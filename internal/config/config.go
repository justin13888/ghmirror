// Package config loads and validates ghmirror's configuration from the
// environment and an optional YAML file (docs/spec/10-config.md).
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// EnvPrefix starts every ghmirror environment variable.
const EnvPrefix = "GHM_"

// fileEnv names the optional YAML file.
const fileEnv = "GHM_CONFIG"

// Config is the validated configuration.
type Config struct {
	// AppID is the GitHub App ID.
	AppID int64
	// AppKeyFile is the path of the App's PEM private key.
	AppKeyFile string
	// PublicURL is the external base URL of the web interface, without a
	// trailing slash.
	PublicURL string
	// OIDCIssuer is the OpenID Connect issuer URL.
	OIDCIssuer string
	// OIDCClientID is the OAuth client ID.
	OIDCClientID string
	// OIDCClientSecretFile and OIDCClientKeyFile are the paths of the
	// client secret and of the client's private key. Exactly one is set;
	// the key is for providers that enforce FAPI 2.0.
	OIDCClientSecretFile string
	OIDCClientKeyFile    string
	// OIDCMachineAudience is the audience of the provider's access tokens
	// that work as a git password; empty when none does.
	OIDCMachineAudience string
	// DataDir holds the repositories and the state DB.
	DataDir string
	// Include and Exclude are lower-cased globs on "owner/repo"
	// (path.Match semantics; exclude wins).
	Include []string
	Exclude []string
	// SkipArchived and SkipForks filter repositories by kind.
	SkipArchived bool
	SkipForks    bool
	// PollInterval is the time between syncs of one repository.
	PollInterval time.Duration
	// Workers is the number of concurrent repository syncs.
	Workers int
	// Retention is how long discarded history is kept; zero means forever.
	Retention time.Duration
	// MinFree is the free-space threshold of the disk guard.
	MinFree MinFree
	// LFS turns the mirroring and serving of Git LFS objects on.
	LFS bool
	// LFSDir holds the LFS objects; <DataDir>/lfs unless set.
	LFSDir string
	// LFSMaxObject and LFSMaxTotal cap, in bytes, one LFS object and all of
	// them together; zero is no cap.
	LFSMaxObject int64
	LFSMaxTotal  int64
	// LFSMinFree is the free-space threshold of the volume LFSDir is on;
	// MinFree unless set.
	LFSMinFree    MinFree
	lfsMinFreeSet bool
	// ArchiveIssues, ArchivePulls and ArchiveReleases turn archiving of the
	// issues, the pull requests and the releases on.
	ArchiveIssues   bool
	ArchivePulls    bool
	ArchiveReleases bool
	// HTTPAddr and OpsAddr are the listen addresses.
	HTTPAddr string
	OpsAddr  string
	// HealthcheckPingURL is requested after each completed cycle; empty
	// when unset.
	HealthcheckPingURL string
	// LogLevel is the minimum level logged.
	LogLevel slog.Level
	// GitHubURL and GitHubAPIURL locate GitHub, without trailing slashes.
	GitHubURL    string
	GitHubAPIURL string
}

// RetentionForever reports whether discarded history is kept without limit.
func (c *Config) RetentionForever() bool { return c.Retention == 0 }

// MinFree is a free-space threshold: a share of the volume or a byte count.
// Exactly one of the fields is non-zero, unless the guard is disabled (both
// zero).
type MinFree struct {
	// Percent of the volume's capacity, 0 to 100.
	Percent float64
	// Bytes is an absolute amount.
	Bytes uint64
}

// Below reports whether free space is under the threshold on a volume with
// the given capacity.
func (m MinFree) Below(freeBytes, totalBytes uint64) bool {
	if m.Bytes > 0 {
		return freeBytes < m.Bytes
	}
	return float64(freeBytes) < float64(totalBytes)*m.Percent/100
}

// key describes one configuration key: GHM_<NAME> in the environment,
// <name> in the YAML file.
type key struct {
	name     string
	required bool
	// list marks the comma-separated settings, which YAML may give as a
	// sequence.
	list bool
	// local marks the settings the commands that only read a data
	// directory or talk to GitHub's manifest flow need (ScopeLocal).
	local bool
	def   string
	set   func(c *Config, v string) error
}

func (k key) env() string { return EnvPrefix + strings.ToUpper(k.name) }

