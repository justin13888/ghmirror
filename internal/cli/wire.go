//go:build unix

package cli

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"go.opentelemetry.io/otel/trace"

	"github.com/justin13888/ghmirror/internal/archive"
	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/config"
	"github.com/justin13888/ghmirror/internal/github"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/retention"
	"github.com/justin13888/ghmirror/internal/sched"
	"github.com/justin13888/ghmirror/internal/state"
)

// This file is the seam between this package and the packages `serve` and
// `check` are completed with (github, sched, retention, auth, web, githttp).
// Everything those need is on Components / CheckContext; everything they add
// goes through the two functions below.

// Names of the checks `check` runs that are filled in here.
const (
	// CheckApp: the App key signs a JWT GitHub accepts, and the report
	// lists what would be mirrored and what would be skipped.
	CheckApp = "github app"
	// CheckOIDC: the issuer's discovery document can be fetched and is
	// usable.
	CheckOIDC = "oidc"
)

// PublicListenerReadyCheck is the name the public HTTP server's readiness
// check is registered under (docs/spec/08-ops.md).
const PublicListenerReadyCheck = "public_listener"

// SchedulerService is the name of the service that discovers, syncs and
// runs retention.
const SchedulerService = "scheduler"

// wireServe adds the services that complete `serve`. It runs after every
// component is built and the ops server is in the list, before anything
// starts. Order matters: services start in the order added and stop in
// reverse, so the public HTTP server, added last, stops accepting first.
//
//	c.AddWriter(Service{Name: SchedulerService, Run: ...})  // writer only
//	c.Add(Service{Name: "http server", Start: listen, Run: serve})
//	c.Readiness.Register(PublicListenerReadyCheck, ...)
//
// The scheduler owns the retention pass and the disk guard, so there is no
// separate retention service. It does not recover the repositories: serve
// has done that (openStorage) before this runs.
func wireServe(ctx context.Context, c *Components) error {
	objects, err := wireLFS(ctx, c)
	if err != nil {
		return err
	}
	if !c.Writer() {
		// Only the writer talks to GitHub; a read-only process needs
		// neither the App key nor the API. It still serves.
		c.AddWriter(Service{Name: SchedulerService})
		return wirePublic(c, nil)
	}
	cfg := c.Config
	gh, err := newGitHub(cfg, c.Clock, c.Logger, c.Metrics, c.Tracing.Tracer())
	if err != nil {
		return err
	}
	filter, err := sched.NewFilter(cfg.Include, cfg.Exclude, cfg.SkipArchived, cfg.SkipForks)
	if err != nil {
		return err
	}
	guard := retention.NewGuard(retention.GuardOptions{
		Path: c.Layout.Root, MinFree: cfg.MinFree, Logger: c.Logger, Metrics: c.Metrics,
	})
	passOpts := retention.Options{
		State: c.State, Mirrors: c.Mirrors, Retention: cfg.Retention, Clock: c.Clock, Logger: c.Logger, Metrics: c.Metrics,
	}
	if objects != nil { // or the interface would not be nil
		passOpts.LFS = objects
	}
	threads, err := archive.New(archive.Options{
		State: c.State, Dir: archive.NewDir(c.Layout.Archive, c.Layout.Tmp), GitHub: gh, Kinds: archiveKinds(cfg),
		Room: guard.Room, Clock: c.Clock, Logger: c.Logger, Metrics: c.Metrics,
	})
	if err != nil {
		return err
	}
	passOpts.Archive = threads // with every kind off too: what was stored before still expires
	pass, err := retention.New(passOpts)
	if err != nil {
		return err
	}
	s, err := sched.New(sched.Options{
		State: c.State, Mirrors: c.Mirrors, GitHub: gh, Guard: guard, Retention: pass, LFS: objects, Archive: threads, Filter: filter,
		Storage: sched.StorageOptions{
			DataDir: c.Layout.Root, LFSDir: cfg.LFSDir, MinFree: cfg.MinFree, LFSMinFree: cfg.LFSMinFree,
			LFSMaxTotal: cfg.LFSMaxTotal, Retention: cfg.Retention,
		},
		PollInterval: cfg.PollInterval, Workers: cfg.Workers, HealthcheckPingURL: cfg.HealthcheckPingURL,
		Clock: c.Clock, Logger: c.Logger, Metrics: c.Metrics, Tracer: c.Tracing.Tracer(),
	})
	if err != nil {
		return err
	}
	c.AddWriter(Service{Name: SchedulerService, Run: s.Run})
	// Last, so it is the first to stop accepting at shutdown.
	return wirePublic(c, s)
}

