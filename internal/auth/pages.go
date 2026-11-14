package auth

import (
	"bytes"
	"embed"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
)

//go:embed templates/*.html
var templateFS embed.FS

// pages renders the few HTML pages of the /auth/ routes. They use the
// stylesheet the web package serves and no script or inline style, as the
// Content-Security-Policy demands.
type pages struct {
	tmpl *template.Template
	log  *slog.Logger
}

func loadPages(log *slog.Logger) (*pages, error) {
	tmpl, err := template.ParseFS(templateFS, "templates/*.html")
	if err != nil {
		return nil, fmt.Errorf("auth: parse templates: %w", err)
	}
	return &pages{tmpl: tmpl, log: log}, nil
}

// messageData feeds message.html.
type messageData struct {
	Title string
	Text  string
	// Failed styles the text as an error.
	Failed bool
}

// credentialData feeds credential_form.html and credential.html.
type credentialData struct {
	Title       string
	Name        string
	LogoutToken string
	CSRF        string
	Hours       int
	// PlainURL is a clone URL without a credential in it.
	PlainURL string
	// The rest is set once a credential was minted.
	Credential string
	Expires    string
	CloneURL   string
}

// render executes a template into a buffer first, so a failure never
// leaves half a page behind.
func (p *pages) render(w http.ResponseWriter, r *http.Request, status int, name string, data any) {
	var buf bytes.Buffer
	if err := p.tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		p.log.ErrorContext(r.Context(), "auth: render page", "page", name, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(buf.Bytes())
	}
}

// message renders a page that is one heading and one paragraph.
func (p *pages) message(w http.ResponseWriter, r *http.Request, status int, title, text string) {
	p.render(w, r, status, "message.html", messageData{Title: title, Text: text, Failed: status >= 400})
}
