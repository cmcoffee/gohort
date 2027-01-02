package orchestrate

import (
	"context"
	"fmt"
	"strings"

	. "github.com/cmcoffee/gohort/core"

	"github.com/cmcoffee/gohort/core/textutil"
)

// introspectToolDef builds the per-turn `introspect` tool: read-only,
// code-derived self-awareness. It reports what the agent ACTUALLY is —
// configuration, capabilities, channels + cortex, and memory state — read
// straight from the agent record + registries + bindings, so the agent answers
// "what can you do / how are you set up / what are you connected to" from FACT
// instead of imagining it (the same gap behind self-description confabulation).
// Never writes.
func (t *chatTurn) introspectToolDef() AgentToolDef {
	return AgentToolDef{
		Tool: Tool{
			Name:        "introspect",
			Description: "Get accurate, CURRENT details about YOURSELF and your gohort setup, configuration, capabilities (tools/skills/knowledge), channels + cortex, memory state, and the requests you or your sub-agents made that are waiting for the owner's approval, read straight from the framework. Use it to answer \"what can you do?\" / \"how are you set up?\" / \"what are you connected to?\" / \"what is waiting on me?\" from FACT instead of guessing, and to check your own config before acting. Pending requests change whenever the owner acts on them: check them here, never from memory or a saved note. Read-only.",
			Parameters: map[string]ToolParam{
				"section": {Type: "string", Description: "Optional. Which slice to report: \"identity\", \"capabilities\", \"channels\", \"memory\", \"schedules\", \"requests\" (waiting for the owner's approval), \"safeguards\" (what guards against instructions planted in outside content, as set on you, and what happened on this turn), or \"all\" (default). Omit for the full picture."},
			},
			Caps: []Capability{CapRead},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			section := strings.ToLower(strings.TrimSpace(stringArg(args, "section")))
			if section == "" {
				section = "all"
			}
			want := func(s string) bool { return section == "all" || section == s }
			a := t.agent
			var b strings.Builder

			if want("identity") {
				b.WriteString("## Identity\n")
				b.WriteString("- Name: " + chFirst(a.Name, a.ID) + "\n")
				if d := strings.TrimSpace(a.Description); d != "" {
					b.WriteString("- Description: " + d + "\n")
				}
				typeBits := []string{}
				if a.Cortex {
					typeBits = append(typeBits, "Cortex (persistent home thread) ON")
				} else {
					typeBits = append(typeBits, "Cortex OFF")
				}
				if a.Fleet {
					typeBits = append(typeBits, "Fleet (delegation + scheduling) ON")
				}
				b.WriteString("- Type: " + strings.Join(typeBits, "; ") + "\n")
				mode := a.MemoryMode
				if mode == "" {
					mode = memoryModeAgent
				}
				b.WriteString("- Memory mode: " + mode + "\n")
				if r := strings.TrimSpace(a.Rules); r != "" {
					b.WriteString("- Rules (always applied):\n")
					for _, item := range ruleItems(r) {
						b.WriteString("    - " + item[0] + "\n")
						for _, line := range item[1:] {
							b.WriteString("      " + line + "\n")
						}
					}
				}
				b.WriteString("\n")
			}

			if want("capabilities") {
				b.WriteString("## Capabilities\n")
				if len(a.AllowedTools) == 0 {
					b.WriteString("- Tools: default pool (every read + network tool)\n")
				} else {
					b.WriteString("- Tools (allowlist): " + strings.Join(a.AllowedTools, ", ") + "\n")
				}
				// The allowlist is NOT the whole catalog. Capability toolsets
				// (authoring, conductor) and per-session credential tools are
				// appended AFTER allowlist filtering, so they never appear in
				// AllowedTools. Reporting the allowlist alone as "Capabilities"
				// told Builder it had no tool_def — it read its own record,
				// believed it, and told the user to report a framework bug.
				// An introspection surface that under-reports is worse than
				// none: the model trusts it over its own tool array.
				for _, extra := range effectiveExtraToolsets(a) {
					b.WriteString("- " + extra + "\n")
				}
				if len(a.AllowedSkills) == 0 {
					b.WriteString("- Skills: none attached\n")
				} else {
					name := map[string]string{}
					for _, sk := range t.agentSkills() {
						name[sk.ID] = sk.Name
					}
					var ss []string
					for _, id := range a.AllowedSkills {
						ss = append(ss, chFirst(name[id], id))
					}
					b.WriteString("- Skills: " + strings.Join(ss, ", ") + "\n")
				}
				if len(a.AttachedCollections) == 0 {
					b.WriteString("- Knowledge collections: none explicitly attached\n")
				} else {
					cname := map[string]string{}
					for _, c := range listCollections(t.udb, t.user) {
						cname[c.ID] = c.Name
					}
					var cs []string
					for _, id := range a.AttachedCollections {
						cs = append(cs, chFirst(cname[id], id))
					}
					b.WriteString("- Knowledge collections: " + strings.Join(cs, ", ") + "\n")
				}
				b.WriteString("\n")
			}

			if want("channels") {
				b.WriteString("## Channels & cortex\n")
				chans := ListChannelsForAgent(RootDB, t.user, a.ID)
				switch {
				case a.Cortex && len(chans) == 1:
					b.WriteString("- Cortex ON with one channel → that channel RELAYS into your cortex; the conversation (in + out) lives in your cortex thread, not a separate channel thread.\n")
				case a.Cortex:
					b.WriteString("- Cortex ON with multiple channels → each channel keeps its own per-room thread and feeds your cortex digests.\n")
				default:
					b.WriteString("- Cortex OFF → channels (if any) use per-room threads.\n")
				}
				if len(chans) == 0 {
					b.WriteString("- No channels bound.\n")
				} else {
					for _, ch := range chans {
						parts := []string{chFirst(ch.Name, ch.Address, ch.ID)}
						if ch.Service != "" {
							parts = append(parts, ServiceDisplayName(ch.Service))
						} else {
							parts = append(parts, "inert (no source hooked)")
						}
						dir := strings.TrimSpace(ch.Direction)
						if dir == "" {
							dir = "bidirectional"
						}
						parts = append(parts, "direction="+dir)
						if ch.AutoReply {
							parts = append(parts, "auto-reply")
						}
						if strings.TrimSpace(ch.Gatekeeper) != "" {
							parts = append(parts, "gatekeeper set")
						}
						b.WriteString("- " + strings.Join(parts, " - ") + "\n")
					}
					// Reply-routing grounding — matches the per-turn [CHANNEL CONTEXT]
					// note on each inbound: a reply goes BACK to the conversation it
					// came from automatically; reaching anyone else is a separate send.
					b.WriteString("- Reply routing: when a message reaches you on a channel, your reply is delivered straight back to that same conversation automatically, no tool needed, and you're already \"on\" it. Reaching a DIFFERENT person or channel is a separate, proactive outbound message (which may be gated).\n")
				}
				b.WriteString("\n")
			}

			if want("memory") {
				b.WriteString("## Memory & state\n")
				facts := ListMemoryFacts(t.udb, factsNamespace(a.ID))
				b.WriteString(fmt.Sprintf("- Explicit memory (always-in-prompt saved facts): %d\n", len(facts)))
				if ents, edges := GraphCounts(t.udb, factsNamespace(a.ID)); ents > 0 || edges > 0 {
					b.WriteString(fmt.Sprintf("- Graph memory (entities + relationships, via link_entities / recall_about): %d entities, %d edges\n", ents, edges))
				}
				b.WriteString(t.introspectKV())
				if a.Cortex {
					if sess, ok := loadChatSession(t.udb, a.ID, cortexSessionID(a.ID)); ok && len(sess.Messages) > 0 {
						obs := 0
						for _, m := range sess.Messages {
							if strings.TrimSpace(m.ReportFrom) != "" {
								obs++
							}
						}
						b.WriteString(fmt.Sprintf("- Cortex thread: %d message(s), %d observation card(s)\n", len(sess.Messages), obs))
					} else {
						b.WriteString("- Cortex thread: empty\n")
					}
				}
				b.WriteString("\n")
			}

			// The owner's monitors, runs and recurring tasks, as the schedule
			// tool lists them: theirs to see (ownerOnlyFleetTools).
			if want("schedules") && !t.ownerOnTurn() {
				b.WriteString("## Scheduled runs & monitors\n- Scheduled runs and monitors are the agent owner's to see, not shown on this turn.\n\n")
			} else if want("schedules") {
				b.WriteString("## Scheduled runs & monitors\n")
				// Event monitors / bridges that WAKE this agent — WakeAgent scoping
				// (empty WakeAgent = the default chat agent), matching the per-agent
				// console pane. These are the recurring watches feeding you.
				monCount := 0
				for _, m := range ListEventMonitors(RootDB, t.user) {
					wake := m.WakeAgent
					if wake == "" {
						wake = "seed-chat"
					}
					if wake != a.ID {
						continue
					}
					monCount++
					state := "active"
					if m.Paused {
						state = "paused"
					}
					if lbl := m.FireLabel(); lbl != "" {
						state += ", " + lbl
					}
					fmt.Fprintf(&b, "- monitor %q: %s, %s, %s\n", m.Name, m.Kind, monitorCadence(m), state)
				}
				if monCount == 0 {
					b.WriteString("- No event monitors / bridges wake you.\n")
				}
				// Standing agents that RUN as this agent on a schedule (AgentID) —
				// your scheduled runs.
				runCount := 0
				for _, sa := range ListStandingAgents(RootDB, t.user) {
					if sa.AgentID != a.ID {
						continue
					}
					runCount++
					state := "active"
					if sa.Paused {
						state = "paused"
					}
					fmt.Fprintf(&b, "- scheduled run %q: %s, %s\n", sa.Name, StandingScheduleLabel(sa), state)
				}
				if runCount == 0 {
					b.WriteString("- No scheduled runs (standing agents) run as you.\n")
				}
				// Recurring tasks (schedule, when="every" with no agent named) that post back into your
				// own sessions on an interval. Distinct from monitors (wake-on-change)
				// and standing runs (scheduled) — this is the third scheduling surface,
				// scoped by the agent that runs it.
				recCount := 0
				for _, rt := range listAgentRecurringTasks(t.user, a.ID) {
					recCount++
					fmt.Fprintf(&b, "- recurring task, %s, %d fire(s) so far: %s\n",
						recurringDetail(rt.Payload), rt.Payload.FireCount, firstLineLabel(rt.Payload.Prompt))
				}
				if recCount == 0 {
					b.WriteString("- No recurring tasks post into your sessions.\n")
				}
				if monCount > 0 || runCount > 0 || recCount > 0 {
					b.WriteString("- Before creating a new bridge/monitor/scheduled run/recurring task, check this list so you don't duplicate one that already exists.\n")
				}
				b.WriteString("\n")
			}

			if want("requests") {
				b.WriteString(t.pendingRequestsSection())
			}
			if want("safeguards") {
				b.WriteString(t.safeguardsSection())
			}

			out := strings.TrimSpace(b.String())
			if out == "" {
				return "Unknown section, use one of: identity, capabilities, channels, memory, schedules, requests, safeguards, all.", nil
			}
			return out, nil
		},
	}
}

