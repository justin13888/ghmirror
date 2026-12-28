package githttp

import (
	"net/http"
	"strings"

	"github.com/justin13888/ghmirror/internal/lfs"
)

// Kind classifies a request path.
type Kind int

// The kinds of request the router tells apart.
const (
	// KindNone: not a git endpoint; the HTML browser owns the path.
	KindNone Kind = iota
	// KindInfoRefs is the smart-HTTP ref advertisement for upload-pack.
	KindInfoRefs
	// KindUploadPack is the upload-pack RPC.
	KindUploadPack
	// KindLFSBatch is the Git LFS batch API, and KindLFSObject the download
	// of one object. Uploads and locks have no route.
	KindLFSBatch
	KindLFSObject
	// KindForbidden is every other git endpoint: another service, or a
	// dumb-protocol path. It is answered with the fixed refusal.
	KindForbidden
)

// Route is a parsed git request.
type Route struct {
	Kind Kind
	// Repo is the repository reference ("owner/name" or "owner/name~id"),
	// to be resolved through the state DB. It never becomes a path.
	Repo string
	// OID is the object of a KindLFSObject request: 64 lower-case hex
	// digits.
	OID string
}

const (
	uploadPackService = "git-upload-pack"
	infoRefsEndpoint  = "info/refs"
	gitSuffix         = ".git"
)

// Template names the route for logs and metrics.
func (r Route) Template() string {
	switch r.Kind {
	case KindInfoRefs:
		return "/{repo}.git/info/refs"
	case KindUploadPack:
		return "/{repo}.git/git-upload-pack"
	case KindLFSBatch:
		return "/{repo}.git/info/lfs/objects/batch"
	case KindLFSObject:
		return "/{repo}.git/info/lfs/objects/{oid}"
	case KindForbidden:
		return "/{repo}.git/{forbidden}"
	}
	return ""
}

// Match classifies a request. Only upload-pack's two endpoints and the two
// for downloading LFS objects are served; any other service a git client can
// name, and every dumb-protocol file, is KindForbidden.
func Match(r *http.Request) Route {
	repo, endpoint, ok := ParsePath(r.URL.Path)
	if !ok {
		return Route{}
	}
	switch endpoint {
	case infoRefsEndpoint:
		if r.URL.Query().Get("service") == uploadPackService {
			return Route{Kind: KindInfoRefs, Repo: repo}
		}
		// No service: the dumb protocol. Another service: not offered.
	case uploadPackService:
		return Route{Kind: KindUploadPack, Repo: repo}
	case lfsBatchEndpoint:
		return Route{Kind: KindLFSBatch, Repo: repo}
	}
	if oid, ok := strings.CutPrefix(endpoint, lfsObjectEndpoint); ok && lfs.ValidOID(oid) {
		return Route{Kind: KindLFSObject, Repo: repo, OID: oid}
	}
	return Route{Kind: KindForbidden, Repo: repo}
}

// ParsePath splits "/owner/name[.git]/<endpoint>" into the repository
// reference and the endpoint. With the ".git" suffix everything below the
// repository is a git endpoint; without it only "info/refs" and names
// starting with "git-" (the service RPCs) are, so the HTML routes keep the
// rest of the namespace.
func ParsePath(p string) (repo, endpoint string, ok bool) {
	rest, found := strings.CutPrefix(p, "/")
	if !found {
		return "", "", false
	}
	owner, rest, found := strings.Cut(rest, "/")
	if !found || owner == "" {
		return "", "", false
	}
	name, endpoint, found := strings.Cut(rest, "/")
	if !found || endpoint == "" {
		return "", "", false
	}
	bare, dotGit := strings.CutSuffix(name, gitSuffix)
	if bare == "" {
		return "", "", false
	}
	if !dotGit && endpoint != infoRefsEndpoint && (!strings.HasPrefix(endpoint, "git-") || strings.Contains(endpoint, "/")) {
		return "", "", false
	}
	return owner + "/" + bare, endpoint, true
}

// ProtocolEnv validates a Git-Protocol request header and returns the value
// to pass on as GIT_PROTOCOL, with the protocol version it selects. Exactly
// "version=0", "version=1" and "version=2" are accepted; anything else is
// dropped (version 0), never forwarded: the header reaches a child's
// environment.
func ProtocolEnv(header string) (env string, version int) {
	switch header {
	case "version=0":
		return header, 0
	case "version=1":
		return header, 1
	case "version=2":
		return header, 2
	}
	return "", 0
}