// keys is the complete configuration surface, in documentation order.
var keys = []key{
	{name: "app_id", required: true, set: func(c *Config, v string) (err error) { c.AppID, err = parsePositiveInt64(v); return }},
	{name: "app_key_file", required: true, set: func(c *Config, v string) error { c.AppKeyFile = v; return nil }},
	{name: "public_url", required: true, set: func(c *Config, v string) (err error) { c.PublicURL, err = parseURL(v); return }},
	{name: "oidc_issuer", required: true, set: func(c *Config, v string) (err error) { c.OIDCIssuer, err = parseURL(v); return }},
	{name: "oidc_client_id", required: true, set: func(c *Config, v string) error { c.OIDCClientID = v; return nil }},
	{name: "oidc_client_secret_file", set: func(c *Config, v string) error { c.OIDCClientSecretFile = v; return nil }},
	{name: "oidc_client_key_file", set: func(c *Config, v string) error { c.OIDCClientKeyFile = v; return nil }},
	{name: "oidc_machine_audience", set: func(c *Config, v string) error { c.OIDCMachineAudience = v; return nil }},
	{name: "data_dir", local: true, def: "/data", set: func(c *Config, v string) (err error) { c.DataDir, err = parseDir(v); return }},
	{name: "include", list: true, def: "*/*", set: func(c *Config, v string) (err error) { c.Include, err = parseGlobs(v); return }},
	{name: "exclude", list: true, set: func(c *Config, v string) (err error) { c.Exclude, err = parseGlobs(v); return }},
	{name: "skip_archived", def: "false", set: func(c *Config, v string) (err error) { c.SkipArchived, err = parseBool(v); return }},
	{name: "skip_forks", def: "false", set: func(c *Config, v string) (err error) { c.SkipForks, err = parseBool(v); return }},
	{name: "poll_interval", def: "2m", set: func(c *Config, v string) (err error) { c.PollInterval, err = parsePollInterval(v); return }},
	{name: "workers", def: "4", set: func(c *Config, v string) (err error) { c.Workers, err = parseWorkers(v); return }},
	{name: "retention", def: "365d", set: func(c *Config, v string) (err error) { c.Retention, err = parseRetention(v); return }},
	{name: "min_free", def: "10%", set: func(c *Config, v string) (err error) { c.MinFree, err = ParseMinFree(v); return }},
	{name: "lfs", def: "false", set: func(c *Config, v string) (err error) { c.LFS, err = parseBool(v); return }},
	{name: "lfs_dir", set: func(c *Config, v string) (err error) { c.LFSDir, err = parseDir(v); return }},
	{name: "lfs_max_object", set: func(c *Config, v string) (err error) { c.LFSMaxObject, err = parseCap(v); return }},
	{name: "lfs_max_total", set: func(c *Config, v string) (err error) { c.LFSMaxTotal, err = parseCap(v); return }},
	{name: "lfs_min_free", set: func(c *Config, v string) (err error) {
		c.LFSMinFree, err = ParseMinFree(v)
		c.lfsMinFreeSet = true
		return
	}},
	{name: "archive_issues", def: "false", set: func(c *Config, v string) (err error) { c.ArchiveIssues, err = parseBool(v); return }},
	{name: "archive_pulls", def: "false", set: func(c *Config, v string) (err error) { c.ArchivePulls, err = parseBool(v); return }},
	{name: "archive_releases", def: "false", set: func(c *Config, v string) (err error) { c.ArchiveReleases, err = parseBool(v); return }},
	{name: "http_addr", def: ":8080", set: func(c *Config, v string) (err error) { c.HTTPAddr, err = parseAddr(v); return }},
	{name: "ops_addr", def: ":9090", set: func(c *Config, v string) (err error) { c.OpsAddr, err = parseAddr(v); return }},
	{name: "healthcheck_ping_url", set: func(c *Config, v string) (err error) { c.HealthcheckPingURL, err = parseURL(v); return }},
	{name: "log_level", local: true, def: "info", set: func(c *Config, v string) (err error) { c.LogLevel, err = parseLevel(v); return }},
	{name: "github_url", local: true, def: "https://github.com", set: func(c *Config, v string) (err error) { c.GitHubURL, err = parseURL(v); return }},
	{name: "github_api_url", local: true, def: "https://api.github.com", set: func(c *Config, v string) (err error) { c.GitHubAPIURL, err = parseURL(v); return }},
}

// Load reads the configuration of this process: os.Environ, plus the YAML
// file named by GHM_CONFIG when that is set.
func Load() (*Config, error) {
	return LoadFrom(os.Environ(), os.ReadFile)
}

// Scope selects how much of the configuration a command needs.
type Scope int

