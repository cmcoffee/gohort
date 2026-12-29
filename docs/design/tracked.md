# Tracked: exact entries an agent keeps for itself

## The problem

A scheduled agent kept the posts it had already answered in its task notes,
so it would not answer one twice. Notes are read whole on every run and capped
at 1,500 characters, so the list grew past the cap: in 13 of its last 20 runs
the notes write was refused. A list of handled ids is not running state. It is
a ledger, and a ledger wants a key.

## The three layers

| Layer | Read how | In the prompt | Size |
|---|---|---|---|
| Notes | whole, every run | yes | 1,500 characters |
| Memory and knowledge | searched by meaning | the hits | large |
| Tracked | exact lookup by key | one line saying how many | 2,000 entries |

Notes keep the playbook: what each key means, when to check, when to set.
Tracked keeps the ledger. The framework never writes an entry: how the last
run went, the failures that keep coming back and the actions already taken
come from the run record as before. An entry is only what the agent, or the
owner, decided to keep.

## Scope

Picked for the agent, so it never chooses between two ledgers:

- A scheduled run that carries its task's notes gets the task's entries, at
  the notes' own namespace (`task:<surface>:<owner>:<id>`) in the store beside
  the task records. The `track` tool is mounted beside its `update_notes`.
  They are deleted with the task, kept when it parks, and a link group's
  members share one set, as they share one note.
- Any other run gets the agent's own entries, `agent:<id>` in its memory store
  (the person's copy for an app run on someone else's behalf). The tool waits
  behind `load_tool` on the web turn.
- A sub-agent called during a fire gets neither, as it gets neither set of
  notes, so one agent's errand never writes another's ledger.

## The tool

`track`, with four actions:

- `check`: one key or many, each answered with its value or "not tracked".
- `set`: entries (or one key and value). Setting a key again replaces it.
- `remove`: keys.
- `list`: newest first, optionally by key prefix, 50 at a time.

A key is one line, up to 200 characters, exact (ids are case-sensitive). A
value is up to 500 characters: a few words about the key, not a document.

## The cap

2,000 entries a scope. A write that would pass it drops the oldest set first,
never an entry being written, and its result says how many it dropped. A batch
with one refused entry writes none of them.

## Storage

kvlite, one table per scope: `core_tracked/<namespace>`. Each row is the key's
value, when it was set, who set it (the owner, or the agent), and the
conversation of the run that set it. A new table: nothing existing changes, so
there is no migration.

## The prompt

A scheduled run carries one line under its notes: how many entries it holds
against the cap, and that they are looked up with `track`. An agent's own
entries add no line: its notes are retired, and a count that changed with every
write would rewrite the cached part of its prompt each time.

## The owner's side

A Tracked section beside the notes on the scheduled task, and on the agent:
each entry's key, value, when it was set and by whom; search; edit, delete,
add by hand, clear all.
