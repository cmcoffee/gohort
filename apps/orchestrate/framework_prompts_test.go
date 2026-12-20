package orchestrate

import "strings"
import "testing"

import core "github.com/cmcoffee/gohort/core"

func chatSeed(t *testing.T) AgentRecord {
	t.Helper()
	for _, s := range coreSeedAgents() {
		if s.Name == "Chat" {
			return s
		}
	}
	t.Fatal("Chat seed not found in coreSeedAgents()")
	return AgentRecord{}
}

// The plan_set guidance must be LIFTED OUT of the Chat seed persona — no longer
// hand-authored into the one seed that happened to carry it.
func TestPlanSetSectionRemovedFromChatSeed(t *testing.T) {
	if strings.Contains(chatSeed(t).OrchestratorPrompt, planSetSectionHeading) {
		t.Fatalf("Chat seed still contains %q — it should be lifted into framework_prompts.go", planSetSectionHeading)
	}
}

// ...and re-injected by the framework block on any surface that actually offers
// plan_set (the web chat surface passes hasPlanSet=true), so the behavior the
// Chat agent had is preserved — and Research/Knowledge/user agents now inherit
// it too.
func TestFrameworkInjectsPlanSetWhenSurfaceHasIt(t *testing.T) {
	got := frameworkPromptBlocks("", chatSeed(t), true)
	if !strings.Contains(got, planSetSectionHeading) {
		t.Fatalf("framework blocks missing %q when hasPlanSet=true", planSetSectionHeading)
	}
}

// ...and gated OFF where the surface has no plan_set (dispatch passes false), so
// an agent is never told to use a tool the surface can't give it.
func TestFrameworkOmitsPlanSetWhenSurfaceLacksIt(t *testing.T) {
	// Check the section HEADING, not the bare word "plan_set" — other blocks
	// (Builder-routing) legitimately mention plan_set in prose.
	if strings.Contains(frameworkPromptBlocks("", chatSeed(t), false), planSetSectionHeading) {
		t.Fatal("plan_set section leaked onto a surface without plan_set (hasPlanSet=false)")
	}
}

// Clarifying-questions guidance must be LIFTED OUT of the Chat seed persona.
func TestClarifyingRemovedFromChatSeed(t *testing.T) {
	if strings.Contains(chatSeed(t).OrchestratorPrompt, clarifyingSectionHeading) {
		t.Fatalf("Chat seed still contains %q", clarifyingSectionHeading)
	}
}

// ...injected on the interactive surface (hasPlanSet true), gated off otherwise.
func TestFrameworkGatesClarifyingOnInteractiveSurface(t *testing.T) {
	if !strings.Contains(frameworkPromptBlocks("", chatSeed(t), true), clarifyingSectionHeading) {
		t.Fatal("clarifying block missing when hasPlanSet=true")
	}
	if strings.Contains(frameworkPromptBlocks("", chatSeed(t), false), clarifyingSectionHeading) {
		t.Fatal("clarifying block leaked onto a non-interactive surface (hasPlanSet=false)")
	}
}

// export must be LIFTED OUT of the Chat seed persona, and the retired
// tools-self-serve block must not have been left behind in it.
func TestToolBlocksRemovedFromChatSeed(t *testing.T) {
	p := chatSeed(t).OrchestratorPrompt
	if strings.Contains(p, "**Tools are self-serve.") {
		t.Fatal("Chat seed still tells agents to build their own tools")
	}
	if strings.Contains(p, exportMarker) {
		t.Fatalf("Chat seed still contains the export block (%q)", exportMarker)
	}
}

// Default-pool agent (empty AllowedTools, like Chat) has export, so its block
// injects. No agent is told to build its own tools any more (v0.7.146).
func TestFrameworkInjectsToolBlocksForDefaultPool(t *testing.T) {
	got := frameworkPromptBlocks("", chatSeed(t), true)
	if strings.Contains(got, "**Tools are self-serve.") {
		t.Fatal("an agent was told tools are self-serve; tools go through Builder now")
	}
	if !strings.Contains(got, exportMarker) {
		t.Fatal("export block missing for a default-pool agent")
	}
}

