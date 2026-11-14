//go:build unix

package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/config"
	"github.com/justin13888/ghmirror/internal/datadir"
	"github.com/justin13888/ghmirror/internal/state"
)

// reportLine returns the report line of one check, split into status and
// detail.
func reportLine(t *testing.T, report, name string) (status, detail string) {
	t.Helper()
	re := regexp.MustCompile(`(?m)^(ok|FAIL|skip) +` + regexp.QuoteMeta(name) + ` +(.*)$`)
	m := re.FindStringSubmatch(report)
	if m == nil {
		t.Fatalf("the report has no line for %q:\n%s", name, report)
	}
	return m[1], m[2]
}

func TestCheckPasses(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data") // check creates it, as serve would
	code, out, errOut := runMain(t, serveEnviron(dir, "GHM_RETENTION=forever", "GHM_MIN_FREE=0"), "check")
	if code != ExitOK || errOut != "" {
		t.Fatalf("check: exit %d, stderr %q\n%s", code, errOut, out)
	}
	want := map[string][2]string{
		"config":   {"ok", "app 1, public URL https://mirror.example.com, github https://github.com, poll every 2m0s, retention forever"},
		"data dir": {"ok", dir + " writable; "},
		"git":      {"ok", "git "},
		"state db": {"ok", "not created yet"},
		// Filled in by the integration; until then visibly not checked.
		CheckApp:  {"skip", "not part of this build"},
		CheckOIDC: {"skip", "not part of this build"},
	}
	for name, w := range want {
		if status, detail := reportLine(t, out, name); status != w[0] || !strings.HasPrefix(detail, w[1]) {
			t.Errorf("%s: %s %q, want %s %q...", name, status, detail, w[0], w[1])
		}
	}
	if _, detail := reportLine(t, out, "data dir"); !regexp.MustCompile(`; \d[\d.]* [KMGTPE]?i?B free of \d[\d.]* [KMGTPE]?i?B \(\d+\.\d%\), minimum none \(disk guard disabled\)$`).MatchString(detail) {
		t.Errorf("data dir line has no free-space readout: %q", detail)
	}
	if !strings.HasSuffix(out, "\n4 ok, 0 failed, 2 skipped\n") {
		t.Errorf("summary:\n%s", out)
	}
	// It leaves no probe file behind and takes no lock.
	layout := datadir.Paths(dir)
	entries, err := os.ReadDir(layout.Internal)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "check-") {
			t.Errorf("check left %s behind", e.Name())
		}
	}

	// With a state DB, next to a writer that holds the lock.
	lock, err := layout.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Release() }()
	st, err := state.Open(context.Background(), layout.StateDB)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, _, err := st.UpsertRepo(context.Background(), state.Discovered{ID: 1, FullName: "a/b"}, state.StatusPending, t0); err != nil {
		t.Fatal(err)
	}
	code, out, _ = runMain(t, serveEnviron(dir), "check")
	if status, detail := reportLine(t, out, "state db"); code != ExitOK || status != "ok" || detail != "schema version 1, 1 repositories (0 ok, 0 failing)" {
		t.Errorf("state db with a live writer: exit %d, %s %q", code, status, detail)
	}
	if _, detail := reportLine(t, out, "data dir"); !strings.HasSuffix(detail, "minimum 10%") {
		t.Errorf("data dir line: %q", detail)
	}
}

func TestCheckFailures(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	corrupt := t.TempDir()
	layout, err := datadir.Prepare(corrupt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(layout.StateDB, []byte("this is not a database"), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		environ []string
		failed  string // the check that fails
		detail  string
		skipped []string
		summary string
	}{
		{"configuration", []string{"GHM_DATA_DIR=" + t.TempDir(), "GHM_WORKERS=0"}, "config",
			"config: GHM_APP_ID is required; ", []string{"data dir", "state db"}, "1 ok, 1 failed, 4 skipped"},
		{"data directory under a file", serveEnviron(filepath.Join(file, "data")), "data dir",
			"datadir: create ", []string{"state db"}, "2 ok, 1 failed, 3 skipped"},
		{"disk below the minimum", serveEnviron(t.TempDir(), "GHM_MIN_FREE=9000000TB"), "data dir",
			"", nil, "3 ok, 1 failed, 2 skipped"},
		{"corrupt state DB", serveEnviron(corrupt), "state db",
			"state: ", nil, "3 ok, 1 failed, 2 skipped"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, out, errOut := runMain(t, tt.environ, "check")
			if code != ExitFailure || errOut != "ghmirror: check: 1 check(s) failed\n" {
				t.Fatalf("exit %d, stderr %q\n%s", code, errOut, out)
			}
			if status, detail := reportLine(t, out, tt.failed); status != "FAIL" || !strings.HasPrefix(detail, tt.detail) {
				t.Errorf("%s: %s %q", tt.failed, status, detail)
			}
			for _, name := range tt.skipped {
				if status, _ := reportLine(t, out, name); status != "skip" {
					t.Errorf("%s: %s, want skip", name, status)
				}
			}
			// Git does not depend on the rest and is always checked.
			if status, _ := reportLine(t, out, "git"); status != "ok" {
				t.Errorf("git: %s", status)
			}
			if !strings.HasSuffix(out, "\n"+tt.summary+"\n") {
				t.Errorf("summary, want %q:\n%s", tt.summary, out)
			}
		})
	}
	if _, detail := reportLine(t, mustReport(t, serveEnviron(t.TempDir(), "GHM_MIN_FREE=9000000TB")), "data dir"); !strings.Contains(detail, "below GHM_MIN_FREE, so syncing would pause") {
		t.Errorf("disk below the minimum: %q", detail)
	}
}

