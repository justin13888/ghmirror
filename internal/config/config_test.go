package config

import (
	"errors"
	"io/fs"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"
)

var required = []string{
	"GHM_APP_ID=12345",
	"GHM_APP_KEY_FILE=/secrets/app.pem",
	"GHM_PUBLIC_URL=https://mirror.example.com/",
	"GHM_OIDC_ISSUER=https://id.example.com/realms/x",
	"GHM_OIDC_CLIENT_ID=ghmirror",
	"GHM_OIDC_CLIENT_SECRET_FILE=/secrets/oidc",
}

func noFile(string) ([]byte, error) { return nil, fs.ErrNotExist }

func fileWith(content string) func(string) ([]byte, error) {
	return func(path string) ([]byte, error) {
		if path != "/etc/ghmirror.yaml" {
			return nil, fs.ErrNotExist
		}
		return []byte(content), nil
	}
}

func with(extra ...string) []string {
	return append(append([]string{"PATH=/bin", "HOME=/root", "NOTGHM_X=1"}, required...), extra...)
}

func TestLoadDefaults(t *testing.T) {
	c, err := LoadFrom(with(), noFile)
	if err != nil {
		t.Fatal(err)
	}
	want := &Config{
		AppID:        12345,
		AppKeyFile:   "/secrets/app.pem",
		PublicURL:    "https://mirror.example.com",
		OIDCIssuer:   "https://id.example.com/realms/x",
		OIDCClientID: "ghmirror",

		OIDCClientSecretFile: "/secrets/oidc",

		DataDir:      "/data",
		Include:      []string{"*/*"},
		PollInterval: 2 * time.Minute,
		Workers:      4,
		Retention:    365 * 24 * time.Hour,
		MinFree:      MinFree{Percent: 10},
		LFSDir:       "/data/lfs",
		LFSMinFree:   MinFree{Percent: 10},
		HTTPAddr:     ":8080",
		OpsAddr:      ":9090",
		LogLevel:     slog.LevelInfo,
		GitHubURL:    "https://github.com",
		GitHubAPIURL: "https://api.github.com",
	}
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("defaults =\n %+v\nwant\n %+v", c, want)
	}
	if c.RetentionForever() {
		t.Fatal("default retention is forever")
	}
}

func TestLoadEveryKeyFromEnvironment(t *testing.T) {
	c, err := LoadFrom(with(
		"GHM_OIDC_CLIENT_SECRET_FILE=",
		"GHM_OIDC_CLIENT_KEY_FILE=/secrets/oidc-key.pem",
		"GHM_OIDC_MACHINE_AUDIENCE=2001",
		"GHM_DATA_DIR=/srv/ghm/",
		"GHM_INCLUDE=Acme/*, other/Tool-?",
		"GHM_EXCLUDE=acme/secret-*",
		"GHM_SKIP_ARCHIVED=true",
		"GHM_SKIP_FORKS=1",
		"GHM_POLL_INTERVAL=30s",
		"GHM_WORKERS=16",
		"GHM_RETENTION=forever",
		"GHM_MIN_FREE=5GiB",
		"GHM_ARCHIVE_ISSUES=true",
		"GHM_ARCHIVE_PULLS=true",
		"GHM_ARCHIVE_RELEASES=true",
		"GHM_LFS=true",
		"GHM_LFS_DIR=/srv/lfs/",
		"GHM_LFS_MAX_OBJECT=2GiB",
		"GHM_LFS_MAX_TOTAL=500GB",
		"GHM_LFS_MIN_FREE=0",
		"GHM_HTTP_ADDR=127.0.0.1:8000",
		"GHM_OPS_ADDR=[::1]:9000",
		"GHM_HEALTHCHECK_PING_URL=https://hc.example.com/ping/abc",
		"GHM_LOG_LEVEL=debug",
		"GHM_GITHUB_URL=https://ghe.example.com",
		"GHM_GITHUB_API_URL=https://ghe.example.com/api/v3/",
	), noFile)
	if err != nil {
		t.Fatal(err)
	}
	checks := map[string]bool{
		"secret file":  c.OIDCClientSecretFile == "",
		"key file":     c.OIDCClientKeyFile == "/secrets/oidc-key.pem",
		"audience":     c.OIDCMachineAudience == "2001",
		"data dir":     c.DataDir == "/srv/ghm",
		"include":      reflect.DeepEqual(c.Include, []string{"acme/*", "other/tool-?"}),
		"exclude":      reflect.DeepEqual(c.Exclude, []string{"acme/secret-*"}),
		"skips":        c.SkipArchived && c.SkipForks,
		"poll":         c.PollInterval == 30*time.Second,
		"workers":      c.Workers == 16,
		"retention":    c.RetentionForever(),
		"min free":     c.MinFree == MinFree{Bytes: 5 << 30},
		"archive":      c.ArchiveIssues && c.ArchivePulls && c.ArchiveReleases,
		"lfs":          c.LFS && c.LFSDir == "/srv/lfs" && c.LFSMaxObject == 2<<30 && c.LFSMaxTotal == 500e9,
		"lfs min free": c.LFSMinFree == MinFree{},
		"addrs":        c.HTTPAddr == "127.0.0.1:8000" && c.OpsAddr == "[::1]:9000",
		"healthcheck":  c.HealthcheckPingURL == "https://hc.example.com/ping/abc",
		"log level":    c.LogLevel == slog.LevelDebug,
		"github urls":  c.GitHubURL == "https://ghe.example.com" && c.GitHubAPIURL == "https://ghe.example.com/api/v3",
		"empty unset":  true,
		"public url /": c.PublicURL == "https://mirror.example.com",
	}
	for name, ok := range checks {
		if !ok {
			t.Errorf("%s: wrong value in %+v", name, c)
		}
	}
}

