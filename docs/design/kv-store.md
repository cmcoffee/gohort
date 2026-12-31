# Key-Value Store: exact entries an agent keeps for itself, in lists

First built as Tracked (0.9.1319, the tool `track`); renamed the Ledger in
0.9.1324, when it gained lists, and the Key-Value Store (the tool `kv_store`)
in 0.9.1396. Its stored tables keep the first name.

## The problem

A scheduled agent kept the posts it had already answered in its task notes,
so it would not answer one twice. Notes are read whole on every run and capped
at 1,500 characters, so the list grew past the cap: in 13 of its last 20 runs
the notes write was refused. A list of handled ids is not running state. It
wants to be looked up by key.

## The three layers

| Layer | Read how | In the prompt | Size |
|---|---|---|---|
| Notes | whole, every run | yes | 1,500 characters |
| Memory and knowledge | searched by meaning | the hits | large |
| Key-value store | exact lookup by key, in a named list | one line naming the lists | 20 lists of 2,000 |

Notes keep the playbook: what each list means, when to check, when to set.
The key-value store keeps the entries. The framework never writes an entry: how the
last run went, the failures that keep coming back and the actions already
taken come from the run record as before. An entry is only what the agent, or
the owner, decided to keep.

## Scope

One key-value store per agent: `agent:<id>` in its memory store (the person's copy for
an app run on someone else's behalf). Every run of the agent uses it, so the
agent never chooses between two:

- A scheduled run that carries its task's notes gets the `kv_store` tool beside
  its `update_notes`, bound to its agent's key-value store. Two tasks of one agent see
  what each other kept: two tasks answering on one account cannot both reply
  to the same comment. Each entry a run sets records its task (`From`); it is
  not part of the key, so an entry one task set counts for the others.
- Any other run gets the same key-value store, the tool waiting behind `load_tool` on
  the web turn.
- A sub-agent called during a fire gets none, as it gets no notes, so one
  agent's errand never writes another's key-value store.

An agent's Key-Value Store switch (Agent edit, Memory; `disable_kv_store`,
added in 0.9.1330 as `disable_ledger`)
turns it off: no `kv_store` tool in its chats or on its tasks, no key-value store line
under a task's notes, and no notes refusal pointing at it. The entries are
kept, Open key-value store still shows them, and switching it back on brings them back.

Deleting a task leaves its entries with the agent, where its other tasks
still read them. A task that needs entries of its own uses a list of its own.

Until 0.9.1328 each task kept a key-value store of its own, at its notes' namespace
(`task:<surface>:<owner>:<id>`) in the store beside the task records, deleted
with the task. Two Moltbook tasks of one agent each answered callouts and
could not see each other's replies. The first time a task's key-value store is reached
under 0.9.1328 (its next run, its View, `schedule get`), what it kept moves
into its agent's, list by list, keeping when each entry was set and stamped
with the task; a key the agent's key-value store set later stays. The task's own lists
are then emptied. A list the agent has no room for (20 lists already) stays
where it was and the move logs it.

## Lists

Every entry is in a named list, one per kind of entry: `replied`, `skip`,
`muted`. There is no unnamed list: naming one is choosing what kind of entry
it is, and an unnamed bucket fills with everything, which is how notes came to
hold a key-value store. A call that reads or writes without a list is refused, and the
refusal names the lists there are, so the agent picks one rather than coining
a near-duplicate.

A name is a word or two: lowercase letters, digits, `-` and `_`, up to 40
characters, case folded. A scope keeps at most 20 lists; a 21st is refused,
naming the 20.

Entries set before lists existed are in the list `unsorted`, which is the
scope's first table, so nothing was moved.

## The tool

`kv_store`, with four actions:

- `check`: a list and one key or many, each answered with its value or "not
  in it".
- `set`: a list and entries (or one key and value), with an optional
  `expires` for all of them or one per entry. Setting a key again replaces it.
- `remove`: a list and keys.
- `list`: with a list, its entries newest first, optionally by key prefix, 50
  at a time; without one, the lists and their sizes.

A key is one line, up to 200 characters, exact (ids are case-sensitive). A
value is up to 500 characters: a few words about the key, not a document.

## Expiry

An entry may carry an expiry: a span (`90m`, `6h`, `3d`, `2w`) or a date
(`2027-01-05`, which ends with that day, or with a time). Dates are read and
shown in the person's zone. The reader is the one `remember` uses for a
pinned note (`notes.Expiry`, 0.9.1325), so a date ends at the same moment in
both. After it the entry reads as not there, and it
is removed when next met (a check, a listing, or a full list making room) or
by the nightly memory pass, which sweeps every key-value store (0.9.1326): an agent's
in its person's store, a task's beside the task records. Until one of those,
it is still counted in the prompt's line and the editor. One
set without `expires` keeps no expiry, so setting a key again without one
makes it permanent. The case it is for: an id to skip for a week, then try
again.

## The caps

2,000 entries a list. A write that would pass it drops that list's expired
entries first, then its oldest set, never an entry being written, and its
result says how many it dropped. Another list is never touched. A batch with
one refused entry writes none of them.

## Storage

kvlite, one table per list. The first list, `unsorted`, is
`core_tracked/<namespace>`; another list `x` is
`core_tracked/<namespace>\x1ex` (a control character, so no namespace or list
name can contain it). Each row is the key's value, when it was set, when it
expires, who set it (the owner, or the agent), and the conversation of the run
that set it. Expiry and the list tables are new; existing rows read as they
did, so there is no migration.

## The prompt

A scheduled run carries one line under its notes: how many entries its
agent's key-value store holds in which lists, and that they are looked up, not read.
The list names ride the prompt so a run reuses a list rather than starting
another. An ordinary run of the agent adds no line: its notes are retired,
and a count that changed with every write would rewrite the cached part of
its prompt each time. `introspect` reports the lists the key-value store holds, by
name and size.

## The owner's side

"Open key-value store", in an agent's Memory pane, opens one dialog on the
agent's key-value store. A scheduled task's View once had the same button,
opening its agent's; it was removed (0.9.1416) because the whole store, shown
on one task, read as that task's own. The dialog is a list picker (`ui.SelectView`) with New list
and Clear list beside it, and under it the chosen list's entries: key, value,
when set, expiry and by whom (you, or the agent and in which task),
searched and scrolled inside the dialog, with
Edit and Delete on each and New entry above them. New list makes a list with
its first entry, and the picker moves to it.

## The notes refusal

A write to a task's notes refused over the limit, whose largest section (or
the section being written) is a list of items by id, says that list belongs in
the key-value store, in a list named for what it holds. Such a section write is refused
rather than condensing the rest of the notes around it.

A section named for a list the agent's key-value store already keeps is refused at
any size (0.9.1329): `ENGAGED` beside the list `engaged`, the names matched
apart from case, with a space or `-` read as `_`. Under 8 items the shape
check above never fires, and a run that had just set its reply in `engaged`
then wrote a 359-character `ENGAGED` section to its notes, following an
instruction written before the key-value store. The refusal names the list and says
to follow such an instruction with the key-value store instead. A section already
there may stay as it was, shrink or be removed; only a write that starts or
grows one is refused. The owner, writing in the notes panel, is not held to
it.
