# MCP clients sign in with OAuth

Status: built (steps 1 to 6 below, 2026-12-01 on branch `mcp-oauth`),
checked against the MCP authorization spec of 2025-11-25 and merged in
0.9.1065 (2026-12-13) behind "MCP clients may sign in with OAuth", off by
default until 0.9.1101 and on by default since. Open questions decided with the owner the same day (see
Decisions). It adds public paths to the frozen outward surface and new
stored records, agreed with the owner.

## Why

Gohort's own MCP server (`/mcp/`, and one app at `/mcp/app/<slug>/`) takes
an MCP key: a person makes one on Account > API keys and pastes it into
their client's config. That works for clients that let you set a header.
Some clients cannot: a hosted assistant's "add a remote MCP server"
dialog asks for a URL and nothing else, then expects the server to send
the person through an OAuth sign-in. Against gohort today such a client
gets a 401 it cannot act on.

The MCP authorization spec answers this with OAuth 2.1: the server says
where its sign-in is, the client registers itself (dynamic client
registration, RFC 7591, or a client metadata document), sends the person
to sign in and consent, and gets a token. This note is how gohort would
serve that without adding a second kind of credential.

Not the same as the MCP **client** OAuth already built (`core/mcp_oauth.go`,
gohort signing in to someone else's MCP server). That code is a useful
reference for the protocol shapes; it is the other side of the exchange.

## What exists (verified in code, 2026-12-01)

- **Bearer is already accepted.** `rawAPIKey` (`core/desktop_bridge.go`)
  reads `X-API-Key` or `Authorization: Bearer`, so a token presented the
  OAuth way reaches `authorize` (`apps/mcpserver/mcpserver.go`) unchanged.
- **The MCP key** is an `AccountToken` of kind MCP (`KeyKindMCP`, door
  `mcp`) with a deny-by-default `TokenScope`: tools, agents (`AgentsBindMCP`),
  apps (`app:<slug>` features). It has `Expires` bounded by the admin's
  `AccountKeyLifetime`, a `LastSeen`, a deadline warning, and the expiry
  sweep. It lists and revokes on Account > API keys.
- **The per-user MCP grant**: `FeatureAllowedForUser(RootDB, "mcp", owner)`,
  checked on every action.
- **The External URL** setting (`WebTable`, `external_url`), which the MCP
  client callbacks already prefer over the request's Host.
- **A public-only HTTP client** (`NewPublicHTTPClient`), checked on the
  address actually dialled.
- **Rotating tokens with theft detection**: the peer key flow
  (`core/peer_token.go`): a short-lived access token and a refresh token,
  both rotated on every refresh, a reused refresh token being the alarm.
- **Nothing in gohort acts as an OAuth authorization server.** Every
  `authorization_code` in the tree is gohort as a client.

## The shape

**A sign-in makes an MCP key.** Consent creates an ordinary `AccountToken`
of kind MCP, named after the client ("Claude, signed in 2026-12-01"),
holding the scope the person chose. It shows on Account > API keys beside
the pasted kind, its scope is edited and checked by the same code, the
expiry sweep and the deadline warning apply, and revoking it there ends the
client's access. No new noun: an OAuth grant is a way of minting a key.

What differs is the secret. A pasted key's secret lives in a config file
for its whole life. A client that signed in never sees a key secret; it
holds the peer-style pair instead: an access token good for an hour and a
refresh token rotated on every use. Both point at the key's record, so the
scope is always the key's current scope, and revoking the key kills both.
A refresh token presented a second time revokes the key and tells its
owner, as a reused peer refresh token does, except within a short grace
window after its use, when it answers with the tokens it already produced
(as `peerRefreshGrace` does), so a client retrying a refresh whose answer
it lost is not taken for a thief.

### The flow

1. The client calls `/mcp/` (or `/mcp/app/<slug>/`) with no token and gets
   401 with
   `WWW-Authenticate: Bearer resource_metadata="<base>/.well-known/oauth-protected-resource/mcp"`,
   the handshake included. Found when building: the open handshake answers
   a keyless client with a tool error inside a 200, and a client starts
   its sign-in on a 401 and nothing else, so with the switch on, a request
   carrying no session, no pasted key and no token that resolves is
   answered 401 at every step. A pasted key, right or wrong, a session and
   the status page in a browser keep today's answers; with the switch off
   nothing changes (`apps/mcpserver/signin.go`).
2. **Protected resource metadata** names the resource (the exact MCP URL)
   and gohort as its authorization server. Also served at the bare
   `/.well-known/oauth-protected-resource`, describing `/mcp`, since the
   spec has a client that missed the 401's pointer try the path form and
   then the root.
3. **Authorization server metadata** (`/.well-known/oauth-authorization-server`)
   lists the endpoints below, `code_challenge_methods_supported: ["S256"]`,
   `token_endpoint_auth_methods_supported: ["none"]`, and
   `client_id_metadata_document_supported: true`.
4. **The client registers**, one of two ways:
   - **Dynamic registration**: `POST /oauth/register` with a name and
     redirect URIs; gohort stores a client record and answers a `client_id`.
   - **Client metadata document**: the `client_id` *is* an HTTPS URL; at
     `/oauth/authorize` gohort fetches it on the public-only client and
     reads the name and redirect URIs from it. Nothing is stored until
     consent.
5. **`/oauth/authorize`** (browser). The person signs in to gohort as
   usual, then sees the consent page:
   - who is asking: the client's name, marked as the client's own claim,
     and the redirect host, which is what actually receives the token;
     for a metadata-document client, the `client_id` host, which is real;
   - what it will reach: the MCP key editor's own scope picker (tools,
     agents, apps), starting where a new key does, with one line above
     Approve saying in words what it grants. Signed in through an app's
     endpoint, the scope is that app alone, the owner is named, and the
     picker is not shown;
   - how long: the key's lifetime, within `AccountKeyLifetime`.
   Approve mints the key and redirects with a single-use code.