// effectiveExtraToolsets describes the toolsets an agent receives ON TOP of
// its AllowedTools allowlist, so an introspection answer matches the catalog
// the model is actually holding.
//
// These are appended by the runner after allowlist filtering (see the
// agentCanAuthor / Fleet branches in buildTurnTools), which is why none of
// them appear in the record's allowlist. Kept as prose rather than a tool
// enumeration because the exact membership is assembled per session; the
// point is to stop the model concluding "absent from the allowlist" means
// "absent from my catalog".
func effectiveExtraToolsets(a AgentRecord) []string {
	var out []string
	if agentCanAuthor(a) {
		out = append(out, "Authoring toolset (always on for Builder): tool_def, create_agent, update_agent, clone_agent, "+
			"delete_agent, add_tool, skill_def, app_def, survey, bulletins (create a board; allow_poster gives an agent "+
			"bulletin_board, to post and clear), plus credential drafting. schedule sits in the load-before-use index: load_tool it. "+
			"These are appended to the catalog AFTER allowlist filtering, so they never appear in the allowlist "+
			"above: its absence there says nothing about whether you can call them. "+
			"Check the tool list you were actually given this turn: if tool_def is there, use it. "+
			"They are withheld only when the turn runs as someone other than this agent's owner.")
	}
	if a.Fleet {
		out = append(out, "Conductor toolset (capability granted), APPENDED beyond the allowlist above: "+
			"delegation, standing-agent scheduling, event monitors, and the run ledger.")
	}
	out = append(out, "Credential-backed fetch tools are added per session for any credential this agent may use; "+
		"framework tools (plan_set, respond_directly, stay_silent, keep_going) are always present.")
	return out
}

