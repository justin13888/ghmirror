//go:build unix

package sched

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
)

// Run recovers, cycles every poll interval, pings after each completed
// cycle whatever the ping answers, and stops promptly on cancellation.
func TestRunLoopPingsAndStops(t *testing.T) {
	var pings atomic.Int32
	ping := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if pings.Add(1)%2 == 0 || r.URL.Path != "/ping/secret-uuid" {
			http.Error(w, "down", http.StatusInternalServerError)
		}
	}))
	defer ping.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var e *env
	var waits []time.Duration
	e = newEnv(t, func(s *settings) {
		s.pingURL = ping.URL + "/ping/secret-uuid"
		s.wait = func(ctx context.Context, d time.Duration) error {
			waits = append(waits, d)
			// A cycle's work is done before the clock moves on or the
			// loop is stopped.
			e.eventually("the cycle's ping", func() bool { return int(pings.Load()) == len(waits) })
			if len(waits) == 5 {
				cancel()
				return ctx.Err()
			}
			e.clock.Advance(d)
			return nil
		}
	})
	e.gh.AddInstallation(1, "acme")
	u := e.add(1, 10, "acme/app")
	if err := e.s.Run(ctx); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if len(waits) != 5 || pings.Load() != 5 {
		t.Fatalf("%d waits, %d pings; want 5 and 5", len(waits), pings.Load())
	}
	for _, d := range waits {
		if d != poll {
			t.Fatalf("waits = %v, want the poll interval each time", waits)
		}
	}
	e.assertMirrored(10, u)
	st, err := e.s.Status(context.Background())
	if err != nil || !st.LastCycleAt.Equal(t0.Add(4*poll)) || st.CycleID == "" || st.InFlight != 0 {
		t.Fatalf("Status = %+v, %v", st, err)
	}
	if v, ok, err := e.state.Meta(context.Background(), MetaLastCycle); err != nil || !ok || v != itoa(t0.Add(4*poll).Unix()) {
		t.Fatalf("meta %s = %q, %v, %v", MetaLastCycle, v, ok, err)
	}
	if got := testutil.ToFloat64(e.metrics.LastCycle); got != float64(t0.Add(4*poll).Unix()) {
		t.Errorf("last-cycle gauge = %v", got)
	}
	logs := e.logs.String()
	if !strings.Contains(logs, "healthcheck ping failed") || strings.Contains(logs, "secret-uuid") {
		t.Errorf("ping failures must be logged, without the URL")
	}

	// A scheduler that is not the writer refuses to run.
	if err := e.lock.Release(); err != nil {
		t.Fatal(err)
	}
	if err := e.s.Run(context.Background()); !errors.Is(err, mirror.ErrReadOnly) {
		t.Fatalf("Run on a read-only store = %v", err)
	}
}

// Every scheduler log line names its cycle, every line about a repository
// names the repository, and cycles and syncs have spans.
func TestLogsAndSpansCarryCycleAndRepo(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	u, bad := e.add(1, 10, "acme/app"), e.add(1, 11, "acme/broken")
	e.healthy()
	bad.Rename("acme/gone")
	u.Commit("main", "more")
	e.gh.UpdateRepo(10, func(r *fakegithub.Repo) { r.FullName = "acme/renamed" })
	u.Rename("acme/renamed")
	if res := e.cycle(); res.Failed != 1 || res.OK != 1 {
		t.Fatalf("cycle = %+v", res)
	}
	e.gh.RemoveRepo(11)
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.Installations, Status: 500})
	e.cycle()
	for range OrphanAfter {
		e.cycle()
	}

	recs := e.records()
	cycles, perRepo := map[string]bool{}, 0
	for _, rec := range recs {
		id, _ := rec["cycle_id"].(string)
		if id == "" {
			t.Errorf("log line without cycle_id: %v", rec)
		}
		cycles[id] = true
		msg, _ := rec["msg"].(string)
		_, hasRepo := rec["repo_id"]
		if hasRepo {
			perRepo++
		}
		if !hasRepo && (strings.HasPrefix(msg, "sync") || strings.Contains(msg, "repository")) && !strings.HasPrefix(msg, "discovery incomplete") {
			t.Errorf("log line about a repository without repo_id: %v", rec)
		}
		if rec["trace_id"] == nil {
			t.Errorf("log line outside the cycle's span: %v", rec)
		}
	}
	if len(cycles) != 6 || perRepo < 8 {
		t.Fatalf("%d cycle IDs and %d repository lines in %d records", len(cycles), perRepo, len(recs))
	}
	if err := e.trace.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	names := map[string]int{}
	for _, s := range e.spans.GetSpans() {
		names[s.Name]++
	}
	if names["sync cycle"] != 6 || names["repository sync"] < 4 || names["git fetch"] == 0 ||
		names["github GET /app/installations"] != 6 {
		t.Fatalf("spans = %v", names)
	}
}

// GitHub cannot issue tokens (an outage, while the cached ones are gone):
// repositories are skipped, not failed, and keep their status; when tokens
// are back, so is syncing.
func TestTokenOutageSkipsWithoutFailing(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	e.gh.AddInstallation(2, "other")
	u := e.add(1, 10, "acme/app")
	e.healthy()
	u.Commit("main", "during the outage")
	// A repository of an installation that has never had a token: its
	// first sync must not leave an empty directory behind.
	fresh := e.add(2, 20, "other/new")
	e.gh.RevokeTokens()
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.AccessTokens, Status: 500, Times: -1})
	for range 3 {
		res := e.cycle()
		if res.DiscoveryErr == nil || res.Failed != 0 || res.Skipped != 1 || res.Completed {
			t.Fatalf("cycle during the outage = %+v", res)
		}
	}
	if e.hasRow(20) || len(e.dirs()) != 1 {
		t.Fatalf("directories during the outage = %v", e.dirs())
	}
	// The row exists but the token does not.
	if _, _, err := e.state.UpsertRepo(context.Background(), state.Discovered{ID: 20, InstallationID: 2, FullName: "other/new"},
		state.StatusPending, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if res := e.cycle(); res.Skipped != 2 || res.Failed != 0 {
		t.Fatalf("cycle with a pending repository and no token = %+v", res)
	}
	if got := e.dirs(); len(got) != 1 || got[0] != "10.git" {
		t.Fatalf("a first sync without a token left a directory: %v", got)
	}
	defer func() { e.assertMirrored(20, fresh) }()
	if row := e.row(10); row.Status != state.StatusOK || row.FailCount != 0 || row.LastError != "" || !row.NextAttemptAt.IsZero() {
		t.Fatalf("row during the outage = %+v", row)
	}
	if got := testutil.ToFloat64(e.metrics.SyncOutcomes.WithLabelValues(outcomeSkipped)); got != 5 {
		t.Errorf("skipped outcomes counted = %v", got)
	}
	e.gh.ClearFaults()
	e.healthy()
	e.assertMirrored(10, u)
}