// A restricted allowlist gates the export block on membership, so an agent is
// never told to reach for a tool it does not have.
func TestFrameworkGatesToolBlocksOnAllowlist(t *testing.T) {
	without := AgentRecord{ID: "restricted", AllowedTools: []string{"web_search"}}
	if strings.Contains(frameworkPromptBlocks("", without, true), exportMarker) {
		t.Fatal("export block appeared for an agent whose allowlist lacks export")
	}
	with := AgentRecord{ID: "exporting", AllowedTools: []string{"export"}}
	if !strings.Contains(frameworkPromptBlocks("", with, true), exportMarker) {
		t.Fatal("export block missing for an agent that allowlists export")
	}
}

// Channel + fleet supervision must be LIFTED OUT of the Chat seed persona.
func TestChannelFleetRemovedFromChatSeed(t *testing.T) {
	p := chatSeed(t).OrchestratorPrompt
	if strings.Contains(p, channelSectionHeading) {
		t.Fatalf("Chat seed still contains the channel block (%q)", channelSectionHeading)
	}
	if strings.Contains(p, fleetSupervisionMarker) {
		t.Fatalf("Chat seed still contains the fleet block (%q)", fleetSupervisionMarker)
	}
}

// The channel block is gated on Cortex; the fleet block on Fleet. A Cortex-only
// agent gets the home-thread guidance but not fleet supervision, and vice-versa.
func TestFrameworkGatesChannelAndFleetIndependently(t *testing.T) {
	cortexOnly := AgentRecord{ID: "cx", Cortex: true}
	got := frameworkPromptBlocks("", cortexOnly, false)
	if !strings.Contains(got, channelSectionHeading) {
		t.Fatal("channel block missing for a Cortex agent")
	}
	if strings.Contains(got, fleetSupervisionMarker) {
		t.Fatal("fleet block leaked onto a non-Fleet agent")
	}

	fleetOnly := AgentRecord{ID: "fl", Fleet: true}
	got = frameworkPromptBlocks("", fleetOnly, false)
	if !strings.Contains(got, fleetSupervisionMarker) {
		t.Fatal("fleet block missing for a Fleet agent")
	}
	if strings.Contains(got, channelSectionHeading) {
		t.Fatal("channel block leaked onto a non-Cortex agent")
	}
}

// Chat (Cortex+Fleet) reconstructs the original single section: the heading, then
// the channel paragraph, then the fleet paragraphs, in order.
func TestChatReconstructsChannelThenFleet(t *testing.T) {
	got := frameworkPromptBlocks("", chatSeed(t), true)
	ch := strings.Index(got, channelSectionHeading)
	fl := strings.Index(got, fleetSupervisionMarker)
	if ch < 0 || fl < 0 {
		t.Fatalf("expected both channel and fleet blocks for Chat (ch=%d fl=%d)", ch, fl)
	}
	if ch > fl {
		t.Fatal("channel heading should precede the fleet block, matching the original section order")
	}
}

// How-to-decide and Work-it-honestly must be LIFTED OUT of the Chat seed.
func TestHowToDecideAndWorkHonestlyRemovedFromChatSeed(t *testing.T) {
	p := chatSeed(t).OrchestratorPrompt
	if strings.Contains(p, howToDecideSectionHeading) {
		t.Fatalf("Chat seed still contains %q", howToDecideSectionHeading)
	}
	if strings.Contains(p, workHonestlyMarker) {
		t.Fatalf("Chat seed still contains %q", workHonestlyMarker)
	}
}

// ...injected on the interactive surface, gated off otherwise.
func TestFrameworkGatesHowToDecideAndWorkHonestly(t *testing.T) {
	on := frameworkPromptBlocks("", chatSeed(t), true)
	if !strings.Contains(on, howToDecideSectionHeading) || !strings.Contains(on, workHonestlyMarker) {
		t.Fatal("how-to-decide / work-honestly missing when hasPlanSet=true")
	}
	off := frameworkPromptBlocks("", chatSeed(t), false)
	if strings.Contains(off, howToDecideSectionHeading) || strings.Contains(off, workHonestlyMarker) {
		t.Fatal("how-to-decide / work-honestly leaked onto a non-interactive surface")
	}
}

// Milestone: with every framework block lifted, the Chat seed persona is now
// pure voice — no "## " framework sections and none of the lifted markers.
func TestChatSeedIsPurePersona(t *testing.T) {
	p := chatSeed(t).OrchestratorPrompt
	if strings.Contains(p, "\n## ") || strings.HasPrefix(p, "## ") {
		t.Fatalf("Chat seed still contains a '## ' framework section:\n%s", p)
	}
	for _, marker := range []string{
		planSetSectionHeading, clarifyingSectionHeading,
		exportMarker, builderRoutingMarker, channelSectionHeading,
		fleetSupervisionMarker, howToDecideSectionHeading, workHonestlyMarker,
	} {
		if strings.Contains(p, marker) {
			t.Fatalf("Chat seed still contains lifted marker %q", marker)
		}
	}
}

