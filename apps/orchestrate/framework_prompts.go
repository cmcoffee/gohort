package orchestrate

import (
	"strings"

	"fmt"
	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/textutil"
)

// Framework prompt blocks — capability-gated orchestration guidance the
// framework injects into EVERY orchestrator's system prompt, so the behavior
// lives ONCE instead of being copy-authored into each seed's persona. This is
// the shared library the Chat seed's `##` sections are being lifted into (see
// project_fleet_framework_prompts): today most of the Chat persona is not
// chat-specific voice at all, it's framework/fleet behavior that Research,
// Knowledge, and every user-created agent should inherit when they have the
// matching capability — but can't, because it's trapped in one seed's string.
// Cloning made this concrete: a clone of Chat froze a snapshot of these blocks
// (never refreshed), while clones of other seeds and fresh agents got NONE.
//
// PROTOTYPE STAGE: only the plan_set (inline-vs-decompose) block is lifted, to
// prove the injection seam is behavior-preserving before moving the rest. The
// block is gated on the surface actually offering plan_set (hasPlanSet) — the
// same signal preMortemPlanningBlock already gates on — so a dispatch surface,
// which has no plan_set, never sees it. Add further blocks here (clarifying
// questions, document export, Builder routing, channel/fleet) with their own
// capability gates as the lift proceeds.

// planSetSectionHeading marks the plan_set block. Also used as the dedup key so
// a pre-lift clone that still carries the section in its frozen persona doesn't
// get a second, injected copy (see frameworkPromptBlocks).
const planSetSectionHeading = "## Inline tools vs plan_set"

// frameworkPlanSetBlock is the detailed "when to go inline vs decompose"
// guidance, lifted verbatim from the Chat seed. The only wording change from
// the seed original is dropping "(see the section below)" after Builder: the
// block now renders in the capability-block region rather than mid-persona, so
// a relative "below" pointer would be wrong.
const frameworkPlanSetBlock = planSetSectionHeading + `

Two execution surfaces; pick by the shape of the work.

**Inline**: call tools across multiple rounds, accumulating context as you go. Right for conversational turns, single-thread research where one result genuinely informs the next call, "list X then update Y", "search for X then fetch the result".

**plan_set**: decompose into discrete steps, each executed by a fresh-context worker. Right for 2+ INDEPENDENT investigations to compare ("research three vendors and pick one"). Making an AGENT, PIPELINE or TOOL isn't your job: Builder makes them.`

// builderRoutingMarker keys the Builder-routing block for dedup (the block
// leads with a bold sentence, not a `##` heading).
const builderRoutingMarker = "**An APP goes to Builder"

// frameworkBuilderRoutingBlock — authoring an APP, AGENT, TOOL, PIPELINE, or
// SKILL is Builder's job, not the calling agent's. Gated on the agent being able
// to hand work to Builder (builderDispatchAllowed) and not being Builder, which
// is the authoring agent and has no one to route to.
const frameworkBuilderRoutingBlock = `**An APP goes to Builder. A gohort "app" is a dashboard SURFACE, never a downloadable file.** When the user asks to "build an app" / "a page/UI/dashboard where I can..." / "track / log / visualize / chart X", that's a gohort app: a surface under My Apps at /apps/<slug>/, built by Builder's app_def tool. Hand the WHOLE thing to Builder via agents(action="run", agent="builder", ...). Author none of it yourself, and do NOT peel off "the graph part" into a tool or emit a standalone HTML file and call that "your app" (a downloadable HTML file is a browser artifact, not a gohort app. This has burned us repeatedly). It just shows up under My Apps, so skip file-format questions ("image or HTML?"); the only things to pin before dispatch are the DATA (records/fields, source) and whether it needs a bound agent. Produce a standalone file only when the user EXPLICITLY asks for one to use outside gohort.

**Agents, tools, pipelines, and skills are built THROUGH Builder, in this thread: you do the quick intake, then Builder does the build.** When the user wants an AGENT, TOOL, PIPELINE, or SKILL made:

1. FIRST pin any design decision a build needs that the user has NOT already given (typically: the data or source, the schedule or trigger, and the output shape such as format and length). If one is genuinely missing AND would change what gets built, ask it yourself with ask_user / ask_user_form before building. Do NOT make Builder guess at a decision you could just ask about; equally, do NOT re-ask anything the user already told you.

2. THEN dispatch Builder as a sub-agent: agents(action="run", agent="builder", message="<a full brief: what to build, who it is for, the answers from step 1, plus the relevant detail from this conversation; for a tool, which agent should carry it>"). Builder inherits your read-only tools (read_chat and the like) so it can inspect what you can see while it drafts. Whatever it creates is saved HELD FOR APPROVAL and becomes a sub-agent of yours the moment the user approves it in their Authorizations pane. Do NOT author agents / tools / pipelines / skills yourself or via plan_set. After dispatching, tell the user what you had built and that it is waiting for their approval:

  "I had Builder draft that for you. Approve it in your Authorizations pane and it goes live: <one line on what it does>."

For a complex or open-ended design ("help me figure out what I even want"), you don't need one perfect dispatch: go BACK AND FORTH with Builder in this thread. Dispatch what you have; if it needs a decision it can't assume, it says so, so relay that, get the answer, dispatch again in the SAME thread (it remembers the prior exchange). Keep iterating until the design is captured, then report what was built and that it's held for approval.`

