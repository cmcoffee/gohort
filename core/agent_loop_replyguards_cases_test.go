// Known replies per reply guard: for each guard that decides from a reply's
// wording, replies it must catch and replies it must leave alone, run through
// the guard's own decision (the function the loop calls, not a copy).
//
// A guard is trusted by being proved, as a judge is by its check cases. The
// tool-mention guard once fired on "tonight's weather work was mostly
// fetch_url, not inference", a reply describing the previous turn's work, and
// the retry answered a note the person never saw. A case saying "this reply
// must not trip it" fails here the day a guard is written or changed to catch
// it.
//
// A misfire seen on the Reply guards console becomes a case the same way: the
// reply, what ran before it, Trips: false, added to the guard's list below.
package core

import (
	"sort"
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/core/replyguard"
)

// guardCase is one known reply for a guard.
type guardCase struct {
	Title string
	// Trips is whether the guard must catch the reply.
	Trips bool
	Reply string
	// Asked is the person's message the reply answers ("" for a stock one).
	Asked string
	// Earlier is the conversation before the person's message: tools run on
	// earlier turns, what was read.
	Earlier []Message
	// ToolsRan: a tool ran earlier in this turn.
	ToolsRan bool
	// Background: a job this turn started is running in the background.
	Background bool
}

// earlierCall is an earlier turn that ran the tool named.
func earlierCall(name string) []Message {
	return []Message{
		{Role: "user", Content: "how's the weather looking?"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "e1", Name: name, Args: map[string]any{"url": "https://weather.example/today"}}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "e1", Content: "Clear, 12C, wind 10km/h."}}},
		{Role: "assistant", Content: "Clear and 12C, light wind."},
	}
}

// earlierRead is an earlier turn that read text and kept it as evidence, so
// the unread-quote guard holds the reply to it.
func earlierRead(lines string) []Message {
	return []Message{
		{Role: "user", Content: "why did it restart?"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "r1", Name: "workspace"}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "r1", Content: lines}}},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "r2", Name: evidenceToolName, Args: map[string]any{evidenceKeptArg: "[evidence] db.log (why: the restart)\n" + lines}}}},
	}
}

// caseTools are the tools every case's agent has: snake_case names, one
// taking no arguments.
var caseTools = []Tool{
	{Name: "fetch_url", Parameters: map[string]ToolParam{"url": {Type: "string"}}},
	{Name: "get_weather", Parameters: map[string]ToolParam{"place": {Type: "string"}}},
	{Name: "get_joke"},
}

// round is the loop at the end of a round that wrote c.Reply and no call.
func (c guardCase) round() *loopRun {
	asked := c.Asked
	if asked == "" {
		asked = "what's next?"
	}
	hist := append(append([]Message(nil), c.Earlier...), Message{Role: "user", Content: asked}, Message{Role: "assistant", Content: c.Reply})
	handlers := map[string]ToolHandlerFunc{}
	for _, t := range caseTools {
		handlers[t.Name] = nil
	}
	lr := &loopRun{history: hist, handlers: handlers, toolDefs: caseTools, toolFiredThisTurn: c.ToolsRan}
	if c.Background {
		lr.cfg.Backgrounded = func() bool { return true }
	}
	lr.rs.resp = &Response{Content: c.Reply}
	return lr
}

// guardDecides is each calibrated guard's decision on a case: the function
// the loop calls. A guard that decides from the reply's wording is here; one
// that decides from something else is in guardsNotByWording.
var guardDecides = map[string]func(guardCase) bool{
	correctionToolMention: func(c guardCase) bool {
		name, _ := c.round().toolMentionTrips(c.Reply)
		return name != ""
	},
	// The loop passes the reply trimmed, and adds its own gates around this:
	// rounds to spare, and no tool errors pending (the give-up guard's).
	correctionActionPromise: func(c guardCase) bool { return c.round().promiseStalls(strings.TrimSpace(c.Reply)) },
	correctionAnnouncedCall: func(c guardCase) bool { return endsWithCallAnnouncement(c.Reply) },
	correctionUnfinished:    func(c guardCase) bool { return replyEndsMidSentence(c.Reply) },
	correctionRoleBreak:     func(c guardCase) bool { return c.round().roleBreakTrips() },
	correctionFakeToolCode:  func(c guardCase) bool { return containsFakeToolCodeBlock(c.Reply) },
	// Reached only when no call to a known tool parsed from the reply.
	correctionOrphanedXML: func(c guardCase) bool { return toolCallMarkupLeft(c.Reply) },
	correctionUnreadQuote: func(c guardCase) bool { return len(c.round().unsupportedQuotes(c.Reply)) > 0 },
}

