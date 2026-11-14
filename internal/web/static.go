package web

import (
	"crypto/sha256"
	_ "embed" // the stylesheet
	"encoding/hex"
	"net/http"
	"sync"
)

// StylesheetPath is the one static asset.
const StylesheetPath = "/static/style.css"

//go:embed static/style.css
var baseCSS []byte

// stylesheet is the embedded CSS followed by the syntax-highlighting
// classes, built once.
var stylesheet = sync.OnceValues(func() ([]byte, error) {
	code, err := highlightCSS()
	if err != nil {
		return nil, err
	}
	return append(append([]byte{}, baseCSS...), code...), nil
})

// Static serves the stylesheet. It holds nothing private, so the server
// mounts it without authentication (the sign-in pages need it).
func Static() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		SetSecurityHeaders(w.Header())
		css, err := stylesheet()
		switch {
		case r.URL.Path != StylesheetPath:
			http.NotFound(w, r)
			return
		case r.Method != http.MethodGet && r.Method != http.MethodHead:
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		case err != nil:
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		sum := sha256.Sum256(css)
		etag := `"` + hex.EncodeToString(sum[:8]) + `"`
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = w.Write(css)
	})
}
