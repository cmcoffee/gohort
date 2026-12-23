package core

// A ceiling on this package, because nothing else says no.
//
// core is where AppCore and the shared vocabulary live, so it is where every new
// subsystem lands by default: a peer transport, a face detector, a model
// provider. Between 2026-08-06 and 2026-08-22 it took on 58 files and 25,600
// lines with nothing removed, undoing in a week an extraction project that had
// spent weeks cutting it down. Every one of those additions was a reasonable
// local decision, and that is the problem — nothing made any of them a decision
// at all.
//
// This test is the prompt. It does not judge whether a file belongs here; it
// makes putting one here something a person has to type a number for.
//
// WHEN THIS FAILS, in order of preference:
//
//  1. Put the code in a subpackage. `go run ./scripts/cutmap core <prefix>`
//     says whether a cluster can leave and what it would cost; docs/design/core-cuts.md
//     ranks the candidates and records the two traps (methods pinned to a type
//     in another file, and outbound TYPE edges, which cannot become hooks).
//  2. Unexport what does not need to be exported. Every exported name here lands
//     in the namespace of 548 dot-importing files — that is how core.PlanStep
//     collided with orchestrate's own and forced a rename in v0.6.335.
//  3. Raise the number below, in the same commit, and say in the message why
//     this subsystem belongs in the hub. That is a legitimate answer. It is
//     just not a silent one.
//
// And when you cut something OUT, lower the number. A ceiling that stays above
// the real figure stops measuring anything, so this fails in that direction too.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