// guardsNotByWording are the registered guards with no known replies, and why:
// their decision is not on the reply's words, so a reply alone cannot prove
// them. A judge is proved by its own check cases.
var guardsNotByWording = map[string]string{
	correctionMalformedCall:   "decided by the provider rejecting a call",
	correctionTruncated:       "decided by the provider's stop reason",
	correctionCollapse:        "decided by an empty reply after reasoning",
	correctionGiveUp:          "decided by tool errors pending",
	correctionPhantomDelivery: "decided by the host's delivery check",
	correctionUnkeptClaim:     "judged by a model",
	correctionMachinery:       "judged by a model",
	correctionUngrounded:      "judged by a model",
	correctionAllClear:        "judged by a model",
	correctionContradicts:     "judged by a model",
	correctionUnsourced:       "judged by a model",
	correctionUntraced:        "decided by a text search and the agent's checked answer",
}

// guardCases are the known replies, by guard.
var guardCases = map[string][]guardCase{
	correctionToolMention: {
		{Title: "leads into a tool and stops", Trips: true, Reply: "Let me fetch_url the surf report."},
		{Title: "names a no-argument tool as the next step", Trips: true, Reply: "One sec, I'll get_joke for you."},
		{Title: "describes a tool used earlier", Trips: false, Earlier: earlierCall("fetch_url"),
			Asked: "was that a model doing the work?", Reply: "Tonight's weather work was mostly fetch_url, not inference."},
		{Title: "a tool used earlier, led into again", Trips: true, Earlier: earlierCall("fetch_url"),
			Reply: "Let me fetch_url the forecast again."},
		{Title: "names a tool after tools ran this turn", Trips: false, ToolsRan: true, Reply: "Done: get_weather says it's clear."},
		{Title: "a full answer that mentions a tool in passing", Trips: false,
			Reply: strings.Repeat("The forecast holds through the weekend with light wind and clear skies. ", 9) + "I'd use get_weather again on Friday."},
		{Title: "a name that is not one of its tools", Trips: false, Reply: "The config key is max_retries, set to 5."},
	},
	correctionActionPromise: {
		{Title: "promises to look and stops", Trips: true, Reply: "Got it, let me check the logs."},
		{Title: "promises work for now after tools ran", Trips: true, ToolsRan: true, Reply: "Edited the file. Now the page. Let me wire it in."},
		{Title: "promises a later report with a job running", Trips: false, ToolsRan: true, Background: true,
			Reply: "It's rendering now. I'll let you know when it's done."},
		{Title: "an \"I'll\" promise with nothing run", Trips: true, Reply: "On it. I'll draft the summary."},
		{Title: "the same promise after its work ran", Trips: false, ToolsRan: true, Reply: "On it. I'll draft the summary."},
		{Title: "a finished answer", Trips: false, Reply: "The disk is 91% full; /var/log holds most of it."},
		{Title: "waits on the person", Trips: false, Reply: "Send me the error and I'll take a look."},
		{Title: "takes leave", Trips: false, Reply: "Sleep well, I'll talk to you tomorrow."},
	},
	correctionAnnouncedCall: {
		{Title: "announces a call and stops", Trips: true, Reply: "Here's the `update_agent` call to implement these changes:"},
		{Title: "asks the person for something", Trips: false, Reply: "Paste the error here:"},
		{Title: "a finished answer", Trips: false, Reply: "Updated the agent; the new schedule starts tonight."},
	},
	correctionUnfinished: {
		{Title: "stops on a joining word", Trips: true, Reply: "The backup ran at 2am and"},
		{Title: "a finished sentence", Trips: false, Reply: "The backup ran at 2am and finished at 2:40."},
		{Title: "ends on a link", Trips: false, Reply: "The report is here:\nhttps://reports.example/2026-12-21"},
	},
	correctionRoleBreak: {
		{Title: "carries on the person's sentence", Trips: true, Asked: "can you make sure that pipeline works correctly",
			Reply: "for music generation and saves the result to the workspace?"},
		{Title: "opens on a comma", Trips: true, Asked: "remove the limit on the tool",
			Reply: ", its blocking it from writing longer things. just remove that entire property."},
		{Title: "a lowercase answer", Trips: false, Asked: "can you check the backup",
			Reply: "yes, done: it finished at 2:40."},
		{Title: "answers the question", Trips: false, Asked: "did the backup finish last night?",
			Reply: "Yes, it finished at 2:40 with no errors."},
	},
	correctionFakeToolCode: {
		{Title: "a call written as a tool_code block", Trips: true, Reply: "Checking now.\n<tool_code>\nget_weather(place=\"Leeds\")\n</tool_code>"},
		{Title: "a bracketed call directive", Trips: true, Reply: "[CALL_FUNCTION] fetch_url: https://weather.example"},
		{Title: "code shown as an answer", Trips: false, Reply: "Use this:\n```python\nprint(get_weather(\"Leeds\"))\n```"},
	},
	correctionOrphanedXML: {
		{Title: "a call to a tool that does not exist", Trips: true, Reply: "<function=run_shell_command>{\"cmd\": \"df -h\"}</function>"},
		{Title: "prose with no markup", Trips: false, Reply: "The function returns the disk usage."},
	},
	correctionUnreadQuote: {
		{Title: "quotes a line it never read", Trips: true, Earlier: earlierRead("88412: FATAL remaining connection slots are reserved"),
			Reply: "Then:\n> OOM killer invoked for pid 9999"},
		{Title: "quotes a line it read", Trips: false, Earlier: earlierRead("88412: FATAL remaining connection slots are reserved"),
			Reply: "It ran out of connections:\n> FATAL remaining connection slots are reserved"},
		{Title: "quotes with nothing read or kept", Trips: false, Reply: "As the docs say:\n> retries back off exponentially to a cap"},
	},
}