// dispatchBriefHint turns an agent's intake_form into a "put this in the brief"
// cue: required markers, a document note for file fields, buttons skipped, and
// "" when there's no form.
func TestDispatchBriefHint(t *testing.T) {
	if got := dispatchBriefHint(AgentRecord{}); got != "" {
		t.Fatalf("no intake form should give empty hint, got %q", got)
	}
	a := AgentRecord{IntakeForm: IntakeFormSpec{
		{Name: "company", Label: "Company name", Required: true},
		{Name: "audience", Label: "Target audience"},
		{Name: "resume", Label: "Resume", Type: "file"},
		{Name: "go", Label: "Submit", Type: "button"},
	}}
	got := dispatchBriefHint(a)
	for _, want := range []string{
		"Company name (required)", "Target audience", "Resume (as document text)",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("hint missing %q; got %q", want, got)
		}
	}
	if strings.Contains(got, "Submit") {
		t.Fatalf("button field should be skipped; got %q", got)
	}
}

// Every lifted framework block should be registered (with non-empty text) so
// overrides and tuning reach it. Catches a dropped reg() or an emptied const.
func TestFrameworkBlocksAreRegistered(t *testing.T) {
	have := map[string]core.PromptBlock{}
	for _, b := range core.AllPromptBlocks() {
		have[b.Key] = b
	}
	for _, key := range []string{
		"framework.how_to_decide", "framework.plan_set", "framework.clarifying",
		"framework.work_honestly", "framework.pushback", "framework.export",
		"framework.builder_routing", "framework.channel", "framework.fleet",
	} {
		b, ok := have[key]
		if !ok {
			t.Errorf("framework block %q is not registered", key)
			continue
		}
		if strings.TrimSpace(b.Text) == "" {
			t.Errorf("framework block %q registered with empty text", key)
		}
	}
}

