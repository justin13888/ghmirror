// Package signin is the browser side of ghmirror's OIDC sign-in, for the
// end-to-end suites: it follows the redirects to the identity provider,
// posts Dex's password form, and mints a clone credential. It knows the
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
	// Email and Password are a static password user of Dex.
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
	credential = regexp.MustCompile(`ghm_[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`)
)

func (f Flow) do(ctx context.Context, method, target string, form url.Values) (*http.Response, string, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, "", err
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := f.Client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	page, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, "", err
	}
	return resp, string(page), nil
}

func (f Flow) public(path string) string { return strings.TrimSuffix(f.PublicURL, "/") + path }

// SignIn opens the mirror, is sent to the identity provider, signs in there
// with the password form and must end up back on the mirror with a session.
func (f Flow) SignIn(ctx context.Context) error {
	resp, page, err := f.do(ctx, http.MethodGet, f.public("/"), nil)
	if err != nil {
		return fmt.Errorf("open the mirror: %w", err)
	}
	if strings.HasPrefix(resp.Request.URL.String(), f.public("/")) {
		return fmt.Errorf("the mirror answered %s at %s without sending the browser to the identity provider", resp.Status, resp.Request.URL)
	}
	m := postForm.FindStringSubmatch(page)
	if resp.StatusCode != http.StatusOK || m == nil {
		return fmt.Errorf("no login form at %s (%s):\n%s", resp.Request.URL, resp.Status, page)
	}
	action, err := resp.Request.URL.Parse(html.UnescapeString(m[1]))
	if err != nil {
		return fmt.Errorf("login form action: %w", err)
	}
	resp, page, err = f.do(ctx, http.MethodPost, action.String(), url.Values{"login": {f.Email}, "password": {f.Password}})
	if err != nil {
		return fmt.Errorf("post the login form: %w", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Request.URL.String(), f.public("/")) {
		return fmt.Errorf("after the login form the browser is at %s (%s), not signed in to %s:\n%s",
			resp.Request.URL, resp.Status, f.PublicURL, page)
	}
	return nil
}

// Credential mints a clone credential as the signed-in user.
func (f Flow) Credential(ctx context.Context) (string, error) {
	resp, page, err := f.do(ctx, http.MethodGet, f.public("/auth/credential"), nil)
	if err != nil {
		return "", err
	}
	m := csrfField.FindStringSubmatch(page)
	if resp.StatusCode != http.StatusOK || m == nil {
		return "", fmt.Errorf("no credential form at %s (%s):\n%s", resp.Request.URL, resp.Status, page)
	}
	resp, page, err = f.do(ctx, http.MethodPost, f.public("/auth/credential"), url.Values{"csrf": {html.UnescapeString(m[1])}})
	if err != nil {
		return "", err
	}
	cred := credential.FindString(page)
	if resp.StatusCode != http.StatusOK || cred == "" {
		return "", fmt.Errorf("no credential in the answer (%s):\n%s", resp.Status, page)
	}
	return cred, nil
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
