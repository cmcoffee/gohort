# Record conversations: Builder in the window, one conversation per record

Status: design, 2026-12-05; open questions decided 2026-12-06. Phase 1 merged in 0.9.902;
phase 2 (the record's page) shipped in 0.9.904; phase 5 (Builder chat to the page) built on
main for machines and pipelines.

## Why it exists

Gohort's big goal for making things: **talking to an agent about what you want is the
preferred way, and it never blocks anyone.** It should be conceptually simple through the
assistant, and a power user can always build exactly what they want by hand, through an
interface that is itself straightforward. The assistant should be easy to reach everywhere,
including for one section of a record.

What exists today does not add up to that:

- **Three unrelated assistants.** Builder in Agents (full authoring tools, sessions kept);
  the create and edit windows for machines and pipelines (`definition_assist.go`: a drafter
  with no tools, the draft held in the page); the form ✨ (`core/assist`: stateless, history
  sent from the browser each turn, gone when the page closes).
- **The page windows hit a ceiling.** A machine that needs a tool that does not exist, or a step
  worth trying against the real system, is past what the drafter can do. The only way on is to
  start again in Builder.
- **Nothing is kept.** Browse away from a create window and the conversation and draft are gone.
  Come back to a machine Builder made in chat and its page knows nothing of that conversation.
- **Help is whole-record only.** ✨ on a form looks at the whole form; there is no "help me with
  this step".

## Settled

1. **Three ways in, one place they end.** Ask Builder in Agents (simplest, any kind of thing);
   the assistant on the thing's page (already where it lives); by hand (knows exactly what they
   want). All three lead to the same record, and the two conversational ones to the same
   conversation.
2. **The page window is a Builder session.** Not a separate small assistant: a Builder session
   started small (a light set of tools), loading the rest of Builder's tools as the work needs them.
3. **The session lives in Agents.** It is a Builder session like any other, kept, listed, and
   opened from Agents. Browse away mid-way and the only way back is Agents (or the record's ✨,
   once the record exists), but nothing is lost.
4. **One conversation per record, about all of it.** ✨ on a record opens the same
   conversation every time, and it is an open discussion of the whole machine or pipeline: no
   part of it is put in focus (see Focus, removed).
5. **The person keeps the final say.** Changes to the record arrive as a proposal in a review
   pane; nothing is saved until Create or Apply. Anything Builder does beyond the record (making a
   tool it needs) asks for approval in the window, as it does in chat.
6. **The hand-built path is one click away, always,** including mid-conversation, and carries the
   draft so far.
7. **Secrets never enter a conversation.** A session can name a credential, never hold its value.
   Credential forms keep their stateless form ✨ (`core/assist`), where password fields travel
   only as set or empty.

## What it is

### The record conversation

**It already exists, once.** Mapping a file-store command (`apps/filestore/mapping.go`) is a
Builder conversation about one record: the send goes to Builder with tools of its own added
(`PublicHandleSendWithAppTools`), the session is filed under the record through
`ChatSession.AppContext` (`filestore-map:<command>`), and the record's conversations are listed,
reopened, cancelled and answered through the same host calls (`PublicHandleSessionListOnly`,
`PublicHandleSessionOne`, `PublicHandleCancel`, `PublicHandleConfirm`). Record conversations are
that pattern, made the general one.

- **Filed by AppContext:** `record:<kind>:<id>`; a new record's conversation is filed
  `record:<kind>:new:<session>` until Create gives it an id, then re-filed under the id.
- **The record's conversation** is the latest Builder session filed under it
  (`sessionsAbout(..., only)` already narrows by context). No index table.
- **Kept in Agents for free.** Builder's list in Agents does not filter by context, so these
  sessions are listed with the rest, and a send from Agents (which names no context) continues
  the same session (`runner_http.go`: only a send naming a DIFFERENT context starts a new one).
  Continued from Agents it is full Builder with its own direct tools and approvals.