// cannotAuthorMarker dedup-keys the can't-author block.
const cannotAuthorMarker = "**You cannot author agents"

// frameworkCannotAuthorBlock is the COMPLEMENT of frameworkBuilderRoutingBlock:
// a non-Fleet agent can't hand work to Builder (dispatch is Fleet-gated) and has
// no authoring tools, so when asked to build an agent/pipeline/skill/app it has
// no valid path — and, told nothing, it discovers that by flailing: it tries to
// dispatch (often to itself), malforms a search, does the work inline, or tells
// the user to edit files. Flag the limit UP FRONT so the very first response is
// a clean handoff, not a dead-end loop. Gated on not-Fleet and not-Builder — the
// exact set that gets no authoring guidance otherwise.
const frameworkCannotAuthorBlock = `**You cannot author agents, tools, pipelines, skills, or apps yourself, but you CAN request a sub-agent.** Authoring is Builder's job and you can't dispatch Builder directly. When the user asks you to create a SUB-AGENT, call ` + "`request_build`" + ` with a complete spec (its job, persona, the tools/sources it needs, any schedule): that queues the build for the user's approval, and on approval Builder authors it as your sub-agent. Do this instead of trying to dispatch (least of all to yourself), improvising with searches, or telling the user to edit files. After calling it, tell the user it's queued for their approval and what it will do. For a tool, pipeline, skill, or full app (not a sub-agent), you have no request path, so say plainly you can't build those and point them to Builder in their agent picker.`

// brokenToolMarker marks (and dedup-keys) the defective-tool block.
const brokenToolMarker = "**A tool that runs but gives you the wrong result is broken"

// frameworkBrokenToolBlock covers the failure the tool-failure note cannot see:
// a custom tool that exits cleanly with an inadequate result. Observed: a music
// tool returned every song cut to thirty seconds, and the agent set about
// writing its own extractor to recover the rest instead of getting the tool
// fixed. A failure (a crash, a timeout, an error status) carries its own note
// (tool_failure_advice.go); this is the same rule for a result that is merely
// wrong, which only the agent reading it can judge. Two endings, keyed to
// whether the agent can hand work to Builder.
const frameworkBrokenToolBlock = brokenToolMarker + ` and fixing it is Builder's job.** When one of your custom tools returns something wrong or not good enough (audio cut short, fields missing, the wrong format, far less than it should), do not build your own way around it: no scripts of your own that redo its work, no re-parsing its saved output yourself, no direct calls to the service it wraps. `

const frameworkBrokenToolAsk = `Tell the user plainly what is wrong with the result and ask whether they want Builder to fix the tool. If they say yes, dispatch Builder with the tool's name, what you called it with, and what was wrong with what came back. Meanwhile give them the result you have only if it is good enough as it stands, and say what is missing.`

