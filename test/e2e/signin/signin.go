// Package signin is the browser side of ghmirror's OIDC sign-in, for the
// end-to-end suites: it follows the redirects to the identity provider,
// posts Dex's password form when the provider shows one (the fake provider
// approves without asking), and mints a clone credential. It knows the
// public interface only (docs/spec/07-http.md).
package signin

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Flow is one user signing in to one ghmirror.
type Flow struct {
	// Client must keep cookies; NewClient returns a suitable one.
	Client *http.Client
	// PublicURL is ghmirror's GHM_PUBLIC_URL.
	PublicURL string
	// Email and Password are a static password user of Dex; unused with a
	// provider that signs in without asking.
	Email, Password string
}

// NewClient returns a client with a cookie jar. resolve maps a "host:port"
// to the address to dial instead, for services that are only reachable
// through a port-forward but must be addressed by their in-cluster name.
func NewClient(resolve map[string]string) (*http.Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if to, ok := resolve[addr]; ok {
				addr = to
			}
			return dialer.DialContext(ctx, network, addr)
		},
	}
	return &http.Client{Jar: jar, Transport: transport, Timeout: 30 * time.Second}, nil
}

var (
	postForm   = regexp.MustCompile(`(?is)<form[^>]*\bmethod="post"[^>]*\baction="([^"]*)"`)
	csrfField  = regexp.MustCompile(`(?s)action="/auth/credential">\s*<input type="hidden" name="csrf" value="([^"]+)"`)
	credential = regexp.MustCompile(`<code>(ghm_[A-Za-z0-9_.-]+)</code>`)
)

// page is where a request ended after its redirects.
type page struct {
	status string
	ok     bool // 200
	url    *url.URL
	body   string
	// leftMirror: the redirects went through another host than the
	// mirror's, that is, through the identity provider.
	leftMirror bool
}

func (f Flow) public(path string) string { return strings.TrimSuffix(f.PublicURL, "/") + path }

func (f Flow) onMirror(u *url.URL) bool { return strings.HasPrefix(u.String(), f.public("/")) }

func (f Flow) do(ctx context.Context, method, target string, form url.Values) (page, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return page{}, err
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		// What a browser sends with a form post.
		req.Header.Set("Origin", req.URL.Scheme+"://"+req.URL.Host)
	}
	resp, err := f.Client.Do(req)
	if err != nil {
		return page{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	text, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return page{}, err
	}
	p := page{status: resp.Status, ok: resp.StatusCode == http.StatusOK, url: resp.Request.URL, body: string(text)}
	for hop := resp.Request; hop != nil; hop = hop.Response.Request {
		if !f.onMirror(hop.URL) {
			p.leftMirror = true
		}
		if hop.Response == nil {
			break
		}
	}
	return p, nil
}

// SignIn opens the mirror, is sent to the identity provider, signs in there
// (with the password form if there is one) and must end up back on the
// mirror with a session.
func (f Flow) SignIn(ctx context.Context) error {
	p, err := f.do(ctx, http.MethodGet, f.public("/"), nil)
	if err != nil {
		return fmt.Errorf("open the mirror: %w", err)
	}
	if !p.leftMirror {
		return fmt.Errorf("the mirror answered %s at %s without sending the browser to the identity provider", p.status, p.url)
	}
	if !f.onMirror(p.url) {
		// The provider asks who we are.
		m := postForm.FindStringSubmatch(p.body)
		if !p.ok || m == nil {
			return fmt.Errorf("no login form at %s (%s):\n%s", p.url, p.status, p.body)
		}
		action, err := p.url.Parse(html.UnescapeString(m[1]))
		if err != nil {
			return fmt.Errorf("login form action: %w", err)
		}
		p, err = f.do(ctx, http.MethodPost, action.String(), url.Values{"login": {f.Email}, "password": {f.Password}})
		if err != nil {
			return fmt.Errorf("post the login form: %w", err)
		}
	}
	if !p.ok || !f.onMirror(p.url) {
		return fmt.Errorf("after signing in the browser is at %s (%s), not on %s:\n%s", p.url, p.status, f.PublicURL, p.body)
	}
	return nil
}

// Credential mints a clone credential as the signed-in user.
func (f Flow) Credential(ctx context.Context) (string, error) {
	p, err := f.do(ctx, http.MethodGet, f.public("/auth/credential"), nil)
	if err != nil {
		return "", err
	}
	m := csrfField.FindStringSubmatch(p.body)
	if !p.ok || m == nil {
		return "", fmt.Errorf("no credential form at %s (%s):\n%s", p.url, p.status, p.body)
	}
	p, err = f.do(ctx, http.MethodPost, f.public("/auth/credential"), url.Values{"csrf": {html.UnescapeString(m[1])}})
	if err != nil {
		return "", err
	}
	cred := credential.FindStringSubmatch(p.body)
	if !p.ok || cred == nil {
		return "", fmt.Errorf("no credential in the answer (%s):\n%s", p.status, p.body)
	}
	return cred[1], nil
}

// Anonymous reports how the mirror treats a browser without a session: it
// must be sent to the login, never shown content.
func Anonymous(ctx context.Context, publicURL string) error {
	client := &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(publicURL, "/")+"/", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if loc := resp.Header.Get("Location"); resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "/auth/login") {
		return errors.New("without a session the mirror answered " + resp.Status + " (Location: " + loc + "), not a redirect to /auth/login")
	}
	return nil
}
