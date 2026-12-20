# Keeping the prompt's start the same from turn to turn

Status: proposal, for agreement before any code. Two new stored fields, both
optional; no migration.

## Why

Prompt caching saves money only where a request starts exactly as an earlier
one did. Claude bills a cache read at a tenth of normal input and a cache write
at 1.25x (5-minute cache) or 2x (1-hour cache). A request reads from the cache
only up to the first byte that differs from an earlier request, and only at a
point where an earlier request put a cache breakpoint. Everything after that is
written again.

gohort puts three breakpoints on a Claude request: after the tools, after the
system prompt, and on the newest message. Within one turn this works: each
round reads everything the round before it sent (the lead's log lines show
reads growing 39k, 42k, 43k with writes of 1-3k). The losses are between
turns. The Mac instance reports about 3 tokens read for every 1 written.

## What changes between turns today

### 1. The history the model gets is rebuilt, not replayed

This costs the most, and it is not in the system prompt.

- When a turn runs, the agent loop stamps the person's message with
  `[Current date & time: ...]` and adds the turn's hints (triggered skills,
  agent and skill trigger hints, recall hints) to it. Each tool round goes
  out as its own assistant message with the model's own call ids, and the
  loop adds notes of its own between rounds (pacing, check-ins, notes that
  arrive mid-turn).
- orchestrate saves none of that. It saves the person's message as typed
  (`runner_http.go:617`) and a display record of the reply and its tool
  calls, and discards the history the loop returns (`runner.go:2154`).
- The next turn rebuilds the earlier turns from what was saved
  (`toLLMMessages`): the person's message without the stamp or hints, and the
  turn's tool work as one assistant message holding every call under made-up
  `hist-N-M` ids, then one message holding every result, then the reply.

So the conversation as sent on turn N stops matching what turn N-1 sent at the
first byte of turn N-1's own message. A read can only land at a point where an
earlier request put a breakpoint, and the earlier breakpoints all sat at or
after that message. **The first call of every turn reads only the tools and the
system prompt, and writes the whole conversation again.** The amount written
grows with every turn: in a session whose turns each add about 15k tokens of
tool results, the sixth turn re-writes about 75k before it starts its own work.
Over six turns that is about 225k tokens written that a matching replay would
have read.

The core loop was written expecting the stamped message to come back
("the stamp freezes here and rides into the returned history"); orchestrate
never hands it back.

The same mismatch affects the local model: vLLM keeps one restart point for a
hybrid model, at the end of the previous request, and today that point is
never a prefix of the next turn. I expect the fix to help there too, but that
has not been measured; step 0 below measures both.

### 2. The system prompt carries context that changes

The system prompt is built fresh each turn, in this order (`runner.go`
`assemblePrompt`, `memory.go` `prependAgentContext`):

| Block | Changes when |
|---|---|
| Deployment and style rules, guardrails, the agent's Rules | an admin or the owner edits them |
| Saved facts ("Lessons learned", "Saved notes") | the agent stores or forgets a fact |
| Working notes | the agent calls `update_notes`, often several times a session |
| Round-shape preamble, persona, machine step | the agent is edited, or the step changes |
| Recent standing activity (cortex) | a channel message or monitor report arrives, or one ages out |
| Available agents | the person's agents change |
| Known topics | a memory is saved under a new topic |
| Capability, catalog and lazy-tool blocks | the agent or its catalog changes |

Facts and working notes sit near the top (about bytes 1.7k-10k of a 45k
prompt). The new-conversation lines in the live log show what moved:
`SYSTEM PROMPT CHANGED at byte 9360 of 44290: was "Engagement window is..."`.
A change there re-writes the system prompt after it (most of it) and, as the
messages follow the system prompt, the whole conversation as well.

Fixing this alone saves little while issue 1 stands, since issue 1 already
re-writes the conversation every turn. Fixed together, a turn that changes the
working notes costs one short message instead of the prompt and the
conversation.

### Already done

- 0.9.1196: calls made once (pipeline steps, judges, checks) no longer pay to
  cache a prompt nothing reads back.
- 0.9.1203: the prefix watch no longer reports a tool's own side call as the
  loop's prompt changing.

## Proposal

### Step 0: measure first (no stored change)

Extend the prefix watch: at the first call of each turn, compare the messages
with the last call of the session's previous turn, and log the first message
where they differ and how many bytes follow it. A turn that differs is logged
at the normal level, once per turn; one that matches is logged at debug level.
The watch runs for every model, so this instance's log shows it as well as the
Mac's. One day of use would show how much of each turn is re-written, by
session, before anything else changes. The same line then shows whether steps
1 and 2 worked.

Built in 0.9.1204 (`core/prompt_prefix_watch.go`). A conversation is told
apart by its session, its caller and its tools, so an agent sent on its own
task in the same session is not read as a turn of it.

### Step 1: replay each turn as it was sent

Keep what the model saw and send it back unchanged.

- **Stored:** `ChatMessage.Sent []Message` (omitempty) on the reply. It holds
  the turn as the model last saw it, from the person's message (stamped, with
  its hints) through the last round, taken from the history `RunAgentLoop`
  already returns.
- **Read:** `toLLMMessages` uses `Sent` for the person's message and the reply
  that carries it, in place of rebuilding them. A reply without `Sent` (every
  turn before this change, a turn that crashed, a turn from a path that does
  not record it yet) is rebuilt as today.
- **Display is unchanged.** The thread still shows `Content` and `ToolCalls`;
  `Sent` is only ever the model's copy.

What it costs and where it stops:

- Storage: a turn's tool results are stored twice (once for display, once as
  sent). Results the loop keeps are already capped, and persistent threads are
  already trimmed in storage, so both copies are bounded.
