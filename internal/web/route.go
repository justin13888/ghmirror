package web

import (
	"sort"
	"strings"
)

// Kind is one row of the route table in docs/spec.md section 7.
type Kind int

// The HTML routes.
const (
	KindNotFound Kind = iota
	KindList
	KindStatus
	KindStorage
	KindStorageOrg
	KindRepo
	KindTree
	KindBlob
	KindRaw
	KindCommits
	KindCommit
	KindRefs
	KindHistory
	KindSnapshot
	KindBundle
	KindStorageRepo
	// Each listing is followed by the page of one of what it lists.
	KindIssues
	KindIssue
	KindPulls
	KindPull
	KindReleases
	KindRelease
	KindAsset
)

// Route is a parsed request path.
type Route struct {
	Kind Kind
	// Repo is "owner/name" or "owner/name~id" exactly as requested. It is
	// resolved through the state DB and never becomes a filesystem path.
	Repo string
	// Org is the owner whose repositories are asked about.
	Org string
	// Rest is what follows the route keyword: "{rev}/{path}", a SHA, a
	// timestamp, or nothing.
	Rest string
}

// repoKinds maps the keyword after "/-/" to its route.
var repoKinds = map[string]Kind{
	"tree": KindTree, "blob": KindBlob, "raw": KindRaw, "commits": KindCommits, "commit": KindCommit,
	"refs": KindRefs, "history": KindHistory, "snapshot": KindSnapshot, "bundle": KindBundle,
	"storage": KindStorageRepo, "issues": KindIssues, "pulls": KindPulls, "releases": KindReleases, "asset": KindAsset,
}

var templates = map[Kind]string{
	KindNotFound:    "other",
	KindList:        "/",
	KindStatus:      "/-/status",
	KindStorage:     storagePath,
	KindStorageOrg:  storagePath + "/{org}",
	KindRepo:        "/{repo}",
	KindTree:        "/{repo}/-/tree/{rev}/{path}",
	KindBlob:        "/{repo}/-/blob/{rev}/{path}",
	KindRaw:         "/{repo}/-/raw/{rev}/{path}",
	KindCommits:     "/{repo}/-/commits/{rev}",
	KindCommit:      "/{repo}/-/commit/{sha}",
	KindRefs:        "/{repo}/-/refs",
	KindHistory:     "/{repo}/-/history",
	KindSnapshot:    "/{repo}/-/snapshot/{unix-ts}",
	KindBundle:      "/{repo}/-/bundle",
	KindStorageRepo: "/{repo}/-/storage",
	KindIssues:      "/{repo}/-/issues",
	KindIssue:       "/{repo}/-/issues/{number}",
	KindPulls:       "/{repo}/-/pulls",
	KindPull:        "/{repo}/-/pulls/{number}",
	KindReleases:    "/{repo}/-/releases",
	KindRelease:     "/{repo}/-/releases/{id}",
	KindAsset:       "/{repo}/-/asset/{id}",
}

// Templates lists the route templates Parse can yield, sorted.
func Templates() []string {
	out := make([]string, 0, len(templates))
	for _, template := range templates {
		out = append(out, template)
	}
	sort.Strings(out)
	return out
}

// Template names the route for logs and metrics: a fixed set, never
// anything taken from the request.
func (r Route) Template() string { return templates[r.Kind] }

// Parse classifies a request path. The "-" segment separates the repository
// from the page, so a repository or a branch may be called "tree" or
// "blob" without ambiguity.
func Parse(p string) Route {
	switch p {
	case "/":
		return Route{Kind: KindList}
	case "/-/status":
		return Route{Kind: KindStatus}
	case storagePath:
		return Route{Kind: KindStorage}
	}
	if org, ok := strings.CutPrefix(p, storagePath+"/"); ok {
		if org == "" || strings.Contains(org, "/") {
			return Route{}
		}
		return Route{Kind: KindStorageOrg, Org: org}
	}
	rest, ok := strings.CutPrefix(p, "/")
	if !ok {
		return Route{}
	}
	seg := strings.Split(rest, "/")
	if len(seg) < 2 || seg[0] == "" || seg[0] == "-" || seg[1] == "" {
		return Route{}
	}
	repo := seg[0] + "/" + seg[1]
	if len(seg) == 2 {
		return Route{Kind: KindRepo, Repo: repo}
	}
	if seg[2] != "-" || len(seg) < 4 {
		return Route{}
	}
	kind, ok := repoKinds[seg[3]]
	if !ok {
		return Route{}
	}
	tail := strings.Join(seg[4:], "/")
	switch kind {
	case KindRefs, KindHistory, KindBundle, KindStorageRepo:
		if len(seg) != 4 {
			return Route{}
		}
	case KindCommit, KindSnapshot, KindAsset:
		if len(seg) != 5 || tail == "" {
			return Route{}
		}
	case KindIssues, KindPulls, KindReleases:
		if len(seg) > 5 || (len(seg) == 5 && tail == "") {
			return Route{}
		}
		if len(seg) == 5 {
			kind++
		}
	}
	return Route{Kind: kind, Repo: repo, Rest: tail}
}
