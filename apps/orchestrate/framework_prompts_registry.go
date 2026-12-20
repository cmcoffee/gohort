package orchestrate

import . "github.com/cmcoffee/gohort/core"

// Register the capability-gated framework blocks (framework_prompts.go). The
// assembler reads each block's effective text by these Keys (an override when
// one is set, else the const registered here), so a block registered here can
// be worded per model and tuned by Optimize.
func init() {
	reg := func(key, title, category, gate, text string) {
		RegisterPromptBlock(PromptBlock{Key: key, Title: title, Category: category, Gate: gate, Text: text})
	}
	reg("framework.how_to_decide", "How to decide", "Orchestration", "Interactive surface", frameworkHowToDecideBlock)
	reg("framework.plan_set", "Inline tools vs plan_set", "Orchestration", "Interactive surface (plan_set)", frameworkPlanSetBlock)
	reg("framework.clarifying", "Asking clarifying questions", "Orchestration", "Interactive surface (ask_user)", frameworkClarifyingBlock)
	reg("framework.work_honestly", "Work it honestly", "Orchestration", "Interactive surface", frameworkWorkHonestlyBlock)
	reg("framework.pushback", "When someone says you got something wrong", "Orchestration", "Every surface, not a sub-agent", frameworkPushbackBlock)
	reg("framework.export", "Document export", "Authoring", "Agent has export", frameworkExportBlock)
	reg("framework.builder_routing", "Apps / agents / pipelines → Builder", "Authoring", "Fleet, not Builder", frameworkBuilderRoutingBlock)
	reg("framework.broken_tool", "A tool that works but gives the wrong result", "Authoring", "Every agent but Builder", frameworkBrokenToolBlock+frameworkBrokenToolAsk)
	reg("framework.channel", "Your channel", "Fleet", "Cortex", frameworkChannelBlock())
	reg("framework.fleet", "Supervising the fleet", "Fleet", "Fleet", frameworkFleetBlock)
	// The tools-available digest — a TEMPLATE, unlike the static blocks above.
	// Placeholders render at prompt-build time: {tool_list} = the bulleted
	// name+description digest (≈200 chars/tool, the legacy shape); {tool_names}
	// = comma-separated bare names (≈15 chars/tool). Overriding this key is the
	// live A/B lever for slimming the biggest always-on prompt contributor.
	reg("framework.tools_directive", "Tools available (digest)", "Orchestration",
		"Always, when tools are in the catalog. Template, placeholders: {tool_list} = bulleted name+description digest; {tool_names} = comma-separated bare names.",
		toolsDirectiveDefault)
}
