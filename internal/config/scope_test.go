package config

import (
	"log/slog"
	"reflect"
	"strings"
	"testing"
)

// The commands that only read a data directory must not need the App or
// OIDC settings, and must not trip over them when they are present.
func TestLoadScopeLocal(t *testing.T) {
	c, err := LoadScope(ScopeLocal, []string{"PATH=/bin", "GHM_DATA_DIR=/srv/mirror/"}, noFile)
	if err != nil {
		t.Fatal(err)
	}
	want := &Config{
		DataDir: "/srv/mirror", LogLevel: slog.LevelInfo,
		GitHubURL: "https://github.com", GitHubAPIURL: "https://api.github.com",
	}
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("local config =\n%+v\nwant\n%+v", c, want)
	}
	if c, err = LoadScope(ScopeLocal, nil, noFile); err != nil || c.DataDir != "/data" {
		t.Fatalf("defaults: %+v, %v", c, err)
	}

	// Settings outside the scope are ignored even when invalid, wherever
	// they come from: the same environment and file serve the whole pod.
	env := []string{"GHM_APP_ID=nope", "GHM_WORKERS=0", "GHM_CONFIG=/etc/ghmirror.yaml", "GHM_GITHUB_URL=https://ghe.example/"}
	c, err = LoadScope(ScopeLocal, env, fileWith("public_url: ftp://x\ndata_dir: /from/file\nlog_level: debug\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.DataDir != "/from/file" || c.LogLevel != slog.LevelDebug || c.GitHubURL != "https://ghe.example" || c.AppID != 0 || c.Workers != 0 {
		t.Fatalf("local config = %+v", c)
	}

	// What is in scope is still validated, and typos are still errors.
	for _, tt := range []struct {
		env  []string
		yaml string
		want string
	}{
		{[]string{"GHM_DATA_DIR=relative"}, "", "GHM_DATA_DIR"},
		{[]string{"GHM_LOG_LEVEL=loud"}, "", "GHM_LOG_LEVEL"},
		{[]string{"GHM_GITHUB_API_URL=ftp://x"}, "", "GHM_GITHUB_API_URL"},
		{[]string{"GHM_DATADIR=/x"}, "", "unknown environment variable(s): GHM_DATADIR"},
		{[]string{"GHM_CONFIG=/etc/ghmirror.yaml"}, "datadir: /x\n", "unknown setting(s): datadir"},
		{[]string{"GHM_CONFIG=/nope.yaml"}, "", "GHM_CONFIG"},
	} {
		if _, err := LoadScope(ScopeLocal, tt.env, fileWith(tt.yaml)); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("LoadScope(%v, %q) = %v, want an error naming %q", tt.env, tt.yaml, err, tt.want)
		}
	}
	// The same environment is refused by the strict scope.
	if _, err := LoadFrom([]string{"GHM_DATA_DIR=/srv/mirror"}, noFile); err == nil {
		t.Fatal("LoadFrom accepted a configuration without the required settings")
	}
}

// Port 0 lets the OS pick the port; tests and local runs rely on it.
func TestListenAddressPortZero(t *testing.T) {
	c, err := LoadFrom(with("GHM_OPS_ADDR=127.0.0.1:0", "GHM_HTTP_ADDR=:0"), noFile)
	if err != nil || c.OpsAddr != "127.0.0.1:0" || c.HTTPAddr != ":0" {
		t.Fatalf("port 0: %+v, %v", c, err)
	}
	for _, bad := range []string{":-1", ":65536"} {
		if _, err := LoadFrom(with("GHM_OPS_ADDR="+bad), noFile); err == nil {
			t.Errorf("accepted GHM_OPS_ADDR=%s", bad)
		}
	}
}
