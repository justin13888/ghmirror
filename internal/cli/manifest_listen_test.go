//go:build unix

package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/test/e2e/relay"
)

// Behind a published port the command listens on every address, but the
// browser is only ever sent to the callback URL.
func TestAppManifestBehindPublishedPort(t *testing.T) {
	door := relay.New(t) // the port the container engine publishes
	outside := "http://" + door.Addr()
	m := startManifest(t, nil, "--listen", "0.0.0.0:0", "--allow-non-loopback", "--callback-url", outside)
	if base := m.localURL(); base != outside {
		t.Fatalf("the command prints %s, want the callback URL %s", base, outside)
	}
	listens := regexp.MustCompile(`(?m)^That address must lead to this command, which listens on \S+:(\d+)\.$`).FindStringSubmatch(m.stdout.String())
	if listens == nil {
		t.Fatalf("stdout does not say where the command listens:\n%s", m.stdout.String())
	}
	inside := "127.0.0.1:" + listens[1]
	door.To(inside)
	action, manifest, _ := m.form(outside)
	var got appManifest
	if err := json.Unmarshal([]byte(manifest), &got); err != nil || got.RedirectURL != outside+"/callback" {
		t.Fatalf("redirect_url = %q (%v), want it under %s", got.RedirectURL, err, outside)
	}

	// Someone who reaches the listener itself, not through the callback
	// URL, gets neither the page nor the callback, even with its path.
	for _, path := range []string{m.start, "/callback?code=abc"} {
		resp, err := http.Get("http://" + inside + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusMisdirectedRequest || strings.Contains(string(body), "<form") {
			t.Errorf("GET %s on the listener's own address = %d:\n%s", path, resp.StatusCode, body)
		}
	}

	if code, body := m.submit(action, manifest); code != http.StatusOK || !strings.Contains(body, "GitHub App created") {
		t.Fatalf("the browser ended on %d:\n%s", code, body)
	}
	if exit := m.wait(); exit != ExitOK || m.stderr.String() != "" {
		t.Fatalf("exit %d, stderr %q", exit, m.stderr.String())
	}
	if n := len(m.gh.Apps()); n != 1 {
		t.Fatalf("%d Apps created, want 1", n)
	}
}

// --public changes the App's visibility and nothing it may do, and every
// place that describes the App says so.
func TestAppManifestPublic(t *testing.T) {
	for _, public := range []bool{false, true} {
		var args []string
		if public {
			args = []string{"--public"}
		}
		m := startManifest(t, nil, args...)
		action, manifest, page := m.form(m.localURL())
		var got appManifest
		if err := json.Unmarshal([]byte(manifest), &got); err != nil {
			t.Fatal(err)
		}
		if got.Public != public || len(got.DefaultPermissions) != 2 || got.DefaultPermissions["contents"] != "read" || got.DefaultPermissions["metadata"] != "read" {
			t.Errorf("public %v: manifest = %+v", public, got)
		}
		if strings.Contains(page, "The App is public (any GitHub account can install it)") != public || strings.Contains(page, "The App is private") == public {
			t.Errorf("public %v: the page misdescribes the App:\n%s", public, page)
		}
		if code, body := m.submit(action, manifest); code != http.StatusOK {
			t.Fatalf("the browser ended on %d:\n%s", code, body)
		}
		if exit := m.wait(); exit != ExitOK {
			t.Fatalf("exit %d, stderr %q", exit, m.stderr.String())
		}
		if out := m.stdout.String(); strings.Contains(out, "GHM_INCLUDE=") != public || strings.Contains(out, "anyone can install it") != public {
			t.Errorf("public %v: next steps:\n%s", public, out)
		}
	}
}

func TestCallbackHost(t *testing.T) {
	for raw, want := range map[string]string{
		"http://127.0.0.1:8080":         "127.0.0.1:8080",
		"http://127.0.0.1:8080/":        "127.0.0.1:8080",
		"http://127.0.0.2:08080":        "127.0.0.2:8080",
		"http://LocalHost:9000":         "localhost:9000",
		"http://[::1]:9000":             "[::1]:9000",
		"http://[0:0:0:0:0:0:0:1]:9000": "[::1]:9000",
		// A browser leaves the default port out of the Host header.
		"http://127.0.0.1:80": "127.0.0.1",
		"http://[::1]:80":     "[::1]",

		"":                               "",
		"127.0.0.1:8080":                 "",
		"https://127.0.0.1:8080":         "",
		"http://127.0.0.1":               "",
		"http://127.0.0.1:0":             "",
		"http://127.0.0.1:65536":         "",
		"http://127.0.0.1:8080/callback": "",
		"http://127.0.0.1:8080?":         "",
		"http://127.0.0.1:8080#x":        "",
		"http://u@127.0.0.1:8080":        "",
		"http://:8080":                   "",
		"http://0.0.0.0:8080":            "",
		"http://192.0.2.1:8080":          "",
		"http://example.com:8080":        "",
		"http://localhost.example:8080":  "",
		"http://127.0.0.1.example:8080":  "",
		"http://127.0.0.1:80\n80":        "",
	} {
		got, err := callbackHost(raw)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("callbackHost(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
}

func TestCheckListen(t *testing.T) {
	tests := []struct {
		addr                  string
		nonLoopback, callback bool
		ok                    bool
	}{
		{"127.0.0.1:0", false, false, true},
		{"localhost:8080", false, false, true},
		{"127.0.0.1:0", false, true, true}, // an SSH or other forward from another loopback port
		{"0.0.0.0:8080", false, false, false},
		{"0.0.0.0:8080", true, false, false},
		{"0.0.0.0:8080", false, true, false},
		{"0.0.0.0:8080", true, true, true},
		{":8080", true, true, true},
		{"[::]:8080", true, true, true},
		{"0.0.0.0:0", true, true, true},
		{"0.0.0.0", true, true, false},
	}
	for _, tt := range tests {
		if err := checkListen(tt.addr, tt.nonLoopback, tt.callback); (err == nil) != tt.ok {
			t.Errorf("checkListen(%q, %v, %v) = %v, want ok %v", tt.addr, tt.nonLoopback, tt.callback, err, tt.ok)
		}
	}
}
