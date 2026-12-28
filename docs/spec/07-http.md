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
  (`/auth/login`, `/auth/callback`, `POST /auth/logout`). ghmirror proves
  itself there with a client secret or, in strict mode, a client key. State, nonce and the
  PKCE verifier live in a short-lived (10 minutes) signed cookie. The session
  is a signed cookie (`__Host-` prefixed, `Secure`, `HttpOnly`,
  `SameSite=Lax`, 12h) holding subject, display name and expiry; it is
  stateless, so signing out clears it in that browser only. The display
  name is the ID token's `name`, else `preferred_username`, else `email`,
  else the subject; when the ID token has no `name`, the issuer's userinfo
  endpoint is asked for the three once, and a failure there never fails the
  sign-in. With a plain
  `http://` public URL (local use; warned about at startup) the prefix and
  `Secure` are dropped. After sign-in the browser returns to the page it
  asked for, which must be a path on this site. The two state-changing
  requests, `POST /auth/logout` and `POST /auth/credential`, need a
  per-session CSRF token and, when sent, an `Origin` equal to the public
  URL's. Any user the issuer signs in has the same read-only access; there
  are no roles.
- Strict mode: a client key instead of a client secret, for providers that
  enforce the FAPI 2.0 Security Profile.
  - ghmirror proves itself with `private_key_jwt`: the assertion has the
    issuer as its only `aud`, a fresh `jti` and a lifetime of one minute.
  - The sign-in request is pushed (RFC 9126); the browser carries only
    `client_id` and `request_uri`.
  - The code exchange and the userinfo request carry DPoP proofs (RFC 9449)
    of a key made for that sign-in and never stored. A request refused with
    `use_dpop_nonce` is repeated once. An access token that is not of type
    `DPoP` ends the sign-in.
  - The callback, an error included, must name the issuer in `iss` (RFC
    9207). PKCE with S256 stays, and none of these requests follows a
    redirect.
  - Assertions and proofs are signed with EdDSA and an Ed25519 key, nothing
    else. The provider's metadata must list `private_key_jwt`, EdDSA for
    both, the pushed request endpoint and the `iss` parameter.
- Git: HTTP Basic, any username, password = a clone credential minted at
  `/auth/credential` by a signed-in user: `ghm_<payload>.<mac>`, HMAC-SHA256
  with `session.key`, valid 24h, stateless. Missing or bad credentials get
  `401` with `WWW-Authenticate: Basic realm="ghmirror"`. A session cookie is
  not accepted on git routes, nor a credential on pages.
- Machine tokens: with `GHM_OIDC_MACHINE_AUDIENCE` set, and not otherwise,
  the password may also be an access token of `oidc_issuer`, so that jobs
  clone without anybody signing in.
  - The issuer is asked about it (RFC 7662), by its introspection endpoint
    and with the client secret or key. A secret goes by HTTP Basic or in the
    form, whichever the metadata allows; where it allows both, a `401` to
    one is followed by the other. The token must be active, name the
    audience in `aud`, have an `exp` that has not passed, and name no other
    issuer. One bound to a key or certificate (`cnf`) is refused, because
    Basic cannot carry the proof. Its reader is `sub`, else `client_id`.
  - Whoever the issuer gives a token for that audience can read everything,
    as anyone it signs in can.
  - An accepted token is not asked about again for 60 seconds, or until it
    expires if that is sooner; so a revocation takes at most that long. Only
    a hash of it is kept, in memory. A refused one is asked about each time.
  - Without an answer (an outage, a client the issuer refuses) the request
    gets `503` with `Retry-After`, not `401`, on which git would forget the
    token, and is not counted as a failure. Clone credentials keep working.
  - A password starting with `ghm_`, or without the syntax of a bearer
    token, is never sent to the issuer.
  - At most 4 questions are asked at once, apart from the sign-ins' limit; a
    request waits up to 15 seconds for its turn and answer together.
- Every token's MAC covers a versioned, purpose-specific prefix, so a
  session, a login-state cookie, a clone credential and a CSRF token can
  never stand in for one another.