// archiveKinds are the kinds that are turned on.
func archiveKinds(cfg *config.Config) []state.ArchiveKind {
	var kinds []state.ArchiveKind
	if cfg.ArchiveIssues {
		kinds = append(kinds, state.ArchiveIssue)
	}
	if cfg.ArchivePulls {
		kinds = append(kinds, state.ArchivePull)
	}
	if cfg.ArchiveReleases {
		kinds = append(kinds, state.ArchiveRelease)
	}
	return kinds
}

// missingPermissions names what an installation does not let the App read
// although it is turned on. Releases need nothing beyond the contents.
func missingPermissions(cfg *config.Config, inst github.Installation) []string {
	var missing []string
	if cfg.ArchiveIssues && inst.Permissions["issues"] == "" {
		missing = append(missing, "Issues (GHM_ARCHIVE_ISSUES)")
	}
	if cfg.ArchivePulls && inst.Permissions["pull_requests"] == "" {
		missing = append(missing, "Pull requests (GHM_ARCHIVE_PULLS)")
	}
	return missing
}

// newGitHub builds the App client from the configuration.
func newGitHub(cfg *config.Config, clk clock.Clock, log *slog.Logger, m *obs.Metrics, tr trace.Tracer) (*github.Client, error) {
	key, err := github.LoadKey(cfg.AppKeyFile)
	if err != nil {
		return nil, err
	}
	return github.New(github.Options{
		AppID: cfg.AppID, Key: key, APIURL: cfg.GitHubAPIURL, GitURL: cfg.GitHubURL,
		Clock: clk, Logger: log, Metrics: m, Tracer: tr,
	})
}

// wireChecks returns the checks of `check` that need those packages, in
// report order; they run after the built-in ones and see the CheckContext
// those filled in.
func wireChecks() []Check {
	return []Check{
		{Name: CheckApp, Run: checkApp},
		{Name: CheckOIDC, Run: checkOIDC},
	}
}

// checkApp authenticates as the App, lists what it can read and reports
// what `serve` would mirror and what it would skip, with the reason. Any
// failure to authenticate or to get a complete listing fails the check.
func checkApp(ctx context.Context, cc *CheckContext) (string, error) {
	cfg, err := cc.NeedConfig()
	if err != nil {
		return "", err
	}
	gh, err := newGitHub(cfg, clock.System{}, cc.Logger, nil, nil)
	if err != nil {
		return "", err
	}
	filter, err := sched.NewFilter(cfg.Include, cfg.Exclude, cfg.SkipArchived, cfg.SkipForks)
	if err != nil {
		return "", err
	}
	insts, err := gh.Installations(ctx)
	if err != nil {
		return "", err
	}
	var mirrored, skipped, suspended int
	for _, inst := range insts {
		if inst.Suspended() {
			suspended++
			cc.Listf("suspended  installation %d (%s): its repositories cannot be listed or fetched", inst.ID, inst.Account)
			continue
		}
		if missing := missingPermissions(cfg, inst); len(missing) > 0 {
			return "", fmt.Errorf("installation %d (%s) does not grant read access to %s: add the permission in the App's settings and accept it on the installation",
				inst.ID, inst.Account, strings.Join(missing, " and "))
		}
		repos, err := gh.Repositories(ctx, inst.ID)
		if err != nil {
			return "", fmt.Errorf("installation %d (%s): %w", inst.ID, inst.Account, err)
		}
		sort.Slice(repos, func(i, j int) bool { return repos[i].FullName < repos[j].FullName })
		for _, r := range repos {
			if reason := filter.Reason(r.FullName, r.Archived, r.Fork); reason != "" {
				skipped++
				cc.Listf("skip    %s (%s)", r.FullName, reason)
				continue
			}
			mirrored++
			cc.Listf("mirror  %s", r.FullName)
		}
	}
	detail := fmt.Sprintf("app %d authenticated; %d installation(s), %d suspended; %d repositories would be mirrored, %d skipped",
		cfg.AppID, len(insts), suspended, mirrored, skipped)
	return detail, nil
}