6. **`/oauth/token`** exchanges the code (PKCE S256 required, the
   `resource` checked against the one consented to) for the access and
   refresh tokens, and later refreshes them.
7. The client calls MCP with `Authorization: Bearer <access token>`.
   `authorize` resolves it to the key, and from there nothing is new.

### Endpoints

| Path | Who calls it | Does |
|---|---|---|
| `/.well-known/oauth-protected-resource/mcp` (and `/mcp/app/<slug>` form) | client | names the resource and gohort as its authorization server |
| `/.well-known/oauth-authorization-server` | client | the endpoints and what they accept |
| `/oauth/register` | client | dynamic registration, public clients only |
| `/oauth/authorize` | the person's browser | sign-in, consent, code |
| `/oauth/token` | client | code and refresh exchange |

The `.well-known` documents, `/oauth/register` and `/oauth/token` answer CORS for any origin,
since a browser-based client (an inspector page) calls them directly. They
carry no cookie and no secret of gohort's.

### What is stored

New tables, no change to what exists, so no migration:

- **clients**: registered by `/oauth/register`: id, name, redirect URIs,
  registered-from address, created, last used.
- **codes**: single-use, 60 seconds, holding the key id, PKCE challenge,
  redirect URI and resource.
- **access / refresh tokens**: keyed by a hash of the secret, as account
  keys and peer tokens are, each holding the key id and its expiry.