func TestLoadYAMLWithEnvironmentOverride(t *testing.T) {
	yaml := `
app_id: 777
app_key_file: /from/file.pem
public_url: https://file.example.com
oidc_issuer: https://id.example.com
oidc_client_id: from-file
include:
  - acme/*
  - Widgets/API
exclude: acme/tmp-*,acme/old-*
skip_forks: true
workers: 8
retention: 30d
min_free: 2.5%
poll_interval: 1d12h
oidc_client_secret_file:
oidc_client_key_file: /from/file-key.pem
`
	env := []string{"GHM_CONFIG=/etc/ghmirror.yaml", "GHM_WORKERS=2", "GHM_OIDC_CLIENT_ID=from-env"}
	c, err := LoadFrom(env, fileWith(yaml))
	if err != nil {
		t.Fatal(err)
	}
	if c.AppID != 777 || c.AppKeyFile != "/from/file.pem" || c.PublicURL != "https://file.example.com" {
		t.Errorf("file values not used: %+v", c)
	}
	if c.Workers != 2 || c.OIDCClientID != "from-env" {
		t.Errorf("environment did not win: workers=%d client=%s", c.Workers, c.OIDCClientID)
	}
	if !reflect.DeepEqual(c.Include, []string{"acme/*", "widgets/api"}) ||
		!reflect.DeepEqual(c.Exclude, []string{"acme/tmp-*", "acme/old-*"}) {
		t.Errorf("globs = %v / %v", c.Include, c.Exclude)
	}
	if !c.SkipForks || c.SkipArchived || c.Retention != 30*24*time.Hour ||
		c.MinFree != (MinFree{Percent: 2.5}) || c.PollInterval != 36*time.Hour || c.OIDCClientSecretFile != "" || c.OIDCClientKeyFile != "/from/file-key.pem" {
		t.Errorf("values = %+v", c)
	}

	// An empty file is fine when the environment has everything.
	for _, content := range []string{"", "# only a comment\n", "---\n", "~\n"} {
		if _, err := LoadFrom(with("GHM_CONFIG=/etc/ghmirror.yaml"), fileWith(content)); err != nil {
			t.Errorf("empty file %q: %v", content, err)
		}
	}
}

