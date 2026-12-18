# Approval checklist: see what you approve, and approve part of it

Status: steps 1 and 2 built (0.9.1151, 0.9.1152); step 3 not built. Rewritten 2026-12-17 from the earlier "approval
gates" design (a card each tool could define, written by Builder) to a
smaller shape: one owner setting on a toolbox action, and nothing new for
Builder to learn. Agreed by the owner 2026-12-17 (see Decided).

## What already shipped

Step 1 of the earlier design: every permission row offers the same four
choices, Default / Always allow / Ask / Never, and **Ask means ask on every
call** (0.9.1120 to 0.9.1137). A grant clicked once no longer answers later
calls of a tool set to Ask. That closed the worst gap: a yes that sticks.

## The problem left

A tool that cannot be undone (deleting mail, closing tickets) asks with the
generic card: the tool's sentence, the call's arguments as lines, Allow and
Deny. On a batch call that card has two weaknesses:

1. **You judge ids, not things.** "Delete `18c2f..`, `18c31..`" shows what
   the model chose to send. What those are (sender, subject, date) is not on
   the card, so the yes is a yes to whatever they turn out to be.
2. **It is all or nothing.** Twelve messages, one of which should stay: the
   only answers are all twelve or none, and none sends the model off to try
   again.

## The idea

On a toolbox action set to Ask, the owner can name one of the toolbox's
**read** actions that shows what the call touches. Before the card is
drawn, gohort calls that read action for the items the call names, and the
ordinary card gains a **checklist** of them, all ticked. The person unticks
what should stay and presses Allow. **The action runs once, on exactly what
is still ticked.** The model does not get a second pass at the arguments; it
is told what ran and what was kept.

That is the whole feature: a checklist on the card that exists, filled by a
read the toolbox already has.

## Setting it up

By hand, in the toolbox's Security section, on the action's row (only an
action that writes, `temptool.ActionWrites`, and only while it is set to
Ask). Two selects, both filled from the toolbox itself, nothing typed:

| Setting | Choices | Example |
|---|---|---|
| **Show before asking** | the toolbox's actions that only read (`ActionWrites` false: GET/HEAD/OPTIONS, or marked Reads) | `get_messages` |
| **Items are in** | the action's own array parameters | `message_ids` |

Both set turns the checklist on; either blank turns it off. Setting it is a
tightening (it only adds what the person sees) and takes effect when saved;
removing it is a loosening, and for a shared tool goes through the
administrator's release review like any loosening.

**Builder does not know it exists.** It adds no parameter to `tool_def`, no
skill and no words to the authoring catalog (near its byte budget). Builder
builds toolboxes exactly as now. Like Ask itself, the setting is carried from
the approved copy over an edit that has not been approved
(`temp_tool_persist.go`, as `ConfirmInChat` is), and a Builder update that
does not mention it keeps it (the update round-trip must carry the two
fields; it has dropped fields before).

## In a conversation

1. The model calls `mail(action="delete", message_ids=[12 ids])`.
2. The action is set to Ask and has a checklist, so gohort calls the read
   action first, through the same credential, sandbox and audit as any call,
   with no question (it only reads):
   - if the read action has an array parameter of the same name, or exactly
     one array parameter, the call's ids go in it;
   - otherwise it is called with no arguments (a `list`) and its rows are
     filtered by id.
3. The rows: the reply itself if it is a JSON array, else the one array at
   its top level (or one level down). Each row is matched to a named id by
   the row field whose values match the call's ids. **Rows for ids the call
   did not name are dropped**; ids with no row are shown as "not found",
   unticked.
4. The card is the existing confirm card, with a checklist above Allow and
   Deny: one line per item, showing up to four short fields of the row in
   the reply's order (the id field left out, long values clipped). No
   configuration of columns.
5. On Allow, gohort rebuilds the arguments server-side: `message_ids` =
   the ticked ids, each one the call named. Every other argument is the
   model's, unchanged. The action runs once.
6. The model's result says what ran and what was kept: "Ran on 11 of 12.
   The person kept 1 (id 18c31..); do not retry it unless asked." The kept
   ids are named so the model does not read the gap as a failure.
7. Unticking everything is the same as Deny.

If the card times out it is kept like any other card (`approval_resume.go`)
and the turn ends waiting. The kept card is answered through a Review that
reads the list again, and the kept call is held to what stayed ticked, so the
woken turn's repeat of the call runs on that alone.

## With nobody watching

A schedule, monitor, machine step or dispatch calls the action:

- The call is not run. It is queued through `queueApproval`, the one queue,
  as one entry for that call with its arguments, never "allow this on future
  runs".
- Opening the entry on the Requests tab draws the same card. The read runs
  **then**, so the checklist shows what the items are now (a message deleted
  since shows as not found, unticked).
- Allow runs that one call on the selection, as the agent, and records the
  outcome in the agent's cortex so its next run knows.
- A tool marked Never unattended keeps refusing, as today.

## Rules it cannot break

1. **It only adds to a person's decision.** It exists only on an action set
   to Ask, so every call still ends in the person's Allow or Deny.
