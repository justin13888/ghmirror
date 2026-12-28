//go:build unix

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/justin13888/ghmirror/internal/config"
	"github.com/justin13888/ghmirror/internal/datadir"
	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/retention"
	"github.com/justin13888/ghmirror/internal/state"
)

// checkTimeout bounds one check of `ghmirror check`.
const checkTimeout = 30 * time.Second

// Check is one line of the `check` report.
type Check struct {
	// Name labels the line.
	Name string
	// Run returns a one-line detail for the report. A nil error is "ok", a
	// Skip is "skip" and anything else is "FAIL". It may store what it
	// established on the CheckContext for the checks after it.
	Run func(ctx context.Context, cc *CheckContext) (detail string, err error)
}

// CheckContext is what the checks share. The built-in checks fill it in as
// they pass; a later check that needs a field which is still unset skips.
type CheckContext struct {
	// Environ and ReadFile are the configuration sources.
	Environ  []string
	ReadFile func(string) ([]byte, error)
	Logger   *slog.Logger
	// Config is set by the configuration check.
	Config *config.Config
	// Layout is set by the data directory check.
	Layout *datadir.Layout
	// Git is set by the git check.
	Git *gitx.Runner

	// listing holds the lines the running check wants below its own.
	listing []string
}

// Listf adds a line to the list printed, indented, below the status line
// of the check that is running: what a check found, item by item.
func (cc *CheckContext) Listf(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	cc.listing = append(cc.listing, strings.Join(strings.Fields(line), " "))
}

// skipped is the error of a check that could not run.
type skipped struct{ reason string }

func (s *skipped) Error() string { return s.reason }

// Skip returns the error a check reports when it cannot run (what it needs
// did not pass). A skip is not a failure.
func Skip(reason string) error { return &skipped{reason: reason} }

// NeedConfig returns the configuration, or a Skip when it did not validate.
func (cc *CheckContext) NeedConfig() (*config.Config, error) {
	if cc.Config == nil {
		return nil, Skip("needs a valid configuration")
	}
	return cc.Config, nil
}

// builtinChecks are the checks that need nothing outside this package's own
// dependencies, in report order.
func builtinChecks() []Check {
	return []Check{
		{Name: "config", Run: checkConfig},
		{Name: "data dir", Run: checkDataDir},
		{Name: "lfs dir", Run: checkLFSDir},
		{Name: "git", Run: checkGit},
		{Name: "state db", Run: checkStateDB},
	}
}

// runChecks runs the checks in order, writes the report to w and returns the
// number that failed.
func runChecks(ctx context.Context, w io.Writer, checks []Check, cc *CheckContext) (failed int, err error) {
	width := 0
	for _, c := range checks {
		width = max(width, len(c.Name))
	}
	var ok, skip int
	for _, c := range checks {
		cctx, cancel := context.WithTimeout(ctx, checkTimeout)
		detail, cerr := c.Run(cctx, cc)
		cancel()
		status := "ok"
		var s *skipped
		switch {
		case errors.As(cerr, &s):
			status, detail = "skip", s.reason
			skip++
		case cerr != nil:
			status, detail = "FAIL", cerr.Error()
			failed++
			cc.listing = nil // a list that stopped at the failure would mislead
		default:
			ok++
		}
		// One line per check, whatever the detail contains.
		detail = strings.Join(strings.FieldsFunc(detail, func(r rune) bool { return r == '\n' || r == '\r' }), "; ")
		if _, err := fmt.Fprintf(w, "%-4s  %-*s  %s\n", status, width, c.Name, detail); err != nil {
			return failed, err
		}
		for _, line := range cc.listing {
			if _, err := fmt.Fprintf(w, "      %s\n", line); err != nil {
				return failed, err
			}
		}
		cc.listing = nil
	}
	_, err = fmt.Fprintf(w, "\n%d ok, %d failed, %d skipped\n", ok, failed, skip)
	return failed, err
}

// check validates the deployment without starting it and prints a report.
// It takes no lock and changes nothing except creating the data directory's
// skeleton, as `serve` would.
func (a *App) check(ctx context.Context, args []string) error {
	if err := a.noArgs(a.flagSet("check"), args); err != nil {
		return err
	}
	cc := &CheckContext{Environ: a.environ, ReadFile: a.readFile, Logger: obs.Discard()}
	failed, err := runChecks(ctx, a.stdout, append(builtinChecks(), a.wireChecks()...), cc)
	if err != nil {
		return fmt.Errorf("write report: %w", err)
	}
	if failed > 0 {
		return fmt.Errorf("%d check(s) failed", failed)
	}
	return nil
}

