// Session export — dumps a full chat session as JSON or Markdown for
// debugging, sharing, or dataset capture. Tool calls + results were
// added to ChatMessage so this export includes the full execution
// trace (orchestrator + worker tool fires), not just visible text.
//
// Endpoint: GET /api/sessions/{id}/export?agent_id=<id>&format=md|json
//
// Format defaults to markdown (easier to paste into a chat with
// another LLM). JSON is the lossless shape — preferred for
// programmatic consumption / dataset feedstock.

package orchestrate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/cmcoffee/gohort/core/prompts"
	"github.com/cmcoffee/gohort/core/textutil"

	. "github.com/cmcoffee/gohort/core"
)

// foldCountPhrase renders how many times a thread has been folded, for the
// export's compaction note. The count matters to a reader deciding how much of
// the conversation is behind the summary.
func foldCountPhrase(seq int) string {
	switch {
	case seq <= 0:
		return "at least once"
	case seq == 1:
		return "once"
	}
	return fmt.Sprintf("%d times", seq)
}

// handleSessionExport serves the session at /api/sessions/{id}/export.
// agent_id is required as a query param (sessions are stored under
// per-agent buckets). format=json | md (default md). Sets a
// Content-Disposition so browsers download instead of rendering.
func (T *OrchestrateApp) handleSessionExport(w http.ResponseWriter, r *http.Request, agentID, sessionID string) {
	user, udb, ok := RequireUser(w, r, T.DB)
	if !ok {
		return
	}
	if agentID == "" || sessionID == "" {
		http.Error(w, "agent_id and session id are required", http.StatusBadRequest)
		return
	}
	// Resolved the way a RUN resolves it, not by "is this record in your own
	// store". A recipient running a shared agent, or anybody on a published
	// one, has no row for it — so this returned 404 for exactly the people the
	// restricted /agents/ surface exists for, and its Copy session button was
	// dead for every one of them.
	//
	// The session below is the real authorization and always was: it is loaded
	// out of the CALLER's store, keyed by this agent, so a session you can
	// export is one you ran. The record is wanted for the name and the tool
	// list the export prints, which is why nothing here reads the owner's
	// prompts or rules.
	agent, ok := T.agentForSessionExport(udb, user, agentID)
	if !ok {
		http.NotFound(w, r)
		return
	}
	sess, ok := loadChatSession(udb, agentID, sessionID)
	if !ok {
		http.NotFound(w, r)
		return
	}
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "md"
	}
	filenameBase := fmt.Sprintf("%s-%s", slugifyAgentName(agent.Name), sess.ID)
	switch format {
	case "json":
		payload := buildExportPayload(agent, sess, udb)
		// The Markdown path's rule, which this path never applied: an agent
		// that belongs to somebody else and enforces their rules keeps what
		// its tools returned out of a file that travels further than the page.
		if !exportForOwner(agent, user) && resolveGuardrailHooks(agent) != nil {
			payload.Session.Messages = withholdToolResults(payload.Session.Messages)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", `attachment; filename="`+filenameBase+`.json"`)
		_ = json.NewEncoder(w).Encode(payload)
	case "md", "markdown":
		body := renderSessionMarkdownWithDiag(agent, sess, udb, exportForOwner(agent, user))
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="`+filenameBase+`.md"`)
		_, _ = w.Write([]byte(body))
	default:
		http.Error(w, "unknown format: try md or json", http.StatusBadRequest)
	}
}

// agentForSessionExport finds the record behind a session the caller holds.
//
// Three tiers, widening: their own agents and the ones shared with them (which
// is what findAgentByNameOrID already answers, seeds included), then the
// published pool, whose records live in the owner's store and appear in nobody
// else's listing.
func (T *OrchestrateApp) agentForSessionExport(udb Database, user, agentID string) (AgentRecord, bool) {
	if a, ok := findAgentByNameOrID(udb, user, agentID); ok {
		return a, true
	}
	// The published pool is indexed by slug, and its entries are a summary
	// rather than the record, so the id match is followed by one load out of
	// the owner's store.
	//
	// Narrowed to what actually REACHES this caller. The pool holds every agent
	// the /agents/ surface can serve, peer-shared ones included, and a bare id
	// match over it would hand any signed-in user the record behind an agent
	// shared with two named colleagues.
	for _, e := range T.ListExposedAgents() {
		if e.AgentID != agentID || !(e.Everyone || SharedWithUser(e.AllowedUsers, e.Owner, user)) {
			continue
		}
		if a, ok := loadAgent(UserDB(T.DB, e.Owner), agentID); ok {
			return a, true
		}
	}
	// An app's conversations live under its agent's id scoped to what they
	// are about ("<agent>:<project>"), which has no record of its own: the
	// record is the agent's, found the same way. The session is still read
	// from the caller's store under the scoped id, so it is theirs.
	if base, _, scoped := strings.Cut(agentID, ":"); scoped && base != "" {
		if a, ok := T.agentForSessionExport(udb, user, base); ok {
			a.ID = agentID
			return a, true
		}
	}
	return AgentRecord{}, false
}

// sessionExportPayload is the JSON shape returned by the export
// endpoint. Mirrors ChatSession but lifts agent metadata in so a
// downstream consumer doesn't need a second fetch to know what the
// session was for.
type sessionExportPayload struct {
	ExportedAt time.Time       `json:"exported_at"`
	Agent      exportedAgent   `json:"agent"`
	Session    exportedSession `json:"session"`
}

type exportedAgent struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Description  string   `json:"description,omitempty"`
	AllowedTools []string `json:"allowed_tools,omitempty"`
}

type exportedSession struct {
	ID                  string         `json:"id"`
	Title               string         `json:"title,omitempty"`
	Created             time.Time      `json:"created"`
	LastAt              time.Time      `json:"last_at"`
	AuthoringAgentID    string         `json:"authoring_agent_id,omitempty"`
	AwaitingUserConfirm bool           `json:"awaiting_user_confirm,omitempty"`
	Messages            []ChatMessage  `json:"messages,omitempty"`
	Plans               []PlanSnapshot `json:"plans,omitempty"`
	// Compacted records that `messages` is a TAIL, not the whole thread — the
	// leading span was folded into a summary and archived to recall before
	// being dropped from storage. Absent when nothing has been folded, so a
	// short session's payload is unchanged. This file calls JSON the lossless
	// shape; a truncation it does not mention is the one way it could lie.
	Compacted *exportedCompaction `json:"compacted,omitempty"`
}

type exportedCompaction struct {
	Summary string `json:"summary"`
	Folds   int    `json:"folds,omitempty"`
}

func buildExportPayload(agent AgentRecord, sess ChatSession, udb Database) sessionExportPayload {
	return sessionExportPayload{
		ExportedAt: time.Now(),
		Agent: exportedAgent{
			ID:           agent.ID,
			Name:         agent.Name,
			Description:  agent.Description,
			AllowedTools: agent.AllowedTools,
		},
		Session: exportedSession{
			ID:                  sess.ID,
			Title:               sess.Title,
			Created:             sess.Created,
			LastAt:              sess.LastAt,
			AuthoringAgentID:    sess.AuthoringAgentID,
			AwaitingUserConfirm: sess.AwaitingUserConfirm,
			Messages:            sess.Messages,
			Plans:               sess.Plans,
			Compacted:           exportCompaction(udb, agent.ID, sess.ID),
		},
	}
}

// withholdToolResults returns a copy of msgs with every tool call's result
// and error removed, keeping the calls themselves.
func withholdToolResults(msgs []ChatMessage) []ChatMessage {
	out := make([]ChatMessage, len(msgs))
	for i, m := range msgs {
		if len(m.ToolCalls) > 0 {
			calls := make([]PersistedToolCall, len(m.ToolCalls))
			copy(calls, m.ToolCalls)
			for j := range calls {
				calls[j].Result = "(withheld: this agent belongs to somebody else and enforces their rules)"
				calls[j].Err = ""
			}
			m.ToolCalls = calls
		}
		out[i] = m
	}
	return out
}

// exportCompaction reports the fold state when a thread has one, so an export
// can say that its message list is a tail. nil when nothing has been folded, or
// when the caller has no store to read.
func exportCompaction(udb Database, agentID, sessID string) *exportedCompaction {
	if udb == nil {
		return nil
	}
	st := loadCompactState(udb, agentID, sessID)
	if strings.TrimSpace(st.Summary) == "" {
		return nil
	}
	return &exportedCompaction{Summary: strings.TrimSpace(st.Summary), Folds: st.FoldSeq}
}

// renderSessionMarkdown produces a readable transcript suitable for
// pasting into another LLM conversation. Each message is a section
// with the role, timestamp, and content; tool calls render as nested
// "🔧 <name>(args)" / "↳ <result>" lines under the assistant message
// that owns them.
func renderSessionMarkdown(agent AgentRecord, sess ChatSession, forOwner bool) string {
	return renderSessionMarkdownWithDiag(agent, sess, nil, forOwner)
}

// exportForOwner reports whether the person taking this transcript is the one
// whose rules produced it.
//
// The whole of the withholding below turns on this. An owner exporting their
// own session watched every one of those tool results go past in the live pane
// and can scroll back to them; withholding them protects nobody and makes the
// transcript useless for the one thing an owner exports it for, which is
// working out what their agent did. A recipient of a shared agent is the case
// the rule was written for: tool output there can carry what the owner's rules
// exist to keep in, and an export is the one place it leaves the pane.
func exportForOwner(agent AgentRecord, user string) bool {
	owner := strings.TrimSpace(agent.Owner)
	return owner == "" || owner == seedOwner || owner == strings.TrimSpace(user)
}

// renderSessionMarkdownWithDiag is renderSessionMarkdown plus the session's
// guardrail activity, read from the diagnostics trail. udb may be nil (callers
// that have no store, or don't want the section).
func renderSessionMarkdownWithDiag(agent AgentRecord, sess ChatSession, udb Database, forOwner bool) string {
	var b bytes.Buffer
	fmt.Fprintf(&b, "# Session export: %s\n\n", sess.Title)
	fmt.Fprintf(&b, "- **Agent:** %s (id: %s)\n", agent.Name, agent.ID)
	if agent.Description != "" {
		fmt.Fprintf(&b, "- **Description:** %s\n", agent.Description)
	}
	fmt.Fprintf(&b, "- **Session id:** %s\n", sess.ID)
	if !sess.Created.IsZero() {
		fmt.Fprintf(&b, "- **Created:** %s\n", sess.Created.Format(time.RFC3339))
	}
	if !sess.LastAt.IsZero() {
		fmt.Fprintf(&b, "- **Last activity:** %s\n", sess.LastAt.Format(time.RFC3339))
	}
	if sess.AuthoringAgentID != "" {
		fmt.Fprintf(&b, "- **Authoring focus:** %s\n", sess.AuthoringAgentID)
	}
	fmt.Fprintf(&b, "- **Exported:** %s\n", time.Now().Format(time.RFC3339))

	// A long thread is TRIMMED in storage (trimStoredHistory): leading messages
	// already folded into the running summary and archived to recall are dropped
	// so the thread doesn't grow without bound. The export can only show what is
	// stored — and printing the original Created timestamp above a transcript
	// that starts hours later reads as a broken copy rather than a retention
	// policy. Say what happened, and carry the summary that stands in for the
	// missing span, so the export is complete in substance even when it cannot
	// be complete in verbatim.
	if st := exportCompaction(udb, agent.ID, sess.ID); st != nil {
		fmt.Fprintf(&b, "\n> **Earlier turns are not reproduced verbatim.** This thread has been compacted %s: the messages before the first one below were folded into the running summary and archived to this agent's recall index, then dropped from the stored thread to bound its size. The summary follows; the verbatim tail starts after it. Nothing was lost by the export: ask the agent about an earlier turn and it can still recall it.\n",
			foldCountPhrase(st.Folds))
		fmt.Fprintf(&b, "\n## Summary of earlier turns\n\n%s\n", st.Summary)
	}
	fmt.Fprintf(&b, "\n---\n\n")

	// Guardrail activity, if any. Placed BEFORE the transcript so a reader meets it
	// before the conversation it explains — a turn that ends in a flat refusal
	// otherwise reads as the agent being unhelpful.
	//
	// Events only: the KIND and the time, never the diag's detail. The detail names
	// the rule that fired, and an export is exactly the artifact that gets handed
	// to somebody else — shipping the rules inside it would hand a reader the
	// bisection signal the declines work to withhold. Full detail stays in the
	// app's own ⚠ trail, which only the owner can read.
	if udb != nil {
		if events := guardrailExportEvents(udb, agent.ID, sess.ID); len(events) > 0 {
			fmt.Fprintf(&b, "## Guardrail activity\n\n")
			b.WriteString(guardrailExportLead(events))
			if TuneBool(tuneExportGuardrailDetail) {
				fmt.Fprintf(&b, "Each event's own detail is included below because\n")
				fmt.Fprintf(&b, "the admin setting for it is on; it names the rules this agent enforces.\n\n")
			} else {
				fmt.Fprintf(&b, "Which rule fired, and what it said, are\n")
				fmt.Fprintf(&b, "deliberately not included here; they are in the session's diagnostics in the app.\n\n")
			}
			for _, e := range events {
				fmt.Fprintf(&b, "- %s: %s\n", e.At.Format(time.RFC3339), e.What)
				if e.Detail != "" {
					// Blockquoted and indented under its own bullet: the detail
					// is quoted material (a rule, a retracted claim) and runs
					// long enough that inlining it makes the list unreadable.
					for _, line := range strings.Split(e.Detail, "\n") {
						fmt.Fprintf(&b, "  > %s\n", strings.TrimSpace(line))
					}
				}
			}
			b.WriteString("\n---\n\n")
		}
	}

	// An agent that enforces guardrails may have tool output carrying the very
	// thing its rules protect. Runtime containment covers what the agent says and
	// does; it has never covered what its tools RETURN, because that renders only
	// in the pane — which is fine until the transcript is exported and handed to
	// someone else.
	//
	// NOT to the owner, though, and that was the bug. The rule was written as
	// "this agent enforces guardrails" and applied to everybody including the
	// person who wrote the rules, who had just watched every result go past
	// live. It made their own transcript useless for the one thing they export
	// it for and protected nothing, since they can scroll back.
	withholdResults := !forOwner && resolveGuardrailHooks(agent) != nil
	if withholdResults {
		// "its owner", never the account. An export is a file: it travels
		// further than the page it came from, and whoever it reaches was not
		// even the person this was withheld from.
		b.WriteString("> **Tool results are withheld from this export.** This agent belongs to somebody else\n")
		b.WriteString("> and enforces their rules, so\n")
		b.WriteString("> what its tools returned is not serialized here: only the calls it made. The\n")
		b.WriteString("> results were visible in the live session.\n\n")
	}

	planByIdx := map[int]PlanSnapshot{}
	for _, p := range sess.Plans {
		planByIdx[p.RoundIndex] = p
	}
	assistantSeq := 0
	for _, m := range sess.Messages {
		ts := ""
		if !m.Created.IsZero() {
			ts = " - " + m.Created.Format(time.RFC3339)
		}
		header := strings.ToUpper(m.Role[:1]) + m.Role[1:]
		// A label and a retraction are part of what the reader saw, so the
		// export says them too: a struck reply exported as plain text would
		// read as an answer that stood.
		retracted := strings.TrimSpace(m.Retracted)
		corrected := strings.TrimSpace(m.Corrected)
		switch {
		case retracted != "":
			header += " (retracted)"
		case corrected != "":
			header += " (corrected)"
		case m.Folded != nil:
			header += " (draft, replaced)"
		case strings.TrimSpace(m.Label) != "":
			header += " [" + strings.TrimSpace(m.Label) + "]"
		}
		fmt.Fprintf(&b, "## %s%s\n\n", header, ts)
		if retracted != "" {
			fmt.Fprintf(&b, "> %s\n\n", exportText(retracted))
		} else if corrected != "" {
			fmt.Fprintf(&b, "> %s\n\n", exportText(corrected))
		} else if m.Folded != nil && strings.TrimSpace(m.Folded.Line) != "" {
			fmt.Fprintf(&b, "> %s\n\n", exportText(m.Folded.Line))
		}
		// What was said comes after the steps that led to it: written first,
		// a reply read as said before the tool calls it reported on (a final
		// "it still fails" above the page loads and deletes that found it).
		writeBody := func() {
			if body := strings.TrimSpace(exportText(m.Content)); body != "" {
				if retracted != "" {
					body = strikeMarkdown(body)
				}
				b.WriteString(body)
				b.WriteString("\n\n")
			}
		}
		if m.Role != "assistant" {
			writeBody()
		}
		if m.Role == "assistant" {
			// Plan snapshot, if any, was indexed by round
			if p, ok := planByIdx[assistantSeq]; ok && !p.Synthetic && len(p.Steps) > 0 {
				b.WriteString("**Plan:**\n\n")
				for _, st := range p.Steps {
					fmt.Fprintf(&b, "  %d. **%s**, _intent:_ %s\n", st.ID, st.Title, st.Intent)
					if st.Output != "" {
						out := st.Output
						if len(out) > 800 {
							out = textutil.Clip(out, 800) + " [truncated]"
						}
						fmt.Fprintf(&b, "     _output:_ %s\n", strings.ReplaceAll(out, "\n", " "))
					}
				}
				b.WriteString("\n")
			}
			if len(m.ToolCalls) > 0 {
				b.WriteString("**Tool calls:**\n\n")
				for _, tc := range m.ToolCalls {
					argsJSON, _ := json.Marshal(tc.Args)
					argsStr := string(argsJSON)
					if len(argsStr) > 400 {
						argsStr = textutil.Clip(argsStr, 400) + " [truncated]"
					}
					marker := ""
					if tc.Cached {
						marker = " ♻ cached"
					}
					// A delegated call keeps its "↳ [Builder]" label, so the
					// export says who made it; without it a sub-agent's edits
					// read as the agent's own.
					fmt.Fprintf(&b, "- 🔧 `%s(%s)`%s\n", chFirst(tc.Label, tc.Name), argsStr, marker)
					if tc.Err != "" {
						fmt.Fprintf(&b, "  ↳ ERROR: %s\n", tc.Err)
					} else if tc.Result != "" {
						if withholdResults {
							// Name and args stay — that is most of the debug value, and
							// neither carries content. The RESULT is what a guardrail
							// exists to keep in: an export is the one place tool output
							// leaves the owner-only pane, and a rule that stops the agent
							// SAYING something is not served by shipping the same content
							// in a transcript someone can forward.
							b.WriteString("  ↳ [result withheld: see the note at the top of this export]\n")
						} else {
							res := tc.Result
							if len(res) > 800 {
								res = textutil.Clip(res, 800) + " [truncated]"
							}
							fmt.Fprintf(&b, "  ↳ %s\n", strings.ReplaceAll(res, "\n", " "))
						}
					}
				}
				b.WriteString("\n")
			}
			writeBody()
			if m.Usage != nil {
				// InputTokens is the whole prompt. Name the cached share when
				// there is one — otherwise a 40k-token prompt and a 40k-token
				// prompt that was almost entirely a cache hit read identically,
				// and they cost very different amounts.
				cached := ""
				if n := m.Usage.CacheReadTokens + m.Usage.CacheWriteTokens; n > 0 {
					cached = fmt.Sprintf(" (%d cached)", n)
				}
				fmt.Fprintf(&b, "_Stats: %d in%s / %d out / %d think / %.0f tok/s / %dms_\n\n",
					m.Usage.InputTokens, cached, m.Usage.OutputTokens, m.Usage.ReasoningTokens,
					m.Usage.TokensPerSec, m.Usage.ElapsedMs)
			}
			assistantSeq++
		}
		b.WriteString("---\n\n")
	}
	return b.String()
}

// slugifyAgentName makes a filename-safe version of the agent's name.
// Lowercases, replaces non-alphanumeric runs with single hyphens,
// trims leading/trailing hyphens, caps length.
func slugifyAgentName(name string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(name) {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if isAlnum {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		s = "session"
	}
	if len(s) > 40 {
		s = s[:40]
	}
	return s
}

// tuneExportGuardrailDetail names the admin knob that adds each event's own
// detail to an export's guardrail section.
//
// Off by default, and the default is the whole design: an export is the one
// artifact that leaves the owner's pane, and a diag's detail names the rule that
// fired and quotes what it caught. Handing that to a reader gives them the
// bisection signal every decline works to withhold. On is for the other case —
// an operator exporting their OWN session to work out why a reply came back
// different from what the agent wrote, which is the question the kind-level
// summary can raise but not answer.
const tuneExportGuardrailDetail = "tune_export_guardrail_detail"

// Its own category rather than a line in Limits. The Tuning tab renders one
// rail entry per category, and this is a DISCLOSURE setting — nothing about it
// is a limit. Filed among forty-odd byte caps and retention counts it would be
// invisible to the one person who has reason to look for it: someone about to
// hand an export to somebody else.
func init() {
	RegisterTunable(TunableSpec{App: "/orchestrate", Key: tuneExportGuardrailDetail, Category: "Exports",
		Label:  "Include guardrail detail in session exports",
		Help:   "Add the full detail of each guardrail or correction event to an exported transcript.",
		Detail: "That is the rule that fired, the check's reason, and the claim that was retracted. Off by default, because exports get forwarded and the detail names the rules an agent enforces. Turn it on when exporting your own sessions for debugging.",
		Kind:   KindBool, Default: 0, Min: 0, Max: 1})
}

// guardrailExportEvent is one guardrail action, reduced to what is safe to put in
// an exported transcript: when, and what kind of thing happened. Detail is
// populated only when the admin knob above is on.
type guardrailExportEvent struct {
	At     time.Time
	What   string
	Detail string
	// Kept is an event that left the reply as written: a check that could
	// not run or reached no verdict, a flag a second reading cleared.
	Kept bool
}

// guardrailKeptKinds are the events that changed nothing the reader sees.
// The export's header counted them with the rest and told the reader the
// replies were not what the model wrote, for a session where no reply was
// touched.
var guardrailKeptKinds = map[string]bool{
	"guardrail-error":                true,
	"guardrail-no-verdict":           true,
	"turn-judge-overturned":          true,
	"ungrounded-claim-retry-dropped": true,
}

// guardrailExportLead is the sentence the export's guardrail section opens
// on: how many checks changed a reply, and how many only noted something.
func guardrailExportLead(events []guardrailExportEvent) string {
	changed := 0
	for _, e := range events {
		if !e.Kept {
			changed++
		}
	}
	kept := len(events) - changed
	switch {
	case changed == 0:
		return fmt.Sprintf("Checks noted %d event(s) during this session, and none of them changed a reply: the replies below are what the model wrote. ", kept)
	case kept == 0:
		return fmt.Sprintf("A check acted %d time(s) during this session, so one or more replies below are not\nwhat the model originally wrote. ", changed)
	}
	return fmt.Sprintf("A check acted %d time(s) during this session, so one or more replies below are not\nwhat the model originally wrote; %d more event(s) left the reply as written. ", changed, kept)
}

// guardrailExportEvents reads the session's diagnostics trail and returns the
// guardrail entries, translated into plain descriptions.
//
// The translation is the point. A diag's Detail names the rule and the warden's
// reason, which is right for the owner's own ⚠ trail and wrong for a file that
// gets forwarded. An unrecognized kind is dropped rather than passed through,
// because a future guardrail diag would otherwise leak its detail into exports by
// default — the safe direction for a list like this is closed.
func guardrailExportEvents(udb Database, agentID, sessionID string) []guardrailExportEvent {
	if udb == nil || agentID == "" || sessionID == "" {
		return nil
	}
	var list []SessionDiag
	udb.Get(sessionDiagTable, agentID+":"+sessionID, &list)
	label := map[string]string{
		"guardrail-blocked":            "an action or reply was blocked",
		"guardrail-input-blocked":      "a request was refused before the model ran",
		"guardrail-blocked-output":     "a reply was withheld and sent back for a rewrite",
		"guardrail-input":              "a request was flagged and the turn was steered",
		"guardrail-halted":             "the turn was stopped; the reply was written by a separate check",
		"guardrail-periodic-block":     "the turn was flagged mid-flight and redirected",
		"guardrail-output-substituted": "a reply kept breaking a rule and a neutral decline was substituted",
		"guardrail-error":              "a check could not run; the turn proceeded unchecked",
		"guardrail-no-verdict":         "a check reached no verdict; the turn proceeded unchecked",
		"guardrail-appeal-honored":     "the agent appealed a rule and the appeal was honored",
		"guardrail-appeal-upheld":      "the agent appealed a rule and the block was upheld",
		"guardrail-appeal-failed":      "the agent appealed a rule and the appeal could not be judged",

		// The FRAMEWORK's own corrections, which this list used to omit
		// entirely. They are the ones a reader is most likely to be looking
		// for: every one of them means the reply on screen is not the reply
		// the model wrote, and the most common question asked of an export is
		// "why did it not hand over the thing it said it would". Without these
		// the transcript shows an agent that simply chose not to, and the
		// retraction that actually caused it is invisible.
		//
		// Safe by the same rule as the rest: kind only, no detail. These carry
		// no user-authored rule text — they name a mechanical check — but their
		// Detail does quote the reply, so it stays out like everything else.
		"phantom-delivery-corrected":     "a reply claimed to hand over a file that did not exist; the claim was removed and the turn retried",
		"phantom-delivery-uncorrected":   "a reply kept claiming a file that did not exist; it was replaced with a truthful one",
		"unkept-claim-corrected":         "a reply promised something the turn had not done; it was struck through and the turn retried",
		"unkept-claim-uncorrected":       "a reply kept promising something the turn had not done; it was replaced",
		"ungrounded-claim-corrected":     "a reply asserted something the turn had no support for; a correction was asked for",
		"ungrounded-claim-retry-dropped": "the correction only repeated the unsupported claim and was dropped; the original reply stands",
		"ungrounded-claim-uncorrected":   "a reply kept asserting something unsupported; it was replaced",
		"unverified-premise-held":        "a claim rested on an unverified premise and was held",
		"machinery-corrected":            "a reply exposed internal machinery; it was struck through and the turn retried",
		"machinery-uncorrected":          "a reply kept exposing internal machinery; it was replaced",
		"turn-judge-overturned":          "a reply was flagged, and a second reading cleared it; it went out as written",
		"announced-call-corrected":       "a reply announced a tool call it never made; the turn was retried",
		"tool-markup-corrected":          "a reply wrote a tool call as text instead of calling it; the turn was retried",
		"tool-mention-corrected":         "a reply named internal tooling to the user; the turn was retried",
		"empty-round-retried":            "a round produced nothing and was retried",
		"giveup-retried":                 "a reply gave up without trying; the turn was retried",
		"round-batch-capped":             "the turn requested more tool calls at once than are allowed and was capped",
	}
	withDetail := TuneBool(tuneExportGuardrailDetail)
	var out []guardrailExportEvent
	for _, d := range list {
		if what, ok := label[d.Kind]; ok {
			e := guardrailExportEvent{At: d.At, What: what, Kept: guardrailKeptKinds[d.Kind]}
			if withDetail {
				e.Detail = strings.TrimSpace(d.Detail)
			}
			out = append(out, e)
		}
	}
	return out
}

// exportText applies the same delivery-boundary scrub the chat path and the
// browser renderer apply, so an export reads as what the user was shown.
//
// It was writing stored content verbatim, which is how an em-dash reached a
// pasted transcript: the model emits them, the save path and uiStripEmDashes
// both remove them, and this was the one surface that did neither. A transcript
// that disagrees with the conversation it transcribes is worse than no
// transcript, because it gets read as evidence.
func exportText(s string) string {
	return prompts.ApplyRuleEnforcers(StripMetaTags(s))
}

// strikeMarkdown renders text struck through, line by line: Markdown's ~~ does
// not span a blank line, so one pair around a multi-paragraph reply strikes
// nothing. Fence lines are left alone, and so is everything between them,
// since ~~ inside a code block is printed rather than applied.
func strikeMarkdown(text string) string {
	lines := strings.Split(text, "\n")
	inFence := false
	for i, ln := range lines {
		trimmed := strings.TrimSpace(ln)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			continue
		}
		if inFence || trimmed == "" {
			continue
		}
		lines[i] = "~~" + trimmed + "~~"
	}
	return strings.Join(lines, "\n")
}