func mustReport(t *testing.T, environ []string) string {
	t.Helper()
	_, out, _ := runMain(t, environ, "check")
	return out
}

func TestCheckGit(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	out := mustReport(t, serveEnviron(t.TempDir()))
	if status, detail := reportLine(t, out, "git"); status != "FAIL" || !strings.Contains(detail, "git not found in PATH") {
		t.Errorf("without git: %s %q", status, detail)
	}
	script := "#!/bin/sh\necho 'git version 2.30.2'\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil { //nolint:gosec // G306: an executable test double
		t.Fatal(err)
	}
	out = mustReport(t, serveEnviron(t.TempDir()))
	if status, detail := reportLine(t, out, "git"); status != "FAIL" || !strings.Contains(detail, "git 2.30.2 is too old: ghmirror needs git 2.46 or newer") {
		t.Errorf("with an old git: %s %q", status, detail)
	}
}

// The extension point: wired checks run after the built-in ones, see what
// those established, and fail or skip like any other.
func TestCheckExtensionPoint(t *testing.T) {
	var seen *CheckContext
	wired := []Check{
		{Name: CheckApp, Run: func(_ context.Context, cc *CheckContext) (string, error) {
			seen = cc
			cfg, err := cc.NeedConfig()
			if err != nil {
				return "", err
			}
			return "would mirror 2, skip 1\n(acme/secret: excluded) for app " + cfg.PublicURL, nil
		}},
		{Name: CheckOIDC, Run: func(context.Context, *CheckContext) (string, error) {
			return "", errors.New("discovery: 404\nNot Found")
		}},
	}
	var out, errb bytes.Buffer
	dir := t.TempDir()
	a := newApp([]string{"ghmirror", "check"}, nil, &out, &errb, serveEnviron(dir))
	a.wireChecks = func() []Check { return wired }
	if code := a.Run(context.Background()); code != ExitFailure {
		t.Fatalf("exit %d\n%s", code, out.String())
	}
	if seen == nil || seen.Config == nil || seen.Layout == nil || seen.Layout.Root != dir || seen.Git == nil || seen.Logger == nil {
		t.Fatalf("the wired check did not get the built-in results: %+v", seen)
	}
	// Details are one line each, whatever a check returns.
	if status, detail := reportLine(t, out.String(), CheckApp); status != "ok" || detail != "would mirror 2, skip 1; (acme/secret: excluded) for app https://mirror.example.com" {
		t.Errorf("app: %s %q", status, detail)
	}
	if status, detail := reportLine(t, out.String(), CheckOIDC); status != "FAIL" || detail != "discovery: 404; Not Found" {
		t.Errorf("oidc: %s %q", status, detail)
	}
	if !strings.HasSuffix(out.String(), "\n5 ok, 1 failed, 0 skipped\n") {
		t.Errorf("summary:\n%s", out.String())
	}

	// Without a configuration the wired check skips through NeedConfig.
	out.Reset()
	a = newApp([]string{"ghmirror", "check"}, nil, &out, &errb, nil)
	a.wireChecks = func() []Check { return wired[:1] }
	a.Run(context.Background())
	if status, detail := reportLine(t, out.String(), CheckApp); status != "skip" || detail != "needs a valid configuration" {
		t.Errorf("app without configuration: %s %q", status, detail)
	}
}

type failingWriter struct{ after int }

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.after <= 0 {
		return 0, errors.New("broken pipe")
	}
	w.after--
	return len(p), nil
}

func TestCheckReportWriteError(t *testing.T) {
	checks := []Check{{Name: "one", Run: func(context.Context, *CheckContext) (string, error) { return "fine", nil }}}
	for after := range 2 {
		if _, err := runChecks(context.Background(), &failingWriter{after: after}, checks, &CheckContext{}); err == nil {
			t.Errorf("runChecks ignored a write error after %d writes", after)
		}
	}
	a := newApp([]string{"ghmirror", "check"}, nil, &failingWriter{}, &bytes.Buffer{}, nil)
	if code := a.Run(context.Background()); code != ExitFailure {
		t.Errorf("check with a broken stdout: exit %d", code)
	}
}

func TestHumanSizes(t *testing.T) {
	for n, want := range map[uint64]string{
		0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 1536: "1.5 KiB", 5 << 30: "5.0 GiB", 1 << 40: "1.0 TiB", 1 << 63: "8.0 EiB",
	} {
		if got := humanBytes(n); got != want {
			t.Errorf("humanBytes(%d) = %q, want %q", n, got, want)
		}
	}
	if got := minFreeString(config.MinFree{Bytes: 5 << 30}); got != "5.0 GiB" {
		t.Errorf("minFreeString(bytes) = %q", got)
	}
	if percent(1, 0) != 0 || percent(1, 4) != 25 {
		t.Error("percent")
	}
	if _, _, err := diskSpace(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("diskSpace of a missing path succeeded")
	}
}