const (
	// coreFileCeiling is the number of non-test .go files in package core.
	// Hard: one new file is exactly the decision this exists to catch.
	//
	// 167 as of v0.6.444, for connector_botframework.go. A connector kind has
	// nowhere else to live: it implements ConnectorHandler and takes Connector,
	// both declared here, and docs/design/core-cuts.md records that outbound TYPE edges
	// are the thing that kills a cut. Every sibling kind (bridge, restmessaging,
	// restpoll, mcp, desktop, command) is in the hub for that same reason. The
	// part of that work with no such edge, JWKS verification, did leave: it is
	// core/jwks, and this test is why.
	//
	// 166 as of v0.6.467: archive.go left for core/archive. It had no outbound
	// TYPE edge at all — stdlib plus two nfo calls — so it was always a
	// candidate, and what finally moved it was a sibling that could not reach
	// it: the bundle store being lifted out of servitor into core/bundle
	// cannot import core, and archive expansion is the one thing bundle ingest
	// needs from the hub that is not a type alias.
	//
	// 167 as of v0.6.469, for bundle_tools.go. It arrived from servitor in the
	// same lift that created core/bundle, and it is the half of that lift which
	// could NOT go down with the rest: `cutmap core bundle_tools` reports three
	// outbound type edges — AgentToolDef, Tool, ToolParam — and says what this
	// file's own header says, that a type edge must move or be restated and
	// cannot be a hook. Those three are the agent-tool vocabulary in
	// agent_loop.go; every tool constructor in the tree has the same edge, and
	// moving them is a different and much larger cut. So the hub is the right
	// home here, and the 1,095 lines of store, format and ingest that had no
	// such edge went to core/bundle instead.
	//
	// 168 as of v0.6.473, for image_reap.go — the age half of image-store
	// cleanup, next to the count half that already lived here. `cutmap core
	// image_reap` reports one outbound type edge (TunableSpec) and 15 func and
	// value edges across seven files, and the type edge is not the reason it
	// stays: core registers tunables on behalf of leaf packages already, so
	// that one could have been inverted.
	//
	// What keeps it in the hub is that the file IS a set of recognition rules
	// for filename schemes two siblings own — the <unixnano>-<uuid>.png the ring
	// writes in image_space.go, and the att_<uuid> chat_attachments.go writes
	// and gates with ValidChatAttachmentID. A reaper that deletes only what it
	// positively recognizes is coupled to those spellings by construction. Put
	// it a package away and a change to either one silently blinds it: nothing
	// fails, files simply stop being recognized, and the symptom is a disk that
	// did not shrink months later. Beside them, that edit is in the reviewer's
	// diff. The alternative was 15 hooks to move 430 lines further from the two
	// files they describe.
	//
	// 168 -> 177 (v0.6.590): agent_loop.go, 8,213 lines around one 3,180-line
	// method, was cut into nine more files by what each part does (config,
	// failures, guardrail, reply guards, tool parse, context, budget,
	// provenance, digest); the tool-grant code went to agent_grants.go, which
	// already existed. Nothing new lives in the hub; the same code has ten
	// names instead of one, and the ceiling counts names.
	//
	// 177 -> 186 (v0.6.593): common.go, 3,814 lines, was mostly not common:
	// AppCore, Session, the chat calls, the config hooks, the route stages,
	// the tool interfaces, ToolSession, the TempTool types and the session
	// media each have a file named for them now. common.go keeps the alias
	// facade and the small utilities that were the reason for its name.
	//
	// 186 -> 193 (v0.6.595): webapp.go, 2,520 lines, kept the WebApp registry
	// and gave the rest files named for it: the task queue, the HTML shell,
	// the middleware and internal-request helpers, the dashboard and its
	// page, the live session map and the live entry.
	//
	// 193 -> 196 (v0.6.606): pipeline_def.go, 1,551 lines, kept the types and
	// gave validation (two files: the stage list and the reference checks)
	// and the store their own. Its eleven topic-named tests could not merge
	// onto a 1,551-line stem without passing the test-file cap; they can now.
	//
	// 196 -> 199 (v0.6.607): machine.go, 1,059 lines, kept the state and the
	// walk and gave the phase runner, the prompt rendering and the routing
	// (reach, tools, think, tier, depth) their own files, so the routing test
	// has the stem it was named for.
	//
	// 199 -> 200 (v0.6.621): core/objective.go, for the one type BOTH scheduling
	// surfaces store — a recurring task's payload and a standing agent's record
	// each keep an attempt history, and the type they keep it in cannot live in
	// either of their files. It is the record only; the judging and the outcome
	// rules stay with the runner in apps/orchestrate.
	//
	// 200 -> 201 (v0.6.806): core/paged_output.go, for paged tool output —
	// the offset window every capped reply hands the agent, and the store a
	// command's spilled output waits in. Two tools in two apps (orchestrate's
	// document fetch, servitor's run_command) page the same way, and the
	// text they page is the one thing they have in common.
	//
	// 198 -> 199 (v0.8.751): core/peer_speech.go, a peer capability's serving
	// and consuming halves beside its siblings (peer_transcribe.go): the peer
	// auth, hold and credential helpers they use are unexported here.
	//
	// 199 -> 200 (v0.8.826): core/peer_relay.go, the inbound relay capability
	// and the peer_relay connector kind in one file, for the same reason: the
	// serving half needs peerAuthorize and peerHold, the consuming half the
	// connector registry, isPublicRequest and the dashboard handler.
	//
	// 199 -> 200 (request adaptation, stage 1): core/request_adapt.go, the one
	// registry for the request fields a model may refuse. Its users are the
	// provider clients and retryLLM, all in core, and core cannot import a
	// subpackage that would need APIError and Log back.
	//
	// 200 -> 201 (Microsoft sign-in): core/auth_sso.go, the sign-in routes
	// beside LoginHandler. They make the session the way a password sign-in
	// does (auth_cookie_name, sessionMaxAge, requestIsHTTPS, authNewName,
	// serveLoginPage), all unexported here; the protocol, the settings and the
	// links are core/oidc's.
	//
	// 201 -> 202 (the person's own account): core/me.go, what someone sets
	// for themselves from a page (their name, the zone their browser reports,
	// the getting-started card). It writes the account record and draws on
	// the dashboard, both unexported here; the rule for a name is
	// core/displayname's and the steps are core/gettingstarted's.
	//
	// 202 -> 203 (credentials made of fields): core/secure_fields.go, the
	// stand-ins a tool gets for a field credential's secrets. They are
	// swapped and masked inside dispatch (apiCall's auth and redaction
	// phases), handed out by the sandbox hook and held to the run's session,
	// all unexported here. The connection relay (phase 2) goes in the same
	// file, not a new one.
	coreFileCeiling = 203

	// coreExportCeiling is the number of exported top-level symbols — funcs,
	// types, vars, consts. Methods are excluded because they are not what
	// collides: a dot-import puts these names, and only these, into another
	// package's namespace.
	//
	// Re-baselined to 2137 at v0.6.444. 2109 was measured on 2026-08-22; ordinary
	// growth had since taken it to 2133, most of the slack, so bot_framework's
	// four (the Kind const, BotFrameworkSpec, BotFrameworkVerifier and
	// RegisterBotBridge) tripped it. Those four are the whole API two other
	// packages need. What did NOT get exported is the runner's func type, since
	// every caller passes a literal, and that is the deal this number is meant to
	// force: name the ones a caller must say, not the ones that were merely
	// convenient.
	// Raised 2137 -> 2139 for the mount rename (RegisterLegacyMount,
	// MigrateAppPathGrants). Both are called from apps/customapps so neither
	// can be unexported, and a subpackage for two functions about the root mux
	// and stored auth grants would be further from their subjects, not closer.
	//
	// Raised 2139 -> 2140 for PromptDigest, ONE type, and the count was sitting
	// on 2164 — the exact top of the slack — when it arrived, which is the
	// ceiling working rather than a reason to argue with it. The type cannot
	// leave the hub: it is a field on RunRecord and a hook parameter on
	// AgentLoopConfig, both declared here, and docs/design/core-cuts.md records
	// outbound TYPE edges as the thing that kills a cut. It cannot be
	// unexported either, because orchestrate writes the hook's closure and has
	// to name the parameter. What did NOT get exported is its total: Estimated
	// is a field on the struct rather than a method, which is also the better
	// shape for a stored record.
	//
	// Raised 2140 -> 2141 for WithPromptDigest, which is how a caller that
	// never sees the loop config collects a digest: an event-monitor wake calls
	// an opaque registered waker and writes the run record itself. ONE name for
	// that, not three — it returns its reader as a closure, and the writer stays
	// unexported because only this package's loop ever writes one.
	//
	// Raised 2141 -> 2142 for EventCardFromContext, the one name the event
	// waker (registered from another package) reads a watch's readable card
	// off the wake's context. The writer and the card builder stay unexported:
	// only this package's watch poll ever attaches one.
	// 2142 -> 2168 (v0.6.621). The +25 band had been fully consumed by ordinary
	// growth, so this re-baselines it rather than spending the last of it: the
	// deliberate addition here is ONE exported type, core.ObjectiveAttempt, for
	// the attempt history both scheduling surfaces store. Re-baselining is the
	// point of typing the number by hand — a band that stays full stops meaning
	// anything, exactly like a ceiling that is never lowered.
	//
	// Raised 2168 -> 2169 for AppVerifyState, ONE type: the stored verdict of an
	// app's last verify, a field on AppSpec, which is declared here and is the
	// portable recipe — an outbound TYPE edge, so it cannot leave with its
	// owner. The count was at 2193, the top of the band, when it arrived. What
	// did NOT get exported is the reader and the writer: VerifyStatus and
	// RecordVerify are methods on AppSpec, which the count excludes because a
	// method never lands in a dot-importer's namespace.
	//
	// Raised 2169 -> 2170 for AppSetting, ONE type: an authored app's declared
	// tunable, a slice on AppSpec, which is the portable recipe — the same
	// outbound TYPE edge as AppVerifyState above, and it arrived at the top of
	// the band the same way. Everything that reads or writes a value (the
	// page, the coercion, the scope rule) stays in apps/customapps; PerUser is
	// a method, which the count excludes.
	//
	// Raised 2170 -> 2171 for AppStoreName, ONE func: the resolver of the
	// name an app's store is keyed by, which main (gohort.go, menu.go) calls
	// where it used to call Name() and so cannot be unexported. The interface
	// an app satisfies to override it stays unexported — an app only needs the
	// method — and the writer that motivated it (a doc-rules save) went to
	// core/docs, where the app imports it directly.
	//
	// Raised 2171 -> 2172 for SortChunksForAssembly, ONE func: document order
	// for a chunk set, which is a property of the store (the Ord stamp and the
	// legacy fallback both live with EmbeddedChunk) and which two fetch
	// surfaces — FetchCollectionDoc here and fetch_knowledge_doc in
	// orchestrate — must agree on, or the same document reads differently
	// depending on which tool asked. It arrived at the top of the band. What
	// did NOT get exported is the part-suffix parser it sorts by, nor the
	// embed header; the store is the only writer of both.
	//
	// Raised 2172 -> 2173 for HitFormat, ONE type: how a search hit reads to
	// a model. Seven render loops in four apps had each dropped a different
	// subset of what the store stamps on a hit (page locator, comment
	// provenance, title), so the shape belongs next to SearchHit, and a
	// struct with a Render method costs one name where a function and its
	// options would cost two. The excerpt cut stays unexported.
	//
	// Raised 2173 -> 2174 for RelevanceFloor, ONE const: the score below which
	// a retrieved item is not worth showing, which three packages' worth of
	// retrieval surfaces had each kept a private copy of. orchestrate prints
	// it in tool replies and filters by it, so it cannot be unexported; the
	// filter helper that uses it stays unexported on both sides.
	//
	// Raised 2174 -> 2175 for DeleteChunksWhere, ONE func: the one delete for
	// the chunk store, by any rule. Eight hand-rolled kvlite walks in
	// orchestrate and admin each deleted their own way, and four of them
	// never invalidated the read cache, so the store needs to own the
	// delete the way it already owns the read (ChunksWhere). The report and
	// source-prefix deletes now go through it too.
	//
	// Raised 2175 -> 2176 for WindowText, ONE func: the offset window a paged
	// tool reply is cut with. orchestrate's fetch_knowledge_doc and servitor's
	// run_command both page through it, so it cannot be unexported.
	//
	// Raised 2176 -> 2178 for SpillOutput and OutputPage, the two halves of
	// paging a command's captured output: the first keeps a capture that
	// spilled the reply cap and writes the offset note, the second (a type,
	// read by offset or searched by pattern) serves a later look by id.
	// Both are called from servitor's exec helpers and run_command tools,
	// so neither can be unexported; the store, its bounds and the notes are
	// all private.
	//
	// Raised 2178 -> 2179 for IngestDocument, ONE func: the document-side
	// ingest with a Title. Uploads, pastes and fetched pages all needed it
	// (IngestReport stamps no title; IngestReportTitled is the report side
	// and drops a Sources section), and it is called from orchestrate.
	//
	// Raised 2179 -> 2181 for ReembedStaleChunks and ReembedAllChunks, the
	// two selections the re-embed walker gained beside the existing
	// missing-vector one. Registered as maintenance functions from this
	// package, so they could be unexported — but the existing pass is
	// exported and tested by name, and three passes read as one set.
	//
	// Raised 2181 -> 2182 for PlaybookRule, ONE type: a skill's declared
	// conditional, a field on SkillRecord, which is declared here and is the
	// portable recipe — an outbound TYPE edge, so it cannot leave with its
	// user. Everything that validates, compiles and decides it is a method,
	// which the count excludes; the resolver that runs it lives in
	// orchestrate, where the machine host is.
	// 2182 -> 2208 (v0.6.816). The +25 band was full again, so this
	// re-baselines rather than spending the last of it; the deliberate
	// addition here is ONE name, PlaybookEvidenceField, the output field an
	// establishing step reports the line that decided its fact in — read by
	// the resolver in orchestrate, so it cannot be unexported. What did NOT
	// get exported is the firing rule: PlaybookApplies is a method on
	// SkillRecord, which the count excludes.
	//
	// (v0.9.096) The playbook was replaced by skill conditions: PlaybookRule
	// and PlaybookEvidenceField left, SkillCase (one entry of the if / else
	// if / else list, the field's type) and SkillGate (what the app hands the
	// three skill tools) came in. Net zero; everything else is a method or
	// unexported.
	//
	// 2208 -> 2234 (v0.6.858). The band filled with a real subsystem's worth
	// of API, which is what it is meant to catch rather than absorb: revision
	// history for the four authored definitions (SaveSkillAs /
	// SaveMachineDefAs / SavePipelineDefAs, the three RollbackX, and
	// SkillRevisionRing, whose store and key are both un-guessable from
	// outside), then keeping a collection in step with a source
	// (ReferenceEnumerator + ReferenceDoc, the optional interface and its
	// row; ReferenceSourceByKind, because a caller needs the SOURCE to ask
	// whether it enumerates, not its text; CuratedSource, a field on
	// Collection; CuratableSourceOptions, read by the app that RENDERS the
	// picker, which is not the app that owns collections).
	//
	// What did NOT get exported is as much of it as would go: the ring itself
	// is a subpackage (core/revisions), and the curation binding's encode and
	// decode are methods — CuratedSource.Value and Collection.BindCuratedFrom
	// — which the count excludes. That pass is what took this from 2237 to
	// 2234, and it is the pass to make again before raising this further.
	//
	// Note for anyone reading the paragraph above: the SECOND half of that
	// raise no longer exists. Keeping a collection in step with a source was
	// removed, taking ReferenceEnumerator, ReferenceDoc, ReferenceSourceByKind,
	// CuratedSource and CuratableSourceOptions with it. The number is
	// deliberately NOT lowered to match — ordinary growth since has taken the
	// count back above this line, and it sits inside the slack band, which is
	// what the band is for. What replaced the subsystem is much smaller: the
	// agent-listing seam (AgentNamerFunc, RegisterAgentNamer, AgentNameOptions)
	// for pickers built in packages that cannot see an AgentRecord. The
	// scoped-corpus grant beside it added NO exports at all — GroupedTool.Action
	// and ActionNames are methods, and being in charge of a collection is a
	// field on Collection.
	// Raised from 2234 to 2235 (2026-09-19) for the named rung on TOOLS: a
	// user can now hand one of their own tools to a colleague without it going
	// through the deployment catalog. It was the last kind in the user plane
	// with no owner-controlled share, and closing that gap is three exports —
	// SetPersistentTempToolSharedWith, PeerSharedToolsFor and the LentTool it
	// returns, which carries the lender because every caller has to say whose
	// code this is before anybody runs it.
	//
	// Two of the three were paid for rather than added: SharedToolAllowedUsers
	// went unexported in the same change, and the three rungs before this one
	// (skills, credentials, recipes) each paid their own way the same way. This
	// is the first raise since the four-rung run began, and the band is exactly
	// where it was.
	// 2236: SetUserToolConfirmInChat, the peer of SetUserToolScopeAgents
	// beside it. The flag it writes is preserved across a re-persist, which
	// is what makes a dedicated setter necessary rather than a load-edit-save
	// through AdminPersistTempTool: that path deliberately keeps the old
	// value, so it cannot be the route by which the value changes.
	// Re-baselined to 2264 for the ask-before-every-call marks:
	// UserToolAsksInChat, AskInChatTools and SetUserToolAsksInChat. Three
	// exports, and they replace a flag that could only ever be set on a tool
	// somebody had authored - so the framework's own tools, the searches and
	// the browsing and the fetches, were the only ones that could not be
	// stopped on. The mark is keyed by NAME now, which is what lets any tool
	// carry it, and reading it needs a function rather than a struct field.
	// 2266: SetYieldGate and ModelInUse, people first at the shared LLM
	// handle. Background work that spends a model for hours (Optimize) has to
	// see that someone is using it and hold its calls back, and the handle is
	// the one place every call passes. Two exports, not four: the gate itself
	// says which calls are the waiting work, so core carries no marker of its
	// own for it.
	// 2267: StageVerify, the pipeline kind that checks a stage's writing
	// against what the run read. A stage kind is an exported constant like
	// every other one; the rest of sources and verification (the run's
	// source list, the extractor registry) lives in core/sources instead.
	// 2268: StageGather, the kind that searches and reads pages into the
	// run's sources, so gathering is a step a pipeline names rather than a
	// tool loop it hopes a worker runs.
	// 2269: ToolSessionFromContext, so a tool an app hands the loop can reach
	// the turn's session: the pictures the user attached to the message, which
	// only built-in tools could see before.
	// 2297: the slack had been spent (HEAD stood at 2295 with the ceiling at
	// 2269), plus EventKindTimer and ValidateThreshold: a monitor kind whose
	// trigger is the clock, and the refusal of a numeric comparison against a
	// threshold that is not a number, both from the 1:10pm alert that polled a
	// time API and parked itself before the time came.
	// 2303: the lanes on the model (run_lane.go): RunLane with its three
	// values, WithRunLane and RunLaneOf, so a scheduled run gives way to the
	// person asking a question, and an agent can be marked to give way to
	// anything. The hold itself and its counters stay unexported.
	// 2332: the slack had been spent again (HEAD stood at 2328), plus ChangeOp
	// with its three values: ToolSession.ApproveChange tells a deletion from a
	// change, so the item the owner picked in Builder's form is approved for
	// changes while deleting it still asks.
	// 2333: KeepOutput, so a caller with its own one-line preview (app_def's
	// script checks) can hand the rest to read_output instead of cutting it.
	// 2360: the slack had been spent again (HEAD stood at 2358), plus
	// PeerCapSpeech and ResolveSpeechProvider, the speech capability's name
	// and the admin save's resolver, as transcription has. Its handlers and
	// manifest entry stay unexported.
	// 2388: the slack had been spent again (HEAD stood at 2384, the last one
	// TunableCategories, the Tuning tab's subjects), plus WithMaintenanceBy,
	// MaintenanceEnded, OnMaintenanceEnded and ReportMaintenanceFailure: how
	// every maintenance pass ended, the scheduled ones too, reaches the admin's
	// record, so a nightly repair that gave up is on the page and not only in
	// the server log. The run state and its hold stay unexported.
	// 2357: down 31. Exported functions nothing called anywhere in the repo
	// were deleted (old path/date helpers, unused LLM constructors and chat
	// options, an always-empty registry's setter, unused search variants).
	// 2384: the slack had been spent again (HEAD stood at 2383), plus
	// ShadowRoute, the hook core/decide fills so a machine step that only
	// routes is asked of System One beside the step (core cannot import
	// decide). The shadow itself and its tally live in core/decide.
	// 2385: FactGateDecision, so the memory gate's check tests ask the gate's
	// own prompt on a chosen model (core cannot import checktest).
	// 2386: ViewLive, so the Monitor shows live work it keeps after it ends
	// exactly as /api/live shows it (masked labels, gated links) rather than
	// a second copy of that gate.
	// 2388: AuthGetChannelDefaultWakeRules and its setter, the admin's wake
	// rules for new channels, read by orchestrate and bridges alike, beside
	// the master rules they sit next to in core/auth.go.
	// 2391: OutboundWrite, SetWriteHostPolicy and ListWriteHostPolicies, the
	// owner's trusted hosts for writes no credential covers. The check runs
	// in the fetch hook (core) and the fetch_url tool, so it lives beside the
	// other allow/ask/block policies in core/authorizations.go; the check
	// itself is a ToolSession method and adds no name.
	// 2392: PutChunks, so orchestrate writes the chunks it re-tags through
	// the one path that patches the read cache instead of dropping it (a
	// dropped cache reloaded every chunk, about 4s, on the next search).
	// 2394: AdminSites, the administrator's Always allow / Never for sending
	// to a site, for every user, read by the same outbound check as each
	// owner's list (one value with methods, not three functions); and
	// SiteFromInput, moved from orchestrate so the admin page and an agent's
	// Security page key a typed site the same way. The slack was spent
	// (2417) before them.
	// 2421: the slack had been spent again (HEAD stood at 2419), plus
	// PeerModelTiers and SetPeerKeyTiers: which models a key's Inference
	// grant lends (the Offload model alone, say), as Appliances scopes Run
	// commands. LendsTier is a method and adds no name.
	// 2447: the slack had been spent (HEAD stood at 2446), plus AppToolsFor:
	// the tools a person's apps expose beyond their pages, which the tool
	// lookup here resolves by name, so it carries core's tool types and
	// cannot live in a leaf. The custom apps host sets it.
	// 2448: AuthWrapLegacyHashes, the start-up pass that keeps old SHA-256
	// password hashes under bcrypt. It needs auth's own hashing and table, so
	// it lives beside them, and the main package calls it once AuthDB is
	// wired (HEAD stood at the edge of the slack, 2472).
	// 2449: ConfirmArgCut, the mark the confirm summary ends a cut value
	// with. The summary is core's (the agent loop renders it) and the check
	// reading a command out of it is orchestrate's, which must refuse a cut
	// value rather than grant on what is left (HEAD stood at 2473).
	// 2450: ModelChoice, what ListModels now answers: an id, and for one
	// that says nothing (a Bedrock application profile's ARN) a name and the
	// model it runs, which the admin picker shows (HEAD stood at the edge of
	// the slack, 2474).
	// 2451-2452: LiveFor and LiveDetailsNote, everyone's running work with
	// the details of anyone else's masked, and the note that says so. Core
	// decides it once for every surface (/api/live, the dashboard), and the
	// Monitor, which keeps finished work of its own beside the feed, views
	// it the same way and says the same note. (They took the places of
	// LiveTally and SplitLive, which counted other people's work instead.)
	// 2453: AccountTokenStandIn, the one hook an MCP client's OAuth sign-in
	// needs here: a token it holds resolves to the key it stands for, in the
	// same lookup every key goes through, so scope, expiry and revocation are
	// the key's own. The protocol lives in core/oauthsrv, which core cannot
	// import; the rest of its surface here is a method (StoreRef).
	// 2454-2455: SecureCredFields and CredField, the credential type made of
	// fields and one field of it, which the person's credential form saves
	// (apps/extensions). Everything else of it is unexported (HEAD stood at
	// the edge of the slack, 2478).
	// 2456: PasswordProblem, the deployment's password rule, asked by every
	// place a password is set (sign-up and reset here, the account page, the
	// admin user API, setup). It reads auth's own settings beside the lockout
	// ones, so it lives with them; the policy reader and the floor are
	// unexported (HEAD stood at the edge of the slack, 2480).
	// 2482: FactSweepPlan and PlanFactSweep, the memory sweep's judgement
	// apart from its changes, which the Memory page's Tidy shows a person
	// before anything is applied (apps/orchestrate). Applying is a method on
	// the plan and the proposal items are unexported; HEAD stood at 2480
	// with this session's memory-provenance helpers, and the band is
	// re-centred on the count rather than raised by the slack.
	coreExportCeiling = 2482

	// coreExportSlack is a small band on the export count only. A file here
	// legitimately grows an exported helper or two during ordinary work, and a
	// test that fails on that gets raised reflexively until it means nothing.
	// A new subsystem's worth of API still trips it.
	coreExportSlack = 25
)

