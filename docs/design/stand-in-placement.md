# A stand-in is swapped only where a login goes

Status: built 0.9.1160 (2026-12-18), HTTP and connections; SMTP's login-only
rule 0.9.1170. Follows the security pre-audit's
finding 4: a credential can be leaked through the service it logs in to.

## The problem

A field credential's secret reaches a tool only as a stand-in
(`docs/design/tool-credentials.md`), and gohort swaps the real value in as the
request leaves for a server the credential covers. Today it swaps it anywhere
in that traffic:

- over HTTP, in any header, anywhere in the URL, and anywhere in the body
  (`apiCall.swapStandIns`, `core/secure_fields.go`);
- over a connection (SMTP, IMAP, LDAP), anywhere in what the tool sends once
  the connection is encrypted (`credConn.toUp`, `streamSwap`).

So a tool steered by an injection can put the stand-in where the service keeps
or forwards what it is sent, and gohort fills in the real secret:

- an email's body, through the mail credential's own SMTP connection, to any
  address;
- a public gist or a paste, through an HTTP credential for that service;
- a file name or a commit message, through a URL path or a body field.

The tool-credentials design named this risk but scoped it to "a server that
both stores what it is sent and transforms it on the way back". These leaks
need neither: the server stores or forwards the secret, and someone else reads
it. No approval is asked, since the call goes to a server the owner chose.

## The rule

A login puts a secret in a few kinds of places, and nowhere else. gohort
swaps a stand-in only there; anywhere else in the same request it refuses the
request and says why. Nothing is stored, nothing new is set by anyone, and
nothing changes for a tool that logs in the usual way.

### HTTP

The check runs on the request as it would leave, after the swap: every place
a real secret value now appears (in any form the tool asked for: as is,
URL-encoded, base64 inside a header) must be one of these:

1. **A header.** Authorization, X-API-Key, Cookie and the like. Any header
   name.
2. **A query parameter's whole value** (`?api_key=...`). Not part of a longer
   value, and never in the path: a path names things the server keeps.
3. **A body field's value**, in a form body or a JSON body (at any depth,
   an array's strings counting as the field that holds it), when the field's
   name reads as a credential:
   - one of the credential's own secret field names (the owner already named
     them: `password`, `app_password`, `client_secret`);
   - or a common credential name: `password`, `passwd`, `pass`, `pwd`,
     `secret`, `client_secret`, `token`, `access_token`, `refresh_token`,
     `id_token`, `api_token`, `auth_token`, `api_key`, `apikey`, `key`, `private_key`, `auth`,
     `credential`, `credentials`, `pin`, `otp`, `passcode`, `assertion`,
     `client_assertion`.
   Matched without regard to case, `-` and `_`.

Anywhere else is a refusal, and nothing is sent: inside longer text, in a field
named `content`, `description`, `body`, `message` or `text`, in the path, or as
a whole raw body. A `format` template that builds a whole login body (for
example `username={username}&password={password}`) passes, since the check reads
the body after the swap, where the secret sits in a field named `password`.

### Connections

A connection has no fields to read, but a login is short and comes first. Two
limits:

1. **Each secret value is swapped at most once per connection.** AUTH PLAIN,
   IMAP LOGIN and an LDAP bind each send it once. A second stand-in for the
   same value on the same connection, such as one in an email's DATA, goes out
   as the meaningless string it is.
2. **Only in the first 8 KiB the tool sends after encryption.** A login fits
   in that easily. Past it, stand-ins are not swapped.
3. **On SMTP, only in the login.** A stand-in sent before AUTH, in `EHLO`,
   `MAIL FROM` or `RCPT TO`, would otherwise be swapped there: a server that
   takes mail without a login puts the EHLO name in a Received header and
   the addresses in the message's routing, so the secret reaches a message's
   readers or another domain, and the AUTH that follows fails because the
   value was already spent. On SMTP a stand-in is swapped only in an `AUTH`
   line or a bare line of its exchange right after one (AUTH LOGIN's
   username and password); anywhere else it goes as it is, and is not
   spent. A line with a CR or other control byte inside is not an AUTH
   line. A connection is SMTP by its port (25, 465, 587, 2525), by a 220
   greeting that names SMTP, or from the first SMTP command the tool sends
   (`HELO`, `EHLO`, `LHLO`, `MAIL`, `RCPT`, `VRFY`, `EXPN`). Other
   connections are unchanged: IMAP's LOGIN and an LDAP bind carry no
   command that forwards what it is sent.

A stand-in left unswapped is not an error on a connection: the server gets a
string that means nothing. That is the same thing that happens today when a
stand-in is sent to a server the credential does not cover.

## What the person and the agent see

A refused HTTP request returns an error naming the credential and the place:

> gohort did not send this: credential "mail-api"'s secret would go in the
> body field "content", which is not where a login goes. It is sent only in a
> header, a query parameter's value, or a body field named for a credential
> (password, token, api_key, or one of mail-api's own field names).

The refusal is written to the credential's ledger like a refused call.

## Not covered

- **A token in the URL path.** Some APIs take theirs there (a bot token in
  `/bot<token>/`). Those are refused; a credential of another type, whose auth
  gohort adds itself, reaches them.
- **A login that is not a form or JSON** (an XML or SOAP body) is refused: it
  cannot be read as fields.
- **An unusual field name.** An API that takes its secret in a field the list
  does not name (say `login_secret`) is refused until the credential has a
  field of that name, which the owner can add. If that proves awkward, a later
  step adds an owner setting on the credential, "Also sent in", naming extra
  fields. It is not in the first version.
- **A header the service keeps.** A header whose value the service stores and
  shows (rare: some APIs echo request headers into a log the user can read).
  Headers stay allowed, because every common login uses one.
- **Ordinary and secured credentials.** They mint no stand-ins: a secured
  credential's auth is added by gohort itself (`fetch_via`), and the tool never
  holds anything to misplace. A raw key handed to a script is covered
  separately (0.9.1158: a fetch carrying it to another host is refused).

## Building it

1. HTTP: after `swapStandIns`, find each real value's occurrences in the
   headers, URL and body; check each against the rule; refuse the request if
   any fails. Tests: each allowed place passes, and each leak above is refused
   (gist content, a message body, a path segment, a raw body, inside longer
   text, a non-credential field name).
2. Connections: count each real value's swaps on the connection and the bytes
   sent since encryption; past either limit, stop swapping. Tests: an SMTP
   transcript whose AUTH is swapped and whose DATA is not.
3. tool-credentials.md: replace "What is left, said plainly" with this rule.

No stored data changes and no migration.
