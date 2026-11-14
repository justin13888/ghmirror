package gitx

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// MinVersion is the oldest git ghmirror works with: `update-ref --stdin`
// gained `symref-update` in 2.46, which the sync apply step relies on.
var MinVersion = Version{Major: 2, Minor: 46}

// Version is a git release number.
type Version struct {
	Major, Minor, Patch int
}

func (v Version) String() string {
	return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
}

// Less reports whether v is older than o.
func (v Version) Less(o Version) bool {
	if v.Major != o.Major {
		return v.Major < o.Major
	}
	if v.Minor != o.Minor {
		return v.Minor < o.Minor
	}
	return v.Patch < o.Patch
}

// ParseVersion reads the output of `git version`, for example
// "git version 2.47.1" or "git version 2.39.5 (Apple Git-154)".
func ParseVersion(out string) (Version, error) {
	fields := strings.Fields(out)
	if len(fields) < 3 || fields[0] != "git" || fields[1] != "version" {
		return Version{}, fmt.Errorf("unrecognised `git version` output %q", strings.TrimSpace(out))
	}
	parts := strings.Split(fields[2], ".")
	if len(parts) < 2 {
		return Version{}, fmt.Errorf("unrecognised git version number %q", fields[2])
	}
	var nums [3]int
	for i := 0; i < 3 && i < len(parts); i++ {
		n, err := strconv.Atoi(parts[i])
		if err != nil {
			if i < 2 {
				return Version{}, fmt.Errorf("unrecognised git version number %q", fields[2])
			}
			break // a suffix such as "rc1" or "windows" in the patch slot
		}
		nums[i] = n
	}
	return Version{Major: nums[0], Minor: nums[1], Patch: nums[2]}, nil
}

// Version runs `git version`.
func (r *Runner) Version(ctx context.Context) (Version, error) {
	res, err := r.Run(ctx, Cmd{Args: []string{"version"}, Timeout: 30 * time.Second, MaxStdout: 4096})
	if err != nil {
		return Version{}, err
	}
	return ParseVersion(string(res.Stdout))
}

// CheckVersion fails with an actionable message when git is older than
// MinVersion.
func (r *Runner) CheckVersion(ctx context.Context) error {
	v, err := r.Version(ctx)
	if err != nil {
		return fmt.Errorf("determine git version: %w", err)
	}
	if v.Less(MinVersion) {
		return fmt.Errorf("git %s is too old: ghmirror needs git %d.%d or newer (found at %s)",
			v, MinVersion.Major, MinVersion.Minor, r.git)
	}
	return nil
}

// ExecPath returns git's directory of helper programs (`git --exec-path`).
func (r *Runner) ExecPath(ctx context.Context) (string, error) {
	res, err := r.Run(ctx, Cmd{Args: []string{"--exec-path"}, Timeout: 30 * time.Second, MaxStdout: 4096})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(res.Stdout)), nil
}