No new fields on `AccountToken`, found when building: the key is named
after its client ("Desk Assistant (signed in 2026-12-01)"), which is what
the Account page shows, and its codes and tokens reach it through
`AccountToken.StoreRef` (a method, so core's export count is unchanged).
Revoking the key needs no step of its own: a token that stands for a key
no longer stored resolves to nothing.

A person not signed in is sent to `/login?next=<the authorize request>`
and back after signing in, by password or Microsoft. Login had no return
before; `next` is held in a short-lived cookie and must be a path on this
site.

## Gates

- **An administrator switch, on by default since 0.9.1101** (off before):
  "MCP clients may sign in with OAuth". It also needs a usable External
  URL, so a deployment without one is unchanged. Off, the metadata
  documents and `/oauth/*` answer 404 and the 401 carries no
  `resource_metadata`, so a deployment with it off looks exactly as it did
  before.
- **The MCP feature grant** still decides who may use MCP at all; a person
  without it is refused at consent, not after.
- **The External URL must be set, `https` unless it is loopback, and the
  bare address with no path,** for the switch to turn on (a path would put
  the well-known documents under the host's root at a path gohort does not
  serve, RFC 8414's path insertion); the switch says so and links to it. The
  issuer, every URL in the metadata and the resource each token is bound
  to come from it, never from the request's Host, which is whatever the
  client sent. Changing it later strands existing tokens (they are bound
  to the old resource), so clients sign in again once; the setting says
  so.

## Security checks

- **Open registration is an abuse surface.** Public clients only (no
  client secrets issued); redirect URIs must be `https` or loopback
  (`http://127.0.0.1`, `http://localhost`, any port); registrations are
  rate-limited per address and capped in total; a client not used for a
  consent within a day of registering, or unused for 30 days, is
  deleted.
- **Consent phishing.** A client can call itself anything. The page leads
  with the redirect host and says plainly that the name is the client's
  own; a loopback redirect says the token goes to a program on the
  person's own computer.
- **Metadata documents are fetched from the outside.** Public addresses
  only, a few kilobytes at most, a short timeout, HTTPS only, and the
  document's own `client_id` must equal the URL it was fetched from.
- **Consent is a state-changing form.** Same-origin check and a form
  token, like every other signed-in write.
- **Codes and tokens.** PKCE S256 mandatory (no `plain`); a code is
  single-use and short-lived; tokens are hashed at rest and never logged;
  the access token is refused at any path other than the resource it was
  issued for.
- **Refresh reuse** revokes the key and notifies the owner.
- **Peer keys are untouched.** This is a person's own client reaching their
  own things through their own key: the MCP door as it stands. Nothing
  here lets another instance in.

## Out of scope

- Gohort as an identity provider for other applications (OpenID Connect
  issuing). This serves MCP only.
- Confidential clients with secrets; every client is public with PKCE.
- OAuth for the Model API (`/v1`). The same machinery could serve it
  later; not proposed here.

## Decisions (owner, 2026-12-01)

1. **Paths: `/oauth/*`.** The sign-in is the deployment's, not MCP's: its
   metadata sits at the root as the spec requires, and OAuth for the Model
   API, if it ever comes, fits without moving anything (a move would break
   every registered client). It also keeps the signed-in consent page off
   `/mcp/`, which is a public path.
2. **Consent starts where a new MCP key does**: no agents, no apps ticked
   (which reaches every app the person may use), tools not narrowed. One
   rule for both ways of making the key. Because a third party starts this
   flow, a line above Approve says what it grants in words ("every app you
   can use, no agents, all tools"). If that default is ever judged too
   wide, it changes in the key editor, for both paths together.
3. **Lifetimes**:

   | What | Lifetime |
   |---|---|
   | Access token | 1 hour |
   | Refresh token | until the key's end (30 days from its last use for a key that never ends), rotated on every use, with a retry grace window (as peer tokens) |
   | The grant | the key's own `Expires`, SLIDING (0.9.1068, owner 2026-12-13): the span chosen at consent (within `AccountKeyLifetime`, default 90 days) counts from the client's last refresh, so a client in use never signs in again and one unused that long does (`AccountToken.RenewDays`, `Renew`). Shortening the key stops it renewing. No "ends soon" warning for it; the sweep's notice says sign in again |
   | Code | 60 seconds, single use |
   | Registered client | deleted a day after registering if never consented to, else 30 days after its last use |

4. **An app's endpoint for people it is shared with: yes**, by the rule app
   keys follow (`app_server.go`): their own app by that slug, else one
   shared with them whose owner offers it over MCP. Which app a call
   reaches is resolved at each call, so unsharing, withdrawing the offer or
   switching the app off stops the next call; consent freezes nothing. The
   consent names the owner ("Weather, <owner>'s app, shared with you").
   A call runs as the person's own click would, on their records.
   Inherited, not new: the app is found by slug at each call, so if the
   person later makes their own app by that slug, theirs shadows the shared
   one, as it does for a pasted key. It never reaches past what the person
   may use, so it stays as is.
5. **No External URL: the switch stays off.** The clients that need OAuth
   are hosted ones, which need a public `https` address anyway; a program
   on the same machine can send a pasted key. The Host header cannot be
   the issuer (above).

## Build order

On a branch, merged as one release:

1. Metadata documents and the 401 header, behind the switch.
2. Registration and client records, with the caps and the expiry sweep.
3. Authorize and consent, reusing the key editor's scope picker; minting
   the key.
4. Token endpoint: code exchange, refresh rotation, reuse revocation; and
   access tokens resolving to their key in core's key lookup
   (`AccountTokenStandIn`, the one export added), each good only at the
   address it was issued for.
5. Folded into 3 and 4 when building: the key is named after its client,
   and revoking it ends its tokens by construction, so the Account page
   needed nothing new.
6. Metadata-document clients.

Tests beside each piece, plus one end-to-end test that drives a client
through discovery, registration, consent, token and a tool call with
`httptest`, and the refused cases: wrong redirect, `plain` PKCE, reused
code, reused refresh token, token used at another resource, switch off.