// ownerOnTurn reports whether the person this turn answers is the agent's
// owner: not someone it is shared with, a person outside gohort, or a
// contact writing in on a channel.
func (t *chatTurn) ownerOnTurn() bool {
	if !t.runByOwner() {
		return false
	}
	return t.requesterChannel == "" || t.requesterOwnerHandle
}

// runByOwner reports whether the person this turn runs for owns its agent:
// the one answer every owner-only part of a turn goes by. An agent with no
// owner set, or a built-in one ("system"), is the person's own only in their
// own store. Bound to somebody else's shared app (storeOwner) it is not the
// viewer's, or Builder's authoring tools went to whoever the app was shared
// with; and no agent is an outside visitor's.
//
// Nor is work someone else started (the non-owner mark: a contact on a
// channel, a webhook, a person using a shared app), which often runs as the
// owner's account: the account says nothing about who asked
// (authoring_requester.go).
func (t *chatTurn) runByOwner() bool {
	if t == nil || t.outsideAudience() || nonOwnerRequester(t.ctx) {
		return false
	}
	if t.ownerUser != "" && t.ownerUser != t.user {
		return false
	}
	if s := t.agent.storeOwner; s != "" && s != t.user {
		return false
	}
	o := t.agent.Owner
	return o == "" || o == seedOwner || o == t.user
}

