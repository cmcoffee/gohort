# Log triage: reading more than fits

Status: 2026-12-07. Part 1 built (`workspace` actions `patterns` and `timeline`,
`tools/files/log_shape.go`), not yet committed. Part 2 held until Part 1 has been
tried on real logs. Part 3 (evidence) built 2026-12-07, owner's decisions:
named `evidence`, from files and from tool results, and replies are flagged.

## The problem

An agent investigating logs reads them in its own context. A few large files
reach the top of the window, and most of what they hold does not matter to the
question. What happens today is clean-up after the fact: old tool results are
trimmed, old history is folded into summaries, and only what the agent wrote
down with `note` is carried across word for word. Anything it did not note in
time is summarised away. The bulk was in the window before any of that ran.

Servitor does not have this problem because its lead never holds raw output.
A probe reads in its own context, with a budget, and hands back findings. The
lead decides what to look at and what it means.

The aim here is the same split for any agent, with logs as the first case:
throw most of the text away before it reaches the agent, and say in a sentence
what was looked at and ruled out, so the agent knows the ground was covered
without carrying it.

Two parts. The first is useful on its own and needs no model.

## Part 1: read a log the way a person skims one (built)

Someone good at this does not read a log top to bottom. They look at its shape,
find what is unusual and when it started, and read closely only around that.
Most of that skim needs no model, so the tool does it, and the model's
judgement goes into what the unusual parts mean. (Owner, 2026-12-07: "the
question is how do we make it parse log files intelligently".)

### `workspace(action="patterns", path, match?, top?)`

One file's shape, in four steps:

1. **Each line's parts.** Its time (ISO 8601, Apache, syslog, a bare time of
   day, epoch seconds or milliseconds), its level (the word, `level=`, glog's
   letter, a lower-case level in brackets as nginx writes `[error]` and syslog
   `<warning>`, an access line's HTTP status with 5xx as an error, or failure
   words such as panic and out of memory when the log has no levels) and its
   message. A line that carries on the one before, such as a
   stack trace, is grouped with it rather than counted on its own, and the
   first line of the trace that says something (the exception, not a frame)
   is shown with it.
2. **Kinds of line.** What varies between occurrences is masked: times,
   numbers with their units, IPv4 and IPv6 addresses, UUIDs, hex, ids that mix
   letters and digits, and the id part of a name such as `worker-3` or
   `user-3dfcef`. The words stay, and so does an HTTP status (a 502 is not the
   kind of line a 200 is); an access line's referrer and user agent are masked,
   since which browser asked says nothing about what broke. An id that drew
   only digits is the same kind as one that drew letters. Millions of lines come
   down to a few thousand kinds, usually far fewer.
3. **Where each kind appears.** Counted across twenty equal slices of the file.
4. **Ranked by how unusual.** Each kind goes in the first section that fits:
   errors and failures; started partway through (absent from the first 20%);
   bursts (one slice at 4 times its usual rate or more); stopped (steady, then
   gone before the last 20%); warnings; rare (3 times or fewer); and the
   background, the most frequent, last and shortest.

Each row: the count, the first line number (for `read_lines`), its time, its
level and the masked line. On a planted test log of 200,000 lines the page is
seven kinds of line and every planted fault lands in its section; on 2 million
lines (112 MB) it takes about 7 seconds and the page is 1.3 KB. A 48 MB access
log, whose lines carry no level, takes about 7 seconds: the level patterns run
only on a line that has one of their words, and the status is found by a scan,
not a regex (the two were 32 seconds between them).

### `workspace(action="timeline", paths, around, minutes?, match?)`

What several logs said around one moment, each line with its file and line
number, in two parts. In time order, the lines that say something happened:
errors and warnings, kinds rare around the window, kinds that start in it, and
kinds that stop in it (shown at their last line, where they stopped). A kind
seen often is shown twice and then counted. Then the background, one row per
kind with its count and span. Each judgement is made against what the files
said for four windows' worth either side, read but not shown: a ten-minute
window alone cannot tell an unusual line from a sparse one, and an error that
was already happening before the window says so. A start or a stop needs five
lines. Times are compared on what both sides say: a time of day against a time
of day when one file has no dates; the moment may be given without seconds.

**Tried on a built incident (2026-12-07).** Four logs from three machines,
600k lines and 99 MB, with a backup filling the database's disk, a crash loop,
pool timeouts, an in-memory retry queue, an OOM kill and red herrings. The
first version hid the outage in the access log (the status was masked, and an
access line had no level), split one kind into many by user agent and by ids
that drew only digits, and its timeline spent its 32 KB on the window's first
seconds of routine traffic. The changes above came from that; the timeline at
the crash is now 17 KB and reads as the incident. The generator and its answer
key live outside the tree.

Both are read-only and deterministic, store nothing, and cap their page at
32 KB like the other read actions. No migration.

## Part 2: a worker that reads for the agent (`examine`), held

