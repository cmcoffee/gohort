# Credentials a tool declares: any fields, reached through stand-ins

Status: agreed 2026-12-14 (third shape of the day: per-protocol recipes, then generic recipes, then
this). Phase 1 is being built.

## Why it exists

A credential today is an API key or an OAuth grant for an HTTP service. gohort keeps the secret
encrypted and adds it to each request as the request leaves, only for the servers the credential
names. The model names the credential and the request, and never sees the key.

That covers a few fixed shapes of HTTP. A tool that needs a login of another shape has nowhere to
put it: a mail client logs in with a command on a connection, a service's key comes in three parts,
a token endpoint wants the password in a form body.

The tempting way round, handing the password to the tool, gives the secret to code the model wrote.
Code holding a password can leak it past anything downstream: print it backwards, split it across
two requests, hash it and compare. The rule that makes today's credentials safe stays: **the real
secret never enters the tool's own process.**

The case that prompted it: asking Builder for an IMAP client. Builder knows it needs a login and a
password. It should be able to write ordinary code that uses them, and the person should be able to
give them without Builder, the agent or the tool ever reading the password back.

## What it is

### 1. A credential made of fields

Whatever the tool needs, each with a name, a label, and whether it is **secret**:

| field | label | secret |
|---|---|---|
| server | Mail server | no |
| username | Username | no |
| password | Password or app password | yes |

The person fills them in under Connected accounts, a labelled line per field, where every other
key is set (0.9.1085); the credential's form under Integrations says what it is made of and, when
it is first added, takes its values too. Secret values are stored encrypted like today's keys and
never shown again (a saved one reads as set, a blank line keeps it, and it is replaced, not
edited). Plain values are ordinary settings the tool may read. An edit that gives no values to
one with none kept (a draft, a disconnected one, or one moved to another server, whose old values
are not carried) is kept and waits for them; a tool asking for a value not filled in is told
where it is filled in.

Ownership, sharing, lending, Disabled, Secured and the admin holds are today's, unchanged: this is
a new type of the same credential record. Today's credential types are untouched (no migration).

### 2. The tool asks for a stand-in

In the tool's code:

```python
mail = gohort.secret("Gmail")
user = mail.username()            # a plain field: the value itself
pw   = mail.password()            # a secret field: a stand-in
auth = mail.format("{username}:{password}", encode="base64")   # a stand-in for the encoded whole
```

A **stand-in** is a string made fresh for this run (`gsec_...`), meaning nothing anywhere else. The
tool uses it exactly as it would use the password: in a header, a body, a login line.
`format` covers logins that want the secret combined or encoded (basic auth, SMTP's AUTH PLAIN):
gohort works out the real value and gives a stand-in for it.

### 3. gohort swaps it on the way out, only toward the credential's server

Everything a tool sends out goes through gohort. When a request is going to a server the credential
covers (its Base URL and Also covers, as today), gohort replaces the credential's stand-ins in it
with the real values as it leaves. Sent anywhere else, a stand-in goes out as the meaningless
string it is.

On the way back, the real values (in every form the tool asked for) are masked in whatever returns
to the tool, so a server that echoes the password doesn't hand it in.

**Phase 1 is HTTP** (`gohort.fetch`, `gohort.fetch_via`, and curl and wget in the sandbox, which go
through the same fetch). **Phase 2 is connections** (built in 0.9.1083): a field credential whose
Base URL is `tls://host:port` or `starttls://host:port` is a server, not a website. A tool declares
`connect:<name>` and calls `gohort.connect("<name>")`, which asks the run's relay for the
connection (the credential named in a header, the run's relay token as the proxy password). gohort
dials the server (anywhere on this network or the internet, never a cloud metadata address,
and the machine gohort runs on only for a deployment's or an administrator's credential since
0.9.1421, checked on the address dialled), does the TLS with the certificate checked, and hands the tool
a socket it speaks the protocol over in plain text. On a
`starttls://` server the tool says STARTTLS itself, reads the server's yes, and calls
`gohort.starttls(sock)`; gohort then makes the handshake. Stand-ins are swapped in what the tool
sends **only once the connection is encrypted**, so a secret never crosses the network in the
clear. For a connection the stand-in is made the same length as the real value, so binary
protocols that count bytes (LDAP's bind) stay correct. A stand-in split across two writes is still
swapped: the stream holds a tail that may be the start of one for a moment (50 ms), then sends it
as it is. Coming back, each real value is masked as asterisks of its own length.

A connection takes every check a dispatch makes on who and whether (Disabled, who may use it, the
agent's credential scope, Private mode, Secured), and is refused where a dispatch's limits cannot
hold over a stream: a credential lent for reads, or one limited to some methods. A credential that
asks before its calls is asked about before the tool runs, as for `fetch_via`. Each connection is
one row in the credential's ledger (CONNECT, bytes back).

### 4. The locks

- **The real secret never enters the tool.** Only stand-ins do. There is no call that returns a
  secret field's value, and the older `gohort.secret` raw hand-out never applies to a field
  credential.
- **One server.** Stand-ins are swapped only in traffic to servers the credential covers. Changing
  the Base URL or Also covers asks the owner again, as `credDestinationMoved` does today.
- **A stand-in belongs to one run and one credential.** One minted for Gmail is not swapped toward
  another credential's server, and a run's stand-ins die with it.
- **Masked on the way back,** in every form the tool asked for.
- **The tool must be granted the credential** (`secret:<name>`, as today), and every gate
  `fetch_via` applies (Secured binding, the agent's credential scope, lending) applies to minting a
  stand-in.

Where on the credential's own server the secret may go is held too
(docs/design/stand-in-placement.md, 0.9.1160): over HTTP a stand-in is swapped
only in a header, as a query parameter's whole value, or in a body field named
for a credential, and a request with one anywhere else is refused; on a
connection each secret is swapped once, in the first 8 KiB, so a login works
and a message's body carrying the stand-in gets the meaningless string.

### 5. Builder's part (phase 3, built 0.9.1086)

Asked for an IMAP client, Builder declares the credential the tool needs (its fields), writes
ordinary code against `gohort.secret(...)`, and hands the person the credential's line under
Connected accounts. Builder's
session sees that the credential exists and whether a test call worked, never what was typed.

## Building it, in order

1. **Field credentials over HTTP.** The `fields` type, its form, secret values encrypted together in
   the credential's existing secret slot, the `secret` call returning a handle for a field
   credential, stand-ins minted per run and swapped in fetch and fetch_via toward covered servers,
   masking of every form on the way back.
2. **Connections** (built, 0.9.1083). The relay's connection request, TLS on gohort's side,
   STARTTLS on the tool's word, same-length stand-ins swapped in the stream once encrypted, masking
   on the way back.
3. **Builder** (built, 0.9.1086). `draft_api_credential` type `fields` declares the fields (a
   secret's value is dropped: the person types it), the setup card opens Connected accounts, and
   the reply and `check_credential` say how a script reaches it (`secret:` and, for a server,
   `connect:`). A `secret:` grant on a fields credential takes the credential's own tier, since it
   hands stand-ins, not the key; a Secured one binds as `fetch_via` does.

## Decided

1. Names: "fields", "secret" (a field the tool never sees), "stand-in".
2. Stand-ins are the only way a tool reaches a field credential's secrets. No per-protocol code,
   no recipes.
3. Everyone may make field credentials, as for their own API keys today.
4. No migration: today's credential types work as they do.
