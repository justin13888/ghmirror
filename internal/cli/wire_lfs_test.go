//go:build unix

package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// With LFS on, check proves that its directory can be written to, wherever
// that is, and says what limits apply.
func TestCheckLFSDir(t *testing.T) {
	data, objects := t.TempDir(), filepath.Join(t.TempDir(), "disk", "lfs")
	code, out, errOut := runMain(t, checkEnviron(t, data,
		"GHM_MIN_FREE=0", "GHM_LFS=true", "GHM_LFS_DIR="+objects, "GHM_LFS_MAX_OBJECT=2GiB"), "check")
	if code != ExitOK || errOut != "" {
		t.Fatalf("check: exit %d, stderr %q\n%s", code, errOut, out)
	}
	want := regexp.MustCompile(`^` + regexp.QuoteMeta(objects) +
		` writable; .+ free of .+, minimum none \(disk guard disabled\); object cap 2\.0 GiB, total cap none$`)
	if status, detail := reportLine(t, out, "lfs dir"); status != "ok" || !want.MatchString(detail) {
		t.Errorf("lfs dir: %s %q", status, detail)
	}
	entries, err := os.ReadDir(objects)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "check-") {
			t.Errorf("check left %s behind", e.Name())
		}
	}
}

func TestCheckLFSDirFailures(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sealed := t.TempDir()
	for _, name := range []string{"objects", "tmp"} {
		if err := os.Mkdir(filepath.Join(sealed, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(sealed, 0o500); err != nil { //nolint:gosec // G302: a directory needs its execute bit
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sealed, 0o700) }) //nolint:gosec // G302: so that it can be removed
	for name, tc := range map[string]struct {
		setting, detail string
		root            bool // whether it fails for root too
	}{
		"below the minimum":    {"GHM_LFS_MIN_FREE=9000000TB", "below the minimum, so no object would be fetched", true},
		"under a file":         {"GHM_LFS_DIR=" + filepath.Join(file, "lfs"), "lfs: create ", true},
		"cannot be written to": {"GHM_LFS_DIR=" + sealed, sealed + " is not writable: ", false},
	} {
		t.Run(name, func(t *testing.T) {
			if !tc.root && os.Geteuid() == 0 {
				t.Skip("root may write anywhere")
			}
			code, out, _ := runMain(t, checkEnviron(t, t.TempDir(), "GHM_MIN_FREE=0", "GHM_LFS=true", tc.setting), "check")
			if status, detail := reportLine(t, out, "lfs dir"); code != ExitFailure || status != "FAIL" || !strings.Contains(detail, tc.detail) {
				t.Errorf("exit %d, %s %q", code, status, detail)
			}
			// The data directory has a check of its own.
			if status, _ := reportLine(t, out, "data dir"); status != "ok" {
				t.Errorf("data dir: %s", status)
			}
		})
	}
}
