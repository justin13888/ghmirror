package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/justin13888/ghmirror/internal/obs"
)

func alive(pid int) bool {
	// Signal 0 probes; a zombie awaiting its reaper still counts as gone
	// for our purposes, so read its state too.
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
	return len(fields) > 0 && fields[0] != "Z"
}

// Timeout and cancellation kill the whole process group, not just git.
func TestKillTakesTheProcessGroup(t *testing.T) {
	for _, mode := range []string{"timeout", "cancel", "ignores-sigterm"} {
		t.Run(mode, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pids")
			trap := ""
			if mode == "ignores-sigterm" {
				trap = "trap '' TERM\n" // inherited by the sleep below
			}
			r := runner(t, Options{WaitDelay: 300 * time.Millisecond, GitPath: script(t, trap+`
sleep 300 &
echo "$$ $!" > '`+pidFile+`'
wait`)})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cmd := Cmd{Args: []string{"fetch"}}
			want := context.Canceled
			if mode == "timeout" {
				cmd.Timeout = 300 * time.Millisecond
				want = context.DeadlineExceeded
			} else {
				go func() {
					for {
						if _, err := os.Stat(pidFile); err == nil {
							cancel()
							return
						}
						time.Sleep(5 * time.Millisecond)
					}
				}()
			}
			start := time.Now()
			_, err := r.Run(ctx, cmd)
			if !errors.Is(err, want) || ExitCode(err) != -1 {
				t.Fatalf("killed command returned %v", err)
			}
			if elapsed := time.Since(start); elapsed > 20*time.Second {
				t.Fatalf("Run took %v to return after the kill", elapsed)
			}
			data, err := os.ReadFile(pidFile)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range strings.Fields(string(data)) {
				pid, _ := strconv.Atoi(f)
				deadline := time.Now().Add(10 * time.Second)
				for alive(pid) {
					if time.Now().After(deadline) {
						t.Fatalf("process %d of the killed group is still running", pid)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
		})
	}
}

// Cancellation asks politely first: git removes its lock files when it gets
// SIGTERM, and cannot when it gets SIGKILL.
//
// The script uses builtins only once it has announced itself. A child forked
// around that moment (a background sleep, say) can receive the group's
// SIGTERM between fork and exec, while it still has the shell's trap, and
// lose it; it then lives on holding the output pipe, and Run rightly waits
// the whole WaitDelay for it.
func TestCancelSendsSIGTERMFirst(t *testing.T) {
	dir := t.TempDir()
	started, cleaned := filepath.Join(dir, "started"), filepath.Join(dir, "cleaned")
	r := runner(t, Options{WaitDelay: 10 * time.Second, GitPath: script(t, `
trap 'echo bye > "`+cleaned+`"; exit 0' TERM
echo hi > "`+started+`"
while :; do :; done`)})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			if _, err := os.Stat(started); err == nil {
				cancel()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	start := time.Now()
	_, err := r.Run(ctx, Cmd{Args: []string{"fetch"}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled command returned %v", err)
	}
	if _, err := os.Stat(cleaned); err != nil {
		t.Fatal("the child was killed outright: its SIGTERM handler never ran")
	}
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Fatalf("Run waited %v although the child exited on SIGTERM", elapsed)
	}
}

// A stdin reader that never returns must not keep Run from returning.
func TestBlockedStdinDoesNotHangRun(t *testing.T) {
	r := runner(t, Options{GitPath: script(t, "exit 0")})
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	done := make(chan error, 1)
	go func() {
		_, err := r.Run(context.Background(), Cmd{Args: []string{"hash-object"}, Stdin: pr})
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Run is stuck waiting for a stdin reader the child never read")
	}
}

func TestObservability(t *testing.T) {
	var logs bytes.Buffer
	metrics := obs.NewMetrics()
	spans := tracetest.NewInMemoryExporter()
	tracing := obs.NewTracing(spans, "test")
	r := runner(t, Options{
		GitPath: script(t, `[ "$1" = fail ] && exit 1; exit 0`),
		Logger:  obs.NewLogger(&logs, slog.LevelDebug),
		Metrics: metrics,
		Tracer:  tracing.Tracer(),
	})
	ctx := context.Background()
	secretArg := "https://example.com/secret-repo.git"
	if _, err := r.Run(ctx, Cmd{Args: []string{"ls-remote", secretArg}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(ctx, Cmd{Args: []string{"fail", secretArg}}); err == nil {
		t.Fatal("expected a failure")
	}
	if _, err := r.Run(ctx, Cmd{Args: []string{"--exec-path"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(ctx, Cmd{Args: []string{"Weird Sub;command"}}); err != nil {
		t.Fatal(err)
	}

	// One series per (command, outcome); unrecognisable names collapse to
	// "git" so arguments can never become label values.
	if n := testutil.CollectAndCount(metrics.GitCommandDuration); n != 3 {
		t.Errorf("duration series = %d, want 3 (ls-remote/ok, fail/error, git/ok)", n)
	}
	problems, err := testutil.CollectAndLint(metrics.GitCommandDuration)
	if err != nil || len(problems) != 0 {
		t.Errorf("metric lint: %v, %v", problems, err)
	}

	if err := tracing.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range spans.GetSpans() {
		names = append(names, s.Name)
		for _, a := range s.Attributes {
			if strings.Contains(fmt.Sprint(a.Value.AsInterface()), "secret") {
				t.Errorf("span %s carries an argument: %v", s.Name, a)
			}
		}
		if strings.Contains(s.Status.Description, "secret") {
			t.Errorf("span %s status carries an argument", s.Name)
		}
	}
	if !slices.Equal(names, []string{"git ls-remote", "git fail", "git git", "git git"}) {
		t.Errorf("span names = %v", names)
	}
	if strings.Contains(logs.String(), "secret") {
		t.Errorf("a log line carries an argument:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), `"command":"ls-remote"`) || !strings.Contains(logs.String(), `"outcome":"error"`) {
		t.Errorf("git commands are not logged:\n%s", logs.String())
	}
}