2. **It narrows, never widens.** The ids that run are a subset of the ids
   the call named. A read that returns more cannot add them.
3. **It fails closed to the card of today.** If the read errors, times out,
   is refused, returns something with no array of rows, matches no row to
   any id, or returns more than 100 rows, the person gets the ordinary card
   with one line saying why the checklist is missing. It never fails toward
   running.
4. **Nothing is hidden.** The card still names the tool and action, shows
   the call's other arguments, and Code Review still shows the full call.
5. **The selection goes to the tool directly**, built server-side from the
   answer, never back through the model.

## Where it lives

- Two fields on `TempToolAction` (strings, stored through gob like the rest:
  a record without them decodes as off; no migration).
- The checklist is generic in `core/ui`: "a confirm card may carry a list of
  items to tick, and its answer returns the ticked ones". Nothing in it knows
  mail or tools (the generalization rule). The answer endpoint (`api/confirm`)
  accepts the ticked ids beside the answer.
- The read, the matching and the rebuilt call live beside the toolbox
  dispatcher in `tools/temptool`, not in `core`, which is at its file and
  export ceilings.

Not in this version: single tools (no read action to call), remote MCP
tools (their arguments and replies are the remote server's), editable
fields, and custom wording on the card.

## Steps

1. `core/ui`: the confirm card's item checklist and the answer's ticked ids.
   **Built 0.9.1151**: `items` / `with_items` / `picked` on the confirm
   event (documented on `AgentLoopPanel`); in orchestrate,
   `toolConfirmRequest.items` puts the list on the card and `picked`
   receives what a yes kept, held to the listed ids by `keptItems`; a yes
   with nothing ticked is a no. Nothing sets `items` yet: step 2 does.
2. The toolbox: the two settings, the read before asking, matching, the
   rebuilt call and the result line, in conversation. The Security section's
   two selects. Carried over unapproved edits and Builder updates.
   **Built 0.9.1152**: `TempToolAction.CheckWith` / `CheckItems`;
   `tools/temptool/approval_checklist.go` (ValidateChecklist, ChecklistFor,
   NarrowCall); in orchestrate the Ask branch of `confirmFuncForAsks` calls
   `attachChecklist`, and a yes narrows the call's own argument map (the one
   `noteConfirming` was handed, which the loop then runs), so nothing is
   stashed to be matched later. The reply starts with the kept-out line
   (`withChecklistNote`). Settings in the tool's Security panel as "Before
   you approve" (`section=checks`), shown while the tool asks before every
   call (the fleet-wide mark or ConfirmInChat) or once set. Carried by
   `carryChecklists` in AdminPersistTempTool and version restore; taking it
   away is a widening in the admin release review. A card kept for later
   (timeout): **built 0.9.1154**, below.
3. Nobody watching: the per-call queue entry drawing the same card on the
   Requests tab.
   **Built 0.9.1153**: `autonomousGate.queueCall` queues an `approve_call`
   authorization (Brief = the tool as called, Text = the call's arguments as
   JSON) when a held unattended call is to a toolbox action with a checklist;
   identical calls are one request. The gate sees the arguments through the
   turn it runs in (`gate.watch`, wired on scheduled fires, both dispatch
   paths and, through `withUnattendedGate`, standing runs). The Requests tab
   row and the thread's pending card show Review (`assets/review_call.html`,
   `window.orchReviewHeldCall`), which GETs `/api/console/approvals/review`:
   the read runs then, and the list is drawn with `window.uiConfirmChecklist`
   (the live card's list, now reachable from an app's dialog). Allow posts
   `picked` to approve, which runs the call once as the agent
   (`runHeldCall`: its network setting, workspace and credential limits),
   narrowed by `NarrowCall`, and returns what came of it; the outcome, or a
   Deny, goes to the agent's cortex. An allow with no list (a page that drew
   none) keeps what the read finds now; a read that cannot be drawn runs the
   call as asked, as today's card does. A never-unattended mark or a
   credential denied since it was queued stops it at run time. Not covered:
   a machine step's gate has no turn keeping the arguments, so a held call
   there stays held as before.
4. A live card with a checklist that nobody answered in time.
   **Built 0.9.1154**: `keepForLater` marks the kept record `Review` when the
   card carried a list. The kept card then shows Review in place of Approve
   and opens the same dialog (`window.orchReviewKeptCard`), which reads
   through `/api/approvals/review` (the held call's read, as the agent) and
   answers through `/api/approvals/answer` with `picked`. An Allow holds the
   kept call to the call's own ids that stayed ticked (`narrowKeptCall`)
   before the pass is granted, and the wake tells the agent the call is
   narrower and to leave the rest alone. None of its own ids ticked is
   refused and the card stays open. An answer that carries no `picked`
   (not through the Review) is taken on the call as the card asked it.

## Decided (owner, 2026-12-17)

- The smaller shape above: an owner setting on a toolbox action, nothing new
  for Builder.
- More than 100 rows falls back to today's card; no paging.
- The two selects appear only on an action already set to Ask.
