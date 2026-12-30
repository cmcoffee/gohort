# Security

Gohort runs code an LLM wrote, holds credentials on your behalf, and answers on a network
port. This file sets out the terms for all three.

## Reporting a vulnerability

Use GitHub's private vulnerability reporting:

**https://github.com/cmcoffee/gohort/security/advisories/new**

Please do not open a public issue for a security problem: gohort holds people's API keys,
and a public issue is a disclosure with no fix available yet.

Useful to include: the version (`gohort --version` or `version.txt`), the platform, whether
the deployment is single- or multi-user, and the smallest sequence that reproduces it. If
it involves a tool or an agent, the definition matters more than the transcript.

What to expect: best-effort handling. You will get an acknowledgement, and then either a fix
on `main` or an explanation of why the behavior is intended. There is no bounty. Credit in
the advisory if you want it.

## Which versions get fixes

Pre-1.0. Fixes land on `main` and ship in the next version; nothing is backported. On an
older build, the first answer to most reports is to update: the version moves several
times a day.

## The trust model

| Party | Trusted? |
|---|---|
| **The operator / admin** | Yes, completely. They author tools, approve credentials, and configure the deployment. Nothing here defends against a hostile admin, and that is deliberate: it is their machine. |
| **Users of a deployment** | Semi-trusted. Per-user data isolation, per-user credentials, explicit cross-user sharing. A user is not an admin and cannot become one by asking. |
| **The model** | **Not trusted.** The design rests on this: approval gates on tools that need them, capability grants per tool, credentials the model cannot read, an independent guardrail warden that never saw the conversation, dispatch allowlists that cannot widen along a chain. |
| **Tool output and fetched content** | Not trusted. Anything a tool brings back (a web page, an API response, a file) is data, never instruction, and is scanned on the way in. |
| **Peers** | Authenticated and semi-trusted. A peer is reached by key, gated per capability, and a shared recipe runs against the *recipient's* tools and credentials: the recipe travels, the authority does not. |

The practical consequence: a model that has been talked into something should still be
unable to reach a credential it was not granted, a tool it was not given, or another user's
data. When it *can*, that is a vulnerability.

## Confinement: what "sandboxed" means on your host

Shell and script tools run under one of three backends, and the third one is not a sandbox:

- **bubblewrap** (Linux): a mount namespace. The workspace is writable, most of the
  filesystem is read-only or absent, network follows the caller's grant. A sandboxed
  command holds no capabilities and cannot gain any (no-new-privileges), even when
  gohort itself runs as root: every bwrap run drops them all and gets its own user
  namespace where the kernel allows one.
- **Seatbelt** (macOS, `sandbox-exec`): a deny-by-default profile with the workspace
  writable. Seatbelt cannot hide another run's hook socket the way a mount namespace
  does, so every request a run sends gohort carries a token only that run is given, and
  a run allowed the network is still denied every hook socket but its own.
- **unconfined**: no bwrap on a Linux host, or a macOS host where `sandbox-exec` is
  missing or refused the probe profile. **Shell tools then run at the daemon's own
  privilege.**

Unconfined happens in practice. Check which you are in at **Admin → System Status**, or
call `GetSandboxStatus()`.

**Confinement is required by default.** On a host with no working backend, shell and script
tools are refused rather than run at the daemon's privilege: `run_local`, temp tools,
persistent shells, response pipes, and event-monitor evaluator scripts all fail closed with
an error naming the cause. To permit unconfined execution, say so explicitly:

```
GOHORT_ALLOW_UNSANDBOXED=off      # default: nothing runs unconfined, ever
GOHORT_ALLOW_UNSANDBOXED=admin    # an admin's own runs may; everything else refused
GOHORT_ALLOW_UNSANDBOXED=on       # anything may
```

`admin` makes an unconfinable host usable. It separates two decisions: whether the deployment
tolerates unconfined execution at all, and whether the caller is trusted to have it. An admin
at the keyboard keeps their shell tools; agents, schedules, channel wakes, monitor evaluators,
export generators and non-admin users stay fail-closed, because the untrusted party is the
model, not the operator.

A run is "an admin's" only if it reaches exec through a session owned by an admin user who is
at the keyboard: the turn was sent from that admin's own signed-in browser. The admin's
schedules, wakes, delegated agents and background sends run under the admin's name with
nobody watching, and are not. Nothing the model says can stamp it: anything with no known
human behind it is not an admin. An
unrecognized value is read as `off`, so a typo in this switch refuses rather than opens.

The older `GOHORT_SANDBOX_REQUIRED` is still honored: `=1` forces `off`, and `=0` is
equivalent to `on`. If the two are set contradictorily, confinement wins.