func seedNamed(t *testing.T, name string) AgentRecord {
	t.Helper()
	for _, s := range coreSeedAgents() {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("seed %q not found in coreSeedAgents()", name)
	return AgentRecord{}
}

// Builder-routing guidance must be LIFTED OUT of the Chat seed persona.
func TestBuilderRoutingRemovedFromChatSeed(t *testing.T) {
	if strings.Contains(chatSeed(t).OrchestratorPrompt, builderRoutingMarker) {
		t.Fatalf("Chat seed still contains the Builder-routing block (%q)", builderRoutingMarker)
	}
}

// ...and injected for a delegating (Fleet) agent that is not Builder — Chat has
// Fleet: true, so its behavior is preserved and Research/user fleet agents now
// inherit it too.
func TestFrameworkInjectsBuilderRoutingForFleetAgent(t *testing.T) {
	chat := chatSeed(t)
	if !chat.Fleet {
		t.Fatal("precondition: Chat seed expected to have Fleet: true")
	}
	if !strings.Contains(frameworkPromptBlocks("", chat, true), builderRoutingMarker) {
		t.Fatal("Builder-routing block missing for a Fleet, non-Builder agent")
	}
}

// ...but NOT for Builder itself — routing the authoring agent to itself is
// nonsense.
func TestFrameworkOmitsBuilderRoutingForBuilder(t *testing.T) {
	builder := seedNamed(t, "Builder")
	if !isBuilderAgent(builder.ID) {
		t.Fatalf("precondition: %q expected to be the Builder seed", builder.ID)
	}
	if strings.Contains(frameworkPromptBlocks("", builder, true), builderRoutingMarker) {
		t.Fatal("Builder-routing block leaked onto Builder itself")
	}
}

// ...and NOT for a non-delegating (no-Fleet) agent — it has no way to hand work
// to Builder, so the guidance is noise.
func TestFrameworkOmitsBuilderRoutingWithoutFleet(t *testing.T) {
	a := AgentRecord{ID: "some-agent", Fleet: false}
	if strings.Contains(frameworkPromptBlocks("", a, true), builderRoutingMarker) {
		t.Fatal("Builder-routing block appeared for a non-Fleet agent")
	}
}

// Dedup guard: a pre-lift clone froze the section into its own persona. The
// framework must NOT inject a second copy — the block already present in the
// prompt-so-far wins.
func TestFrameworkDoesNotDuplicateBlockAlreadyInPersona(t *testing.T) {
	existing := "Some cloned persona text\n\n" + frameworkPlanSetBlock + "\n\nmore text"
	// Non-Fleet agent so only the plan_set block is in play (Builder-routing is
	// Fleet-gated); its heading is already in `existing`, so it must NOT repeat.
	a := AgentRecord{ID: "clone-x", Fleet: false}
	if got := frameworkPromptBlocks(existing, a, true); strings.Contains(got, planSetSectionHeading) {
		t.Fatalf("framework injected a duplicate plan_set block; got:\n%s", got)
	}
}

// A non-Fleet, non-Builder agent (e.g. a channel agent) can't route authoring to
// Builder and has no authoring tools — so it must be TOLD it can't create
// agents, up front, or it flails (self-dispatch loop, malformed search) when
// asked to. Chat (Fleet) must NOT get this block; it gets Builder-routing.
func TestFrameworkFlagsCannotAuthorOnNonFleetAgent(t *testing.T) {
	channelAgent := AgentRecord{ID: "chan1", Name: "Moltbook", Cortex: true, Fleet: false}
	got := frameworkPromptBlocks("", channelAgent, true)
	if !strings.Contains(got, cannotAuthorMarker) {
		t.Error("a non-Fleet agent must be flagged that it cannot author")
	}
	if strings.Contains(got, builderRoutingMarker) {
		t.Error("a non-Fleet agent has no Builder-routing path — that block must not appear")
	}

	// The Fleet Chat seed is the inverse: routes to Builder, never told it can't.
	chat := frameworkPromptBlocks("", chatSeed(t), true)
	if strings.Contains(chat, cannotAuthorMarker) {
		t.Error("a Fleet agent CAN route to Builder — must not get the can't-author block")
	}
	if !strings.Contains(chat, builderRoutingMarker) {
		t.Error("a Fleet agent should get the Builder-routing block")
	}
}

// A tool that runs but returns the wrong thing is a defect to take to
// Builder, not one to engineer around. Every agent but Builder is told so,
// with the offer where it can hand work to Builder and a pointer where not.
func TestFrameworkNamesAWrongResultAsABrokenTool(t *testing.T) {
	fleet := frameworkPromptBlocks("", chatSeed(t), true)
	if !strings.Contains(fleet, brokenToolMarker) || !strings.Contains(fleet, frameworkBrokenToolAsk) {
		t.Fatal("a Fleet agent should be told to offer a Builder fix for a wrong result")
	}
	plain := frameworkPromptBlocks("", AgentRecord{ID: "some-agent", DispatchMode: dispatchNone}, true)
	if !strings.Contains(plain, brokenToolMarker) || strings.Contains(plain, frameworkBrokenToolAsk) || !strings.Contains(plain, "if they open it there") {
		t.Fatal("an agent that cannot hand work to Builder should point the user there")
	}
	if strings.Contains(frameworkPromptBlocks("", seedNamed(t, "Builder"), true), brokenToolMarker) {
		t.Fatal("Builder fixes tools; the block is not for it")
	}
}

// The pushback rule reaches every agent a person talks to, on the channel
// surface as well as the web, where the web chat's other blocks do not go,
// and not a sub-agent, whose reply goes to the agent that sent it.
func TestFrameworkGivesThePushbackRuleWhereAPersonReads(t *testing.T) {
	agent := AgentRecord{ID: "a-pb", Name: "Pebble"}
	if web := frameworkPromptBlocks("", agent, true); !strings.Contains(web, pushbackMarker) {
		t.Error("the web chat lacks the pushback rule")
	}
	if channel := frameworkPromptBlocks("", agent, false); !strings.Contains(channel, pushbackMarker) {
		t.Error("a channel turn lacks the pushback rule")
	}
	sub := AgentRecord{ID: "a-sub", Name: "Scout", OwnedBy: "a-pb"}
	if got := frameworkPromptBlocks("", sub, false); strings.Contains(got, pushbackMarker) {
		t.Error("a sub-agent got the pushback rule")
	}
	for _, c := range []string{"\u2014", "\u2026"} {
		if strings.Contains(frameworkPushbackBlock, c) {
			t.Errorf("the pushback rule carries %q", c)
		}
	}
}