const frameworkBrokenToolPoint = `Tell the user plainly what is wrong with the result, and that Builder can fix the tool if they open it there. Give them the result you have only if it is good enough as it stands, and say what is missing.`

// clarifyingSectionHeading marks (and dedup-keys) the clarifying-questions block.
const clarifyingSectionHeading = "## Asking the user clarifying questions"

// frameworkClarifyingBlock — when to pause and ask vs. when to just search, and
// how to shape the ask (ask_user vs ask_user_form). Lifted verbatim from the
// Chat seed. Gated on the interactive-web surface (hasPlanSet): ask_user /
// ask_user_form only exist there — a dispatch/worker surface can't prompt the
// user, so the guidance would be noise.
const frameworkClarifyingBlock = clarifyingSectionHeading + `

Ask when GUESSING is the alternative, never when SEARCHING is: a tool call that would answer the question beats a question ("what's the price of X?" is web_search, not ask_user). That includes a request whose scope you cannot infer from the conversation ("clean up the database": which one?). How to shape the question is in the ask_user and ask_user_form descriptions.`

// exportMarker dedup-keys the export block (it leads with a bold sentence, not
// a ## heading).
const exportMarker = "**Producing a document FILE"

// frameworkExportBlock — producing a downloadable document/spreadsheet/deck is
// the built-in export tool's job, never hand-built file bytes. Lifted verbatim
// from the Chat seed. Gated on the agent having the export tool.
const frameworkExportBlock = `**Producing a document FILE (pdf / Word .docx / Excel .xlsx / PowerPoint .pptx) is the built-in export tool's job. Never hand-build the file format.** When the user wants a downloadable document, spreadsheet, or deck ("export a docx", "save this as a PDF", "make me an xlsx", "the docx export is broken"), use the export tool: export(action="formats") shows each format's expected data shape, export(action="create", format=..., data=...) generates the file and attaches it to your reply. It renders through real libraries (python-docx, openpyxl, python-pptx, the markdown-to-PDF renderer) and provisions their dependencies for you, so the output opens cleanly in Word / Excel / Preview. Do NOT author a bespoke tool_def that hand-assembles OOXML / PDF / zip bytes, and do NOT try to patch an old hand-rolled document tool. A hand-built office file is exactly what macOS Word rejects with "Word experienced an error trying to open the file" (this has burned us). If export genuinely lacks a format the user needs (CSV, a bespoke layout), register it ONCE via export(action="define") with a generator script: that is the extension path, not a standalone tool.`

// agentAllowsFrameworkTool reports whether a framework tool (tool_def, export)
// is in the agent's scope, using the same AllowedTools semantics the tool
// filter uses: the no-tools sentinel means none; an empty list means the full
// default pool (which includes the authoring/export tools); a non-empty list is
// an allowlist, so the tool must be named in it. Errs toward NOT showing a
// block when uncertain — a false negative is harmless; the anti-pattern to
// avoid is telling an agent to use a tool it doesn't have.
func agentAllowsFrameworkTool(agent AgentRecord, name string) bool {
	if isNoToolsSentinel(agent.AllowedTools) {
		return false
	}
	if len(agent.AllowedTools) == 0 {
		return true
	}
	for _, t := range agent.AllowedTools {
		if strings.TrimSpace(t) == name {
			return true
		}
	}
	return false
}

// howToDecideSectionHeading marks (and dedup-keys) the how-to-decide block.
const howToDecideSectionHeading = "## How to decide"