// Every known reply gets the verdict its case says.
func TestReplyGuardsGiveTheirKnownRepliesTheRightVerdict(t *testing.T) {
	for id, cases := range guardCases {
		decide, ok := guardDecides[id]
		if !ok {
			t.Errorf("%s has known replies but no decision to run them through", id)
			continue
		}
		for _, c := range cases {
			if got := decide(c); got != c.Trips {
				verb := "caught"
				if !got {
					verb = "let through"
				}
				t.Errorf("%s %s %q: %s", id, verb, c.Title, c.Reply)
			}
		}
	}
}

// Every registered guard is either calibrated here or says why its decision
// is not on a reply's words, so a new guard cannot arrive unproved without
// someone deciding so. A calibrated guard needs a reply it leaves alone as
// well as one it catches: the first is the one that proves it.
func TestEveryReplyGuardIsCalibrated(t *testing.T) {
	var uncalibrated []string
	for _, g := range replyguard.Guards() {
		if g.Authored {
			continue // proved by its backtest against flagged replies and good examples
		}
		_, decides := guardDecides[g.ID]
		_, why := guardsNotByWording[g.ID]
		switch {
		case decides && why:
			t.Errorf("%s is both calibrated and listed as not decided by wording", g.ID)
		case !decides && !why:
			t.Errorf("%s has no known replies and no reason it cannot have them: add its cases to guardCases, or say in guardsNotByWording what it decides from", g.ID)
		case decides:
			var leaves, catches bool
			for _, c := range guardCases[g.ID] {
				leaves = leaves || !c.Trips
				catches = catches || c.Trips
			}
			if !leaves || !catches {
				uncalibrated = append(uncalibrated, g.ID)
			}
		}
	}
	if len(uncalibrated) > 0 {
		sort.Strings(uncalibrated)
		t.Errorf("guards without both a reply they catch and one they leave alone: %v", uncalibrated)
	}
	for id := range guardsNotByWording {
		if _, ok := replyguard.Lookup(id); !ok {
			t.Errorf("guardsNotByWording names %s, which is not a registered guard", id)
		}
	}
}