- The service refuses to start without OIDC configuration. With a client
  secret the issuer is contacted on the first sign-in (and by `ghmirror
  check`), not at startup. With a client key its metadata is also read at
  startup, for at most 5 seconds: the service refuses to start when the
  metadata lacks what strict mode needs, and names what is missing. An
  issuer that does not answer is logged and checked at the first sign-in, so
  an outage there stops neither mirroring nor signed-in readers. The same
  check runs when machine tokens are on: the metadata must name an
  introspection endpoint that takes the configured client secret or key.
- Authentication failures are counted and rate-limited per client address
  (the connection's peer; `X-Forwarded-For` is never read; IPv6 by /64) and
  globally, in one-minute windows: past 10 failures from an address, or 200
  in total, further failures get `429` with `Retry-After`. A valid session
  or credential is never refused by the limiter, because behind an ingress
  every client shares one address. Nor does any failure count gate a
  sign-in: a login-state cookie is free, so such a gate would let anyone who
  can reach the port lock everybody out. The identity provider is protected
  by a bound instead: at most 4 token exchanges and pushed requests run at
  once, and further sign-ins wait their turn.

Routes (`{repo}` is `owner/name`, or `owner/name~<id>` to address a repository
shadowed by another holding the same name; active repositories win a name):

| Route | Content |
|---|---|
| `/` | Repository list: search (`?q=`), status, last sync, last error, size |
| `/-/status` | Sync health: last cycle, paused state, failing repositories |
| `/-/storage` | Volume, Git LFS budget, treemap, growth, organisations and largest repositories |
| `/-/storage/{org}` | One owner's growth, and its repositories by size |
| `/{repo}` | Summary: README (markdown rendered, raw HTML disabled), clone URL |
| `/{repo}/-/tree/{rev}/{path}` | Directory listing |
| `/{repo}/-/blob/{rev}/{path}` | File with syntax highlighting (size-capped) |
| `/{repo}/-/raw/{rev}/{path}` | File bytes: `text/plain`, a raster image, or an attachment |
| `/{repo}/-/commits/{rev}` | Paged commit log |
| `/{repo}/-/commit/{sha}` | Commit with diff (size-capped) |
| `/{repo}/-/refs` | Branches and tags |
| `/{repo}/-/history` | Snapshot timeline with change lines and archive refs |
| `/{repo}/-/snapshot/{unix-ts}` | Ref map at a snapshot, linking into tree/commits |
| `/{repo}/-/storage` | Live and retained history, growth, and what each snapshot holds and when it is freed |
| `/{repo}/-/issues`, `/{repo}/-/pulls`, `/{repo}/-/releases` | What is archived of each (section 13) |
| `/{repo}/-/issues/{number}`, `/{repo}/-/pulls/{number}` | One with its discussion; `?version=` an older version |
| `/{repo}/-/releases/{id}` | One with its assets |
| `/{repo}/-/asset/{id}` | An asset's content, always an attachment |
| `/{repo}/-/bundle?at={RFC3339}` | Bundle download of the ref map at that time |
| `/{repo}.git/info/refs?service=git-upload-pack` | Smart HTTP advertisement |
| `/{repo}.git/git-upload-pack` | Smart HTTP upload-pack (`Git-Protocol` forwarded) |
| `/{repo}.git/info/lfs/objects/batch` | Git LFS batch API, downloads only (with `GHM_LFS`) |
| `/{repo}.git/info/lfs/objects/{oid}` | One Git LFS object (with `GHM_LFS`) |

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
MiB as sent, eight times that inflated). A request body is received in full
before anything is spent on it (each read has 30 seconds, the whole body 5
minutes, else `408`), so a client that sends slowly or not at all holds no
slot and no git child. At most 16 git children serve clients at once and
further requests get `503` with `Retry-After`; a client that disconnects
takes its child with it, and one that stops reading fails the transfer after
5 minutes without progress (the same holds for raw files, assets and bundles). A
failed request is answered with the status text only; what git said goes to
the log.

