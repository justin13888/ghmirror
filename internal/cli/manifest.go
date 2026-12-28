//go:build unix

package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/justin13888/ghmirror/internal/config"
)

// The GitHub App manifest flow
// (https://docs.github.com/en/apps/sharing-github-apps/registering-a-github-app-from-a-manifest):
// a page on localhost posts a manifest to GitHub, the user confirms there,
// GitHub redirects back with a one-time code, and the code is exchanged for
// the App's ID and private key.

const (
	// defaultManifestTimeout is how long the command waits for the browser;
	// GitHub's code is valid for one hour.
	defaultManifestTimeout = time.Hour

	// AppIDFile is the file `app-manifest` writes the App ID to.
	AppIDFile = "ghmirror-app-id"
	// AppKeyFile is the file `app-manifest` writes the private key to.
	AppKeyFile = "ghmirror-app.private-key.pem"

	manifestCallbackPath = "/callback"
	// manifestStartPath is followed by the page token.
	manifestStartPath = "/start/"
	// manifestHomepage is the App's public "homepage" link.
	manifestHomepage = "https://github.com/justin13888/ghmirror"
	// manifestHookURL is a placeholder: the manifest must carry a webhook
	// URL, and ghmirror uses none, so the hook is created inactive.
	manifestHookURL = "https://example.com/ghmirror-webhooks-are-not-used"
)

// orgName is what GitHub allows as an organization login.
var orgName = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)

// appManifest is the manifest posted to GitHub: an App that can read
// repository contents and metadata, issues and pull requests if asked for,
// and nothing else.
type appManifest struct {
	Name               string            `json:"name"`
	URL                string            `json:"url"`
	Description        string            `json:"description"`
	HookAttributes     hookAttributes    `json:"hook_attributes"`
	RedirectURL        string            `json:"redirect_url"`
	Public             bool              `json:"public"`
	DefaultPermissions map[string]string `json:"default_permissions"`
	DefaultEvents      []string          `json:"default_events"`
}

type hookAttributes struct {
	URL    string `json:"url"`
	Active bool   `json:"active"`
}

// manifestFlow is one run of `app-manifest`.
type manifestFlow struct {
	app    *App
	org    string
	name   string
	public bool
	// issues and pulls ask for the permission to read those.
	issues    bool
	pulls     bool
	keyPath   string
	idPath    string
	githubURL string
	apiURL    string
	// base is the URL the browser reaches the local server at; host is its
	// Host header, from --callback-url or else the listener's address.
	base string
	host string
	// state ties GitHub's redirect to the form this process rendered.
	state string
	// token is part of the path of the page that carries the state. Only
	// the terminal shows it, so another user of this machine who finds
	// the port cannot fetch the page, read the state and forge a callback.
	token string

	once   sync.Once
	result chan error
}

func (a *App) appManifest(ctx context.Context, args []string) error {
	const cmd = "app-manifest"
	cfg, cfgErr := config.LoadScope(config.ScopeLocal, a.environ, a.readFile)
	if cfgErr != nil {
		// The flags can supply both URLs; only fall back to the defaults.
		cfg = &config.Config{GitHubURL: "https://github.com", GitHubAPIURL: "https://api.github.com"}
	}
	flags := a.flagSet(cmd)
	org := flags.String("org", "", "")
	name := flags.String("name", program, "")
	out := flags.String("out", ".", "")
	public := flags.Bool("public", false, "")
	issues := flags.Bool("issues", false, "")
	pulls := flags.Bool("pulls", false, "")
	listen := flags.String("listen", "127.0.0.1:0", "")
	nonLoopback := flags.Bool("allow-non-loopback", false, "")
	callbackURL := flags.String("callback-url", "", "")
	githubURL := flags.String("github-url", cfg.GitHubURL, "")
	apiURL := flags.String("github-api-url", cfg.GitHubAPIURL, "")
	if err := a.noArgs(flags, args); err != nil {
		return err
	}
	if cfgErr != nil {
		return cfgErr
	}

	f := &manifestFlow{app: a, org: *org, name: *name, public: *public, issues: *issues, pulls: *pulls, result: make(chan error, 1)}
	var err error
	switch {
	case f.org != "" && !orgName.MatchString(f.org):
		return usagef(cmd, "--org %q is not a GitHub organization name", printable(f.org))
	case f.name == "" || len(f.name) > 34:
		return usagef(cmd, "--name must be 1 to 34 characters")
	}
	if f.githubURL, err = config.ParseURL(*githubURL); err != nil {
		return usagef(cmd, "--github-url: %v", err)
	}
	if f.apiURL, err = config.ParseURL(*apiURL); err != nil {
		return usagef(cmd, "--github-api-url: %v", err)
	}
	if *callbackURL != "" {
		if f.host, err = callbackHost(*callbackURL); err != nil {
			return usagef(cmd, "--callback-url: %v", err)
		}
	}
	if err := checkListen(*listen, *nonLoopback, f.host != ""); err != nil {
		return usagef(cmd, "--listen: %v", err)
	}

	// Everything that can fail locally fails here, before an App exists on
	// GitHub whose key would have nowhere to go.
	dir, err := filepath.Abs(*out)
	if err != nil {
		return fmt.Errorf("--out: %w", err)
	}
	if info, err := os.Stat(dir); err != nil {
		return fmt.Errorf("--out: %w", err)
	} else if !info.IsDir() {
		return fmt.Errorf("--out: %s is not a directory", dir)
	}
	f.idPath, f.keyPath = filepath.Join(dir, AppIDFile), filepath.Join(dir, AppKeyFile)
	for _, p := range []string{f.idPath, f.keyPath} {
		if _, err := os.Lstat(p); err == nil {
			return fmt.Errorf("%s already exists; refusing to overwrite it (move it away, or use --out)", p)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return f.run(ctx, *listen)
}

// checkListen accepts a listen address on this machine, and any other only
// when the operator asked for it: the callback carries a code worth the App's
// private key, so it must not travel over a network by accident. Behind a
// published container port the listener has to be reachable from outside the
// container; the browser then uses the callback URL, which stays on loopback.
func checkListen(addr string, nonLoopback, fixedCallback bool) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%q is not host:port", printable(addr))
	}
	switch {
	case isLoopback(host):
		return nil
	case !nonLoopback:
		return fmt.Errorf("%q is not a loopback address (use 127.0.0.1:<port>, or behind a published "+
			"container port add --allow-non-loopback and --callback-url)", printable(addr))
	case !fixedCallback:
		return fmt.Errorf("%q is not a loopback address: --callback-url must say where the browser reaches it", printable(addr))
	}
	return nil
}

