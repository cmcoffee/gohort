# A project's checks: from one command to a QA pipeline

Status: agreed 2026-12-30 (decisions at the end). Phase 1 built and merged in 0.9.1402; phase 2 built in 0.9.1404; phase 3 dropped (decision 4).

## Where Anvil is now

A project has one check (`Project.CheckCommand`, `CheckManual`), a build and
its tests run in the sandbox with a package cache per project and downloads
through the relay (apps/anvil/check.go). After the agent's edits it runs
before the turn may end (`finishCheck`), and a failure sends the reply back
with what failed, within the loop's correction budget. The agent can also run
it as it goes (the check tool).

Separately, a project carries operator actions (apps/anvil/actions.go): host
commands an operator wrote, shown as buttons, one gated on another so a
restart cannot fire on a red build. The model never writes one; it may invoke
one only when the action opts in.

So there is one gate, and it is one command. Anything more (vet, a linter,
mutants on the changed lines, a review, a deploy to a test instance) has to be
packed into that command, fail as one opaque blob, and run at the one moment
the check runs.

## What changes

The check becomes the project's **checks**: an ordered list of stages, each
run only if the ones before it passed, each reported on its own. The list is
data on the project, like its actions, so a project gets its QA without a
release. "Checks" and not a new noun: a project already has a check, and this
is more of them.

### A stage

| Field | Meaning |
|---|---|
| `name` | What the card shows ("Build", "Tests", "Mutants on changed lines") |
| `kind` | `command`, `action` or `review` (below) |
| `command` | For `command`: run in the sandbox, as the check is today |
| `action_id` | For `action`: one of the project's operator actions, by id |
| `rules` | For `review`: what the reviewer holds the change to |
| `when` | The first moment it gates (below), or `request`; empty takes the kind's default |
| `timeout_sec` | Its own limit; the check's limit when unset |

Three kinds, each an existing trust level, nothing new:

- **command**: the check as it is now. Sandboxed, project's cache, relay
  downloads. Anyone who may edit the project may add one, as anyone who may
  edit it may set the check today.
- **action**: runs an operator action on the host (a full test run that needs
  the real toolchain, a deploy to a QA instance). Refers to an action by id
  and never carries a command of its own, so only what an operator wrote runs
  on the host, under the same rule that decides who may run actions
  (`actionsAllowed`). An action stage never runs after a red stage: the gate
  invariant actions already keep. A detached action has no exit status, so it
  cannot be a stage.

  On the assistant's behalf (the end of its turn, its check tool, its own
  commit) an action stage runs only when the action lets the assistant run it
  ("Assistant may run it"), the rule actions already keep. So an action stage
  at `turn` must name such an action (refused when saved otherwise); the
  check tool leaves the others out and says so; and the assistant's commit,
  when one waits on such a stage, is refused as the person's to make.
- **review**: a model reads the change (the diff against the last commit, or
  since the turn began at turn end) against `rules` and gives a verdict with
  findings, in the `decide.Verdict` shape the other judges use. Findings name
  the file and line, so a failing review reads like a failing test.

  As built (0.9.1404, `apps/anvil/review.go`): at the end of a turn, and from
  the check tool during one, a review reads the edit journal's entries since
  the turn began, each file's first pre-image against the disk now. That
  needs no snapshot and writes nothing into the repository; what the journal
  could not record (a command changing more files than it records, a binary)
  is not in it. Before a commit or a push it reads `git diff` against the last
  commit plus the untracked files git does not ignore: what that commit
  holds. Commits already made are not reviewed again at a push, which cannot
  know what the remote lacks without fetching. A stage's `model` is the
  worker (default, the `anvil.review` judge key, routable like other checks)
  or the lead, which is refused for a Private conversation, a project in
  Private mode or Anvil set to Force Private, and is sent no secret-shaped
  line. Past 60,000 characters there is no review, never a pass. A stage that
  cannot say is "not reviewed" (`checkrun.Unreviewed`) where nothing waits,
  and red before a commit or a push.

### When stages run

| Moment | What a red stage does |
|---|---|
| `turn` | After the agent's edits, before the turn may end. The reply goes back with the failing stage's output, as `finishCheck` does now. |
| `commit` | Before a commit, the assistant's or the button's. The commit is refused, naming the stage. A person may skip the checks (decision 5). |
| `publish` | Before a push. The push is refused, naming the stage. A person may skip the checks (decision 5). |
| `request` | Only when asked: a "Run checks" button, or the agent's check tool. |

Moments are cumulative: a stage gates the moment it names and every one after
it, so a commit also waits on the turn's stages (the tree may have changed
since the turn ended) and a push waits on everything. `when` is therefore one
value, the first moment, not a list. A project puts its fast stages on `turn`
and the slow ones (mutants, a review, a deploy) on `commit` or `publish`, so a
turn does not wait on a five-minute mutant run.

