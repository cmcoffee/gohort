# System One gets a model of its own

Status: built in 0.9.1223 (2026-12-20). Where the build differs from the
proposal below:

- A decision model answers a chat, with noise (about 8 tokens a second of
  gibberish), so "the chat gets no answer" could not find one. It is found by
  the one System One question it refuses: instructions beside the question
  (`decide.ReadsOwnPrompt`), which costs no inference.
- Nothing is stored for the unsupported setup. A decision model saved as the
  Offload model is found when it is loaded (`decide.SetAsideDecisionOnlyJudge`)
  and not installed; the card's In use row and System Status say why.
- The Services > System One pointer was not kept: the section moved.
- "A decision server" can be chosen before its address is typed, as the select
  saves first; it is unused, and Status says so, until the address is set.
- The map's subsection is "Check Map" (was "Offload Map").
- Decisions taken: peers lending a decision server later, on its own; the
  connector template kept but not pointed at; the map and check tests under
  System One.

## The question

> Should we just change this to a dedicated System One setup and forgo the
> decision offloading aside from System One?

What prompted it: a decision model (NVIDIA Nemotron 3.5 Decision 8B, which
reads a prompt and never writes) was set as the Offload model, because that is
where the Models page takes a second model. gohort then treated it as a chat
model: Test connection sent a chat, Re-check ran six chat probes that each
waited out their time, and full checks were offered to it. 0.9.1222 stops the
chat when the Offload card's Use is "System One only" and the server is vLLM.
That is a patch on a layout that put the wrong thing in reach; this design
removes it.

## What is there today

Two settings in two places, coupled by a third:

- **Models > Decision Offloading** (`apps/admin/page_llm.go`): the Offload
  model, a second chat model for gohort's own checks; a **Use** mode
  (`offload_mode` in `JudgeLLMTable`: both, System One only, Offload model
  only, off); the Offload Map and the Check Tests.
- **Services > System One** (`apps/admin/system_one.go`): what answers System
  One (`system_one_config` / `provider`): Off, the Offload model, the Worker,
  the Lead, or a connection that gives decisions (the vLLM System One
  connector template).
- To use a decision server you either set it as the Offload model and pick
  "Use the Offload model" with Use on System One only, or add a connector from
  a template under Services. Neither is where anyone would look for a model.

What the logs say about use: from 2026-12-14 to tonight no Offload model was
set. Every full check ran on the worker, which vLLM on llama answers in about
150 to 800 ms in the check tests. System One ran on the worker through its own
/v1/systemone. Full-check offloading has had no use here.

## Why not remove full-check offloading

It earns its place elsewhere, and removing it is not free:

- **A hosted worker.** Where the worker is a paid API, the Offload model takes
  checks off paid calls and keeps what they read on the deployment's own
  hardware. That is the case it was built for.
- **Peers.** An Inference grant can lend only the Offload model
  (`PeerModelTiers`), and a peer's System One reaches a lent tier's
  /v1/systemone through `HandlePeerSystemOne`.
- **Removal is a migration.** The Offload model's settings, the map's judge
  tier and the mode are stored; taking them out is code plus a cleanup on a
  branch.

So it stays, demoted: closed under Advanced, unset by default, and no longer
the way to System One.

## The design

### Models page

Sections in this order:

1. **Worker LLM**, **Lead LLM**: as now.
2. **System One** (new section, moved from Services):
   - **Answered by**: Off; the Worker model; the Lead model (offered only when
     private, as now); **a decision server**; the Offload model (when one is
     set); a connection that gives decisions (when one exists).
   - **A decision server** shows two fields: **Server address** (ending in /v1)
     and **Model** (its served name). vLLM only: the one server with
     /v1/systemone. An optional key, sent as bearer, for a server that takes
     one.
   - **Test** asks one decision with a known answer, the way System One asks,
     and says which way it was answered (native or first-token). A decision
     server is asked through /v1/systemone and nothing else, ever.
   - **Status line**, as Services shows it now: working or not, native or not,
     confidence, time.
   - The **pre-guard** switch, which is about System One, moves here.
   - The **Offload Map** and **Check Tests** move here, below Answered by. The
     map is what decides which checks System One may answer; its Offload model
     column shows only when an Offload model is set.
3. **Advanced: Offload full checks** (closed by default): the Offload model card
   as it is now, less the Use mode. Help says who it fits (a hosted worker, a
   second GPU, a peer) and that System One is set above.

Services > System One becomes a short pointer to the Models page section, so
a bookmark or the help text still lands somewhere.

### The Use mode becomes two switches

The four-way Use mode mixed two independent questions. It becomes:

- **System One**: used when Answered by is anything but Off.
- **Full checks to the Offload model**: an on/off switch on the Advanced card,
  shown when an Offload model is set.

Both are kept in the existing `offload_mode` key, so nothing stored changes
meaning: System One answered and full checks on is "both", only System One is
"system_one", only full checks is "offload", neither is "off". An install
today reads the same after the change.

### A decision server is its own choice