func TestLoadErrorsNameTheVariable(t *testing.T) {
	tests := []struct {
		name string
		env  []string
		yaml string
		want []string
	}{
		{"nothing set", nil, "", []string{"GHM_APP_ID is required", "GHM_APP_KEY_FILE is required",
			"GHM_PUBLIC_URL is required", "GHM_OIDC_ISSUER is required", "GHM_OIDC_CLIENT_ID is required",
			"exactly one of GHM_OIDC_CLIENT_SECRET_FILE and GHM_OIDC_CLIENT_KEY_FILE"}},
		{"neither secret nor key", with("GHM_OIDC_CLIENT_SECRET_FILE="), "", []string{"exactly one of GHM_OIDC_CLIENT_SECRET_FILE and GHM_OIDC_CLIENT_KEY_FILE"}},
		{"secret and key", with("GHM_OIDC_CLIENT_KEY_FILE=/k"), "", []string{"exactly one of GHM_OIDC_CLIENT_SECRET_FILE and GHM_OIDC_CLIENT_KEY_FILE"}},
		{"unknown env", with("GHM_WORKRES=9", "GHM_ZZZ="), "", []string{"unknown environment variable(s): GHM_WORKRES, GHM_ZZZ"}},
		{"unknown yaml key", with("GHM_CONFIG=/etc/ghmirror.yaml"), "threads: 3\nconfig: x\n", []string{"unknown setting(s): config, threads"}},
		{"missing file", with("GHM_CONFIG=/nope.yaml"), "", []string{"GHM_CONFIG", "not exist"}},
		{"bad yaml", with("GHM_CONFIG=/etc/ghmirror.yaml"), "workers: [1\n", []string{"GHM_CONFIG", "invalid YAML"}},
		{"yaml not a mapping", with("GHM_CONFIG=/etc/ghmirror.yaml"), "- a\n- b\n", []string{"must be a mapping"}},
		{"yaml nested value", with("GHM_CONFIG=/etc/ghmirror.yaml"), "workers:\n  a: 1\n", []string{"workers", "must be a plain value"}},
		{"yaml nested list", with("GHM_CONFIG=/etc/ghmirror.yaml"), "include:\n  - [a, b]\n", []string{"include", "list items"}},
		{"yaml comma in item", with("GHM_CONFIG=/etc/ghmirror.yaml"), "include:\n  - 'a/*,b/*'\n", []string{"commas"}},
		{"yaml list for a scalar", with("GHM_CONFIG=/etc/ghmirror.yaml"), "workers: [4]\n", []string{"workers", "not a list"}},
		{"yaml list for a url", with("GHM_CONFIG=/etc/ghmirror.yaml"), "public_url:\n  - https://a.example\n", []string{"public_url", "not a list"}},
		{"yaml list for a duration", with("GHM_CONFIG=/etc/ghmirror.yaml"), "retention: [1d, 2h]\n", []string{"retention", "not a list"}},
		{"yaml duplicate", with("GHM_CONFIG=/etc/ghmirror.yaml"), "workers: 1\nworkers: 2\n", []string{"workers"}},
		{"yaml complex key", with("GHM_CONFIG=/etc/ghmirror.yaml"), "[a]: 1\n", []string{"setting names"}},
		{"yaml value names both", with("GHM_CONFIG=/etc/ghmirror.yaml"), "workers: many\n", []string{"GHM_WORKERS (workers in /etc/ghmirror.yaml)"}},
		{"empty include", with("GHM_INCLUDE="), "", []string{"GHM_INCLUDE must not be empty"}},
		{"app id", with("GHM_APP_ID=abc"), "", []string{"GHM_APP_ID", "positive integer"}},
		{"app id zero", with("GHM_APP_ID=0"), "", []string{"GHM_APP_ID"}},
		{"public url scheme", with("GHM_PUBLIC_URL=ftp://x"), "", []string{"GHM_PUBLIC_URL", "http or https"}},
		{"public url creds", with("GHM_PUBLIC_URL=https://u:p@x"), "", []string{"GHM_PUBLIC_URL", "credentials"}},
		{"public url query", with("GHM_PUBLIC_URL=https://x/?a=1"), "", []string{"GHM_PUBLIC_URL", "query"}},
		{"issuer no host", with("GHM_OIDC_ISSUER=https:///x"), "", []string{"GHM_OIDC_ISSUER", "no host"}},
		{"issuer garbage", with("GHM_OIDC_ISSUER=http://[::1"), "", []string{"GHM_OIDC_ISSUER", "not a valid URL"}},
		{"data dir relative", with("GHM_DATA_DIR=data"), "", []string{"GHM_DATA_DIR", "absolute"}},
		{"bad glob", with("GHM_INCLUDE=acme/[a"), "", []string{"GHM_INCLUDE", "acme/[a"}},
		{"glob without slash", with("GHM_EXCLUDE=acme"), "", []string{"GHM_EXCLUDE", "owner/repo"}},
		{"glob too deep", with("GHM_EXCLUDE=a/b/c"), "", []string{"GHM_EXCLUDE"}},
		{"empty glob", with("GHM_INCLUDE=a/*,,b/*"), "", []string{"GHM_INCLUDE", "empty glob"}},
		{"bool", with("GHM_SKIP_FORKS=maybe"), "", []string{"GHM_SKIP_FORKS", "boolean"}},
		{"poll garbage", with("GHM_POLL_INTERVAL=soon"), "", []string{"GHM_POLL_INTERVAL", "duration"}},
		{"poll too short", with("GHM_POLL_INTERVAL=10ms"), "", []string{"GHM_POLL_INTERVAL", "too short"}},
		{"poll negative", with("GHM_POLL_INTERVAL=-5m"), "", []string{"GHM_POLL_INTERVAL"}},
		{"workers zero", with("GHM_WORKERS=0"), "", []string{"GHM_WORKERS", "between 1 and"}},
		{"workers huge", with("GHM_WORKERS=100000"), "", []string{"GHM_WORKERS"}},
		{"retention garbage", with("GHM_RETENTION=a while"), "", []string{"GHM_RETENTION", "forever"}},
		{"retention zero", with("GHM_RETENTION=0d"), "", []string{"GHM_RETENTION", "too short"}},
		{"min free 100%", with("GHM_MIN_FREE=100%"), "", []string{"GHM_MIN_FREE", "percentage"}},
		{"min free unit", with("GHM_MIN_FREE=5 parsecs"), "", []string{"GHM_MIN_FREE"}},
		{"lfs bool", with("GHM_LFS=some"), "", []string{"GHM_LFS", "boolean"}},
		{"lfs dir relative", with("GHM_LFS_DIR=lfs"), "", []string{"GHM_LFS_DIR", "absolute"}},
		{"lfs dir in use", with("GHM_LFS_DIR=/data/repos/lfs"), "", []string{"GHM_LFS_DIR", "other data"}},
		{"lfs dir is the data dir", with("GHM_LFS_DIR=/data"), "", []string{"GHM_LFS_DIR", "other data"}},
		{"lfs dir in the archive", with("GHM_LFS_DIR=/data/archive"), "", []string{"GHM_LFS_DIR", "other data"}},
		{"lfs max object", with("GHM_LFS_MAX_OBJECT=10%"), "", []string{"GHM_LFS_MAX_OBJECT", "size"}},
		{"lfs max total", with("GHM_LFS_MAX_TOTAL=9000000TiB"), "", []string{"GHM_LFS_MAX_TOTAL", "size"}},
		{"http addr", with("GHM_HTTP_ADDR=8080"), "", []string{"GHM_HTTP_ADDR", "listen address"}},
		{"ops addr port", with("GHM_OPS_ADDR=:http"), "", []string{"GHM_OPS_ADDR", "port"}},
		{"log level", with("GHM_LOG_LEVEL=loud"), "", []string{"GHM_LOG_LEVEL", "loud"}},
		{"several at once", with("GHM_WORKERS=x", "GHM_RETENTION=y"), "", []string{"GHM_WORKERS", "GHM_RETENTION"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := LoadFrom(tt.env, fileWith(tt.yaml))
			if err == nil {
				t.Fatalf("accepted: %+v", c)
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error does not mention %q:\n%v", want, err)
				}
			}
		})
	}
}

func TestLoadReadsProcessEnvironment(t *testing.T) {
	for _, kv := range required {
		name, value, _ := strings.Cut(kv, "=")
		t.Setenv(name, value)
	}
	t.Setenv("GHM_WORKERS", "3")
	c, err := Load()
	if err != nil || c.Workers != 3 {
		t.Fatalf("Load = %+v, %v", c, err)
	}
	t.Setenv("GHM_CONFIG", "/definitely/not/here.yaml")
	if _, err := Load(); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Load with a missing file: %v", err)
	}
}
