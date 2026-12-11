# gohort-desktop

Native desktop host for gohort, plus the local-capability tool bridge.

Shipped as **two apps** (one Go module, two `package main` build targets):

- **Gohort.app**: the viewer. A Wails window that reverse-proxies the
  gohort web UI (orchestrate / Agency / etc.). Dock icon, no special
  permissions, quittable. Knows nothing about tools or iMessage.
- **Gohort-Bridge.app**: the bridge. An always-on **menu-bar** daemon
  (`LSUIElement`, no dock icon) that owns every OS-level permission and
  capability: the WebSocket tool bridge to the gohort server, the local
  tool catalog (filesystem, contacts), an MCP host, and on macOS the
  iMessage relay. Its tray menu launches the viewer.

They are split because Wails and the system-tray library can't share a
process (`fyne.io/systray` claims the `NSApplication` delegate, which Wails needs). Two bundles with
distinct bundle IDs also avoid the single-instance / dock conflicts of one
bundle with two modes.

```
launchd / Run-key ── Gohort-Bridge.app (cmd/gohort-bridge; always on)
                       ├─ menu-bar icon (fyne.io/systray)
                       ├─ WS tool bridge → gohort  /api/desktop/ws   (X-API-Key)
                       ├─ local tools: filesystem_* , contacts_lookup / contacts_search
                       ├─ MCP host (configured stdio MCP servers → tools)
                       ├─ declared-command host (fixed commands → tools)
                       ├─ server-push install: server sends a capability (a
                       │   desktop_mcp / desktop_command connector, admin-approved
                       │   + user-consented) → new local tool, no reship
                       ├─ iMessage relay (macOS): chat.db → /bridges/api/hook,
                       │                          outbox poll → /bridges/api/poll
                       ├─ owns Full Disk Access, Contacts, folder consent
                       └─ "Open Gohort" → launches Gohort.app

user / tray opens ──── Gohort.app (Wails viewer; quittable, no perms)
                       ├─ reverse proxy + webview + gohort login
                       └─ reads server URL + API key from the shared sidecar
```

## Unified auth + config

