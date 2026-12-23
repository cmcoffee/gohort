package orchestrate

// The privacy gate: what an agent's turn sends the lead passes through here.
// The lead is usually a hosted, billed model; the worker is usually on the
// box. A consult, a plan check and a review each carry what the turn saw, and
// the review carries an excerpt of every tool result. On "Lead orchestrates"
// and "Lead for every turn" the lead reads the conversation itself: every
// round of the run's loop that goes to the lead (the plan, a dispatched run's
// work_step results, a Lead-only turn's tool rounds) goes through
// messages(), and so does the planned turn's reply (runSynthesis).
//
// Three things are taken out, all by rule and none by a model's judgment (a
// judge that misses once has already leaked, and it would cost seconds on
// every lead call):
//   - every stored credential value the turn's people can reach, by value
//     (SecureAPI.RedactSecretsFor), so a key gohort holds never leaves;
//   - any line that looks like a secret (RedactSecretLines, which already
//     cleans the recall index and session exports);
//   - what a tool read from the person's own computer, shown to the reviewer
//     as kept local (keptLocalOutputs).
//
// Each lead call that loses something says how much, so it can be checked.

import (
	"context"
	"strings"
	"sync"

	. "github.com/cmcoffee/gohort/core"
)

// leadGate is who a lead call is for: the agent, and the people whose
// credentials its turn can reach (the person in the conversation, and the
// agent's owner when that is someone else).
type leadGate struct {
	agentID string
	users   []string
}

// leadGate is this turn's gate.
func (t *chatTurn) leadGate() leadGate {
	g := leadGate{agentID: t.agent.ID, users: []string{t.user}}
	if _, owner := t.ownerView(); owner != "" && owner != t.user {
		g.users = append(g.users, owner)
	}
	return g
}

// safe is text with the credentials and secret-shaped lines taken out, and
// how many of each.
func (g leadGate) safe(text string) (string, int, int) {
	return g.cleaner()(text)
}

// cleaner is safe with the vault read once, for a caller with many texts.
func (g leadGate) cleaner() func(string) (string, int, int) {
	var redact []func(string) (string, int)
	for _, u := range g.users {
		redact = append(redact, Secure().SecretRedactorFor(u))
	}
	return func(text string) (string, int, int) {
		creds := 0
		for _, r := range redact {
			var n int
			text, n = r(text)
			creds += n
		}
		cleaned := RedactSecretLines(text)
		lines := 0
		if cleaned != text {
			lines = strings.Count(cleaned, "[redacted: possible secret")
		}
		return cleaned, creds, lines
	}
}

// leadChatGated is LeadChat for the consultant and hybrid levels: every
// message made safe first, and what was taken out logged.
func (T *OrchestrateApp) leadChatGated(ctx context.Context, g leadGate, purpose string, msgs []Message, opts ...ChatOption) (*Response, error) {
	out := make([]Message, len(msgs))
	creds, lines := 0, 0
	for i, m := range msgs {
		var c, l int
		m.Content, c, l = g.safe(m.Content)
		creds, lines = creds+c, lines+l
		out[i] = m
	}
	if creds+lines > 0 {
		Log("[lead-gate] agent=%s %s: %d credential value(s) and %d secret-shaped line(s) taken out before it went to the lead", g.agentID, purpose, creds, lines)
	}
	return T.LeadChat(ctx, out, opts...)
}

// messages is the gate for a run's lead rounds (AgentLoopConfig.LeadGate):
// each message's text, reasoning, tool results and tool-call arguments made
// safe. Remembered by text, so a long history is checked once rather than
// every round, and every round sends the same bytes for the same message
// (the prompt cache reads a changed byte as a new prompt). Logged once per
// text that lost something.
func (g leadGate) messages() func([]Message) []Message {
	var mu sync.Mutex
	seen := map[string]string{}
	var safe func(string) (string, int, int) // the vault is read at the first lead round, not before
	return func(msgs []Message) []Message {
		mu.Lock()
		defer mu.Unlock()
		if safe == nil {
			safe = g.cleaner()
		}
		creds, lines := 0, 0
		clean := func(text string) string {
			if strings.TrimSpace(text) == "" {
				return text
			}
			if out, ok := seen[text]; ok {
				return out
			}
			out, c, l := safe(text)
			creds, lines = creds+c, lines+l
			seen[text] = out
			return out
		}
		out := make([]Message, len(msgs))
		for i, m := range msgs {
			m.Content = clean(m.Content)
			m.Reasoning = clean(m.Reasoning)
			if len(m.ToolResults) > 0 {
				trs := make([]ToolResult, len(m.ToolResults))
				for j, tr := range m.ToolResults {
					tr.Content = clean(tr.Content)
					trs[j] = tr
				}
				m.ToolResults = trs
			}
			if len(m.ToolCalls) > 0 {
				tcs := make([]ToolCall, len(m.ToolCalls))
				for j, tc := range m.ToolCalls {
					if tc.Args != nil {
						tc.Args, _ = gateArg(tc.Args, clean).(map[string]any)
					}
					tcs[j] = tc
				}
				m.ToolCalls = tcs
			}
			out[i] = m
		}
		if creds+lines > 0 {
			Log("[lead-gate] agent=%s lead round: %d credential value(s) and %d secret-shaped line(s) taken out before it went to the lead", g.agentID, creds, lines)
		}
		return out
	}
}

// gateArg is a tool call's argument with every string in it passed through
// clean, copied rather than changed in place: the loop's own record of the
// call keeps what was sent.
func gateArg(v any, clean func(string) string) any {
	switch x := v.(type) {
	case string:
		return clean(x)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = gateArg(e, clean)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = gateArg(e, clean)
		}
		return out
	}
	return v
}

// leadBound reports whether a call with this pin and route key goes to the
// lead, read the way the agent loop reads it (AgentLoopConfig.wantsLead).
func leadBound(pin LLMTier, routeKey string) bool {
	if pin != TierUnset {
		return pin == LEAD
	}
	return routeKey != "" && RouteToLead(routeKey)
}

// keptLocal is what the reviewer is shown in place of a result a tool read
// from the person's own computer.
const keptLocal = "[kept local: read from the person's own computer]"

// keptLocalOutputs is outputs with what the desktop's tools returned replaced
// by keptLocal. Each entry is "label: excerpt", the label starting with the
// tool's name; the reviewer still sees that the call ran and whether it failed.
func keptLocalOutputs(outputs []string) []string {
	out := make([]string, len(outputs))
	for i, o := range outputs {
		name, _, _ := strings.Cut(o, ":")
		name, _, _ = strings.Cut(strings.TrimSpace(name), " ")
		if IsClientToolName(name) {
			label, _, _ := strings.Cut(o, ": ")
			o = label + ": " + keptLocal
		}
		out[i] = o
	}
	return out
}