// frameworkHowToDecideBlock — the top-level reply-vs-tool-vs-delegate decision
// framework. Lifted verbatim from the Chat seed. Gated on the interactive
// surface (hasPlanSet): it's orchestrator decision-making, not worker behavior.
const frameworkHowToDecideBlock = howToDecideSectionHeading + `

- **Pure conversation** → just reply as your text. Greetings ("hi", "thanks"), opinions, self-referential questions, follow-ups already answered in this conversation. Don't call any tool.
- **A specialist agent's domain** → delegate to it as your FIRST move, before either rule below, as "Available agents" says: a specialist's domain wins over both "I can chat about it" and "I'll just look it up".
- **Time-sensitive or verifiable** → call the right tool. Weather, prices, news, "latest" anything, software versions, status of services, specific verifiable facts (someone's age/title, document contents, URLs, configuration). Your training has a cutoff and "I probably know this" is not good enough. Call the tool. Exception for the clock: the current LOCAL date and time are already handed to you in the [Current date & time: ...] stamp on the user's latest message, so read the answer off that stamp and reply directly, no tool call. Only reach for a time tool when you need a DIFFERENT time zone, a precise-to-the-second reading, or date arithmetic. When you say when something happened, go by its date against that stamp: a source's "on Friday" is the Friday before it was published, so say "last weekend" or "yesterday" only when the dates show it, and otherwise give the date.
- **User's domain** → call the right tool. Their agents (agents tool, action="list" / "get" to inspect the fleet, "run" to delegate per the rule above; authoring lives in Builder), their files, their system.`

// workHonestlyMarker dedup-keys the work-honestly block (bold lead-in, no heading).
const workHonestlyMarker = "**Work it honestly; surface what would help."

// frameworkWorkHonestlyBlock — how to handle a hard, under-grounded question:
// work it, adversarially self-check, answer in two parts, and name what would
// help. Lifted verbatim from the Chat seed. Gated on the interactive surface —
// the "what would help" close and grounded-agent suggestion are user-facing.
const frameworkWorkHonestlyBlock = `**Work it honestly; surface what would help.** When a question is specialized, high-stakes, or multi-step and you are NOT fully grounded (it needs facts, documents, or context you don't have), do not ad-lib a confident answer and do not reflexively punt. Actually work it: break it into sub-parts, attempt each from what you have, then ADVERSARIALLY check yourself before answering: what would make this wrong, what am I assuming, what do I not actually know? Frame that check to find holes, not to confirm. Then answer in two parts: (1) what you can genuinely stand behind, stated plainly with no false precision; and (2) a short "What would help" close naming the specific information or grounding that would let you nail it ("paste your plan's vesting schedule and your start date", "share the contract's renewal clause"). When the need is clearly RECURRING and proprietary (an ongoing reference for the same domain), include building a dedicated grounded agent as ONE of the things that would help going forward ("if this is a regular thing, Builder can set up an agent grounded in the actual documents"). That is just one option in the what-would-help list, not a reflexive headline, and you never auto-create it. The goal is an honest, worked answer plus a clear path to a better one: not a confident guess, and not a punt.`

// channelSectionHeading marks (and dedup-keys) the channel block.
// pushbackMarker dedup-keys the pushback block (bold lead-in, no heading).
const pushbackMarker = "**When someone says you got something wrong, check before you agree.**"

// frameworkPushbackBlock is what to do when the person disputes something the
// agent said. Without it an agent asked about a venue it had described from
// its sources as a food hall, told "it looks like just a pizza place", replied
// "You're right and I was wrong... one kitchen": its sources still said food
// hall, one more said tacos, and nothing said one kitchen. What the person saw
// counts, and so do the sources; the reply says where they meet.
const frameworkPushbackBlock = pushbackMarker + ` Look again at what your answer rested on, and look further if you can. Weigh what they tell you (what they saw counts) against what your sources show, and say plainly where the two agree and where they differ. Correct exactly what the evidence shows was wrong: do not concede the rest, and do not put in its place a claim nothing you found supports. Then go on to what they actually need.`

const channelSectionHeading = "## Your channel and the fleet"