## Credentials

Two kinds, and the difference is what a script can see:

- **Ordinary credentials** are handed to a tool that was explicitly granted them
  (`secret:<name>` in its declared capabilities). The script receives the secret value.
- **Secured credentials** never leave the server. A script asks for a *call*
  (`fetch_via:<name>`), the host applies the auth, and only the response comes back. Being
  bound to a declaring tool, and to the users the credential is shared with, is enforced at
  the same point. Code the model wrote cannot read the key it is using.

Either way, a call is checked against the credential's base-URL and endpoint allowlist
before the secret attaches, and a rule every agent carries forbids asking for a credential
in chat. A key a script was handed goes only to its own credential's addresses on the calls
gohort makes for it (`fetch`, `browse_page`, `fetch_via` through another credential, and the
proxy and git relay), in the URL, a header or the body, as written or encoded. A tool granted both `raw_network` and a `secret:` can send that key anywhere its
network reaches, and any script holding a key can print it where the model reads it:
approving such a tool is trusting it with the key. In a chat it asks before its first call,
with the reason on the card, and "Allow for this session" covers the rest of that
conversation. Skills can carry tools too; they are per-user, authored in-product rather than
installed from a public registry, and their scripts run in the same sandbox under the same
allowlist.

At rest, the secrets in the database (API keys, credential secrets, OAuth tokens) are
encrypted under a random key, which a padlock set by `[database] lock` in `gohort.ini` wraps.
The rest of the database (conversations, memory, knowledge, app records) is not encrypted, so
protect the data directory itself, with file permissions and disk encryption.

- `lock = portable` (the default): the padlock is kept in `gohort.ini`. The data directory
  opens anywhere alongside that ini, so a backup holding both can read the secrets. Treat the
  ini as a secret, and keep it out of backups that should not carry credentials.
- `lock = machine`: the padlock is derived from this machine's install identity and never
  stored. On another machine a copied database's secrets cannot be read: the file is copied
  aside, then everything stored encrypted in it is cleared, with a notice, and the rest opens
  as it is. That includes whole records saved encrypted (Servitor systems, Anvil projects,
  peers), not only credentials; the copy has them, under the padlock that was lost.

The cipher is AES-256-GCM: each value has its own random nonce and is bound to the table and
key it was written under, so a value that was changed, or copied over another, fails to open
instead of reading as something else. Values written before (AES-CFB) still read, and are
re-encrypted to GCM in the background when the database opens. Someone who can write the
database file can still delete an encrypted value or put back an older one written under the
same key, and can change anything that is not encrypted. See
"The database padlock" in [docs/REFERENCE.md](docs/REFERENCE.md#the-database-padlock) for
moving a database between machines.

## Sending data out

A model does not need a credential to leak data, only a request to somewhere that will
take it. What gohort checks:

- **Writes to a site no credential covers ask the owner first.** A POST, PUT, PATCH or
  DELETE from `fetch_url`, an API tool with no credential, a script's fetch hook (its `curl`
  and `wget` stand-ins) or the proxy's plain-HTTP path. In a chat it is a card; a script
  cannot wait for one and is refused; an unattended run is refused and queued for the
  owner, and approving it trusts the site.
- **The sandbox's HTTPS proxy goes only to package registries and trusted sites.** A tunnel
  shows the host and never the method, so a read and an upload look the same. Anything else
  is refused, and queued on an unattended run. An owner's block wins, even over a registry.
- **A site a credential covers** follows that credential's own "Ask me first" setting, and a
  new credential starts at Never: **a write through a covered host is not asked about by
  default.** Its owner can set it to ask before writes or before every call, and an
  administrator can make every credential ask before writes (**Admin → Oversight → Writes
  Through an API**, off by default). A call the owner listed as one that only reads (a
  search sent as a POST) is not asked about, but only where the tool fixes the call's
  address and nothing in it overrides the method. MCP servers are outside that switch:
  every MCP request is a POST, reads included, so it is the server's tools whose names
  suggest a change that ask in the chat instead.
- **git's fetch from the sandbox reads, so it is not asked about**, but its request goes
  out, so it is held to what git sends: a ref listing, and a POST to `git-upload-pack` whose
  body is git's own request lines (protocol v0/v1 or v2, gzip unpacked to at most 2 MiB, at
  most 4,096 `have` lines). A site set to Never is refused, an app check sends no fetch, and
  a push is refused by name. **What remains:** a request git could send still carries a
  little chosen data to any public host: object ids (20 or 32 bytes each in `want` and `have`
  lines, up to some tens of KB a request), a few short tokens (ref names, a filter, the
  agent string) and the URL's path. Blocking a site with Never is the way to stop it
  reaching one.
