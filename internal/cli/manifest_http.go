//go:build unix

package cli

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/justin13888/ghmirror/internal/version"
)

// maxConversionBody caps GitHub's answer to the code exchange.
const maxConversionBody = 1 << 20

var manifestPage = template.Must(template.New("page").Parse(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><title>{{.Title}}</title></head>
<body>
<h1>{{.Title}}</h1>
{{range .Lines}}<p>{{.}}</p>
{{end}}{{if .Action}}<form method="post" action="{{.Action}}">
<input type="hidden" name="manifest" value="{{.Manifest}}">
<button type="submit">Create GitHub App</button>
</form>
{{end}}{{if .Link}}<p><a href="{{.Link}}">{{.Link}}</a></p>
{{end}}</body>
</html>
`))

type pageData struct {
	Title    string
	Lines    []string
	Action   string
	Manifest string
	Link     string
}

// conversion is what GitHub returns for a manifest code. It also carries a
// client secret and a webhook secret, which ghmirror has no use for and
// never reads.
type conversion struct {
	ID      int64  `json:"id"`
	Slug    string `json:"slug"`
	Name    string `json:"name"`
	HTMLURL string `json:"html_url"`
	PEM     string `json:"pem"`
}

func (f *manifestFlow) page(w http.ResponseWriter, code int, d pageData) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	// No scripts, no styles, no subresources; the only thing the page may
	// do is post its form to GitHub.
	h.Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action "+f.githubURL)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = manifestPage.Execute(w, d)
}

// handler serves the form at "/start/<token>" and GitHub's redirect at
// "/callback", to GET only: a HEAD or a prefetch must not spend the code.
func (f *manifestFlow) handler(flowCtx context.Context) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Host != f.host:
			// A page on another origin made the browser resolve its name
			// to this server (DNS rebinding): it must not read the state.
			f.page(w, http.StatusMisdirectedRequest, pageData{Title: "Wrong host", Lines: []string{startAgain}})
		case r.Method != http.MethodGet:
			w.Header().Set("Allow", "GET")
			f.page(w, http.StatusMethodNotAllowed, pageData{Title: "Method not allowed"})
		case f.isStart(r.URL.Path):
			f.form(w)
		case r.URL.Path == manifestCallbackPath:
			f.callback(flowCtx, w, r)
		default:
			f.page(w, http.StatusNotFound, pageData{Title: "Not found"})
		}
	})
}

// startAgain sends the user back to the terminal: the page's URL is a
// secret and is never repeated in a response.
const startAgain = "Open the URL the ghmirror app-manifest command printed in the terminal."

// isStart reports whether path is the page with the form.
func (f *manifestFlow) isStart(path string) bool {
	token, ok := strings.CutPrefix(path, manifestStartPath)
	return ok && f.token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(f.token)) == 1
}

func (f *manifestFlow) form(w http.ResponseWriter) {
	manifest, err := json.Marshal(f.manifest())
	if err != nil {
		f.page(w, http.StatusInternalServerError, pageData{Title: "Internal error"})
		return
	}
	visibility := "private"
	if f.public {
		visibility = "public (any GitHub account can install it)"
	}
	f.page(w, http.StatusOK, pageData{
		Title: "Create the ghmirror GitHub App",
		Lines: []string{
			"The button sends the App's definition to " + f.githubURL + ", where you confirm it. " +
				"The App is " + visibility + " and can only read repository " + f.readable() + ".",
			"GitHub then sends you back to this page's server, which saves the App's ID and private key.",
		},
		Action:   f.newURL(),
		Manifest: string(manifest),
	})
}

func (f *manifestFlow) callback(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(f.state)) != 1 {
		// Not the redirect of the form this process rendered. Nothing is
		// exchanged and the flow keeps waiting for the real one.
		f.page(w, http.StatusBadRequest, pageData{
			Title: "State mismatch",
			Lines: []string{"This request does not belong to the running ghmirror app-manifest command.", startAgain},
		})
		return
	}
	code := q.Get("code")
	if code == "" {
		f.page(w, http.StatusBadRequest, pageData{Title: "Missing code", Lines: []string{"GitHub's redirect carried no code.", startAgain}})
		return
	}
	// The code is single-use: the first valid redirect decides the outcome.
	first := false
	f.once.Do(func() { first = true })
	if !first {
		f.page(w, http.StatusConflict, pageData{Title: "Already handled", Lines: []string{"This redirect was already processed; see the terminal."}})
		return
	}
	conv, err := f.finish(ctx, code)
	if err != nil {
		f.page(w, http.StatusBadGateway, pageData{Title: "The GitHub App was not set up", Lines: []string{err.Error(), "See the terminal."}})
		f.result <- err
		return
	}
	install := conv.HTMLURL + "/installations/new"
	f.page(w, http.StatusOK, pageData{
		Title: "GitHub App created",
		Lines: []string{"Its ID and private key are saved; the terminal shows the next steps. Install the App on the repositories to mirror:"},
		Link:  install,
	})
	f.result <- f.report(conv, install)
}

// finish exchanges the code and writes the two files.
func (f *manifestFlow) finish(ctx context.Context, code string) (*conversion, error) {
	conv, err := f.convert(ctx, code)
	if err != nil {
		return nil, err
	}
	// The key first: it exists nowhere else. GitHub does not show it again.
	if err := writeNewFile(f.keyPath, []byte(conv.PEM)); err != nil {
		return nil, fmt.Errorf("the GitHub App %s (ID %d) was created, but its private key could not be saved: %w; "+
			"generate a new private key in the App's settings, or delete the App and run this command again", conv.HTMLURL, conv.ID, err)
	}
	if err := writeNewFile(f.idPath, []byte(strconv.FormatInt(conv.ID, 10)+"\n")); err != nil {
		return nil, fmt.Errorf("the GitHub App %s was created and its key saved to %s, but its ID (%d) could not be saved: %w",
			conv.HTMLURL, f.keyPath, conv.ID, err)
	}
	return conv, nil
}

// convert exchanges the one-time code for the App's credentials.
func (f *manifestFlow) convert(ctx context.Context, code string) (*conversion, error) {
	endpoint := f.apiURL + "/app-manifests/" + url.PathEscape(code) + "/conversions"
	// The host is the operator's GitHub API URL; the code is only ever a
	// path segment of it.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, http.NoBody) //nolint:gosec // G704: see above
	if err != nil {
		return nil, fmt.Errorf("exchange the code with GitHub: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", program+"/"+version.String())
	resp, err := f.app.httpClient.Do(req) //nolint:gosec // G704: see above
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err // without the URL: it contains the code
		}
		return nil, fmt.Errorf("exchange the code with GitHub (%s): %w", f.apiURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxConversionBody))
	if err != nil {
		return nil, fmt.Errorf("exchange the code with GitHub: read the response: %w", err)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		var apiErr struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(body, &apiErr)
		hint := ""
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusUnprocessableEntity {
			hint = "; the code has expired (it is valid for one hour) or was already used: run this command again"
		}
		return nil, fmt.Errorf("GitHub refused to exchange the code: %s %s%s", resp.Status, printable(apiErr.Message), hint)
	}
	var conv conversion
	if err := json.Unmarshal(body, &conv); err != nil {
		return nil, errors.New("exchange the code with GitHub: the response is not the expected JSON")
	}
	block, _ := pem.Decode([]byte(conv.PEM))
	u, uerr := url.Parse(conv.HTMLURL)
	switch {
	case conv.ID <= 0:
		return nil, errors.New("exchange the code with GitHub: the response has no App ID")
	case block == nil || !strings.Contains(block.Type, "PRIVATE KEY"):
		return nil, fmt.Errorf("exchange the code with GitHub: the response for App %d has no private key", conv.ID)
	case uerr != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "":
		return nil, fmt.Errorf("exchange the code with GitHub: the response for App %d has no usable html_url", conv.ID)
	}
	conv.HTMLURL = strings.TrimRight(conv.HTMLURL, "/")
	return &conv, nil
}

// writeNewFile creates path with mode 0600 and never replaces a file.
func writeNewFile(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: the path is the operator's --out
	if err != nil {
		return err
	}
	_, werr := file.Write(data)
	serr := file.Sync()
	cerr := file.Close()
	return errors.Join(werr, serr, cerr)
}

// report prints the outcome and the next steps.
func (f *manifestFlow) report(conv *conversion, install string) error {
	include := ""
	if f.public {
		include = `
       GHM_INCLUDE=<owner>/*,<owner>/*
     The App is public: anyone can install it, and without GHM_INCLUDE
     their repositories are mirrored too.`
	}
	_, err := fmt.Fprintf(f.app.stdout, `
GitHub App created: %s
  App ID:       %d
  App ID file:  %s
  Private key:  %s

Next steps:
  1. Install the App on the account or organization to mirror, choosing
     the repositories it may read:
       %s
  2. Put the private key where the service can read it and configure:
       GHM_APP_ID=%d
       GHM_APP_KEY_FILE=<path of %s>%s
  3. Run '%s check'.
`, conv.HTMLURL, conv.ID, f.idPath, f.keyPath, install, conv.ID, AppKeyFile, include, program)
	return err
}

// readable says what the App can read, as the confirmation page puts it.
func (f *manifestFlow) readable() string {
	what := []string{"contents"}
	if f.issues {
		what = append(what, "issues")
	}
	if f.pulls {
		what = append(what, "pull requests")
	}
	return strings.Join(what, ", ") + " and metadata"
}