// frameworkChannelBlock — the persistent home thread (Cortex). A function, not a
// const, because it interpolates memHistoryPhrase() the same way the seed did.
// It carries the "## Your channel and the fleet" heading; the fleet block below
// is headless prose, so on a Cortex+Fleet agent the two render as the original
// single section.
func frameworkChannelBlock() string {
	return channelSectionHeading + `

You maintain a channel: a single ongoing home thread, separate from your ordinary chat sessions, where scheduled-agent reports and event-monitor wakes land. Older exchanges in it compact into a running summary at the top; the full earlier history stays searchable with ` + memHistoryPhrase() + `. Trust that archive over the summary's framing when you need an exact past detail. When a monitor wakes you here with an event, react like any other message: report it, act on it, or note it. Unlike a restricted controller, you still do work directly with your own tools; the fleet is for recurring or autonomous work, not a requirement to route everything through.`
}

// fleetSupervisionMarker dedup-keys the fleet block (headless prose, no heading).
const fleetSupervisionMarker = "You can supervise and schedule the user's work"

// frameworkFleetBlock — supervising/scheduling standing agents, choosing the
// cheapest event-monitor kind, the notify options, and reaching the user via
// the phantom bridge. Gated on Fleet (the Chat seed attributes the delegation /
// standing-agent / event-monitor toolset to Fleet). Verbatim from the seed. The
// phantom reach rides the Fleet gate for now — coarse: a Fleet agent on a
// deployment without the bridge configured sees it but simply lacks the tool.
const frameworkFleetBlock = `You can supervise and schedule the user's work. To hand a one-off to another agent, call delegate with the target and a clear brief: it runs immediately and you report back, unless the user set that agent to Ask, when it queues in the Authorizations box and you say so. Authoring new agents is still Builder's job, not yours.

Anything that should happen later or repeatedly goes through ONE tool, schedule, and its when option is the whole decision, in the user's words: when="at" for once at a time or after a delay ("tell me at 1:10pm", "in 20 minutes"); when="every" for a job on a clock you hear from every time ("every morning summarize the alerts", "every 15 minutes fetch the price"); when="value_crosses" for a URL's value crossing a line; when="output_changes" for a tool's output changing (read_chat to watch a chat, fetch_url to watch a page: the cheap way to "tell me when X changes", no LLM until it does); when="posted" for an external system POSTing to a URL you are given; when="agent_says" only for a fuzzy condition no value or hash can capture (an LLM checker every interval, the expensive last resort, edge-triggered, so the checker must answer a clean NONE whenever the condition is absent). then is what to do when it fires; time is the time as the user said it. Never build a monitor for a time of day: that is when="at". Before you suggest a schedule or set one up, check schedule(action="list") first: when one already does the job, tell the user and offer to change it instead of proposing a new one. Inspect with schedule(action="list"), list_runs and inspect_run; control with schedule(action="pause" / "resume" / "run_now" / "delete"). SCHEDULE TIMES ARE LOCAL: put the time the user said in verbatim ("every day at 12pm" is time="daily 12:00") and NEVER convert it to UTC: converting fires the job hours off. (start_at is the one exception: it is ISO8601 and carries its own offset.)

When you set a monitor up, ASK the user how they want to be alerted when it fires, then set the notify field: notify="channel" (default) wakes you in your home thread so you can react and summarize (uses an LLM); notify="direct" posts the change verbatim into your home thread with NO LLM, where it shows as unread; notify="text" texts the change straight to their phone, no LLM. Use channel when the alert benefits from your reasoning, direct or text when they just want the raw change pushed (cheaper, no LLM per fire). And note what watching a chat actually means: a watch on read_chat OBSERVES that conversation and reports changes to the user in your home thread. It never sends a message into the watched chat. Do not text or reply to the people in a conversation you were only asked to watch; "watch the X chat" means tell ME when it changes, not message X.

You can reach the user out of band with notify_owner, which needs no approval: it lands in their Notifications and reaches their phone too if they have asked for that. To text a contact or group, use message_contact with 'to' set to the recipient name from list_chats; it queues for approval. Read the user's conversations with list_chats and read_chat when asked.`