- **The draft is derived, not stored.** Every proposal is a `propose_record_change` call, and a
  session's tool calls are kept with their arguments (`PersistedToolCall.Args`). The draft is the
  latest proposal in the conversation; the window and Builder in Agents both read it from there.
  Nothing new to store, nothing to keep in step.
- **The section** rides on each send (with the record's id) and is shown on the window's head;
  it is per turn, not stored.

**Shared records:** sessions are per person, so each person who can edit a shared record has
their own conversation about it. Nobody reads another's.

### The window

The create and edit windows (and every section ✨) open a compact chat bound to Builder and to
the record's session:

- **Where it opens.** Creating: + New on the Extensions list opens the window as a dialog over
  the list, with no page of its own; Create lands in the new record's editor, and Start blank
  instead goes to the blank editor. An old link to the New page redirects to the list with the
  window opening. Editing: the record's page is the conversation (below).

- **No session list, no agent picker, no channels.** The conversation, the composer, and the
  review pane beside it (the draft as it would be saved, as today).
- **Approvals render in the window** with the same cards as chat: the SSE `confirm` event,
  `POST /api/confirm`, Allow once / for this session / always, and the parked card when nobody
  answers in time (`confirm.go`, `approval_resume.go`). Ask-first marks and change approval
  apply exactly as in chat: the window is never a way round a rule chat would apply.
- **Proposals** arrive as a block Builder emits through one tool,
  `propose_record_change {kind, id, section, definition, summary}`. The window shows it in the
  review pane, validated against the whole record (`Validate()` as Create does today), and Apply
  saves it with the same save path the page's own editor uses. Builder in ordinary chat keeps its
  direct tools; in a record conversation, changes to the record go through the proposal.
  A proposal is the whole record's content: for a machine, its name, description, start and
  steps, and the two settings that decide what kind of machine it is (`unattended`,
  `route_each_message`; left out, the stored value stays). Who it is shared with, its deny list
  and the agents it is attached to are not part of one.
- **Footer:** Close, the hand-built way in (Start blank instead / Create manually, carrying the
  draft), Open in Agents, and Create or Apply.

Generic parts go in `core/ui` with no knowledge of Builder or machines: a compact mode of the
agent chat (fixed agent, fixed session, no sidebar) and a "record proposal" block renderer with
Apply. What a proposal means, and how Apply saves it, is the orchestrate app's, through the
existing registries.

### The record's page

Decided 2026-12-06, replacing an earlier plan to dock the conversation beside the full editor.
A machine or a pipeline is many parts wired together, unlike a skill or an integration, which is
one form. Showing every part as a form beside the conversation puts the complexity back on the
screen, so the conversation is the way they are built, and the page shows only what a person
needs beside it.

- **Opening a machine or pipeline shows Builder's conversation about it,** the record's
  conversation, as the main column. Beside it: the **name and description**, editable in place
  with their own Save (unsaved edits stay in the browser, as any form's do); **Edit by hand**,
  Export and Duplicate; the **latest proposal's review** with Apply and Open in Agents; and the
  **picture**, where a step or stage clicked opens in the editor.
- **Below them, the sections that are not building it,** taken from the editor as they are:
  Try it or Run it, the last change's Undo, Assign to agents, and who may run it.
- **The full editor is one click away** (Edit by hand, `?hand=1`), and links back with Work on
  it with Builder. It keeps its ✨ dialog: the same conversation, for someone editing by hand.
- **Start blank lands in the editor,** being the hand-built way in. Create lands on the record's
  page.
- **With no model to answer,** the page is the editor, as before. Someone a record is shared
  with only to run gets the read-only page, unchanged.
- On a phone the two columns stack: the conversation, then the record.

Records that are a single form (skills, integrations) are the other shape:
`FormPanel.AssistBeside` (0.9.900, 0.9.901), the form on the left and its assistant on the right,
the assistant's fills landing in the fields and the form's own Save the only one. Their
assistant is the form helper (`core/assist`) until phase 6 moves them to a record conversation.

### Authorizations

A record conversation is Builder working for the person in front of it, with exactly the reach
Builder has in their own chat. The window adds no permission and removes no check.

- **Who can open it:** whoever can edit the record, by the same check the record's own editor
  saves with. Someone a record is shared with to use, not edit, gets no conversation on it.
- **The record change itself needs no approval card.** A proposal is inert; Create or Apply is the
  person saving, the same act as the editor's Save. Asking "Let Builder change the machine?" on
  top of the person's own click would be asking twice.
- **Anything else Builder changes asks, in the window:** a new tool, an agent, a credential, a
  skill. The change-approval card (once per item per conversation, `change_approval.go`) and the
  tool verify gate apply as in chat; publishing to other people still goes through the admin's
  publish gate.
- **Ask-first tools and outbound checks** raise the same confirm card (Allow once / for this
  conversation / always, deny). "Always" applies everywhere (decided).
- **Running to test.** Builder runs only what it created or changed in this conversation
  (`builder_run_scope.go`). In an edit conversation the record has not been changed yet, so
  Builder could not try it. Decided 2026-12-06: the record the conversation is filed under
  counts as being built:
  Builder may run that record, and only it, to test. Its steps keep their own tools and gates.
  A new record cannot run until Create; trying a draft before it exists is a later phase.
- **Nobody watching.** Close the window mid-turn and an unanswered card waits (5 minutes), then
  parks in the conversation and the turn ends (`approval_resume.go`). Answering it later, from
  Agents or from the record's ✨, resumes the work. A change approval with nobody watching goes to
  Requests with a bell. Nothing runs or changes unapproved.
- **Secrets.** The window has no secret field and no tool that takes one from the person. The one
  Builder tool that stores a secret (`store_credential_secret`) is for a key Builder received
  mid-flow, and already scrubs the value from the recorded call. A key the person has goes into
  the credential's own form. Light scope leaves the credential tools out; full has them as in
  chat.

### Focus, removed

Built in phase 3 (0.9.906, tightened in 0.9.907) and taken out the same day at the owner's
request. A box clicked in the record page's picture put that part in focus: a bar above the
conversation named it, and every message told Builder the person had it in view, so a request
that named no other part changed that part only. The owner found it got in the way: talking to
Builder about a machine or pipeline should be an open discussion of the whole thing. A box in the
picture opens the hand-built editor at that part, as it did before phase 3.

### Light and full

A message sent from a record's page or window reaches Builder **light**: Builder's full persona
and model, the record, and a small tool set sent in full. The rest of Builder's catalogue is not
taken away, only held back: listed one line each under "More tools (load before use)" and
loadable with `load_tool`, the same index a small model's window already uses
(`catalog_window_fit.go`). That keeps a simple "check this page every 30 seconds" cheap and quick:
a record turn sends a handful of schemas instead of Builder's whole catalogue.

The light set (`recordLightTools`, plus every turn's `catalogKeepAlways`):

- the change itself: the host's proposal tool, `propose_machine` or `propose_pipeline`;
- the record's own kind's tool, `machine` or `pipeline`, for get, validate, run and repair (it
  refuses to save from a record conversation and points at the proposal); the other kind's
  waits behind `load_tool` with the rest;
- reaching the person and pacing the turn: `ask_user`, `ask_user_form`, `send_status`,
  `keep_going`, `stay_silent`;
- getting more: `load_tool`, `find_tools`;
- reading a long result: `read_output`, `release_output`;
- `agents`, since a step hands its work to one.

Also kept: a tool the message names, and any tool Builder has already used in this conversation,
so one loaded to try a step is still there on the next message.

There is **no Bring in more** button and no stored scope. When the job outgrows the light set (a
step to try against the real system, a fetch, a tool that does not exist yet) Builder loads what
it needs in the same turn. Nothing is stored, so there is nothing to migrate and nothing for the
person to choose. Ask-first marks, change approval and caps apply exactly as before: `load_tool`
only shows a tool the agent already has.

Opened from Agents, a record conversation is always full: the light set applies only to messages
sent from the record's page or window (`recordSend`).

### Builder chat to the page

When Builder, in an ordinary chat, creates or changes a machine or pipeline, the session is
filed under that record (its AppContext set, only while it has none, so a chat that touched two
records stays filed under the first). The record's page then opens that conversation, picking up
where the chat left off. The chat itself is unchanged and stays in Builder's list in Agents.

Only a person's own chat with Builder is filed: a Builder run another agent sent, a turn with
nobody sending it, another agent's chat, and a chat already filed under something are left where
they are. A record an app owns is not filed under, since its page is the app's. Skills and tools
follow with phase 6.

### The hand-built path

The window's footer always has the hand-built way in. Mid-conversation it carries the draft:
a new record opens in its editor with the draft filled in, unsaved, and the conversation stays in
Agents. With no worker or Builder model set up, the page opens on the hand-built path directly,
as today.

## What changes, and what does not

- **No migration and no new stored shape.** Filing uses the existing `AppContext`; the draft is
  read from the conversation's own tool calls. Nothing existing is rewritten.
- `core/assist` stays for plain forms (credentials, MCP servers, settings). Form ✨ on a record
  Builder authors (skills, tools, tasks) moves to the record conversation in a later phase.
- `definition_assist.go`'s create and edit windows are replaced by the record conversation in
  phase 1, and the drafter behind them is gone; its design guidance is in the machine and pipeline
  tools' help (DESIGNING ONE), the one place Builder reads it, so the page and chat cannot
  disagree.

## Phases

1. **Machines and pipelines, whole record.** Filing by AppContext, the compact chat in the
   create and edit windows, `propose_record_change` and the review pane, approvals in the window,
   Open in Agents, the hand-built way in carrying the draft. The create window opens over the
   Extensions list.
2. **The record's page.** Opening a machine or pipeline is the conversation, beside its name,
   description, the latest proposal and the picture; the full editor is Edit by hand.
3. ~~**Sections.** Section ✨ on machine and pipeline editors; focus on every turn.~~ Built as
   a focus picked from the picture, then removed (see Focus, removed).
4. **Light and full.** Built as held-back tools: a record send gets the light set and the rest
   behind `load_tool`; no button, no stored scope (see Light and full).
5. **Builder chat to the page.** When Builder, in an ordinary chat, creates or changes a record,
   the session is filed under it (AppContext back-filled), so the record's ✨ finds it.
6. **More kinds.** Skills, tools (+ New tool), scheduled tasks and monitors.

Each phase on its own branch, merged when checked live.

## Decided 2026-12-06

1. **The compact chat** is a mode of the existing agent chat panel (`AgentLoopPanel`), which
   already renders confirms, tool calls and streaming. A spike proves it mounts in a dialog
   without its sidebar before the rest of phase 1 is built on it.
2. **Builder's model throughout,** light and full alike.
3. **Builder's full persona on every turn,** light or full. Light differs only in its tool set.
   One Builder, one set of rules. The cache is no longer shared with Builder chat, since a
   different tool set changes the prefix; the owner accepted that for a fixed part about half the
   size on every round. Within one record conversation the prefix is reused round to round,
   except the round after Builder loads a tool.
4. **"Always" chosen in a window applies everywhere,** as in chat. One rule.
5. **Several conversations about one record:** the record opens the latest. No list of others.
6. **The Monitor and cost caps** show a record conversation as a Builder session, with the
   record named.
7. **Creating opens over the list.** + New machine and + New pipeline open the window as a
   dialog on Extensions; Create lands in the editor. The New pages are gone.
8. **The record's page is the conversation,** with only the name and description as fields
   beside it; the parts are built in the conversation or by hand in the editor (see The
   record's page). This replaces docking the conversation beside the full editor.
9. **Unsaved edits to the name and description stay in the browser,** saved with their own
   Save, never stored with the draft.
10. **No focus.** A record's conversation is about the whole record. Phase 3's focus was built
    and removed (see Focus, removed); a box in the picture opens the editor at that part.
