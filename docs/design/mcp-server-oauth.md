# MCP clients sign in with OAuth

Status: proposed (2026-12-01). Nothing built. Needs the owner's agreement:
it adds public paths to the frozen outward surface and new stored records.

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
owner, as a reused peer refresh token does.

### The flow

1. The client calls `/mcp/` (or `/mcp/app/<slug>/`) with no token. The
   handshake stays open as it is today; the first call that needs a key
   answers 401 with
   `WWW-Authenticate: Bearer resource_metadata="<base>/.well-known/oauth-protected-resource/mcp"`.
2. **Protected resource metadata** names the resource (the exact MCP URL)
   and gohort as its authorization server.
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
     agents, apps), starting narrow. Signed in through an app's endpoint,
     the scope is that app alone and the picker is not shown;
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

The `.well-known` documents and `/oauth/token` answer CORS for any origin,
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

Two optional fields on `AccountToken`: the client it was made for (the
registration id or metadata URL), so the Account page can say "signed in
from <client>" and a revoke can drop that client's tokens, and the
resource it was consented for. A key without them is a pasted key, as
every existing one is.

## Gates

- **An administrator switch, off by default**: "MCP clients may sign in
  with OAuth". Off, the metadata documents and `/oauth/*` answer 404 and
  the 401 carries no `resource_metadata`, so a deployment that has not
  chosen this looks exactly as it does today.
- **The MCP feature grant** still decides who may use MCP at all; a person
  without it is refused at consent, not after.
- **The External URL must be set** for the switch to turn on. The issuer
  and every URL in the metadata come from it, never from the request's
  Host, which is whatever the client sent.

## Security checks

- **Open registration is an abuse surface.** Public clients only (no
  client secrets issued); redirect URIs must be `https` or loopback
  (`http://127.0.0.1`, `http://localhost`, any port); registrations are
  rate-limited per address and capped in total; a client never used for a
  consent within a day, or unused for 30 days, is deleted.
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

## Open questions

1. **Paths**: `/oauth/*`, or under `/mcp/oauth/*` so the whole feature sits
   under one mount?
2. **Consent default**: start with nothing ticked (deny-by-default, as a new
   key does) or with what the person's most recent MCP key holds?
3. **Lifetimes**: an hour for access tokens; the refresh chain lives as long
   as the key (`AccountKeyLifetime`)? Or a shorter idle limit, so a client
   unused for N days must sign in again?
4. **An app's endpoint for people it is shared with**: the app MCP server
   already lets them in when the owner offers it. Same here, with the
   consent naming the owner's app?
5. **Without an External URL**: refuse to turn the switch on (proposed), or
   allow loopback-only deployments on the request's Host?

## Build order

On a branch, merged as one release:

1. Metadata documents and the 401 header, behind the switch.
2. Registration and client records, with the caps and the expiry sweep.
3. Authorize and consent, reusing the key editor's scope picker; minting
   the key.
4. Token endpoint: code exchange, refresh rotation, reuse revocation.
5. `authorize` resolving access tokens to their key; Account page shows
   the client and revoking drops its tokens.
6. Metadata-document clients.

Tests beside each piece, plus one end-to-end test that drives a client
through discovery, registration, consent, token and a tool call with
`httptest`, and the refused cases: wrong redirect, `plain` PKCE, reused
code, reused refresh token, token used at another resource, switch off.