Held until Part 1 has been tried on real logs: with a page like the one above,
the agent may not need a worker to keep the bulk out of its window. Built only
if agents still reach the top of the window, and against where they do.

The agent hands over files and a question. A worker reads them in its own
context and returns only what bears on the question.

```
examine(paths=["logs/app.log", "logs/db.log"],
        question="When did the restarts start, and what came right before them?")
```

**The worker.** Runs on the Worker tier, through the sub-agent runner the
session already has for pipeline tools (`runPipelineSubAgent`). Its tools are
the read-only workspace actions only: `patterns`, `grep`, `read_lines`, `stat`,
`head`, `tail`. No writes, no network, no other tools. A round budget (about
10). Its instructions: start from each file's patterns, follow what bears on
the question, quote what you rely on.

**What comes back.** A fixed shape, short by construction:

```
Found:
- logs/db.log:88,412 "FATAL: remaining connection slots are reserved" (07:40:51)
- logs/app.log:1,204,117 "disk quota exceeded on /var/lib/pgsql" (07:40:58)
- logs/app.log:1,206,902 "OOM killer invoked for pid 4411 (java)" (07:41:10); restarts follow every 6 to 8 minutes after this
Ruled out:
- No errors in either file before 07:40; connection resets are steady background from 03:12 onward.
Not checked:
- db.log after 07:50 (round budget).
```

"Ruled out" is the part that replaces reading everything: the unimportant bulk
becomes one sentence the agent can trust. "Not checked" keeps a budget running
out from reading as "nothing there".

**Quotes are checked.** Before the result goes back, each quote is compared
with the file at that line. One that does not match is marked as unverified
rather than passed on as fact. This is deterministic and cheap, and it is the
same discipline as Servitor checking identifiers against findings.

**Several at once.** One call per file or per question; independent calls in
the same round run together, so six files cost one round of the agent's time.
(To confirm: that the loop runs these concurrently.)

**Storage.** None new. The findings are the tool result. An agent with a plan
files them with `record_step_findings` as it does today, and an agent with
`note` notes them. Optional: the worker also writes its findings to a file in
the workspace, so they can be re-read after the result is trimmed. That is a
file, not a database record, so there is still no migration.

**Progress and cancel.** The call shows in the conversation while it runs, as
any tool call does. Because it can run for a minute, it reports which file and
round it is on, and it stops at its next round when the turn is cancelled.

## Gaps found while outlining

- The pipeline sub-agent's session does not carry the parent's workspace
  directory, so a worker started that way cannot see the agent's files. The
  worker needs the parent's workspace, read-only.
- Concurrency of independent tool calls in one round: check before promising it.

## Part 3: marking evidence instead of writing notes (built)

Owner, 2026-12-07: "instead of note mark as evidence type of thing".

Today an agent keeps what matters by retyping it with `note`: a sentence in its
own words that is never trimmed and is carried across folds. That works, but a
note is a paraphrase (it can drift from what the log said), it costs output to
write, and it carries no source.

Evidence would be kept by pointing rather than retyping: the agent names a file
and a line range (or a tool result and a range), and the framework copies those
lines word for word into a block that is never trimmed and is carried across
folds the way notes are, each piece with where it came from and the agent's one
line on why it matters. The pages above already give line numbers, so marking
is cheap: `evidence(path="logs/app.log", lines="140001-140004", why="the OOM
that starts the restarts")`. The result it came from can then be released.

Notes stay, for conclusions ("the restarts follow the OOM kills"); evidence is
for what the conclusion rests on. A reply can quote evidence exactly, and a
check can hold a reply to it, as Servitor checks identifiers against findings.

Riding the same path as notes (a tool call in the conversation, carried across
folds), it needs no stored shape of its own and no migration.

**As built.** `evidence(path, lines, why)` reads up to 40 lines of a workspace
file; `evidence(quote, why)` checks the passage, whitespace aside, against
what the agent's tools returned in this conversation and names the tool. Both
return one entry, `[evidence] <where> (why: ...)` and the lines. Once the
round is in, core moves the lines from the result into the call
(`keepEvidence`), so compaction leaves them alone and a fold carries them as
it does a note's text; across turns they are carried from the stored result.
Once a conversation has kept any evidence, a reply's quotes (inline code,
double-quoted runs, blockquotes, fenced lines) are held to everything the
agent kept or read, and any found nowhere are flagged to the person once a
turn as a notice (`evidence_unsupported`). A flag, not a correction: the reply
stands. The large-result reminder offers evidence beside note.

## Decisions for the owner

Parts 1 and 3 are decided and built.

Part 2 (held), if it is built:

1. Name of the worker tool: `examine`, `probe`, or `read_with_worker`.
2. Worker tier only, or the agent's own tier.
3. On by default for every agent that has `workspace`, or switched on per agent.
4. An unverified quote: marked and kept, or dropped.