func checkConfig(_ context.Context, cc *CheckContext) (string, error) {
	cfg, err := config.LoadScope(config.ScopeServe, cc.Environ, cc.ReadFile)
	if err != nil {
		return "", err
	}
	cc.Config = cfg
	retention := "forever"
	if !cfg.RetentionForever() {
		retention = cfg.Retention.String()
	}
	return fmt.Sprintf("app %d, public URL %s, github %s, poll every %s, retention %s",
		cfg.AppID, cfg.PublicURL, cfg.GitHubURL, cfg.PollInterval, retention), nil
}

// checkDataDir proves the data directory can be created and written to, and
// reads the free space the disk guard will be judging.
func checkDataDir(_ context.Context, cc *CheckContext) (string, error) {
	cfg, err := cc.NeedConfig()
	if err != nil {
		return "", err
	}
	layout, err := datadir.Prepare(cfg.DataDir)
	if err != nil {
		return "", err
	}
	// The same kind of write serve does first: a file in the internal
	// directory, flushed to the volume.
	probe, err := os.CreateTemp(layout.Internal, "check-*")
	if err != nil {
		return "", fmt.Errorf("%s is not writable: %w", cfg.DataDir, err)
	}
	_, werr := probe.WriteString("ghmirror check\n")
	serr := probe.Sync()
	cerr := probe.Close()
	rerr := os.Remove(probe.Name())
	if err := errors.Join(werr, serr, cerr, rerr); err != nil {
		return "", fmt.Errorf("%s is not writable: %w", cfg.DataDir, err)
	}
	free, total, err := retention.Statfs(layout.Root)
	if err != nil {
		return "", err
	}
	cc.Layout = &layout
	detail := fmt.Sprintf("%s writable; %s free of %s (%.1f%%), minimum %s",
		layout.Root, humanBytes(free), humanBytes(total), percent(free, total), minFreeString(cfg.MinFree))
	if cfg.MinFree.Below(free, total) {
		return "", fmt.Errorf("%s: below GHM_MIN_FREE, so syncing would pause", detail)
	}
	return detail, nil
}

func checkGit(ctx context.Context, cc *CheckContext) (string, error) {
	// Independent of the data directory, so git is checked even when that
	// failed: HOME and TMPDIR of this one child are a scratch directory.
	scratch, err := os.MkdirTemp("", "ghmirror-check-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	git, err := gitx.New(gitx.Options{Home: scratch, TmpDir: scratch, Logger: cc.Logger})
	if err != nil {
		return "", err
	}
	if err := git.CheckVersion(ctx); err != nil {
		return "", err
	}
	v, err := git.Version(ctx)
	if err != nil {
		return "", err
	}
	if cc.Layout != nil {
		// What later checks get runs in the data directory, like serve's.
		if git, err = gitx.New(gitx.Options{Home: cc.Layout.Home, TmpDir: cc.Layout.Tmp, Logger: cc.Logger}); err != nil {
			return "", err
		}
		cc.Git = git
	}
	return fmt.Sprintf("git %s (needs %d.%d or newer)", v, gitx.MinVersion.Major, gitx.MinVersion.Minor), nil
}

// checkStateDB opens the state DB the way a process without the writer lock
// does: query-only, so it is safe next to a running serve and never
// migrates.
func checkStateDB(ctx context.Context, cc *CheckContext) (string, error) {
	if cc.Layout == nil {
		return "", Skip("needs a usable data directory")
	}
	if _, err := os.Stat(cc.Layout.StateDB); errors.Is(err, fs.ErrNotExist) {
		return "not created yet; the first start creates it", nil
	}
	st, err := state.OpenReadOnly(ctx, cc.Layout.StateDB)
	if err != nil {
		return "", err
	}
	defer func() { _ = st.Close() }()
	if err := st.Ping(ctx); err != nil {
		return "", err
	}
	version, err := st.SchemaVersion(ctx)
	if err != nil {
		return "", err
	}
	counts, err := st.CountByStatus(ctx)
	if err != nil {
		return "", err
	}
	total := 0
	for _, n := range counts {
		total += n
	}
	return fmt.Sprintf("schema version %d, %d repositories (%d ok, %d failing)",
		version, total, counts[state.StatusOK], counts[state.StatusFailing]), nil
}

func percent(part, whole uint64) float64 {
	if whole == 0 {
		return 0
	}
	return float64(part) / float64(whole) * 100
}

func minFreeString(m config.MinFree) string {
	switch {
	case m.Bytes > 0:
		return humanBytes(m.Bytes)
	case m.Percent > 0:
		return fmt.Sprintf("%g%%", m.Percent)
	}
	return "none (disk guard disabled)"
}

// humanBytes renders a size with a binary unit: "12.3 GiB".
func humanBytes(n uint64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}
	v, i := float64(n), 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}
