package config

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/justin13888/ghmirror/internal/obs"
)

const (
	day = 24 * time.Hour
	// maxWorkers bounds concurrent syncs; each is a handful of processes.
	maxWorkers = 256
)

func parsePositiveInt64(v string) (int64, error) {
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%q is not a positive integer", v)
	}
	return n, nil
}

func parseBool(v string) (bool, error) {
	switch strings.ToLower(v) {
	case "true", "1", "yes", "on":
		return true, nil
	case "false", "0", "no", "off":
		return false, nil
	}
	return false, fmt.Errorf("%q is not a boolean (use true or false)", v)
}

// parseURL accepts an absolute http(s) URL without credentials, query or
// fragment, and returns it without a trailing slash.
func parseURL(v string) (string, error) {
	u, err := url.Parse(v)
	if err != nil {
		return "", errors.New("not a valid URL")
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return "", errors.New("must be an http or https URL")
	case u.Host == "" || u.Hostname() == "":
		return "", errors.New("URL has no host")
	case u.User != nil:
		return "", errors.New("URL must not contain credentials")
	case u.RawQuery != "" || u.Fragment != "":
		return "", errors.New("URL must not have a query or fragment")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func parseDir(v string) (string, error) {
	if !filepath.IsAbs(v) {
		return "", fmt.Errorf("%q is not an absolute path", v)
	}
	return filepath.Clean(v), nil
}

// parseGlobs splits a comma-separated list of owner/repo globs, lower-cases
// them (names are matched lower-cased) and validates each with path.Match.
func parseGlobs(v string) ([]string, error) {
	var globs []string
	for part := range strings.SplitSeq(v, ",") {
		g := strings.ToLower(strings.TrimSpace(part))
		if g == "" {
			return nil, errors.New("empty glob in list")
		}
		if _, err := path.Match(g, "owner/repo"); err != nil {
			return nil, fmt.Errorf("glob %q: %w", g, err)
		}
		if strings.Count(g, "/") != 1 {
			return nil, fmt.Errorf("glob %q must have the form owner/repo (one slash); it could never match", g)
		}
		globs = append(globs, g)
	}
	return globs, nil
}

// ParseDuration is time.ParseDuration with an optional leading day count:
// "365d", "1d12h", "90m". Negative durations are rejected.
func ParseDuration(v string) (time.Duration, error) {
	bad := fmt.Errorf("%q is not a duration (examples: 90s, 2m, 12h, 365d)", v)
	var total time.Duration
	rest := v
	if i := strings.IndexByte(v, 'd'); i >= 0 {
		days, err := strconv.ParseInt(v[:i], 10, 64)
		if err != nil || days < 0 || days > int64(math.MaxInt64/day) {
			return 0, bad
		}
		total = time.Duration(days) * day
		rest = v[i+1:]
		if rest == "" {
			return total, nil
		}
	}
	d, err := time.ParseDuration(rest)
	if err != nil || d < 0 || d > math.MaxInt64-total {
		return 0, bad
	}
	return total + d, nil
}

func parsePollInterval(v string) (time.Duration, error) {
	d, err := ParseDuration(v)
	if err != nil {
		return 0, err
	}
	if d < time.Second {
		return 0, fmt.Errorf("%q is too short (minimum 1s)", v)
	}
	return d, nil
}

// parseRetention returns 0 for "forever".
func parseRetention(v string) (time.Duration, error) {
	if strings.EqualFold(v, "forever") {
		return 0, nil
	}
	d, err := ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%w, or forever", err)
	}
	if d < time.Second {
		return 0, fmt.Errorf("%q is too short (minimum 1s; use forever to keep everything)", v)
	}
	return d, nil
}

func parseWorkers(v string) (int, error) {
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > maxWorkers {
		return 0, fmt.Errorf("%q is not an integer between 1 and %d", v, maxWorkers)
	}
	return n, nil
}

var sizeUnits = []struct {
	suffix string
	factor uint64
}{
	// Longest suffixes first, so "KiB" is not read as "B".
	{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}, {"TiB", 1 << 40},
	{"KB", 1e3}, {"MB", 1e6}, {"GB", 1e9}, {"TB", 1e12},
	{"B", 1},
}

// ParseMinFree reads a free-space threshold: a percentage of the volume
// ("10%") or a size ("5GiB", "500MB", "1073741824"). "0" or "0%" disables
// the disk guard.
func ParseMinFree(v string) (MinFree, error) {
	bad := fmt.Errorf("%q is neither a percentage (10%%) nor a size (5GiB, 500MB)", v)
	if pct, ok := strings.CutSuffix(v, "%"); ok {
		p, err := strconv.ParseFloat(pct, 64)
		if err != nil || math.IsNaN(p) || p < 0 || p >= 100 {
			return MinFree{}, bad
		}
		return MinFree{Percent: p}, nil
	}
	n, ok := parseSize(v)
	if !ok {
		return MinFree{}, bad
	}
	return MinFree{Bytes: n}, nil
}

// parseSize reads a number of bytes with an optional unit.
func parseSize(v string) (uint64, bool) {
	digits, factor := v, uint64(1)
	for _, u := range sizeUnits {
		if d, ok := strings.CutSuffix(v, u.suffix); ok {
			digits, factor = strings.TrimSpace(d), u.factor
			break
		}
	}
	n, err := strconv.ParseUint(digits, 10, 64)
	if err != nil || n > math.MaxUint64/factor {
		return 0, false
	}
	return n * factor, true
}

// parseCap reads an upper limit in bytes; 0 is no limit.
func parseCap(v string) (int64, error) {
	n, ok := parseSize(v)
	if !ok || n > math.MaxInt64 {
		return 0, fmt.Errorf("%q is not a size (examples: 2GiB, 500MB; 0 is no limit)", v)
	}
	return int64(n), nil
}

func parseAddr(v string) (string, error) {
	_, port, err := net.SplitHostPort(v)
	if err != nil {
		return "", fmt.Errorf("%q is not a listen address (host:port or :port)", v)
	}
	// Port 0 asks the OS for a free port; the chosen address is logged.
	if n, err := strconv.Atoi(port); err != nil || n < 0 || n > 65535 {
		return "", fmt.Errorf("%q has an invalid port", v)
	}
	return v, nil
}

func parseLevel(v string) (slog.Level, error) {
	return obs.ParseLevel(v)
}

// ParseURL validates a base URL the way the URL settings are validated (an
// absolute http(s) URL without credentials, query or fragment) and returns
// it without a trailing slash. Command-line flags that override a URL
// setting use it.
func ParseURL(v string) (string, error) {
	return parseURL(strings.TrimSpace(v))
}
