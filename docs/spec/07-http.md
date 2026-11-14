# 7. HTTP interface (public port, default `:8080`)

Part of the [ghmirror specification](../spec.md); "section N" refers to the
file of that number in this directory.

Every route except `/auth/*` and `/static/*` requires authentication: the
sign-in routes and the one stylesheet (`/static/style.css`) are all that is
served without it, and `/auth/credential` itself needs a session. Before
authentication a repository that exists is answered exactly like one that
does not. All HTML is rendered server-side with `html/template`; there is no
JavaScript. Responses carry `Content-Security-Policy: default-src 'none';
style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors
'none'`, `X-Content-Type-Options: nosniff` and `Referrer-Policy: same-origin`.
Pages are `Cache-Control: private, no-store` and accept only GET and HEAD.

Authentication:

- Browser: OIDC authorization code flow with PKCE against `oidc_issuer`
  (`/auth/login`, `/auth/callback`, `POST /auth/logout`). State, nonce and the
  PKCE verifier live in a short-lived (10 minutes) signed cookie. The session
  is a signed cookie (`__Host-` prefixed, `Secure`, `HttpOnly`,
  `SameSite=Lax`, 12h) holding subject, display name and expiry; it is
  stateless, so signing out clears it in that browser only. With a plain
  `http://` public URL (local use; warned about at startup) the prefix and
  `Secure` are dropped. After sign-in the browser returns to the page it
  asked for, which must be a path on this site. The two state-changing
  requests, `POST /auth/logout` and `POST /auth/credential`, need a
  per-session CSRF token and, when sent, an `Origin` equal to the public
  URL's. Any user the issuer signs in has the same read-only access; there
  are no roles.
- Git: HTTP Basic, any username, password = a clone credential minted at
  `/auth/credential` by a signed-in user: `ghm_<payload>.<mac>`, HMAC-SHA256
  with `session.key`, valid 24h, stateless. Missing or bad credentials get
  `401` with `WWW-Authenticate: Basic realm="ghmirror"`. A session cookie is
  not accepted on git routes, nor a credential on pages.
- Every token's MAC covers a versioned, purpose-specific prefix, so a
  session, a login-state cookie, a clone credential and a CSRF token can
  never stand in for one another.
- The service refuses to start without OIDC configuration. The issuer is
  contacted on the first sign-in (and by `ghmirror check`), not at startup:
  an outage there stops neither mirroring nor signed-in readers.
- Authentication failures are counted and rate-limited per client address
  (the connection's peer; `X-Forwarded-For` is never read; IPv6 by /64) and
  globally, in one-minute windows: past 10 failures from an address, or 200
  in total, further failures get `429` with `Retry-After`. A valid session
  or credential is never refused by the limiter, because behind an ingress
  every client shares one address. Sign-ins that failed at the identity
  provider are counted separately and checked before the token exchange, so
  a client cannot make the service hammer the provider.

Routes (`{repo}` is `owner/name`, or `owner/name~<id>` to address a repository
shadowed by another holding the same name; active repositories win a name):

| Route | Content |
|---|---|
| `/` | Repository list: search (`?q=`), status, last sync, last error, size |
| `/-/status` | Sync health: last cycle, paused state, failing repositories |
| `/{repo}` | Summary: README (markdown rendered, raw HTML disabled), clone URL |
| `/{repo}/-/tree/{rev}/{path}` | Directory listing |
| `/{repo}/-/blob/{rev}/{path}` | File with syntax highlighting (size-capped) |
| `/{repo}/-/raw/{rev}/{path}` | File bytes: `text/plain`, a raster image, or an attachment |
| `/{repo}/-/commits/{rev}` | Paged commit log |
| `/{repo}/-/commit/{sha}` | Commit with diff (size-capped) |
| `/{repo}/-/refs` | Branches and tags |
| `/{repo}/-/history` | Snapshot timeline with change lines and archive refs |
| `/{repo}/-/snapshot/{unix-ts}` | Ref map at a snapshot, linking into tree/commits |
| `/{repo}/-/bundle?at={RFC3339}` | Bundle download of the ref map at that time |
| `/{repo}.git/info/refs?service=git-upload-pack` | Smart HTTP advertisement |
| `/{repo}.git/git-upload-pack` | Smart HTTP upload-pack (`Git-Protocol` forwarded) |

`{rev}` is a 40-hex SHA or the longest branch or tag name matching the path
prefix (a branch wins over a tag of the same name); without one, the default
branch. Request text is only ever compared with ref names or passed to git as
an object ID, never parsed by git as a revision expression. The git endpoints
also answer without the `.git` suffix. Any other git service, including
`git-receive-pack`, and every dumb-protocol path gets `403` with a fixed
body, before authentication and without looking anything up. Git is invoked
as a subprocess with arguments after `--end-of-options`, never through a
shell, with a timeout and an output cap. Upload-pack runs as `git upload-pack
--stateless-rpc`; only a `Git-Protocol` header of exactly `version=0`, `1` or
`2` is passed on; request bodies may be gzip-compressed and are capped (16
MiB as sent, eight times that inflated); at most 16 git children serve
clients at once and further requests get `503` with `Retry-After`; a client
that disconnects takes its child with it.

Repository content is never served as something a browser would run. The
raw route answers `text/plain; charset=utf-8` for text (HTML and SVG
included), the file's own type for PNG, JPEG, GIF and WebP (so a README's
relative images show), and `application/octet-stream` as an attachment for
everything else. READMEs are rendered from Markdown with raw HTML dropped;
links are kept only to `http`, `https`, `mailto` or a path inside the
repository, relative images load from the raw route and remote ones become
plain links. File pages are highlighted with CSS classes, up to 256 KiB (1
MiB plain); a commit page shows at most 512 KiB of diff; logs and the
timeline are paged; four bundles are assembled at once. `orphaned`, `suspended` and `skipped` repositories with
data stay browsable and cloneable; one without data gets a page saying so.