- **Raw sockets** are closed to shell tools by default (`tune_shell_network_closed`). A tool
  that declares `raw_network` asks before it runs in a chat; attaching it to an agent is the
  approval for unattended runs.
- **Private mode** cuts the network for the turn.

Trusted and blocked sites are kept per owner, not per agent, on each agent's Security page
(Network) and the Permissions page. An administrator can also decide a site for every user
(**Admin → Oversight → Sites agents may send to**): their Never wins over an owner's Always allow and
the package registries, and their Always allow gives way to an owner's own Never.

Not covered: reads. Data packed into a GET's URL to an untrusted site passes, and so does
anything a tool with raw network sends. These checks narrow the ways out; they do not close
them.

## Deployment posture

Before gohort faces anything wider than localhost:

- Put TLS in front of it, or bind it to a local interface and reach it through something
  that does.
- The admin surface takes an IP allowlist (`admin_allowed_ips`, comma-separated CIDR). Set it
  if the deployment is reachable from more than your own machine. Only gohort's own internal
  calls are exempt, and they carry a per-process token: a browser on the machine itself, such
  as through an SSH tunnel to `127.0.0.1`, needs `127.0.0.1` in the list.
- A reverse proxy on the same machine is believed for the client's address and for HTTPS
  (`X-Forwarded-For`, `X-Forwarded-Proto`). A proxy on another host (a load balancer, a Docker
  network, a remote nginx) is believed only when listed in `trusted_proxies`. Leave it off and
  every client looks like the proxy: one address for the login lockout, so guesses at many
  accounts lock everyone out, one address for `admin_allowed_ips`, and the session cookie loses
  Secure.
  A believed proxy must append the address it saw to `X-Forwarded-For` (nginx's
  `$proxy_add_x_forwarded_for`) or set the header itself. One that passes on the header the
  client sent lets the client choose its own address, and gohort cannot tell. One that sends
  no header makes every client the proxy: on this machine that is `127.0.0.1`, so with
  `127.0.0.1` in `admin_allowed_ips` every visitor passes it. A listed proxy that sends none
  is logged once, as a warning.
  The machine itself is a trusted zone for addresses: anything running on it can name any
  client address in `X-Forwarded-For`. It still has to sign in like anyone else; an address
  only decides the logs, the per-address lockout and `admin_allowed_ips`, and the per-account
  lockout still applies.
- Failed sign-ins are counted three ways (`max_login_attempts`, default 5): an account from
  one address at the limit, so one person's mistakes lock only them, from there; an address
  over every account and an account over every address at four times it. A browser or
  address the account has signed in from before passes the two wide counts, so a guess at
  an account does not lock its owner out. All of it is kept in memory and starts over at a
  restart.
- A new password needs at least 8 characters and one that is not a letter, digit or
  space. Both are settings on the admin System page: the length can be raised, never set
  under 8, and the special character can be switched off. The rule is checked wherever a
  password is set (sign-up, a reset link, the account page, an admin, `gohort --setup`);
  a password set before it keeps working until it is next changed. Passwords are stored
  with bcrypt.
- Multi-user means real accounts with per-user isolation, not a shared password. Create
  accounts rather than sharing one.
- With a local model, prompts and tool output never leave the host. Wiring a hosted provider is a deliberate choice, and the per-agent privacy
  controls exist so it can be made per agent rather than globally.

## What is and is not a vulnerability

**In scope**, anything that crosses a boundary the design claims to hold:

- A model, tool, or script reaching a credential, tool, or user's data it was not granted.
- Escaping confinement on a host that reports `Confined: true`.
- A capability grant that widens along a dispatch or peer chain instead of narrowing.
- Authentication or session handling that lets one user act as another, or a non-admin reach
  an admin surface.
- A secured credential's secret becoming readable by tool code.

**Out of scope**, real behavior, but working as designed:

- Prompt injection that makes an agent *say* something wrong or unhelpful. Models can be
  talked into nonsense; that is why nothing downstream trusts their output. Injection that
  crosses a capability boundary **is** in scope.
- An admin authoring a tool that does something dangerous on their own deployment.
- Running unconfined on a host with no sandbox backend, when that state is reported
  correctly and the operator opted in with `GOHORT_ALLOW_UNSANDBOXED`. A sandbox that
  silently reports `Confined: true` while not confining is in scope, and so is an
  unconfined run on a host that opted into nothing.
- Resource exhaustion from a schedule or agent the operator configured themselves.
- Findings from a scanner with no working exploit against a supported configuration.
