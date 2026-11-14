package mirror

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/justin13888/ghmirror/internal/gitx"
)

// remoteEnv hardens the two commands that talk to upstream: only HTTP
// transports (no ext::, file or ssh), and a stalled transfer is abandoned
// instead of holding a worker until the timeout.
var remoteEnv = []string{
	"GIT_ALLOW_PROTOCOL=http:https",
	"GIT_HTTP_LOW_SPEED_LIMIT=1000",
	"GIT_HTTP_LOW_SPEED_TIME=120",
}

// remoteConfig stops git from following an HTTP redirect: the credentials
// are for the configured origin, and a redirect is how they would be asked
// for by somewhere else. (The askpass helper refuses other origins too.)
var remoteConfig = []string{"http.followRedirects=false"}

// scopedTo returns the credentials restricted to the origin of the remote
// URL, whatever origin the caller put in.
func scopedTo(creds *gitx.Credentials, remoteURL string) *gitx.Credentials {
	if creds == nil {
		return nil
	}
	c := *creds
	c.Origin = gitx.Origin(remoteURL)
	return &c
}

// fetchRefspecs stage upstream's branches and tags under the hidden
// incoming namespace; live refs are only touched by the apply step.
var fetchRefspecs = []string{
	"+refs/heads/*:" + incomingPrefix + "heads/*",
	"+refs/tags/*:" + incomingPrefix + "tags/*",
}

// remoteState is what `git ls-remote --symref` reported.
type remoteState struct {
	// head is the branch upstream's HEAD points at, "" when unknown.
	head string
	refs map[string]string
}

// checkRemoteURL rejects anything but a plain http(s) URL. Credentials in a
// URL would end up in argv and in git's error messages.
func checkRemoteURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("mirror: remote URL does not parse")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("mirror: remote URL must be http or https")
	}
	if u.User != nil {
		return errors.New("mirror: remote URL must not carry credentials")
	}
	if u.Host == "" {
		return errors.New("mirror: remote URL has no host")
	}
	return nil
}

func (r *Repo) lsRemote(ctx context.Context, remoteURL string, creds *gitx.Credentials) (*remoteState, error) {
	res, err := r.store.git.Run(ctx, gitx.Cmd{
		Dir: r.dir,
		Args: []string{
			"ls-remote", "--symref", "--end-of-options", remoteURL,
			"HEAD", "refs/heads/*", "refs/tags/*",
		},
		Env:     remoteEnv,
		Config:  remoteConfig,
		Creds:   creds,
		Timeout: lsRemoteTimeout,
	})
	if err != nil {
		return nil, err
	}
	return parseLsRemote(res.Stdout)
}

// parseLsRemote reads `git ls-remote --symref` output:
//
//	ref: refs/heads/main\tHEAD
//	<oid>\tHEAD
//	<oid>\trefs/heads/main
//	<oid>\trefs/tags/v1
//	<oid>\trefs/tags/v1^{}
//
// Peeled entries are dropped: the tag ref itself is what gets mirrored.
func parseLsRemote(out []byte) (*remoteState, error) {
	rs := &remoteState{refs: map[string]string{}}
	for line := range strings.SplitSeq(string(out), "\n") {
		if line == "" {
			continue
		}
		left, name, ok := strings.Cut(line, "\t")
		if !ok {
			return nil, fmt.Errorf("unexpected ls-remote line %q", line)
		}
		if target, isSym := strings.CutPrefix(left, "ref: "); isSym {
			if name == "HEAD" && strings.HasPrefix(target, headsPrefix) {
				if !validRefName(target) {
					return nil, fmt.Errorf("unexpected ls-remote line %q", line)
				}
				rs.head = target
			}
			continue
		}
		if !isLive(name) || strings.HasSuffix(name, "^{}") {
			continue
		}
		if !validOID(left) || !validRefName(name) {
			return nil, fmt.Errorf("unexpected ls-remote line %q", line)
		}
		rs.refs[name] = left
	}
	return rs, nil
}

// fetch stages upstream's refs under refs/ghmirror/incoming/. It is not
// atomic on purpose: refs that did arrive are kept and the apply step works
// from whatever is staged. FETCH_HEAD is not written.
func (r *Repo) fetch(ctx context.Context, remoteURL string, creds *gitx.Credentials) error {
	args := []string{
		"fetch", "--quiet", "--no-tags", "--prune", "--force", "--no-write-fetch-head",
		"--no-auto-maintenance", "--end-of-options", remoteURL,
	}
	args = append(args, fetchRefspecs...)
	_, err := r.store.git.Run(ctx, gitx.Cmd{
		Dir:     r.dir,
		Args:    args,
		Env:     remoteEnv,
		Config:  remoteConfig,
		Creds:   creds,
		Timeout: fetchTimeout,
	})
	return err
}
