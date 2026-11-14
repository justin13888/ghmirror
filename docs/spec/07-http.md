# 7. HTTP interface (public port, default `:8080`)

Part of the [ghmirror specification](../spec.md); "section N" refers to the
file of that number in this directory.

Every route except `/auth/*` and `/static/*` requires authentication. All HTML
is rendered server-side with `html/template`; there is no JavaScript.
Responses carry `Content-Security-Policy: default-src 'none'; style-src 'self';
img-src 'self'; form-action 'self'; frame-ancestors 'none'`,
`X-Content-Type-Options: nosniff` and `Referrer-Policy: same-origin`.

Authentication:

- Browser: OIDC authorization code flow with PKCE against `oidc_issuer`
  (`/auth/login`, `/auth/callback`, `POST /auth/logout`). State, nonce and the
  PKCE verifier live in a short-lived signed cookie. The session is a signed
  cookie (`__Host-` prefixed, `Secure`, `HttpOnly`, `SameSite=Lax`, 12h)
  holding subject, display name and expiry. Any user the issuer signs in has
  the same read-only access; there are no roles.
- Git: HTTP Basic, any username, password = a clone credential minted at
  `/auth/credential` by a signed-in user: `ghm_<payload>.<mac>`, HMAC-SHA256
  with `session.key`, valid 24h, stateless. Missing or bad credentials get
  `401` with `WWW-Authenticate: Basic realm="ghmirror"`.
- The service refuses to start without OIDC configuration. Authentication
  failures are rate-limited and counted.

Routes (`{repo}` is `owner/name`, or `owner/name~<id>` to address a repository
shadowed by another holding the same name; active repositories win a name):

| Route | Content |
|---|---|
| `/` | Repository list: search (`?q=`), status, last sync, last error, size |
| `/-/status` | Sync health: last cycle, paused state, failing repositories |
| `/{repo}` | Summary: README (markdown rendered, raw HTML disabled), clone URL |
| `/{repo}/-/tree/{rev}/{path}` | Directory listing |
| `/{repo}/-/blob/{rev}/{path}` | File with syntax highlighting (size-capped) |
| `/{repo}/-/raw/{rev}/{path}` | File bytes, `text/plain` or attachment |
| `/{repo}/-/commits/{rev}` | Paged commit log |
| `/{repo}/-/commit/{sha}` | Commit with diff (size-capped) |
| `/{repo}/-/refs` | Branches and tags |
| `/{repo}/-/history` | Snapshot timeline with change lines and archive refs |
| `/{repo}/-/snapshot/{unix-ts}` | Ref map at a snapshot, linking into tree/commits |
| `/{repo}/-/bundle?at={RFC3339}` | Bundle download of the ref map at that time |
| `/{repo}.git/info/refs?service=git-upload-pack` | Smart HTTP advertisement |
| `/{repo}.git/git-upload-pack` | Smart HTTP upload-pack (`Git-Protocol` forwarded) |

`{rev}` is a 40-hex SHA or the longest ref name matching the path prefix. Any
other git service, including `git-receive-pack`, gets `403` with a fixed body.
Git is invoked as a subprocess with arguments after `--end-of-options`, never
through a shell, with a timeout and an output cap; upload-pack concurrency is
bounded.
