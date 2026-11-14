package githttp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// forbiddenPaths are requests a git client can make that are not
// upload-pack: other services and the dumb protocol.
var forbiddenPaths = []string{
	"acme/widget.git/info/refs?service=git-receive-pack",
	"acme/widget.git/git-receive-pack",
	"acme/widget/info/refs?service=git-receive-pack",
	"acme/widget/git-receive-pack",
	"acme/widget.git/info/refs?service=git-upload-archive",
	"acme/widget.git/git-upload-archive",
	"acme/widget/git-upload-archive",
	"acme/widget.git/info/refs",
	"acme/widget/info/refs",
	"acme/widget.git/info/refs?service=",
	"acme/widget.git/HEAD",
	"acme/widget.git/config",
	"acme/widget.git/packed-refs",
	"acme/widget.git/objects/info/packs",
	"acme/widget.git/objects/ab/cdef",
	"acme/widget.git/objects/pack/pack-1.pack",
	"acme/widget.git/refs/heads/main",
	"nobody/nothing.git/git-receive-pack",
	"nobody/nothing.git/HEAD",
}

func TestMatch(t *testing.T) {
	for _, tc := range []struct {
		target string
		kind   Kind
		repo   string
	}{
		{"/acme/widget.git/info/refs?service=git-upload-pack", KindInfoRefs, "acme/widget"},
		{"/acme/widget/info/refs?service=git-upload-pack", KindInfoRefs, "acme/widget"},
		{"/Acme/Widget~7.git/git-upload-pack", KindUploadPack, "Acme/Widget~7"},
		{"/acme/widget/git-upload-pack", KindUploadPack, "acme/widget"},
		{"/acme/widget.git/git-upload-pack/extra", KindForbidden, "acme/widget"},
		{"/", KindNone, ""},
		{"/acme", KindNone, ""},
		{"/acme/widget", KindNone, ""},
		{"/acme/widget.git", KindNone, ""},
		{"/acme/widget.git/", KindNone, ""},
		{"/acme/.git/HEAD", KindNone, ""},
		{"//widget.git/HEAD", KindNone, ""},
		{"/acme/widget/HEAD", KindNone, ""},
		{"/acme/widget/-/tree/main/info/refs", KindNone, ""},
		{"/acme/widget/-/blob/main/git-upload-pack", KindNone, ""},
		{"/acme/widget/git-upload-pack/x", KindNone, ""},
		{"/-/status", KindNone, ""},
	} {
		got := Match(httptest.NewRequest(http.MethodGet, tc.target, nil))
		if got.Kind != tc.kind || got.Repo != tc.repo {
			t.Errorf("Match(%q) = %+v, want kind %d repo %q", tc.target, got, tc.kind, tc.repo)
		}
		if (got.Template() == "") != (tc.kind == KindNone) {
			t.Errorf("Match(%q).Template() = %q", tc.target, got.Template())
		}
	}
	for _, path := range forbiddenPaths {
		if got := Match(httptest.NewRequest(http.MethodGet, "/"+path, nil)); got.Kind != KindForbidden {
			t.Errorf("Match(%q) = %+v, want forbidden", path, got)
		}
	}
}

func TestProtocolEnv(t *testing.T) {
	for header, want := range map[string]int{"version=0": 0, "version=1": 1, "version=2": 2} {
		if env, v := ProtocolEnv(header); env != header || v != want {
			t.Errorf("ProtocolEnv(%q) = %q, %d", header, env, v)
		}
	}
	for _, header := range []string{
		"", "version=3", "version=2 ", " version=2", "version=2:version=1", "version=2\nGIT_DIR=/", "VERSION=2",
		"version=02", "version=2;", "version", "2",
	} {
		if env, v := ProtocolEnv(header); env != "" || v != 0 {
			t.Errorf("ProtocolEnv(%q) = %q, %d, want it dropped", header, env, v)
		}
	}
}

func FuzzProtocolEnv(f *testing.F) {
	for _, s := range []string{"version=2", "version=0", "", "version=2:x", "version=1\x00"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, header string) {
		env, v := ProtocolEnv(header)
		switch env {
		case "":
			if v != 0 {
				t.Fatalf("dropped header with version %d", v)
			}
		case "version=0", "version=1", "version=2":
			if env != header || int(env[len(env)-1]-'0') != v {
				t.Fatalf("ProtocolEnv(%q) = %q, %d", header, env, v)
			}
		default:
			t.Fatalf("ProtocolEnv(%q) forwarded %q", header, env)
		}
	})
}

func FuzzParsePath(f *testing.F) {
	for _, s := range []string{
		"/a/b.git/info/refs", "/a/b/git-upload-pack", "/a/b", "", "/", "//", "/a/b.git/objects/../../x", "/a/.git/x",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, path string) {
		repo, endpoint, ok := ParsePath(path)
		if !ok {
			if repo != "" || endpoint != "" {
				t.Fatalf("ParsePath(%q) = %q, %q without ok", path, repo, endpoint)
			}
			return
		}
		owner, name, found := strings.Cut(repo, "/")
		if !found || owner == "" || name == "" || strings.Contains(name, "/") || endpoint == "" {
			t.Fatalf("ParsePath(%q) = %q, %q", path, repo, endpoint)
		}
		if !strings.HasPrefix(path, "/"+owner+"/"+name) || !strings.HasSuffix(path, "/"+endpoint) {
			t.Fatalf("ParsePath(%q) = %q, %q: not parts of the path", path, repo, endpoint)
		}
	})
}