- **One API key** authenticates both `/bridges/api/*` and the tool bridge
  `/api/desktop/ws` (server side: `core.RegisterAPIKeyValidator` + the
  bridge key's `Owner`). Set it once in the viewer.
- **Config is a lock-free JSON sidecar**: `core.BridgeConfig`
  (`server_url`, `api_key`, allowed read/write roots, ...) at
  `<app-support>/gohort-desktop/bridge-config.json` (0600). The viewer
  writes it; the bridge re-reads it live, so edits apply without a
  restart. The two processes share no kvlite lock.
- The viewer keeps its own `viewer.db` (cookies, window size) and falls
  back to the sidecar `server_url` when the daemon holds `settings.db`.

## Repository layout

```
gohort-desktop/
├── core/                 # config, settings, sidecar, fs read/write allowlists, log aliases
├── tools/filesystem/     # filesystem_* tools (read_file, list_dir, query suite, write_file)
├── macos/                # darwin-only capabilities (//go:build darwin)
│   ├── imsg/             # iMessage relay: chat.db watch + AppleScript send
│   └── contacts/         # AddressBook lookup → contacts_lookup core.Tool
├── mcp/                  # MCP host: stdio JSON-RPC client, adapts MCP tools → core.Tool; runtime Install/Remove + mcp.json persistence
├── command/              # declared-command host: fixed command → core.Tool (no shell); Install/Remove + commands.json persistence
├── wsbridge/             # WebSocket client to gohort (X-API-Key, Approver + Installer ifaces); announce, invoke, install frames
├── bridge/               # the daemon: systray, services, consent, per-OS install
├── cmd/gohort-bridge/    # bridge binary entry point (cgo + systray, NO Wails)
├── frontend/             # Wails viewer assets
├── proxy.go              # viewer reverse proxy + popup shims (logs, approval, settings)
├── notify*.go            # page notifications through the system's (macOS; others say unsupported)
├── menu.go               # viewer native menu
├── wails_app.go          # viewer App bindings
├── main.go               # viewer entry (runViewer)
├── Makefile              # build (viewer) / bridge / install-all
└── go.mod
```

## Build & install

```sh
make build          # Gohort.app           (wails build)
make bridge         # Gohort-Bridge.app    (go build cmd/gohort-bridge + LSUIElement bundle)
make install-all    # install both + register the bridge as a login item
```

The bridge needs cgo and is platform-specific (systray Cocoa on macOS).
The viewer builds for macOS and Windows (WebView2). The macOS-only
packages (`macos/imsg`, `macos/contacts`) are `//go:build darwin`, so the
Windows build leaves them out. Windows gets the tray, WS bridge and
filesystem tools, with an HKCU Run-key login item; macOS adds iMessage,
with launchd.

## First-run

1. Launch **Gohort.app** and enter the gohort server URL and the bridge
   API key on the configure/settings page (saved to the sidecar).
2. Install the bridge from the viewer's **Account → Install Gohort-Bridge...**
   (or `make bridge-install`). For iMessage, grant Gohort-Bridge **Full
   Disk Access** under System Settings → Privacy & Security.
3. The bridge connects, announces its tools, and starts the relay. It
   restarts at login and after a crash; a deliberate tray **Quit** stays
   quit.

## Notifications

The viewer's web view has no Notification API of its own, so the page
shim supplies one: Gohort asks macOS for permission once (the first time
you switch notifications on in gohort), each notification is a real macOS
notification, and clicking one brings Gohort to the front. It works while
Gohort.app is open, in the background included; with the viewer closed,
nothing is notified. Allow or stop them later under System Settings,
Notifications, Gohort. macOS can refuse to ask for an app that is not
signed (ad hoc is enough). On Windows the page still says notifications
are not supported.

## Tools

Local capabilities register in the shared `core.Tool` registry and are
announced to the server over the WS bridge, which dispatches them through
the agent's allowlist like any server-side tool. Filesystem reads and
writes need per-folder consent (read and write are separate, stronger
grants). A tool that returns a `data:image/...;base64,...` URI (e.g. MCP
image tools) reaches the LLM as a vision attachment automatically.

The registry has two tiers. **Native** tools (`filesystem_*`,
`contacts_*`) register at `init()` and are permanent. **Dynamic** tools
register at runtime via `core.ReplaceDynamicTools(source, tools)`, keyed
by source (an MCP server, a declared command), and are swapped or dropped
as a set. A native tool always wins a name clash. A change to the dynamic
set fires a change hook, and the WS bridge **re-announces** the catalog
without reconnecting.

**Server-push install.** The server can send an `install` frame (a
`desktop_mcp` or `desktop_command` connector, once admin-approved on the
server) carrying an MCP server spec or a declared-command spec. Applying
it takes the same user-consent prompt as a tool call
(`install_capability:*`), so the machine's owner authorizes any new local
code; a nil `Installer` turns server-push off. Accepted installs persist
to `mcp.json` / `commands.json` and survive a daemon restart; their tools
use the dynamic registry above. Removes apply directly. Declared commands
run via `exec` with no shell: `{placeholder}` tokens only fill argument
values, so there is no shell-injection surface.

## Menu (viewer, "Account")

| Item | Effect |
|---|---|
| Server & Bridge Settings... (⌘,) | Server URL + bridge config |
| Set Bridge API Key... | Update only the API key (sidecar) |
| Auto-approve tool calls | Toggle; off = each server-initiated tool prompts for approval |
| Install / Remove Gohort-Bridge | Install the bridge as a login item, or remove it |
| Show Logs (⌘⌥L) | In-app log viewer (in-process ring buffer) |
| Reload (⌘R) | Reload the current proxied page |
| Log Out (⌘⇧L) | Clear the local cookie jar + hit gohort `/logout` |

> Menu callbacks drive the webview via `runtime.WindowExecJS`: proxy-served
> pages lack the Wails JS runtime (`window.go` / `window.runtime`), so Go
> reaches the page by executing JS, not through bindings. Page-side config
> posts to Go-handled `/__desktop/*` endpoints.

## Security notes

- **Only Gohort-Bridge.app holds OS permissions** (Full Disk Access,
  Contacts, file access). The viewer needs none.
- **API-key auth**, loopback-scoped: the desktop proxy strips
  `X-Forwarded-For` so the gohort server never sees the request as
  loopback (which would bypass its auth).
- **Folder consent** is asked per folder on first use (see Tools) and
  remembered in the sidecar.
- Tools run with the bridge binary's privileges. The allowlists guard
  scope against the LLM; they are not a sandbox. The OS-level permissions
  are the perimeter.