// safeguardsSection is introspect's "safeguards": how this agent is set
// against instructions planted in outside content, and what happened on this
// turn. The settings are the owner's to see. Told to anyone else, "scanning
// is off here" is a map for whoever wants to plant something, so they hear
// only that safeguards apply. How each one works is gohort_help's, for anyone.
func (t *chatTurn) safeguardsSection() string {
	a := t.agent
	var b strings.Builder
	b.WriteString("## Safeguards on this agent\n")
	if t.ownerOnTurn() {
		onOff := map[bool]string{true: "ON", false: "OFF"}
		scan := "- Scan of what your tools bring back: " + onOff[scansToolResults(a)]
		if isAppAgent(a.ID) {
			scan += " (always, for an agent an app runs)"
		}
		b.WriteString(scan + "\n")
		if scansToolResults(a) {
			b.WriteString("- Scanned: every tool that reaches outside")
			if len(a.ScanToolsAdd) > 0 {
				b.WriteString(", plus " + strings.Join(a.ScanToolsAdd, ", "))
			}
			if len(a.ScanToolsSkip) > 0 {
				b.WriteString("; skipped: " + strings.Join(a.ScanToolsSkip, ", "))
			}
			b.WriteString("\n")
			if len(a.ScanTrustedSources) > 0 {
				b.WriteString("- Trusted sources, never scanned: " + strings.Join(a.ScanTrustedSources, ", ") + "\n")
			}
			// The same rule as resolveScanBlocks: listed tools withhold
			// whatever the action says; with none listed, block withholds all.
			blocksAll := strings.EqualFold(strings.TrimSpace(a.ScanAction), scanActionBlock) && len(a.ScanBlockTools) == 0
			switch {
			case len(a.ScanBlockTools) > 0:
				b.WriteString("- A flagged result is withheld from " + strings.Join(a.ScanBlockTools, ", ") + "; from other tools it is delivered, marked\n")
			case blocksAll:
				b.WriteString("- A flagged result is withheld\n")
			default:
				b.WriteString("- A flagged result is delivered, marked\n")
			}
			if a.ScanAppealable && (blocksAll || len(a.ScanBlockTools) > 0) {
				b.WriteString("- You may appeal a withheld result once per turn, by citing the user's own words\n")
			}
		}
		b.WriteString("- Check of your actions after something is flagged: " + onOff[taintChecksActions(a)])
		if !taintChecksActions(a) {
			b.WriteString(" (your owner turned it off)")
		}
		b.WriteString("\n")
		if strings.TrimSpace(a.Guardrails) != "" {
			b.WriteString("- Guardrails: set by your owner, checked on each request, action and reply\n")
		} else {
			b.WriteString("- Guardrails: none set by your owner\n")
		}
		b.WriteString("- Your owner sets these in your Security settings.\n")
	} else {
		b.WriteString("- Safeguards apply to you. Your owner sets them, and they are not shown on this turn.\n")
	}
	b.WriteString("- Always on: outside content and other agents' answers reach you fenced and defanged, " +
		"a note you save while reading outside content is marked, and a flag goes with work you hand to another agent. " +
		"Each reply is checked before it reaches the user, and tool calls that keep going nowhere are stopped. " +
		"Tools marked Ask, and changes to what already exists, ask first.\n")
	// Tainted, not the scan's count: a flag also arrives with handed-over
	// work and with a recalled finding, where no scan ran on this turn.
	if t.turnTainted() || t.scanDetectionCount() > 0 {
		fmt.Fprintf(&b, "- This turn: something read on it was flagged, so your sends, posts and fetches are checked against the user's request; %d stopped so far.\n", t.taintBlockCount())
	} else {
		b.WriteString("- This turn: nothing flagged.\n")
	}
	b.WriteString("- How each of these works: ask gohort_help.\n\n")
	return b.String()
}