`system_one_config` gains one choice value, `server`, and two keys beside
`provider`: `server_url` and `server_model` (and `server_key`, encrypted, when
given). Built like the other tiers at load: a vLLM client, wrapped in
`decide.NativeOnly` (0.9.1222), so it is asked through /v1/systemone only and a
chat to it is refused. Its identity for the map is the address, the served
name and the weights the server reports (as the tiers' identities are), so a
swap behind the name lapses its mappings and the map tests it again.

Privacy as for any System One choice: a server outside this machine and its
network is offered only when every model is declared private.

**No migration.** Existing choices keep their values and meaning, with one
exception below.

### A decision server as the Offload model is unsupported

The Offload model is a chat model, and only a chat model. A decision-only
server set there (tonight's setup) is not used: no checks, no System One, no
probes. Every check it would have taken runs on the worker, which is where
every check ran before it was set, so nothing stops working.

- **Detected** by the Offload card's Test and by Re-check: the chat gets no
  answer and the server's /v1/systemone does. The finding is kept beside the
  Offload model's settings (`decides_only` in `JudgeLLMTable`) and cleared
  when the Offload model is changed or its Test finds a chat model.
- **Said on the card**: the Test fails with "This server answers System One
  decisions only, so it is not used as the Offload model. Set it under
  System One, Answered by: a decision server."
- **Said on the admin Overview**: System Status gains a **System One** row
  (what answers it, and working or not, from the same status the System One
  section shows). With the finding set it reads, in the failing state: "The
  Offload model answers decisions only and is not used. Set it under Models >
  System One as a decision server." So the alert is seen without opening the
  Models page.
- **Nothing is moved for the owner.** The settings stay stored and unused
  until the owner sets the decision server under System One and clears the
  Offload model. No copy button, no migration.

0.9.1222's special cases for this setup (`JudgeDecidesOnly`, the Offload
Test's decision path, Re-check's skip, the log line) are removed.
`decide.NativeOnly` stays: the decision server choice is built with it. It
also carries what a decision model needs asked of it (0.9.1222): no
instructions beside the question and no chat template settings, which it
refuses with HTTP 400 ("reads the checkpoint's own prompt"), the check's rules
put in the question's own instructions instead. The vLLM System One connector
template sends instructions beside the question, so it cannot reach a decision
model; that is one more reason it is not pointed at (decision 2).

## What changes in code

1. `core/decide/model.go`: the `server` choice: its stored keys, building its
   client (vLLM, `NativeOnly`), `Identity`, `Privacy`.
2. `config.go` / the reload path: build the decision server's client when its
   settings change, as the tiers are.
3. `apps/admin/page_llm.go`: the System One section (Answered by, its fields,
   Test, status, pre-guard, map, check tests) and the Advanced Offload card;
   the Use select replaced by the full-checks switch.
4. `apps/admin/system_one.go`: its form and handlers serve the new section;
   the Services section becomes a pointer.
5. `apps/admin/api_llm.go`: the two switches read and write `offload_mode`.
6. `apps/admin/page_setup_wizard.go`: the Offload Test detects a
   decision-only server, fails with the pointer, and keeps the finding;
   0.9.1222's decision path removed.
7. `core/shared_llm.go`: a judge with the finding set is not built into the
   check path (as if no Offload model were set); `JudgeDecidesOnly` and the
   Re-check skip in `core/request_adapt.go` removed (Re-check records the
   finding instead of probing on).
8. `apps/admin/page_system.go` / `api/status`: the System One row.
9. Help text and docs/help pages for the Models page and System Status.

Moderate: mostly admin page plumbing, one new choice in `decide`, one status
row, no new way of asking a decision.

## Tests

- A decision server answers a decision through /v1/systemone and is never sent
  a chat, from System One, its Test, the map, and check tests.
- Each of today's System One choices reads and works as before.
- Each `offload_mode` value shows as the same pair of switches, and each pair
  saves as that value.
- An Offload Test against a decision-only server fails with the System One
  pointer, does not probe, and keeps the finding; a chat model's Test, or a
  changed Offload model, clears it.
- With the finding set, no check, System One ask or probe reaches the Offload
  model; the checks run on the worker.
- System Status shows the System One row failing with the pointer while the
  finding is set, and what answers System One otherwise.
- A decision server outside the network is refused unless every model is
  declared private.
- A swap of the weights behind the decision server lapses its mappings.

## Decisions for the owner

1. **Peers.** A peer can borrow the Worker, Lead or Offload model today. Should
   a decision server be lendable too (a fourth entry in `PeerModelTiers`, with
   `HandlePeerSystemOne` reaching it)? Recommended: yes, later, as its own
   change; nobody borrows one yet. Note that the Offload card's help today
   suggests reaching a peer's System One by setting the peer as the Offload
   model; with decision servers unsupported there, a peer's decision server
   needs this route instead, so the help line is dropped until it exists.
2. **The vLLM System One connector template.** Keep it for connections that are
   not vLLM-shaped, but stop pointing setup text at it? Recommended: yes.
3. **Where the map and check tests live.** Under System One, as above, since
   that is where they are used here? Recommended: yes; they show the Offload
   column only when an Offload model is set.
