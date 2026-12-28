package server

import (
	"net/http"

	"github.com/justin13888/ghmirror/internal/auth"
	"github.com/justin13888/ghmirror/internal/githttp"
	"github.com/justin13888/ghmirror/internal/web"
)

// Access is what a request must present to reach a route.
type Access int

// The kinds of access. AccessSession is the zero value on purpose: a route
// that is missing from the table is not public, it needs a session.
const (
	// AccessSession: a signed-in browser (the session cookie).
	AccessSession Access = iota
	// AccessCredential: HTTP Basic with a clone credential.
	AccessCredential
	// AccessPublic: nothing. Only the sign-in routes and the stylesheet.
	AccessPublic
	// AccessRefused: nothing is needed because nothing is served: the
	// fixed 403 for git services other than upload-pack and, while LFS is
	// on, the download of LFS objects.
	AccessRefused
)

// RouteInfo is one row of the route table: a route template (the name a
// request gets in logs, spans and metrics) and what it takes to reach it.
type RouteInfo struct {
	Template string
	Access   Access
}

// Routes is the route table of the public port, the one the server
// dispatches by: every template a request can be classified as, with the
// authentication it is served behind. A template that is not listed here
// requires a session.
func Routes() []RouteInfo {
	out := []RouteInfo{
		{auth.LoginPath, AccessPublic},
		{auth.CallbackPath, AccessPublic},
		{auth.LogoutPath, AccessPublic},
		{auth.CredentialPath, AccessSession},
		{web.StylesheetPath, AccessPublic},
		{githttp.Route{Kind: githttp.KindInfoRefs}.Template(), AccessCredential},
		{githttp.Route{Kind: githttp.KindUploadPack}.Template(), AccessCredential},
		{githttp.Route{Kind: githttp.KindLFSBatch}.Template(), AccessCredential},
		{githttp.Route{Kind: githttp.KindLFSObject}.Template(), AccessCredential},
		{githttp.Route{Kind: githttp.KindForbidden}.Template(), AccessRefused},
	}
	for _, template := range web.Templates() {
		out = append(out, RouteInfo{Template: template, Access: AccessSession})
	}
	return out
}

// guard puts a handler behind the authentication its route requires.
func (s *Server) guard(access Access, h http.Handler) http.Handler {
	switch access {
	case AccessPublic, AccessRefused:
		return h
	case AccessCredential:
		return s.auth.RequireCredential(h)
	}
	return s.auth.RequireSession(h)
}

// classify names the request's route and picks its handler, in this order:
// the sign-in routes, the stylesheet, the git endpoints, then the pages.
// The handler is wrapped according to the route table, so what is
// reachable without authentication is exactly what Routes says.
func (s *Server) classify(r *http.Request) route {
	p := r.URL.Path
	var rt route
	switch p {
	case auth.LoginPath, auth.CallbackPath, auth.LogoutPath, auth.CredentialPath:
		rt = route{template: p, handler: s.authH}
	case web.StylesheetPath:
		rt = route{template: p, handler: s.static}
	default:
		if g := s.git.Match(r); g.Kind == githttp.KindForbidden {
			// Refused before authentication: the answer is the same fixed
			// text for every path, and a client is not asked for a
			// password only to be told no.
			rt = route{template: g.Template(), handler: http.HandlerFunc(s.forbidden)}
		} else if g.Kind != githttp.KindNone {
			rt = route{template: g.Template(), handler: s.git, streams: true}
		} else {
			page := web.Parse(p)
			rt = route{
				template: page.Template(), handler: s.pages,
				streams: page.Kind == web.KindRaw || page.Kind == web.KindBundle || page.Kind == web.KindAsset,
			}
		}
	}
	rt.handler = s.guard(s.access[rt.template], rt.handler)
	return rt
}

func (s *Server) forbidden(w http.ResponseWriter, _ *http.Request) { s.git.Forbidden(w) }