// pendingRequestMax is the most of one request's description the section
// shows: a queued message carries its whole text.
const pendingRequestMax = 300

// pendingRequestsSection is introspect's "requests": what this agent or one of
// its sub-agents asked for that is waiting on the owner (a change Builder would
// make for work it sent, a handoff, a message, a rule), and what was asked in
// its own conversations, worded as the Requests tab words it
// (approvalDisplay). Read from the queue itself, so the answer is what is
// there now rather than a note the agent kept. Only the agent's owner sees
// them: a request is the owner's to decide, and the queue is the owner's.
func (t *chatTurn) pendingRequestsSection() string {
	var b strings.Builder
	b.WriteString("## Requests waiting for the owner's approval\n")
	a := t.agent
	if !t.ownerOnTurn() {
		b.WriteString("- Pending requests are the agent owner's to see, not shown on this turn.\n\n")
		return b.String()
	}
	family := agentFamilyIDs(t.udb, t.user, a.ID)
	n := 0
	for _, r := range ListAuthorizations(RootDB, t.user) {
		if !requestConcerns(r, family) {
			continue
		}
		who, what := approvalDisplay(t.udb, t.user, r)
		what = strings.Join(strings.Fields(what), " ")
		if len(what) > pendingRequestMax {
			what = strings.TrimSpace(textutil.HeadBytes(what, pendingRequestMax)) + "..."
		}
		fmt.Fprintf(&b, "- %s: %s (asked %s)\n", chFirst(strings.TrimSpace(who), "an agent"), what, r.Requested.Local().Format("Jan 2 3:04 PM"))
		n++
	}
	if n == 0 {
		b.WriteString("- Nothing you or your sub-agents asked for is waiting.\n")
	} else {
		fmt.Fprintf(&b, "- %d waiting. Only the owner approves or denies these, on the Requests tab; you cannot, so point them there.\n", n)
	}
	b.WriteString("\n")
	return b.String()
}

// requestConcerns reports whether a queued request belongs to an agent family:
// asked by one of them (FromAgent: the agent that sent Builder, for a change
// Builder queued), asked in one of their conversations (FromThreadAgent), or
// about one of them (Agent: the asking agent for a message or a rule, the
// target of a handoff).
func requestConcerns(r Authorization, family map[string]bool) bool {
	for _, id := range []string{r.FromAgent, r.FromThreadAgent, r.Agent} {
		if id = strings.TrimSpace(id); id != "" && family[id] {
			return true
		}
	}
	return false
}