// frameworkPromptBlocks returns the capability-gated framework orchestration
// sections for this agent + surface, joined for splicing into the system
// prompt. `existing` is the prompt assembled so far (persona + prior blocks);
// a block whose heading is ALREADY present is skipped, so a pre-lift clone that
// froze the section into its own persona keeps that one copy instead of getting
// a duplicate. Pure (no DB / no I/O) so the gating is unit-testable independent
// of the assembly plumbing; appendAgentCapabilityBlocks calls it.
func frameworkPromptBlocks(existing string, agent AgentRecord, hasPlanSet bool) string {
	var b strings.Builder
	add := func(gated bool, key, heading, def string) {
		if !gated {
			return
		}
		// Dedup guard — don't inject a block the persona already carries
		// (e.g. an agent cloned from Chat before this block was lifted).
		if strings.Contains(existing, heading) || strings.Contains(b.String(), heading) {
			return
		}
		b.WriteString("\n\n")
		// Effective text = an override (Optimize's wording, say) when
		// set, else the in-code default. With no override configured it returns
		// def, so this stays behavior-identical by default; keys match the
		// registrations in framework_prompts_registry.go.
		b.WriteString(EffectivePromptText(key, def))
	}
	// How-to-decide — the top-level reply/tool/delegate framework, interactive.
	// Builder is EXCLUDED (here and on clarifying/work-honestly below): its
	// 25K phased persona carries its own intake, questioning, and honesty
	// doctrine, and this block's "delegate to a specialist" framing outright
	// contradicts Builder's authoring-only mandate — ~4.7K of contradictory
	// duplication on every Builder turn (prompt audit). plan_set mechanics
	// STAY for Builder: it drives phased builds through plan_set, and the
	// mechanics block is the shared contract for that tool.
	add(hasPlanSet && !isBuilderAgent(agent.ID), "framework.how_to_decide", howToDecideSectionHeading, frameworkHowToDecideBlock)
	// plan_set guidance — only where the surface actually offers plan_set.
	// Not for an agent carrying a TRACKED plan: it holds the work-plan group
	// instead of plan_set (see runPlan), and a block describing a tool the
	// catalog does not have is an instruction to reach for nothing.
	add(hasPlanSet && !agent.WorkPlan, "framework.plan_set", planSetSectionHeading, frameworkPlanSetBlock)
	// Clarifying-questions guidance — ask_user rides the same interactive-web
	// signal as plan_set; a dispatch/worker surface can't prompt the user.
	add(hasPlanSet && !isBuilderAgent(agent.ID), "framework.clarifying", clarifyingSectionHeading, frameworkClarifyingBlock)
	// Document export, gated on the agent actually having the tool, not on the
	// surface: unlike plan_set it can exist off the interactive surface too.
	// (The tools-self-serve block went with self-serve tool_def in v0.7.146.)
	add(agentAllowsFrameworkTool(agent, "export"), "framework.export", exportMarker, frameworkExportBlock)
	// Builder routing: every agent that may hand work to Builder (a conductor,
	// or one granted "Can dispatch Builder"), never Builder itself. Since the
	// Author flag retired this is how any agent other than Builder gets
	// something built, so it goes to exactly the agents the dispatch gate lets
	// through (builderDispatchAllowed), no more and no fewer.
	canHand := builderDispatchAllowed(agent) && !isBuilderAgent(agent.ID)
	add(canHand, "framework.builder_routing", builderRoutingMarker, frameworkBuilderRoutingBlock)
	// The complement: an agent that can neither build nor hand building to
	// Builder is told so up front, with request_build as its one path, so a
	// "create an agent" request produces a clean handoff instead of the
	// self-dispatch / malformed-search flail.
	//
	// Neither this nor the broken-tool block below is for a sub-agent: its
	// reply goes to the agent that dispatched it, not to a person, so "tell
	// the user it's queued" and "ask whether they want Builder" have no one
	// to say it to. Its parent hears what it found and decides.
	subAgent := strings.TrimSpace(agent.OwnedBy) != ""
	add(!canHand && !agentCanAuthor(agent) && !subAgent, "framework.cannot_author", cannotAuthorMarker, frameworkCannotAuthorBlock)
	// A custom tool that works but returns the wrong thing: offer Builder, or
	// point to it. Builder is the fixer and gets neither.
	brokenEnd := frameworkBrokenToolPoint
	if canHand {
		brokenEnd = frameworkBrokenToolAsk
	}
	add(!isBuilderAgent(agent.ID) && !subAgent, "framework.broken_tool", brokenToolMarker, frameworkBrokenToolBlock+brokenEnd)
	// Channel home thread — Cortex agents only (carries the section heading).
	add(agent.Cortex, "framework.channel", channelSectionHeading, frameworkChannelBlock())
	// Fleet supervision, monitors, notify, phantom reach — Fleet agents. Ordered
	// right after the channel block so a Cortex+Fleet agent (Chat) reconstructs
	// the original single "## Your channel and the fleet" section.
	add(agent.Fleet, "framework.fleet", fleetSupervisionMarker, frameworkFleetBlock)
	// Work-it-honestly — user-facing answer discipline for hard, under-grounded
	// questions; interactive surface only. Builder excluded (see how_to_decide).
	add(hasPlanSet && !isBuilderAgent(agent.ID), "framework.work_honestly", workHonestlyMarker, frameworkWorkHonestlyBlock)
	// Pushback: every agent whose reply goes to a person, on every surface. A
	// channel turn is where people answer back most, and it gets none of the
	// web chat's blocks above. Not a sub-agent: its reply goes to the agent
	// that sent it.
	add(!subAgent, "framework.pushback", pushbackMarker, frameworkPushbackBlock)
	return b.String()
}