// callbackHost returns the Host header a browser sends for the callback URL.
// Only a loopback origin will do: GitHub's redirect takes the code there over
// plain HTTP.
func callbackHost(raw string) (string, error) {
	invalid := fmt.Errorf("%q is not http://127.0.0.1:<port> (a loopback address and a port, without a path)", printable(raw))
	u, err := url.Parse(raw)
	if err != nil || (raw != "http://"+u.Host && raw != "http://"+u.Host+"/") {
		return "", invalid
	}
	host := strings.ToLower(u.Hostname())
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil || port == 0 || !isLoopback(host) {
		return "", invalid
	}
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String() // the one spelling browsers send
	}
	hostport := net.JoinHostPort(host, strconv.FormatUint(port, 10))
	return strings.TrimSuffix(hostport, ":80"), nil // browsers leave out the default port
}

func isLoopback(host string) bool {
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}

// newURL is where the form posts the manifest.
func (f *manifestFlow) newURL() string {
	u := f.githubURL + "/settings/apps/new"
	if f.org != "" {
		u = f.githubURL + "/organizations/" + url.PathEscape(f.org) + "/settings/apps/new"
	}
	return u + "?state=" + url.QueryEscape(f.state)
}

func (f *manifestFlow) manifest() appManifest {
	permissions := map[string]string{"contents": "read", "metadata": "read"}
	if f.issues {
		permissions["issues"] = "read"
	}
	if f.pulls {
		permissions["pull_requests"] = "read"
	}
	return appManifest{
		Name:               f.name,
		URL:                manifestHomepage,
		Description:        "Read-only mirror of the repositories this App is installed on (ghmirror).",
		HookAttributes:     hookAttributes{URL: manifestHookURL, Active: false},
		RedirectURL:        f.base + manifestCallbackPath,
		Public:             f.public,
		DefaultPermissions: permissions,
		DefaultEvents:      []string{},
	}
}

// run serves the local page until GitHub has redirected back and the App's
// credentials are on disk, the context ends, or the timeout passes.
func (f *manifestFlow) run(ctx context.Context, listen string) error {
	a := f.app
	var secret [48]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return fmt.Errorf("generate state: %w", err)
	}
	f.state = hex.EncodeToString(secret[:32])
	f.token = hex.EncodeToString(secret[32:])

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", listen, err)
	}
	forwarded := ""
	if f.host == "" {
		f.host = ln.Addr().String()
	} else {
		forwarded = fmt.Sprintf("That address must lead to this command, which listens on %s.\n", ln.Addr())
	}
	f.base = "http://" + f.host

	// The conversion must outlive the browser's request but not the command.
	flowCtx, cancel := context.WithTimeout(ctx, a.manifestTimeout)
	defer cancel()
	srv := &http.Server{
		Handler:           f.handler(flowCtx),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      time.Minute,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    32 << 10,
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	defer func() {
		// Let the browser receive the final page, then stop.
		drain, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		if err := srv.Shutdown(drain); err != nil {
			_ = srv.Close()
		}
	}()

	owner := "your account"
	if f.org != "" {
		owner = "the organization " + f.org
	}
	if _, err := fmt.Fprintf(a.stdout, "Open this URL in a browser on this machine to create the GitHub App under %s:\n\n  %s\n\n"+
		"%sWaiting for GitHub to redirect back (up to %s; Ctrl-C to cancel)...\n", owner, f.base+manifestStartPath+f.token, forwarded, a.manifestTimeout); err != nil {
		return err
	}

	select {
	case err := <-f.result:
		return err
	case err := <-served:
		return fmt.Errorf("local server: %w", err)
	case <-flowCtx.Done():
		if ctx.Err() != nil {
			return errors.New("interrupted before the GitHub App was created")
		}
		return fmt.Errorf("timed out after %s waiting for GitHub to redirect back; nothing was written", a.manifestTimeout)
	}
}