The check tool runs the stages that gate `turn` and those at `request` (a
slow stage a project leaves to the assistant's judgement, as `CheckManual`
does today); with `all` it runs every stage. A "Run checks" button runs every
stage.

### What a person sees

One card per run, the check's card grown a row per stage: a moving indicator
on the stage running, `stage 3 of 5 - 41s`, each stage's state and the tail of
its output, and a Stop that ends the run at the stage running (the stage's
context is cancelled; a stage past it does not start). A run started by a
commit or a publish outlives the request that started it
(`context.WithoutCancel`), and a page arriving mid-run rejoins it. The last
run's outcome is kept for the project, so a page arriving afterwards says how
it went, which stage failed and why.

The agent sees the same: the failing stage's name, its command or rules, and
its output.

As built: a conversation's runs draw the card; every run, from a turn, a
button, a commit or a push, goes through one registry per project
(apps/anvil/checks_live.go), one run at a time (a second waits), which Run
checks in the Run menu (the shared `uiRunButton`) and the Commit and Publish
forms (`FormPanel.ProgressSource` and `CancelTo`) read for progress, Stop and
the outcome, kept an hour in memory. A run a button starts has no turn, so
no relay: a command downloads only what the project's cache already holds.

## Stored shape, and no migration

`Project` gains one optional field, `Checks []checkrun.Stage`
(`json:"checks,omitempty"`): the stages AFTER the check.

No migration. `CheckCommand` and `CheckManual` stay and keep their meaning,
and the check stays stage one: a `command` stage named "Check" that gates
`turn` (or runs only on `request` when `CheckManual`). A project with no
`Checks` behaves exactly as today, prompt and card included. The editor shows
"More checks" under the check, and a binary from before this reads the check
as it always did and ignores the list. Keeping stage one in its own fields
rather than copying it into the list leaves one place that says what it is.

## Where the code lives

The stage types and the loop that runs them (in order, stop at red, report
each, honour Stop) are `core/checkrun`, a small subpackage that names no app,
as `core/appcheck` does: it speaks stages and results, and its caller hands it
how to run each kind (the sandbox, an action, a judge). Anvil is the first
caller. An app Builder made has checks of its own (`core/appcheck`), and an
app project in Anvil could run them as one more stage kind later; that is not
in the first cut.

Not a flow: a flow is how a job with a typed output gets done (a file
converted, a page rendered). A stage is a pass or fail gate on a change.

## Phases

1. `Checks` with `command` and `action` stages; the `turn`, `commit`,
   `publish` and `request` moments; the card with progress, Stop and the kept
   outcome. The existing check reads as stage one.
2. `review` stages.
3. An app project's own app checks as a stage kind. Dropped (decision 4).

## Decided (owner, 2026-12-30)

1. **A review that gives no verdict** (model unreachable, blank answer) is a
   red stage at `commit` and `publish`: the assistant's commit or push is
   refused with "could not review" and why. The person gets "Commit anyway"
   (and "Publish anyway"), which goes ahead and records that the review was
   skipped, so an outage of the reviewing model holds up the assistant and
   not the person. At `turn` a missing verdict does not send the reply back,
   since there is nothing for the agent to fix: the card shows "not
   reviewed".
2. **Who may add an `action` stage**: the people who may run actions
   (`actionsAllowed`). A stage runs only an action they could already press;
   a second rule for the same power would gain nothing.
3. **Default moments, by kind**: a `command` stage defaults to `turn`, as the
   check does; an `action` or `review` stage defaults to `commit`, since they
   are slow or act on the host. Either is changed per stage.
4. **Phase 3 is dropped** (2026-12-31; held from 2026-12-30). An app checks
   stage would run the same checks.json on the same files the install runs
   again minutes later, the page checks (the slow part) twice per change.
   What it would add, finding a break before the person presses Install, is
   had without a second run: the assistant runs app_checks once when its work
   is complete, and with Install on save the install at the turn's end is
   that run.

5. **A red check holds up the assistant, never the person** (2026-12-31,
   at the merge). A project's existing check is stage one and gates the end
   of a turn, so with cumulative moments it also gates every commit and
   push, the person's buttons included, which a project had not done
   before. The Commit and Publish dialogs therefore have "Skip the checks"
   whenever the moment has any: the commit or push goes ahead without
   running them, the log says who, and a commit made says "Checks
   skipped." in its message. The assistant's commit has no such way past.
   Decision 1's "Commit anyway" for a review is this same switch.

Phase 1 went on a branch, since it adds a stored field (`Project.Checks`),
and merged in 0.9.1402 with decision 5.