- Images are not kept in `Sent` (they are not kept today either). A turn with
  an uploaded image re-writes from that message once.
- In-turn compaction (the loop eliding old tool results near the window) and a
  channel thread's fold both change history on purpose. They re-write once,
  as now, and the replay carries the compacted form from then on.
- The dispatch history builder (`agent_dispatch.go`) rebuilds history the same
  way. It would get the same treatment as a second piece of work.

Built in 0.9.1208 (`replayHistory` and `sentTurn` in
`apps/orchestrate/runner_plan_parse.go`), on both history builders at once:
the first evening of step 0's log showed every re-write on a channel thread,
which builds its history on the dispatch path. A turn is the person's message
and the replies and mid-turn notes after it; its reply's `Sent` replays only
when its first message holds the stored message's words, so a thread trimmed
or folded under a turn rebuilds it rather than replaying it in the wrong
place. On a channel thread this replays earlier turns' tool rounds, which
that path never did before (it sent each message's words only); `Sent` is
not shown to the page (`json:"-"`). Turns before 0.9.1208 have no `Sent` and
rebuild as before, so the saving starts from the first turn after the update.

The 5-minute cache on the conversation still runs out when the person takes
longer than five minutes to reply. Whether interactive chats should keep the
conversation for an hour (fix 3 of the earlier plan) can be decided from step
0's numbers once step 1 is in.

### Step 2: freeze the system prompt's changing context per conversation

Build the system prompt with the changing blocks (facts, working notes,
standing activity, available agents, known topics) as they were when the
conversation started. Report a later change as a short note on the person's
newest message, which step 1 then keeps in place.

- **Stored:** `ChatSession.Standing map[string]string` (omitempty): each
  changing block's text as last given to the model in this conversation.
- **First turn** (or a session without `Standing`): build the prompt as
  today, in the same order and positions, and store the blocks. New
  conversations therefore look exactly as they do now. That matters because
  of the 0.8.287 lesson recorded in `memory.go`: moving facts out of the
  system prompt made the local model's new conversations slower.
- **Later turns:** build the system prompt from `Standing`. For each block
  whose live text differs, add it to the person's message in full, saying
  that it replaces the earlier version in the instructions, and update
  `Standing`. Full blocks, not differences: saved facts are numbered and
  forgotten by number, so a partial list would leave the numbers ambiguous.
- **When the start moves anyway** (the agent or its catalog is edited, a
  channel thread folds), rebuild from live text and store it again, since the
  conversation is being re-written at that point regardless.

The note goes on the person's message, not in a `role: "system"` message in
the conversation. Claude 5.5 models accept system messages there, but Sonnet 5
does not, and Qwen requires the system message first. One form that works
everywhere keeps it to one path. A native system message for the models that
take it can be added later if salience calls for it.

Salience: the blocks stay where they are at the start of each conversation.
A change arrives next to the newest message, which models weigh heavily, and
it says plainly that it replaces the earlier text.

Built in 0.9.1209 (`standingContext` in `apps/orchestrate/memory.go`), on
the web turn and on continuing threads (channels, dispatches); a one-off
dispatch, an agent run, a scheduled fire and an app's own complete prompt keep
nothing and build live as before. Where it differs from the above:

- `Standing` holds each block as the system prompt carries it, and is not
  updated by a change. What the conversation was last given of a block is
  read from its history instead: the newest change note for it, which step 1
  keeps verbatim. So a change is noted once, a block changed back after a
  note is noted again (or the note would stand), and a note that fell out of
  the history window is given again. Each note ends with its own end line, so
  one block cut back to the start of its last note is not taken for it.
- Not built: rebuilding from live text when the start moves anyway (a fold,
  or the window trimming the front). On a continuing thread the prompt is
  built before the thread's window is known. Nothing goes wrong without it;
  a long thread carries the blocks it started with, and the current text in
  a note near the end.
- The prefix watch now compares the system prompt turn to turn as well
  ("this turn's system prompt differs from the last turn's at byte"), which
  step 0 did not, so the effect shows in the log.

### The window trimming the start of a long thread (0.9.1210)

Found in step 0's first evening, not in the plan above: on a thread past its
tail budget (a channel thread, or a web chat that outgrew its window), each
turn cut the oldest message or two from the model's view and folded them into
the rolling summary. The summary and the first message then changed every
turn, and the cache read nothing of the conversation ("differs from the last
turn's at message 1"). A fold the budget sets off now folds down to
`tune_persistent_tail_refill_pct` of the budget (default 60): the next turns
fit without a cut, and the start holds until the thread fills again. No
stored change: the fold cursor is what holds the cut. 100 folds only what
overflowed, as before.

### Not proposed

- **Moving the changing blocks to the end of the system prompt**, with a
  fourth breakpoint between the fixed and changing parts. It would help a new
  conversation read more of the agent's last one, but it moves Rules-adjacent
  context away from the top for every model, and the 1-hour cache rarely
  spans two conversations of the same agent. Worth revisiting only if step 0
  shows new conversations starting within the hour.
- **Sending only differences** for a changed block (see the numbering issue
  above).

## Order and checks

1. Step 0 ships alone. Read a day of the Mac's log.
2. Step 1, with a test that runs two turns through the runner with the fake
   LLM and checks the second turn's request starts byte for byte with the
   first turn's last request.
3. Step 2, with a test that an `update_notes` call between turns leaves the
   second turn's system prompt unchanged and puts the new notes on its user
   message, and that a new conversation still gets the live blocks in the
   system prompt.
4. After each, compare the `[cache]` lines on the Mac: the first call of a
   turn should read the conversation, not only the tools and system prompt.