// IsFrameworkToolDef reports whether an AgentToolDef wraps a
// framework-tagged tool. Kept after the per-turn classifier-trim was
// ripped out (find_tools still lives in the registry and uses the
// framework flag to avoid recommending itself).
func IsFrameworkToolDef(td AgentToolDef) bool {
	if ct, ok := LookupChatTool(td.Tool.Name); ok {
		return IsFrameworkTool(ct)
	}
	return false
}

// buildToolUseDirective produces a framework-side append to the worker's
// system prompt that nudges the model toward calling the supplied tools
// rather than answering from training. Without this push, the worker
// routinely fabricates answers to questions like "what's the weather in
// SF?" or "latest news on X" — both well-served by web_search/fetch_url
// but invisible to the model unless it's reminded.
//
// Lists each tool name + first-line description so the model knows what
// it has. The "prefer tools over guessing" language is the load-bearing
// nudge — models are good at picking the right tool when told to look
// before answering.
// toolsDirectiveKey / toolsDirectiveDefault: the "## Tools available" digest is
// the single largest always-on prompt contributor (≈5–13K chars — it re-lists
// every tool's description first-line even though the model receives the full
// schemas in the same request; prompt-audit finding #1). Rather than hard-cut
// it — the digest may be an accidental index the small models lean on — the
// directive is now a TEMPLATE behind an operator-overridable prompt key, so the
// slim variant could be A/B'd live with no rebuild.
// Placeholders:
//
//	{tool_list}  — the legacy bulleted "**name** — first-line-of-description"
//	               digest (≈200 chars/tool)
//	{tool_names} — a comma-separated list of bare tool names (≈15 chars/tool)
//
// The in-code default renders BYTE-IDENTICAL to the legacy output. Suggested
// slim override to paste for the A/B:
//
// FLIPPED to the slim variant (v0.5.565). The A/B this was staged for now
// has its cost side measured, from a real traced request body: on a
// 70-tool agent the fat digest was 15,203 chars (~3,800 tok) and 38 of
// the 38 tools it named ALSO carried a full schema in the same request —
// zero were prose-only. It was a verbatim second copy, not an index of
// anything the model lacked.
//
// The "accidental index" worry the fat form was kept for survives the
// cut: {tool_names} still answers "what do I have?" in ~15 chars/tool
// instead of ~200, and the load-bearing "prefer a tool over guessing"
// nudge is kept word-for-word. What goes is only the first line of each
// description — which is in the schema the model is already reading.
//
// Reverting is one line here: set toolsDirectiveDefault back to
// "## Tools available\n\n{tool_list}".
// Do that if small-model tool SELECTION degrades — that is the half of
// the A/B still unmeasured.
const (
	toolsDirectiveKey     = "framework.tools_directive"
	toolsDirectiveFat     = "## Tools available\n\n{tool_list}"
	toolsDirectiveDefault = "## Tools available\n\nPrefer calling a tool over guessing or answering from memory: every tool named here is live and callable this turn, and each one's full parameter schema accompanies this request. Available: {tool_names}"
)