const (
	// ScopeServe is the whole configuration, with every required setting
	// present: what `serve` and `check` need.
	ScopeServe Scope = iota
	// ScopeLocal is the part a command needs that never contacts GitHub as
	// the App nor serves users (`refs-at`, `export`, `app-manifest`): the
	// data directory, the log level and the GitHub URLs. Every other
	// setting is neither required nor validated and stays at its zero
	// value; unknown names are still errors.
	ScopeLocal
)

// LoadFrom is Load with the environment ("KEY=value" strings) and the file
// reader injected.
func LoadFrom(environ []string, readFile func(string) ([]byte, error)) (*Config, error) {
	return LoadScope(ScopeServe, environ, readFile)
}

// LoadScope is LoadFrom for a command that needs only part of the
// configuration.
func LoadScope(scope Scope, environ []string, readFile func(string) ([]byte, error)) (*Config, error) {
	env, err := ghmEnv(environ)
	if err != nil {
		return nil, err
	}
	var file map[string]string
	path := env[fileEnv]
	if path != "" {
		data, err := readFile(path)
		if err != nil {
			return nil, fmt.Errorf("config: %s: %w", fileEnv, err)
		}
		if file, err = parseYAML(data); err != nil {
			return nil, fmt.Errorf("config: %s (%s): %w", fileEnv, path, err)
		}
	}
	return build(scope, env, file, path)
}

// ghmEnv picks the GHM_* variables and rejects the ones that are not
// configuration keys: a typo must not silently fall back to a default.
func ghmEnv(environ []string) (map[string]string, error) {
	known := map[string]bool{fileEnv: true}
	for _, k := range keys {
		known[k.env()] = true
	}
	env := map[string]string{}
	var unknown []string
	for _, kv := range environ {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || !strings.HasPrefix(name, EnvPrefix) {
			continue
		}
		if !known[name] {
			unknown = append(unknown, name)
			continue
		}
		env[name] = value
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, fmt.Errorf("config: unknown environment variable(s): %s", strings.Join(unknown, ", "))
	}
	return env, nil
}

// build merges environment over file over defaults and validates every key,
// reporting all problems at once.
func build(scope Scope, env, file map[string]string, path string) (*Config, error) {
	c := &Config{}
	var errs []error
	for _, k := range keys {
		if scope == ScopeLocal && !k.local {
			continue
		}
		value, source := k.def, ""
		if v, ok := file[k.name]; ok {
			value, source = v, fmt.Sprintf("%s (%s in %s)", k.env(), k.name, path)
		}
		if v, ok := env[k.env()]; ok {
			value, source = v, k.env()
		}
		value = strings.TrimSpace(value)
		if value == "" {
			if k.required {
				errs = append(errs, fmt.Errorf("config: %s is required", k.env()))
			}
			if source == "" {
				continue // optional and unset: the zero value stands
			}
			if k.def != "" {
				errs = append(errs, fmt.Errorf("config: %s must not be empty", source))
			}
			continue
		}
		if source == "" {
			source = k.env() + " (default)"
		}
		if err := k.set(c, value); err != nil {
			errs = append(errs, fmt.Errorf("config: %s: %w", source, err))
		}
	}
	if scope == ScopeServe && (c.OIDCClientSecretFile == "") == (c.OIDCClientKeyFile == "") {
		errs = append(errs, errors.New("config: exactly one of GHM_OIDC_CLIENT_SECRET_FILE and GHM_OIDC_CLIENT_KEY_FILE is required"))
	}
	if scope == ScopeServe {
		errs = append(errs, c.settleLFS())
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return c, nil
}

// settleLFS fills in the LFS settings that follow another one, and refuses a
// directory ghmirror keeps something else in.
func (c *Config) settleLFS() error {
	if !c.lfsMinFreeSet {
		c.LFSMinFree = c.MinFree
	}
	if c.LFSDir == "" {
		c.LFSDir = filepath.Join(c.DataDir, "lfs")
		return nil
	}
	if c.LFSDir == c.DataDir {
		return fmt.Errorf("config: GHM_LFS_DIR: %s is for other data; choose a directory of its own", c.DataDir)
	}
	for _, taken := range []string{"repos", "archive", ".ghmirror"} {
		dir := filepath.Join(c.DataDir, taken)
		if c.LFSDir == dir || strings.HasPrefix(c.LFSDir, dir+string(filepath.Separator)) {
			return fmt.Errorf("config: GHM_LFS_DIR: %s is for other data; choose a directory of its own", dir)
		}
	}
	return nil
}
