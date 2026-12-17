# Approval gates: design

Status: proposed, not built. Nothing here is decided until the owner agrees it.

## Problem

A tool that does something you cannot take back (deleting mail, closing
tickets, sending a batch) can ask first today. What it asks with is the
generic card: the tool's sentence, the call's arguments as key/value lines,
and Allow once / Allow for this session / Always allow / Deny.

That card has three weaknesses for this kind of tool:

1. **You judge ids, not things.** A call to delete messages `18c2f..`,
   `18c31..` shows the ids the model chose. What they are (sender, subject,
   date) is not on the card, so the yes is a yes to whatever they turn out
   to be.
2. **It is all or nothing.** Twelve messages, one of which should stay: the
   only answers are all twelve or none, and "none" sends the model off to
   try again.
3. **A yes can be made to stick.** "Always allow" and "Allow for this
   session" are on every card of a tool that permits them, and a grant
   clicked once answers every later call silently.

## The idea

A tool can carry its own **approval gate**: a card made for that tool, which
takes the place of the generic one. Builder writes it (or the owner does, by
hand); it is made only of pieces the UI already has.

Before the card is shown, the gate can make a **read-only lookup** of what
the call will touch. The card then shows:

- a **summary** line with the call's own values in it
  ("Delete 12 messages from Inbox"),
- the **items** the call names, each with the fields that matter (sender,
  subject, date), as a checklist, all ticked,
- optional **fields** for values the person may correct,
- **Allow** and **Deny**.

The person unticks what should be left alone, corrects a field if needed,
and clicks Allow. **The tool runs on exactly what was ticked and typed.**
The model does not get a second pass at the arguments; it is told the
outcome.

Separately, and usable with or without a gate, the permission choices
become four, and **Ask** means ask every time: no "Always allow", no
"Allow for this session", and no earlier grant counts (below).

## Rules a gate cannot break

These are what make it safe to let Builder write one.

1. **A gate only adds a person's decision, never removes it.** Every gate
   ends in the person's Allow or Deny. There is no gate shape that allows
   on its own, so writing one can never be a way around asking.
2. **It narrows, never widens.** The ticked items are always a subset of
   the items the call itself named. A lookup that returns more (a search
   that matches extra messages) cannot add them: anything the call did not
   name is dropped before the card is drawn. Fields replace only arguments
   the tool already declares.
3. **It fails closed to the default card.** If the lookup errors, times
   out, returns something the gate cannot read, or returns more than the
   item limit (100), the person gets the generic card with a line saying
   why the custom one is missing. It never fails toward running.
4. **The card cannot hide what runs.** Under the summary the card always
   says which tool and action will run, and the existing Code Review button
   shows the full call. A summary that says "archive" over an action that
   deletes is visible as such.
5. **The person's choices go to the tool directly.** The narrowed arguments
   are built server-side from the answer; they do not pass back through the
   model.
6. **Changing a gate is a change to the tool,** and asks like one (see
   Governance). An agent editing a gate is not trusted until a person
   approves the edit.

## Where it lives

**On the tool, as fields.** A gate for one tool has no meaning for any
other, so it is not its own record with an attach step (the
no-noun-that-cannot-stand-alone rule).

- A single tool: on `TempTool`.
- A toolbox: on the `TempToolAction` it guards, since in a mail toolbox
  only `delete` needs a gate and `list` and `read` must not ask at all.

**In the tool's Security section,** next to Ask first and Never unattended.
A gate holds whether or not the model agrees, so it is enforcement, not
behaviour (the behaviour-vs-enforcement rule): it does not go in the tool's
description or the agent's instructions.

**Stored as JSON bytes** (`Approval []byte`), as `TempTool.Pipeline`
already is. Tools are stored through gob; a JSON blob means a gate can grow
fields without ever deciding whether an old tool record still decodes. The
Go type for it lives beside the dispatcher in `tools/temptool`, not in
`core`, which is at its exported-symbol ceiling.

### Scope of the first version

Saved tools only: script tools, API tools and toolboxes (`TempTool`). The
built-in Go tools keep `ToolConfirmation`, which already has
`NeverRemember`. Remote MCP connector tools are a later step: their
arguments and replies are the remote server's, so a lookup there needs its
own thought.

## Stored shape