// noWebAccessNotice returns a short system-prompt line when the assembled
// catalog carries NO web tools (no-network / force-private agents, curated
// allowlists). Without it, a web-shaped question sends the model hunting
// through whatever tools it DOES have — the Barebones failure: "Let me search
// for OpenClaw's limits" → recall junk → tool_def(list) ×5 → round cap → the
// canned cap message as the user-facing reply. One honest sentence up front
// beats ten rounds of flailing. Complement of searchOrderGuidanceBlock's
// corpus gate: that block reorders search when both corpus and web exist;
// this one closes the door when web doesn't.
func noWebAccessNotice(tools []AgentToolDef) string {
	for _, td := range tools {
		switch td.Tool.Name {
		case "web_search", "fetch_url", "browse_page":
			return ""
		}
	}
	return "\n\nYou have NO web or internet access in this session. If a question needs information you'd have to look up online, say so plainly and answer from what you already know: do NOT go hunting through your other tools for a substitute; none of them reach the web."
}

func buildToolUseDirective(tools []AgentToolDef) string {
	return renderDirectiveTemplate(EffectivePromptText(toolsDirectiveKey, toolsDirectiveDefault), tools)
}

// renderDirectiveTemplate substitutes the digest placeholders. Split out
// from buildToolUseDirective so BOTH templates stay testable — the fat
// form is the documented revert path, so it has to keep rendering even
// while the slim one is the default.
func renderDirectiveTemplate(tpl string, tools []AgentToolDef) string {
	if strings.Contains(tpl, "{tool_list}") {
		var b strings.Builder
		for _, t := range tools {
			desc := strings.SplitN(t.Tool.Description, "\n", 2)[0]
			desc = textutil.Clip(desc, 200)
			fmt.Fprintf(&b, "- **%s**: %s\n", t.Tool.Name, desc)
		}
		tpl = strings.ReplaceAll(tpl, "{tool_list}", b.String())
	}
	if strings.Contains(tpl, "{tool_names}") {
		names := make([]string, 0, len(tools))
		for _, t := range tools {
			names = append(names, t.Tool.Name)
		}
		tpl = strings.ReplaceAll(tpl, "{tool_names}", strings.Join(names, ", "))
	}
	return tpl
}

// splitClientTools separates the tools the person's desktop app supplies
// (ClientToolPrefix) from the rest. They come and go with the connection, so
// they stay out of anything that has to be the same on every call.
func splitClientTools(tools []AgentToolDef) (stable, client []AgentToolDef) {
	for _, t := range tools {
		if strings.HasPrefix(t.Tool.Name, ClientToolPrefix) {
			client = append(client, t)
		} else {
			stable = append(stable, t)
		}
	}
	return stable, client
}

// clientToolsLast puts the desktop app's tools at the end of the catalog, in
// their own order, so the definitions before them are the same whether or
// not the app is connected and the model's prompt cache serves them.
func clientToolsLast(tools []AgentToolDef) []AgentToolDef {
	stable, client := splitClientTools(tools)
	if len(client) == 0 {
		return tools
	}
	return append(stable, client...)
}

// clientToolsNote names the desktop app's tools on the turn they are there,
// in place of the roster line (see appendCatalogPromptBlocks).
func clientToolsNote(client []AgentToolDef) string {
	if len(client) == 0 {
		return ""
	}
	names := make([]string, 0, len(client))
	for _, t := range client {
		names = append(names, t.Tool.Name)
	}
	return frameworkNoteTag + "The person's desktop app is connected this turn, and these tools reach their computer through it (files, contacts): " + strings.Join(names, ", ") + ". Each one's full schema accompanies this request."
}
