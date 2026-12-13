# Folding the Bridges page into channels and Integrations (stage 1)

Status: built 0.9.1047-0.9.1051, then REVERTED in 0.9.1052 (2026-12-12):
the owner judged it fixed the wrong problem. Kept as a record of what was
tried; the Bridges page is back as it was.

Update 0.9.1055 (2026-12-12): stage 1 step 1 alone (the channel editor's Source and Chat, 0.9.1047) is BACK, at the owner's word: the friction was that a channel could not be configured from the agent side. The Bridges page stays as it is.

Stage 1 of simplifying how an outside
messaging system reaches an agent. Stage 2 (collapsing `rest_messaging`,
`messaging_bridge` and `rest_poll` into connector + channel + webhook) is
`integration-model.md` "What moves where", needs a migration, and goes on
a branch. This note is stage 1 only.

## The problem

Connecting one outside system to one agent takes three or four pages
today, and two of them edit the same record:

- **Admin > Connectors** (a server-side connector, when the service needs one)
- **Extensions > Integrations** (a linked service, a Teams bot, a webhook)
- **the agent's channel** on the chat rail: name, direction, who it
  answers, gatekeeper, name tag
- **Bridges > Conversations**: the chat itself, its link to a channel
  (which sets the channel's Service and Address), and auto-reply

The Bridges picker lists only channels with no Service yet
(`apps/bridges/connect.go:193`), so a person must make an empty channel on
the rail first, then go to Bridges to fill it. "Bridge" also names three
different things on screen: the message transport, a polling watch, and in
code any connector.

## The shape after stage 1

Two places, each with one job:

1. **Extensions > Integrations: connect a system once.** Every transport
   a person sets up is a row there, as linked services, Teams bots and
   webhooks already are.
2. **The agent's channel: what this agent answers, and how.** The channel
   editor picks the source and the chat as well as everything it holds
   today.

The Bridges page goes away. `apps/bridges` stays as the package that does
the work (inbound endpoints, de-duplication, loop guard, wake budget,
gatekeeper hand-off, outbox, the relay contract), reached through the seams
it already registers. orchestrate still does not import it.

## Where each Bridges section goes

| Bridges section today | Goes to | Notes |
|---|---|---|
| PANIC: disable all bridges | Admin > Oversight > Messaging, "Stop all messaging" beside the switch | Already admin-only in effect: the config is the deployment's (`web.go:243`). |
| Master switch: on/off, your name, your handle, outbound name tag | Admin > Oversight, a "Messaging" section right after Channel Wake Rules (the tab that holds it) | Same endpoint, `/bridges/api/config`; only the page it is drawn on changes. |
| Message bridges (relay devices and server-side keys: status, last check-in, routes, Revoke, relay log) | Extensions > Integrations, new kind **Message relay** | One row per key with its status badge; Revoke and Log as row actions. |
| Connector keys (mint a key for a server-side connector) | the same kind's **Add** | Add > Message relay mints a key and shows it once, as the key manager does now. |
| Conversations: add a chat, link it to a channel, auto-reply, rename, participants, messages, remove | split, see below | |
| Polling bridges | the agent page's monitor list, where they already appear as watch monitors | Its two extra actions, "Deliver to a channel" and "Detach", move onto those rows (shown only for a bridge monitor, `isBridgeMonitor`). The Admin > Extensions copy stays as the admin's cross-user view. |
| MCP Server status | Account, under API keys (personal access), which is where an MCP client's key is made | It is not a bridge; the section already says so. |

### Conversations, split by job

- **Linking a chat to an agent** becomes the channel editor's **Chat**
  field (below). The Bridges-side "Link to an agent" picker and the "Clear
  channel binding" button go away.
- **Auto-reply** is the channel editor's **Wake on message** switch,
  which writes the same `AutoReply` field the conversations list toggled.
- **The chats themselves** (rename, participants, aliases, remove, the
  message log) become a **Chats** action on each Message relay and Linked
  service row in Integrations: a dialog listing that source's chats, each
  showing which channel answers it, or "not answered".

## The channel editor, field by field

Today it has: Name, Description, Direction, Agent, Answers, Answered
handles, Gatekeeper rules, Name tag override. The service and address are
attached elsewhere.

After stage 1, in this order:

| Field | What it is | Stored in |
|---|---|---|
| Name | unchanged | `Channel.Name` |
| Description | unchanged | `Channel.Description` |
| **Source** (new on the form) | a picker of your messaging integrations: each relay service, linked service, Teams bot and webhook that feeds a channel; "None yet" until set | `Channel.Service`, as today |
| **Chat** (new on the form) | "Every chat on this source", or one chat: picked from the people who have messaged you on it, or typed as a number or handle | `Channel.Address`, written through the same bridges seam `connect-channel` uses now |
| Wake on message | already on the form: on, the agent answers; off, messages are recorded and nobody answers. The Bridges auto-reply toggle wrote the same field | `Channel.AutoReply` |
| Direction | unchanged | `Channel.Direction` |
| Agent | unchanged | `Channel.AgentID` |
| Answers, Answered handles | unchanged | `Channel.Senders`, `AllowedHandles` |
| Gatekeeper rules | unchanged | `Channel.Gatekeeper` |
| Name tag override | unchanged | `Channel.TagOverride`, `TagDisabled` |

A channel is still created with no source and works as an interface only
(an empty Service is inert, `core/messaging/channel.go:60`). Picking a
source in the editor replaces the trip to Bridges.

## What is not changing

- **No stored shape changes, so no migration.** Channel, Convo, BridgeKey,
  serviceLink, the webhook secrets, polling monitors: every record keeps
  its table and fields. Only the pages that edit them move.
- The transport code paths: all five inbound doors still end in
  `ingestInbound`, and the reply paths are untouched.
- The `bridge` tool and `rest_poll` both stay (stage 2 merges them).
- Who may do what: the Source and Chat fields are offered only to someone
  with the Bridges grant today. The grant keeps its name in Admin for
  now, and its description says it covers messaging sources.

## Wording

"Bridge" leaves the screens a person sees:

- **Message relay** for what Message bridges listed;
- **channel** for the binding;
- **monitor** for what Polling bridges listed (they are monitors).

The `bridge` tool keeps its name in stage 1, since agents and recorded
instructions use it. Renaming it is stage 2.

## Steps

Each step ships on its own and leaves nothing half-moved:

1. Channel editor: add Source and Chat. The Bridges page keeps working
   beside it, and its Link button links through the same code. (0.9.1047)
2. Integrations: add the Message relay kind (rows, Add mints a key shown
   once through core/ui's ui_show_once, Revoke, Log) and the Chats action
   on relay and linked-service rows. Teams bots keep the conversations view
   they already have. (0.9.1048)
3. Admin > Oversight: the Messaging section (master switch, Stop all
   messaging, identity fields), off the Bridges page. Account: an "MCP
   endpoint" section after API keys. A ToggleGroup now reloads when its
   source is invalidated, so the switch follows the stop button. (0.9.1049)
4. Agent page monitor list: Deliver to a channel (a picker of the
   person's channels) and Detach on bridge monitors, through the
   bridge tool's own setBridgeChannel. (0.9.1050)
5. Retire the Bridges page and its hub tab. Old `/bridges/` links land on
   Extensions > Integrations. Hand-written help that says "on the Bridges
   page" (`apps/bridges/integrations.go:69` and others) is reworded in the
   same commit. The app keeps its dashboard card, which opens Integrations,
   because WebHidden would also take its grant out of the admin's app
   pickers (decision 2). (0.9.1051)

## Decisions

1. **Chats for a whole-service channel.** A channel bound to "every chat
   on this source" answers chats nobody listed. The Chats dialog shows
   them under that channel, since they are being answered.
2. **The Bridges grant** stays the switch for messaging sources in stage 1.
   Removing a grant changes who can do what and is its own decision.