```json
{
  "approval": {
    "summary": "Delete {count} messages from {folder}",
    "allow_label": "Delete {count}",
    "lookup": {
      "action": "get_messages",
      "args": {"ids": "{message_ids}"}
    },
    "items": {
      "from": "lookup",
      "list": "messages",
      "id": "id",
      "show": ["from", "subject", "date"],
      "into": "message_ids"
    },
    "fields": [
      {"arg": "folder", "label": "From folder", "type": "select",
       "options_from": "lookup", "options_list": "folders"}
    ]
  }
}
```

Field by field:

| Field | What it says |
|---|---|
| `summary` | The card's first line. `{arg}` is the call's argument; `{count}` is the number of items currently ticked. Plain text only. |
| `allow_label` | Optional. The Allow button's words, same placeholders. Default "Allow". The count updates as boxes are ticked, editing the button's text node in place (WebKit drops clicks when a button's text node is swapped). |
| `lookup.action` | Another action **of the same toolbox** that only reads (`temptool.ActionWrites` is false: GET/HEAD/OPTIONS, or marked Reads). Refused at save otherwise. A single tool has no lookup; its gate shows items from an argument (below). |
| `lookup.args` | The lookup's arguments, templated from the call's own. |
| `items.from` | `lookup` (rows from the lookup's reply) or `arg` (the call's own list argument, shown as is; for a tool with no read action). |
| `items.list` | Where the rows are in the lookup's reply: a dotted path to a JSON array. |
| `items.id` | The field of each row that identifies it. Rows whose id the call did not name are dropped (rule 2). |
| `items.show` | The row fields shown on the card, in order. At most 4. |
| `items.into` | The call's list argument the ticked ids go back into. Must be a declared array parameter. |
| `fields[]` | Inputs on the card. `arg` must be a declared parameter; the input starts with the model's value. Types: text, select, checkbox, number, the FormPanel field types. `options_from: lookup` fills a select from the reply. |

A gate on an action turns asking on for that action: a gate that never
shows is not a gate.

## The four permission choices

Today every permission row (an agent's In chat and Unattended rows for a
tool, the fleet rows, a tool's own "confirm in chat") offers Always allow /
Ask first / Never, plus a Remove button that forgets the decision. "Ask
first" does not mean every time: its card still offers "Allow for this
session" and "Always allow", and one click there stops the asking.

They become four, the same words on every row:

| Choice | Stored | Means |
|---|---|---|
| **Unset** | no value (what Remove produced) | No decision here; the next level decides: agent row, fleet row, the tool's own setting, the tool's built-in default. When that ends in a question, the card offers Allow once, Allow for this session, Always allow, Deny, as today. |
| **Always allow** | `allow` | Runs without asking. |
| **Ask** | `ask` | Asks on every call. The card offers Allow once (or the gate's Allow) and Deny, nothing else. |
| **Never** | `block` | Does not run. |

Shown in that order: Unset first, since it is not a step on the
free-to-never scale the other three make.

**Ask, in detail:**

- grants already saved for the tool (`findToolGrant`, `compoundGrant`)
  and session allows are not consulted; the tool's page lists them as
  "not used while this tool is set to Ask", so nothing silently revives
  them if it is changed back;
- on a run with nobody watching, a standing unattended approval
  (`autonomousGate.auto`) does not answer it either: each call is queued
  on its own (below).

**Always allow from a card** (only offered under Unset) sets the row to
Always allow, so the decision shows on the Access page rather than living
as a grant nobody sees. A shell tool's per-command grants ("Always allow go
build...") stay grants: a row cannot say "these commands only".

**A tool's own setting** gets the same four. `ConfirmInChat` keeps its
field and becomes the tool's Ask, which now means every time, for every
agent. Setting a delete-mail tool to Ask is how it is never remembered.

**No data migration, one behaviour change:** rows already stored as `ask`,
and tools with `ConfirmInChat`, become ask-every-time. A grant someone
clicked under one of them stops counting, and that tool starts asking
again. That is what Ask now means (owner decision, 2026-12-16).

Moving a row toward Never is a tightening and takes effect when saved.
Moving it toward Always allow, or from Ask to Unset, loosens: it asks the
person (or, for a shared tool, goes through the admin's release review
like any loosening change). An agent or Builder can tighten, never loosen
by itself.

This also closes a gap in today's `NeverRemember`: it hides the buttons,
but a grant clicked before it was set still answers.

## In a conversation

1. The model calls `mail(action="delete", message_ids=[...12], folder="Inbox")`.
2. The loop's Confirm hook sees the action has a gate and does not draw the
   generic card for it (no double asking). The dispatcher takes over.
3. The dispatcher runs the lookup (a read, through the same credential and
   audit as any call), builds the rows, drops rows the call did not name,
   and checks the limit.
4. The card is sent: the existing `confirm` card kind, with an optional
   `form` (the checklist and fields, in the FormPanel field schema). The
   answer endpoint (`api/confirm`) accepts `values` beside `value`. This is
   generic in `core/ui`: "a confirm card may carry a form", nothing about
   mail or tools.
5. On Allow, the dispatcher rebuilds the arguments: `message_ids` = the
   ticked ids that the call named, fields replaced by the person's values.
   It runs the action once with those.
6. The model's result says what ran and what was left out:
   "Ran on 11 of 12. The person left out 1 (id 18c31..). Do not retry the
   ones left out unless asked." The ids left out are named so the model
   does not read the gap as a failure.

If the card times out it is kept like any other card (approval_resume.go)
and the turn ends waiting. The kept record stores the **person's answer**
with the pass, so the woken turn's repeat of the original call runs the
narrowed version, not the original.

## With nobody watching

A scheduled run, a machine step, or a dispatch calls a gated (or
ask-every-time) action:

- The call is not run. It is queued through `queueApproval`, the one queue,
  with its arguments, as one entry per call, never "allow this tool on
  future runs".
- Opening the entry on the Requests tab draws the same gate card. The
  lookup is run **then**, not at queue time, so the card shows what the
  items are now (a message already deleted since is shown as gone and
  unticked).
- Allow runs that one call with the person's choices, as the agent, through
  the same dispatch the tool's Test uses, and records the outcome in the
  agent's cortex so its next run knows.
- A tool marked Never unattended keeps refusing as it does today; a gate
  does not turn that into a queue.

## Trying a gate

Builder (and the hand editor) can **preview** a gate with sample arguments:
the lookup runs (it is a read), the card is drawn in the Builder chat or a
dialog, and Allow is disabled. The person sees exactly what they will be
shown before the gate is saved.

A gate whose lookup fails in preview cannot be saved without the owner
saying so, since it would fall back to the default card on every call.

## Authoring

- **Builder**: `tool_def` create/update takes `approval` (on a tool or on
  one action) and the tool's permission choice, plus a `preview_approval` action. The
  parameter descriptions stay one line each (the authoring catalog is at
  its 92,000-byte budget); the detail goes in a skill Builder reads when it
  is writing a gate.
- **By hand**: the tool's Security section shows "Approval: Default card /
  Custom card". Custom opens a FormPanel: summary, lookup action (a select
  of the toolbox's read actions), where the rows are, the id, which fields
  to show (a checklist from a sample lookup), the argument they go into,
  and fields. The assistant is offered first; the form is always there.

## Governance

- A gate, or a change to one, is a change to the tool and asks like any
  change (the change-approval rule): once per session, queued when nobody
  is watching.
- For a shared tool, adopters run the admin-approved release, and the gate
  is part of the release. A release diff that removes a gate, or moves the tool off
  Ask, is listed in the admin's change review as a loosening
  (`apps/admin/tool_change_review.go`), next to "no longer asks for a
  confirmation in chat".
- Like `ConfirmInChat`, the gate and the tool's Ask are carried from the
  approved copy over an edit that has not been approved yet
  (`temp_tool_persist.go`), so an edit cannot drop them before review.

## Open questions

1. **Who approves a new gate on your own tool:** you (proposed, since a
   gate can only add a person's check), or an admin as for publishing?
2. **Item limit:** 100 rows, then the default card. Or page the checklist?
3. **Fields:** are free-text fields in the first version, or only selects
   and checkboxes (smaller to review, less to get wrong)?
4. **Remote MCP tools:** later, or not at all?

## Staging

1. The four choices: Unset on every row, Ask meaning every time, the card's
   Always allow setting the row, closing the grant gap. Useful on its own.
2. The confirm card's optional `form` and `values` in `core/ui` and the
   answer endpoint.
3. The gate on toolbox actions with a lookup, in conversation; preview.
4. Gates with `items.from: arg` on single tools.
5. Nobody watching: per-call queue entries that draw the gate card.
6. Builder authoring and the skill; the hand editor.