func TestCoreStaysUnderItsCeiling(t *testing.T) {
	files, exports := measureCorePackage(t)

	switch {
	case files > coreFileCeiling:
		t.Errorf("package core is %d files, ceiling %d.\n"+
			"Prefer a subpackage (see docs/design/core-cuts.md and `go run ./scripts/cutmap core <prefix>`).\n"+
			"If the hub is genuinely the right home, raise coreFileCeiling to %d in this file and say why in the commit.",
			files, coreFileCeiling, files)
	case files < coreFileCeiling:
		t.Errorf("package core is down to %d files, ceiling still %d — lower coreFileCeiling to %d "+
			"so it keeps measuring something.", files, coreFileCeiling, files)
	}

	switch {
	case exports > coreExportCeiling+coreExportSlack:
		t.Errorf("package core exports %d top-level symbols, ceiling %d (+%d slack).\n"+
			"Every one of these lands in the namespace of every file that dot-imports core.\n"+
			"Unexport what callers outside this package do not need, move the subsystem to a "+
			"subpackage, or raise coreExportCeiling to %d and say why.",
			exports, coreExportCeiling, coreExportSlack, exports)
	case exports < coreExportCeiling-coreExportSlack:
		t.Errorf("package core is down to %d exported symbols, ceiling still %d — lower "+
			"coreExportCeiling to %d.", exports, coreExportCeiling, exports)
	}
}

// measureCorePackage counts the non-test source files in this directory and the
// exported top-level symbols they declare.
//
// Parsed rather than grepped: a comment mentioning `func Foo` and a string
// containing "type Bar" both fool a regex, and a ceiling that miscounts is worse
// than none — it fails on work that did not change anything.
func measureCorePackage(t *testing.T) (files, exports int) {
	t.Helper()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		return strings.HasSuffix(fi.Name(), ".go") && !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("parse package core: %v", err)
	}
	pkg, ok := pkgs["core"]
	if !ok {
		t.Fatal("no package core in this directory — did the test move?")
	}
	for _, f := range pkg.Files {
		files++
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				// Methods are excluded: they hang off a type, not the package.
				if d.Recv == nil && d.Name.IsExported() {
					exports++
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if s.Name.IsExported() {
							exports++
						}
					case *ast.ValueSpec:
						for _, n := range s.Names {
							if n.IsExported() {
								exports++
							}
						}
					}
				}
			}
		}
	}
	return files, exports
}