Git LFS: with `GHM_LFS` off its two routes are refused like any other git
service, before authentication. With it on they take what git routes take, and
a repository's routes know only the objects its own history references: any
other object, one another repository has included, gets the same `404` as one
that is nowhere. In a batch answer that `404` is the object's own and the rest
of the batch is served; an object that is referenced but not stored gets one
too, saying so. Uploads get `403`; there are no routes for locks. A batch
request is received under the bounds above, up to 1 MiB and 1000 objects. The
download links start with `GHM_PUBLIC_URL` and carry no credential: the client
sends the one it has. Downloads answer range requests; at most 64 run at once,
the next gets `503` with `Retry-After`, and one that stops reading is ended as
above. Errors are LFS API error documents. Only with `GHM_LFS` on do the status
page and a repository's summary say what is stored, and what is missing and
why.

The storage pages show what the state DB holds (section 6) and measure
nothing, so a read-only process shows the same. Their charts are SVG drawn into
the page, styled by the stylesheet alone; each has a name, and a table with the
same figures: a column for each part of a bar in a row, a table of its own for
the bars of a volume, the LFS budget and a repository. Only the small trend in a
repository's row has none beside it: the row says what it comes to, and the
days are in the table on the repository's page. On a narrow screen a row becomes
a block with every figure labelled. Sizes are of what is on disk. A repository shows the LFS
objects it references and which part of them others reference too; a total
counts each stored object once, so organisations can add up to more than the
whole. What has not been measured is said to be so and not shown as zero.
Tables have pages of 50 rows, the treemap shows the 12 largest organisations
and of them those of the 60 largest repositories, and a chart over time at
most 60 days, evenly spread: a page's size does not grow with the mirror.

The route table is data (`server.Routes`): every route template with the
authentication it is served behind, by which the server dispatches. A
template that is not in it requires a session. `OPTIONS *` goes through the
handler like any request.

Repository content is never served as something a browser would run. The
raw route answers `text/plain; charset=utf-8` for text (HTML and SVG
included), the file's own type for PNG, JPEG, GIF and WebP (so a README's
relative images show), and `application/octet-stream` as an attachment for
everything else. READMEs are rendered from Markdown with raw HTML dropped;
links are kept only to `http`, `https`, `mailto` or a path inside the
repository, relative images load from the raw route and remote ones become
plain links. A README over 64 KiB, or one nested beyond what prose produces
(more than 32 levels of block quotes or list markers on a line, or of
unclosed brackets or parentheses in a paragraph), or whose tables come to
more than 65,536 cells once short rows are padded, or whose links and images
come to more than 1 MiB of destinations and titles (each use of a reference
counts in full), is shown as text: such input can cost the square of its
size in time or output. File pages are
highlighted with CSS classes, up to 256 KiB (1 MiB plain); a file of more
than 20,000 lines, or of more than 2,000 lines averaging under 16 bytes, is
printed in one block without per-line markup, so a page is never much larger
than its file.
Markdown and highlighting run two at a time with 2 seconds each; past
either bound the content is shown plain, and rendered READMEs are cached by
blob. Highlighting that nobody waits for any more ends at its next rule
match, in template files (PHTML, Svelte and the like) too, and frees its
turn; only a template that is the body of an HTTP message is read to its end
first, in the formats whose code blocks can hold one: Markdown, MDX, Org,
Gemtext, Markless, Raku, Arturo and Svelte. A file on which one attempt to
match one highlighting rule takes over 250 milliseconds is also shown plain,
all of it. A commit page shows at most
512 KiB of diff; logs and the timeline are paged. At most 16 repository
pages, 8 raw or asset downloads and 4 bundles are served at once; a request waits up
to 3 seconds for a slot and then gets `503` with `Retry-After`. `orphaned`,
`suspended` and `skipped` repositories with data stay browsable and
cloneable; one without data gets a page saying so.

A repository is served once a sync of it has completed: the state DB has a
last successful sync for it, or its mirror has a snapshot log (a mirror whose
state row was lost). Until then a `pending` or `failing` repository is "not
mirrored yet", whether or not its first sync has already created
`repos/<id>.git` (the directory is kept for the retry): its page says so,
with the last sync error, and shows no clone URL and no tabs; its other pages
are `404`; the repository list marks it, going by the state DB alone; and git
requests get `503` with `Retry-After: 60` and a one-line plain-text body
instead of an empty repository that would clone with exit 0. A repository
that is empty upstream and has been synced is browsed and cloned as empty.
