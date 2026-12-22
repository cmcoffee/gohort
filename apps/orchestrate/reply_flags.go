package orchestrate

// Reply guards and flagged replies: the admin's view of the agent loop's
// built-in reply guards (core/replyguard), and the queue of replies people
// marked good or bad.
//
// The guards were code and nothing else: well tuned for the models this
// deployment runs most, with no way to see what they catch on another model
// or to turn one down where it misfires. The Reply guards section shows each
// guard, what it caught per model, and sets it on, in shadow (counted, reply
// left alone) or off, for all models or one.
//
// A thumbs-down on a reply files it for the admin with the person's own
// account of what was wrong, which is required: a bare "bad" says nothing a
// guard could be built from. A thumbs-up keeps a reply as a known-good
// example, which is what a future guard is tested against so it does not
// catch replies that were fine.

import (
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/activity"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/replyguard"
	"github.com/cmcoffee/gohort/core/sections"
	"github.com/cmcoffee/gohort/core/ui"
)

const (
	replyFlagTable = "reply_flags"
	// replyFlagRefTable indexes a person's flags by the thread they are in:
	// "<user>|<agent>|<session>" -> []flagRef, so a session load can show
	// which replies they marked without scanning every flag.
	replyFlagRefTable = "reply_flag_refs"
)

// flagRef ties a flag to one reply in a thread: its position, and the start
// of its text, since a retry or an edit can move what sits at a position.
type flagRef struct {
	ID      string `json:"id"`
	Index   int    `json:"index"`
	Verdict string `json:"verdict"`
	Prefix  string `json:"prefix"`
}

func flagRefKey(user, agentID, sessionID string) string {
	return user + "|" + agentID + "|" + sessionID
}

func flagPrefix(s string) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > 120 {
		return string(r[:120])
	}
	return s
}

// markFlaggedReplies marks the replies in a served thread that this person
// flagged (see ChatMessage.Flag). A reference whose position no longer holds
// the reply it was made on is skipped rather than shown on the wrong one.
func markFlaggedReplies(db Database, user, agentID, sessionID string, msgs []ChatMessage) {
	if db == nil || sessionID == "" {
		return
	}
	var refs []flagRef
	if !db.Get(replyFlagRefTable, flagRefKey(user, agentID, sessionID), &refs) {
		return
	}
	for _, ref := range refs {
		if ref.Index < 0 || ref.Index >= len(msgs) || msgs[ref.Index].Role != "assistant" ||
			!strings.HasPrefix(strings.TrimSpace(msgs[ref.Index].Content), ref.Prefix) {
			continue
		}
		msgs[ref.Index].Flag, msgs[ref.Index].FlagID = ref.Verdict, ref.ID
	}
}

// refFlag files a flag against the reply at index in its thread. One mark per
// reply: a thumbs-down after a thumbs-up replaces it, and the replaced flag is
// gone from the admin's queue too.
func refFlag(db Database, f replyFlag, index int) {
	key := flagRefKey(f.User, f.AgentID, f.SessionID)
	var refs []flagRef
	db.Get(replyFlagRefTable, key, &refs)
	kept := []flagRef{}
	for _, ref := range refs {
		if ref.Index == index {
			db.Unset(replyFlagTable, ref.ID)
			continue
		}
		kept = append(kept, ref)
	}
	kept = append(kept, flagRef{ID: f.ID, Index: index, Verdict: f.Verdict, Prefix: flagPrefix(f.Reply)})
	db.Set(replyFlagRefTable, key, kept)
}

// unflag removes one of a person's flags, and its thread reference.
func unflag(db Database, f replyFlag) {
	db.Unset(replyFlagTable, f.ID)
	key := flagRefKey(f.User, f.AgentID, f.SessionID)
	var refs []flagRef
	if !db.Get(replyFlagRefTable, key, &refs) {
		return
	}
	kept := []flagRef{}
	for _, r := range refs {
		if r.ID != f.ID {
			kept = append(kept, r)
		}
	}
	if len(kept) == 0 {
		db.Unset(replyFlagRefTable, key)
		return
	}
	db.Set(replyFlagRefTable, key, kept)
}

// Flag verdicts and review states.
const (
	flagDown = "down"
	flagUp   = "up"

	flagNew       = "new"       // waiting for the admin
	flagKept      = "kept"      // kept as a case for a future guard
	flagDismissed = "dismissed" // looked at, nothing to do
	flagGood      = "good"      // a thumbs-up: a known-good example, not reviewed
)

// Bounds on what a flag keeps: enough to judge the reply, not a transcript.
const (
	flagReplyMax = 8000
	flagAskedMax = 3000
	flagEvalMax  = 3000
)

// replyFlag is one reply somebody marked.
type replyFlag struct {
	ID        string    `json:"id"`
	At        time.Time `json:"at"`
	User      string    `json:"user"`
	AgentID   string    `json:"agent_id"`
	Agent     string    `json:"agent"`
	SessionID string    `json:"session_id"`
	Model     string    `json:"model"`
	Verdict   string    `json:"verdict"`
	// AgentOwner is who looks after the agent: the flag is theirs to read
	// first (agent_feedback.go). "" for one of gohort's own agents, and on
	// flags from before, which went to the admin directly.
	AgentOwner string `json:"agent_owner,omitempty"`
	Evaluation string `json:"evaluation,omitempty"`
	Asked      string `json:"asked,omitempty"`
	Reply      string `json:"reply"`
	Status     string `json:"status"`
	// The turn around the reply, for testing a drafted guard against it:
	// what the assistant showed earlier in the same turn, and how many tool
	// calls the turn made. TurnKept is false on flags from before these were
	// recorded, and on replies that could not be found in their thread.
	Earlier   string `json:"earlier,omitempty"`
	ToolCalls int    `json:"tool_calls,omitempty"`
	TurnKept  bool   `json:"turn_kept,omitempty"`
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}

// handleReplyFlag files a thumbs-up or thumbs-down on one of the caller's own
// replies. POST {session_id, agent_id, reply, verdict, evaluation}. The reply
// is matched in the stored session, so what the admin reads is what the agent
// said, with the message before it and the model that wrote it.
func (T *OrchestrateApp) handleReplyFlag(c *jsonapi.Call, req struct {
	SessionID  string `json:"session_id"`
	AgentID    string `json:"agent_id"`
	Reply      string `json:"reply"`
	Verdict    string `json:"verdict"`
	Evaluation string `json:"evaluation"`
}) (any, error) {
	r := c.R
	user := c.User
	if r.Method == http.MethodDelete {
		// Pressed again: take it back. Only the person's own.
		var f replyFlag
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" || !T.DB.Get(replyFlagTable, id, &f) || f.User != user {
			return nil, jsonapi.NotFound("no such flag")
		}
		unflag(T.DB, f)
		return map[string]any{"ok": true, "message": "Taken back."}, nil
	}
	req.Evaluation = strings.TrimSpace(req.Evaluation)
	switch {
	case req.Verdict != flagDown && req.Verdict != flagUp:
		return nil, jsonapi.BadRequest("verdict must be up or down")
	case req.Verdict == flagDown && req.Evaluation == "":
		return nil, jsonapi.BadRequest("Say what was wrong with the reply: that is what a fix is built from.")
	case strings.TrimSpace(req.Reply) == "":
		return nil, jsonapi.BadRequest("no reply to flag")
	}
	udb := UserDB(T.DB, user)
	sess, found := loadChatSession(udb, req.AgentID, req.SessionID)
	if found && sess.Incognito {
		return nil, jsonapi.BadRequest("This is an incognito session: nothing from it is kept, so it cannot be flagged.")
	}
	f := replyFlag{
		ID: UUIDv4(), At: time.Now(), User: user, AgentID: req.AgentID, SessionID: req.SessionID,
		Verdict: req.Verdict, Evaluation: clip(req.Evaluation, flagEvalMax), Reply: clip(req.Reply, flagReplyMax),
		Status: flagNew,
	}
	if f.Verdict == flagUp {
		f.Status = flagGood
	}
	// The agent's feedback, for whoever looks after it (agent_feedback.go):
	// the person's own agent, or one shared with them. gohort's own go to
	// the admin's review as before.
	if a, ok := findAgentByNameOrID(udb, user, req.AgentID); ok {
		f.Agent = chFirst(a.Name, a.ID)
		if f.AgentOwner = feedbackOwner(a); f.AgentOwner != "" {
			f.Status = flagOwner
		}
	}
	index := -1
	if found {
		if i, asked, ok := findFlaggedReply(sess, req.Reply); ok {
			m := sess.Messages[i]
			index = i
			f.Reply = clip(m.Content, flagReplyMax)
			f.Asked = clip(asked, flagAskedMax)
			if m.Usage != nil {
				f.Model = m.Usage.Model
			}
			f.Earlier, f.ToolCalls = turnAround(sess.Messages, i)
			f.Earlier, f.TurnKept = clip(f.Earlier, flagReplyMax), true
		}
	}
	f.Model = replyguard.NormalizeModel(f.Model)
	T.DB.Set(replyFlagTable, f.ID, f)
	if index >= 0 {
		refFlag(T.DB, f, index)
	}
	Log("[orchestrate.flag] user=%q agent=%q model=%s marked a reply %s", user, f.Agent, f.Model, f.Verdict)
	T.notifyFeedback(f)
	var msg string
	switch {
	case f.AgentOwner == user:
		msg = "Kept on " + f.Agent + "'s feedback: Builder reads it when you change the agent, and you can send it to the admin from there."
	case f.AgentOwner != "":
		msg = "Sent to " + personName(f.AgentOwner) + ", who looks after " + f.Agent + "."
	case f.Verdict == flagDown:
		msg = "Sent to the admin for review."
	default:
		msg = "Sent to the admin as a good example, for them to keep or not."
	}
	return map[string]any{"ok": true, "message": msg, "id": f.ID, "verdict": f.Verdict}, nil
}

// findFlaggedReply finds the assistant message a flag is about, newest first:
// the one whose text matches, else the one that starts the same way (a bubble
// can differ from the stored text by trailing whitespace or a late edit). It
// returns the message the person sent before it too.
func findFlaggedReply(sess ChatSession, reply string) (int, string, bool) {
	want := strings.TrimSpace(reply)
	prefix := want
	if r := []rune(prefix); len(r) > 200 {
		prefix = string(r[:200])
	}
	match := -1
	for i := len(sess.Messages) - 1; i >= 0 && match < 0; i-- {
		if m := sess.Messages[i]; m.Role == "assistant" && strings.TrimSpace(m.Content) == want {
			match = i
		}
	}
	for i := len(sess.Messages) - 1; i >= 0 && match < 0; i-- {
		if m := sess.Messages[i]; m.Role == "assistant" && strings.HasPrefix(strings.TrimSpace(m.Content), prefix) {
			match = i
		}
	}
	if match < 0 {
		return -1, "", false
	}
	asked := ""
	for i := match - 1; i >= 0; i-- {
		if sess.Messages[i].Role == "user" {
			asked = sess.Messages[i].Content
			break
		}
	}
	return match, asked, true
}

// turnAround is what the assistant said earlier in the turn that ends at
// index i (the rounds after the person's message), and how many tool calls
// the turn made.
func turnAround(msgs []ChatMessage, i int) (earlier string, toolCalls int) {
	toolCalls = len(msgs[i].ToolCalls)
	var parts []string
	for j := i - 1; j >= 0 && msgs[j].Role != "user"; j-- {
		if msgs[j].Role == "assistant" {
			toolCalls += len(msgs[j].ToolCalls)
			if strings.TrimSpace(msgs[j].Content) != "" {
				parts = append([]string{msgs[j].Content}, parts...)
			}
		}
	}
	return strings.Join(parts, "\n\n"), toolCalls
}

// requireAdmin answers a non-admin with 403 and reports whether to go on.
func (T *OrchestrateApp) requireAdmin(c *jsonapi.Call) error {
	if !RequestIsAdmin(c.R) {
		return jsonapi.Forbidden("admin only")
	}
	return nil
}

// handleReplyFlags lists the flags for the admin: the thumbs-downs to review
// and the thumbs-ups kept as good examples. GET.
func (T *OrchestrateApp) handleReplyFlags(c *jsonapi.Call) (any, error) {
	if err := T.requireAdmin(c); err != nil {
		return nil, err
	}
	type row struct {
		replyFlag
		Label string `json:"label"`
	}
	review, good := []row{}, []row{}
	for _, k := range T.DB.Keys(replyFlagTable) {
		var f replyFlag
		// An agent owner's feedback is theirs until they send it on.
		if !T.DB.Get(replyFlagTable, k, &f) || ownersFlag(f) {
			continue
		}
		rw := row{replyFlag: f, Label: clip(chFirst(f.Evaluation, f.Reply), 160)}
		if f.Verdict == flagUp {
			good = append(good, rw)
		} else {
			review = append(review, rw)
		}
	}
	// Waiting ones first, then newest first.
	sort.Slice(review, func(i, j int) bool {
		if (review[i].Status == flagNew) != (review[j].Status == flagNew) {
			return review[i].Status == flagNew
		}
		return review[i].At.After(review[j].At)
	})
	sort.Slice(good, func(i, j int) bool {
		if (good[i].Status == flagGood) != (good[j].Status == flagGood) {
			return good[i].Status == flagGood
		}
		return good[i].At.After(good[j].At)
	})
	return map[string]any{"review": review, "good": good}, nil
}

// handleReplyFlagStatus sets a flag's review state, or deletes it. POST
// ?id=&status=kept|dismissed|new|delete.
func (T *OrchestrateApp) handleReplyFlagStatus(c *jsonapi.Call, _ struct{}) (any, error) {
	r := c.R
	if err := T.requireAdmin(c); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	var f replyFlag
	if id == "" || !T.DB.Get(replyFlagTable, id, &f) || ownersFlag(f) {
		return nil, jsonapi.NotFound("no such flag")
	}
	switch status {
	case "delete":
		unflag(T.DB, f)
	case flagKept, flagDismissed, flagNew:
		f.Status = status
		T.DB.Set(replyFlagTable, id, f)
	default:
		return nil, jsonapi.BadRequest("status must be kept, dismissed, new or delete")
	}
	return map[string]any{"ok": true}, nil
}

// replyGuardRow is one line of the guard table: a guard for all tiers, or on
// the lead or the worker tier.
type replyGuardRow struct {
	Key        string `json:"_id"`
	Guard      string `json:"guard"`
	Group      string `json:"group"`
	Desc       string `json:"desc,omitempty"`
	Scope      string `json:"scope"`
	ScopeLabel string `json:"scope_label"`
	Mode       string `json:"_mode"`
	Follows    string `json:"follows,omitempty"` // what a tier row takes from All tiers
	Retries    int    `json:"retries"`
	Note       string `json:"note_value,omitempty"`
	NoteOwn    bool   `json:"note_own,omitempty"`
	Editable   bool   `json:"_note_editable,omitempty"`
	RetriesOwn bool   `json:"retries_own,omitempty"`
	Checks     string `json:"checks_json,omitempty"` // a drafted guard's checks for this scope, as JSON
	ChecksOwn  bool   `json:"checks_own,omitempty"`
	Fires      string `json:"fires,omitempty"`
	Authored   bool   `json:"_authored,omitempty"`
	Override   bool   `json:"_override,omitempty"`   // this tier has settings of its own
	CanRevert  bool   `json:"_can_revert,omitempty"` // a customized built-in, on its All tiers row
	Warning    string `json:"warning,omitempty"`
	Acted      int    `json:"acted"`
	Shadowed   int    `json:"shadowed"`
	// Of the recent corrections whose turn has ended: how many got the work
	// done (a tool ran after), and how many look like misfires (the same
	// reply came back, or one answering the correction).
	Fixed    int `json:"fixed"`
	Misfired int `json:"misfired"`
	// On trip: correct straight away, or ask the agent first. Only a guard
	// that can ask shows the control (_can_ask).
	OnTrip  string `json:"_on_trip,omitempty"`
	CanAsk  bool   `json:"_can_ask,omitempty"`
	TripOwn bool   `json:"trip_own,omitempty"`
	// What the agent said each time it was asked.
	Agreed   int    `json:"agreed,omitempty"`
	Stood    int    `json:"stood,omitempty"`
	Unbacked int    `json:"unbacked,omitempty"`
	Asks     string `json:"asks,omitempty"`
	// Suggest is what the record says about the on-trip choice, if anything:
	// a suggestion for the admin, never applied by itself.
	Suggest string `json:"suggest,omitempty"`
	Last    string `json:"last,omitempty"`
	Samples string `json:"samples,omitempty"`
	// Change compares the guard on a tier's new model with the one before
	// (guardModelChangeNote).
	Change string `json:"change,omitempty"`
	// Cases is the misfires among the samples as known replies, ready to
	// paste into a built-in guard's list (guardCaseLiteral).
	Cases string `json:"cases,omitempty"`
}

// guardMisfireWarning is the row's warning when most of a guard's recent
// corrections whose turn has ended look like misfires, at least two of them.
// Comparing a guard across a tier's change of model: each model needs this
// many runs before its rate means anything, and a guard quiet for this many
// on the new model is said to be.
const (
	guardChangeMinRuns   = 20
	guardChangeQuietRuns = 300
)

// guardModelChangeNote compares a guard on a tier's current model with the
// model the tier ran before, from the runs counted on each (TurnTally):
// firings per 100 runs on both, and what to consider. A suggestion only,
// never a change. judged and misfired are the current model's recent
// corrections and how many of them misfired. "" when there is nothing to
// say yet: either model with too few runs, or a guard neither model tripped.
func guardModelChangeNote(g replyguard.Guard, tier string, mode replyguard.Mode, old, cur replyguard.TurnTally, judged, misfired int) string {
	if cur.Turns < guardChangeMinRuns || old.Turns < guardChangeMinRuns {
		return ""
	}
	nowFired, wasFired := cur.Fired[g.ID], old.Fired[g.ID]
	per100 := func(n, runs int) string { return strconv.FormatFloat(float64(n)*100/float64(runs), 'f', 1, 64) }
	if nowFired == 0 {
		if cur.Turns < guardChangeQuietRuns || wasFired == 0 {
			return ""
		}
		note := fmt.Sprintf("Has not fired in %d runs on %s (%s per 100 on %s).", cur.Turns, cur.Model, per100(wasFired, old.Turns), old.Model)
		if g.Judge && mode == replyguard.On {
			note += fmt.Sprintf(" It costs a model call each check: consider Shadow on the %s.", tier)
		}
		return note
	}
	note := fmt.Sprintf("On %s it fires %s per 100 runs; %s per 100 on %s.", cur.Model, per100(nowFired, cur.Turns), per100(wasFired, old.Turns), old.Model)
	if judged >= 3 && misfired*2 > judged {
		note += fmt.Sprintf(" %d of its last %d corrections on %s misfired", misfired, judged, cur.Model)
		if mode == replyguard.On {
			note += fmt.Sprintf(": consider Shadow on the %s", tier)
		}
		note += "."
	}
	return note
}

// guardCaseLiteral is a misfired sample as a known reply for its guard: the
// literal a built-in guard's case list takes (guardCase in core's
// agent_loop_replyguards_cases_test.go), with Trips false. A sample keeps the
// reply's last part only, and not what ran before it, so the title says when
// the start is missing and the comment asks for the rest.
func guardCaseLiteral(model string, smp replyguard.Sample) string {
	title := fmt.Sprintf("misfired on %s, %s (%s)", model, smp.At.Format("2006-01-02"), smp.Outcome)
	if strings.HasPrefix(smp.Text, "...") {
		title += ", the reply's end only"
	}
	return fmt.Sprintf("{Title: %s, Trips: false,\n\tReply: %s},\n", strconv.Quote(title), strconv.Quote(smp.Text))
}

func guardMisfireWarning(misfired, judged int) string {
	if misfired < 2 || misfired*2 < judged {
		return ""
	}
	return fmt.Sprintf("%d of its last %d corrections came back as the same reply, or as a reply to the correction itself: it may be firing on good replies. Read the recent replies in Detail, and consider Shadow.", misfired, judged)
}

// Thresholds for suggesting an on-trip change. Few enough samples that a
// suggestion comes while it matters, enough that one bad day does not make
// one.
const (
	suggestAskMisfires = 3 // misfires among the recent corrections, before Ask is suggested
	suggestCorrectAsks = 8 // asks, before an agent that always agrees suggests Correct
)

// guardTripSuggestion reads a tier's record against its on-trip choice. It
// suggests; the admin decides. Moving to a looser response by itself would let
// a run of bad answers turn a check down with nobody watching.
func guardTripSuggestion(onTrip string, judged, misfired, agreed, stood, unbacked int) string {
	asked := agreed + stood + unbacked
	switch onTrip {
	case replyguard.TripAsk:
		if stood >= 2 && stood*2 >= asked {
			return fmt.Sprintf("The agent's reply stood in %d of %d asks. Read them under Recent firings (Asked the agent): if the check was right, switch back to Correct.", stood, asked)
		}
		if asked >= suggestCorrectAsks && (agreed+unbacked)*10 >= asked*9 && stood == 0 {
			return fmt.Sprintf("The agent never disputed the check with the record in %d asks: asking costs a model call each time and changes nothing here. Consider Correct.", asked)
		}
	default:
		if misfired >= suggestAskMisfires && misfired*2 >= judged {
			return fmt.Sprintf("%d of its last %d corrections look like misfires on this tier. Consider Ask: the agent is asked first, and a reply it backs with a real tool result stands.", misfired, judged)
		}
	}
	return ""
}

// guardOutcomeLabel is how the page reads an outcome.
func guardOutcomeLabel(out string) string {
	switch out {
	case replyguard.OutcomeFixed:
		return "a tool ran after it"
	case replyguard.OutcomeUnchanged:
		return "the same reply came back (likely a misfire)"
	case replyguard.OutcomeAnswered:
		return "the reply answered the correction (likely a misfire)"
	case replyguard.OutcomeRewritten:
		return "rewritten, no tool"
	case replyguard.OutcomeStood:
		return "asked, the agent cited the record and the reply stood (likely a misfire)"
	}
	return ""
}

// handleReplyGuards lists every guard on three rows: all tiers, the lead and
// the worker, each with the model the tier runs and what the guard caught
// there. GET.
func (T *OrchestrateApp) handleReplyGuards(c *jsonapi.Call) (any, error) {
	if err := T.requireAdmin(c); err != nil {
		return nil, err
	}
	stats := replyguard.Stats()
	type change struct {
		old, cur replyguard.TurnTally
		ok       bool
	}
	changes := map[string]change{}
	for _, scope := range []string{replyguard.Lead, replyguard.Worker} {
		o, c, ok := replyguard.ModelChangeOn(scope)
		changes[scope] = change{o, c, ok}
	}
	var rows []replyGuardRow
	for _, g := range replyguard.Guards() {
		group := g.Name
		if g.Judge {
			group += " (judge: a model call per check)"
		}
		if g.Authored {
			group += " (drafted)"
		}
		customized := replyguard.Customized(g.ID)
		if customized {
			group += " · customized"
		}
		var authoredChecks []replyguard.Check
		defNote := g.Note
		if g.Authored {
			if a, ok := replyguard.LoadAuthored(g.ID); ok {
				authoredChecks, defNote = a.Checks, a.Correction
			}
		}
		for _, scope := range replyguard.Scopes() {
			eff := replyguard.Resolve(g.ID, scope)
			own, hasOwn := replyguard.SettingFor(g.ID, scope)
			row := replyGuardRow{Key: g.ID + "|" + scope, Guard: g.ID, Group: group, Scope: scope,
				Mode: string(eff.Mode), Retries: eff.Retries, Editable: g.Editable(), Authored: g.Authored,
				Note: chFirst(eff.Note, defNote), NoteOwn: hasOwn && own.Note != "", RetriesOwn: hasOwn && own.Retries > 0,
				ChecksOwn: hasOwn && len(own.Checks) > 0,
				OnTrip:    eff.OnTrip, CanAsk: g.Asks, TripOwn: hasOwn && own.OnTrip != ""}
			checks := authoredChecks
			if len(eff.Checks) > 0 {
				checks = eff.Checks
			}
			if g.Authored && len(checks) > 0 {
				cj, _ := json.MarshalIndent(checks, "", "  ")
				row.Checks, row.Fires = string(cj), replyguard.DescribeAll(checks)
			}
			model := ""
			if scope == replyguard.AllTiers {
				row.ScopeLabel, row.Desc = "All tiers", g.Desc
				row.CanRevert = customized && !g.Authored
			} else {
				model = replyguard.CurrentModel(scope)
				row.ScopeLabel = strings.ToUpper(scope[:1]) + scope[1:]
				if model != "" {
					row.ScopeLabel += ": " + model
				}
				row.Override = hasOwn
				if !hasOwn || own.Mode == "" {
					row.Follows = "mode follows All tiers"
				}
				if hasOwn && own.SetOn != "" && model != "" && own.SetOn != model {
					row.Warning = fmt.Sprintf("Set on %s; the %s is now %s. Review it, or Remove to follow All tiers.", own.SetOn, scope, model)
				}
			}
			var b, cases strings.Builder
			var last time.Time
			judged := 0
			for _, st := range stats {
				if st.ID != g.ID || (scope != replyguard.AllTiers && st.Tier != scope) {
					continue
				}
				row.Acted += st.Acted
				row.Shadowed += st.Shadowed
				row.Agreed += st.Agreed
				row.Stood += st.Stood
				row.Unbacked += st.Unbacked
				if st.Last.After(last) {
					last = st.Last
				}
				for _, smp := range st.Samples {
					tag := "corrected"
					if smp.Shadow {
						tag = "shadow: left as it was"
					}
					if l := guardOutcomeLabel(smp.Outcome); l != "" {
						tag += ": " + l
						judged++
						switch {
						case smp.Outcome == replyguard.OutcomeFixed:
							row.Fixed++
						case replyguard.Misfire(smp.Outcome):
							row.Misfired++
						}
					}
					if !g.Authored && replyguard.Misfire(smp.Outcome) {
						cases.WriteString(guardCaseLiteral(st.Model, smp))
					}
					fmt.Fprintf(&b, "[%s, %s, %s]\n%s\n", smp.At.Local().Format("Jan 2 15:04"), st.Model, tag, smp.Text)
					if smp.After != "" && smp.Outcome != replyguard.OutcomeUnchanged {
						fmt.Fprintf(&b, "  then sent: %s\n", smp.After)
					}
					b.WriteString("\n")
				}
			}
			if ch := changes[scope]; ch.ok {
				var cj, cm int // the current model's judged corrections and misfires
				for _, st := range stats {
					if st.ID == g.ID && st.Model == ch.cur.Model {
						for _, smp := range st.Samples {
							if smp.Outcome != "" {
								cj++
								if replyguard.Misfire(smp.Outcome) {
									cm++
								}
							}
						}
					}
				}
				row.Change = guardModelChangeNote(g, scope, eff.Mode, ch.old, ch.cur, cj, cm)
			}
			if !last.IsZero() {
				row.Last = last.Format(time.RFC3339)
			}
			// Most of its recent corrections ended where a misfire ends: say so
			// on the row, where it is seen, rather than leave it to someone
			// reading the conversations the guard rewrote.
			if w := guardMisfireWarning(row.Misfired, judged); w != "" {
				row.Warning = strings.TrimSpace(row.Warning + " " + w)
			}
			if g.Asks {
				if n := row.Agreed + row.Stood + row.Unbacked; n > 0 {
					row.Asks = fmt.Sprintf("Asked %d times: agreed %d, stood %d, disputed with nothing in the record %d.", n, row.Agreed, row.Stood, row.Unbacked)
				}
				row.Suggest = guardTripSuggestion(eff.OnTrip, judged, row.Misfired, row.Agreed, row.Stood, row.Unbacked)
			}
			row.Samples = strings.TrimSpace(b.String())
			if cases.Len() > 0 {
				row.Cases = "// " + g.ID + ": replies it caught that were fine. Add them to its list in\n" +
					"// core/agent_loop_replyguards_cases_test.go, with what ran before each if the\n" +
					"// guard reads it (Earlier, ToolsRan), and fix the guard until they pass.\n" + cases.String()
			}
			rows = append(rows, row)
		}
	}
	return map[string]any{"records": rows}, nil
}

// guardScope reads "<guard>|<scope>" from ?id=.
func guardScope(r *http.Request) (string, string) {
	id, scope, _ := strings.Cut(strings.TrimSpace(r.URL.Query().Get("id")), "|")
	if scope == "" {
		scope = replyguard.AllTiers
	}
	return id, scope
}

// handleReplyGuardMode sets a guard's mode on one scope. POST
// ?id=<guard>|<scope> with {"_mode": on|shadow|off}.
func (T *OrchestrateApp) handleReplyGuardMode(c *jsonapi.Call, body map[string]string) (any, error) {
	r := c.R
	if err := T.requireAdmin(c); err != nil {
		return nil, err
	}
	id, scope := guardScope(r)
	if err := replyguard.Put(replyguard.Setting{ID: id, Scope: scope, Mode: replyguard.Mode(strings.TrimSpace(body["_mode"]))}); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	Log("[orchestrate.replyguard] %s on %s set to %q", id, scope, body["_mode"])
	recordGuardChange(r, c.User, id, scope, "set to "+guardModeWord(strings.TrimSpace(body["_mode"])))
	return map[string]any{"ok": true}, nil
}

// handleReplyGuardTrip sets what a guard does once it trips, on one scope.
// POST ?id=<guard>|<scope> with {"_on_trip": correct|ask}. Correct on a tier
// that follows All tiers' Correct is no change, and clears the tier's own.
func (T *OrchestrateApp) handleReplyGuardTrip(c *jsonapi.Call, body map[string]string) (any, error) {
	if err := T.requireAdmin(c); err != nil {
		return nil, err
	}
	id, scope := guardScope(c.R)
	trip := strings.TrimSpace(body["_on_trip"])
	if err := replyguard.Put(replyguard.Setting{ID: id, Scope: scope, OnTrip: trip}); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	if scope != replyguard.AllTiers && trip == replyguard.Resolve(id, "").OnTrip {
		replyguard.ClearPart(id, scope, "on_trip")
	}
	Log("[orchestrate.replyguard] %s on %s: on trip %q", id, scope, trip)
	recordGuardChange(c.R, c.User, id, scope, "once it trips, "+guardTripWord(trip))
	return map[string]any{"ok": true}, nil
}

// replyGuardTripOptions is the on-trip control, on a guard that can ask.
func replyGuardTripOptions() []ui.SelectOption {
	return []ui.SelectOption{
		{Value: replyguard.TripCorrect, Label: "Correct"},
		{Value: replyguard.TripAsk, Label: "Ask first"},
	}
}

// handleReplyGuardSetting edits a scope's note, retries and, for a drafted
// guard, its checks. POST ?id=<guard>|<scope> with {note, retries, checks}.
// An empty note, zero retries or empty checks put that part back to what the
// scope above says.
func (T *OrchestrateApp) handleReplyGuardSetting(c *jsonapi.Call, body struct {
	Note    string `json:"note"`
	Retries int    `json:"retries"`
	Checks  string `json:"checks"`
}) (any, error) {
	r := c.R
	if err := T.requireAdmin(c); err != nil {
		return nil, err
	}
	id, scope := guardScope(r)
	g, ok := replyguard.Lookup(id)
	if !ok {
		return nil, jsonapi.NotFound("no such guard")
	}
	set := replyguard.Setting{ID: id, Scope: scope, Retries: body.Retries}
	// A note that is the guard's own, word for word, is not a change.
	def := g.Note
	if a, ok := replyguard.LoadAuthored(id); ok {
		def = a.Correction
	}
	if n := strings.TrimSpace(body.Note); n != "" && n != strings.TrimSpace(def) {
		set.Note = n
	}
	if c := strings.TrimSpace(body.Checks); c != "" {
		if err := json.Unmarshal([]byte(c), &set.Checks); err != nil {
			return nil, jsonapi.BadRequest("the checks are not valid JSON: " + err.Error())
		}
		if a, ok := replyguard.LoadAuthored(id); ok {
			if cur, _ := json.Marshal(a.Checks); string(cur) == mustJSON(set.Checks) && scope == replyguard.AllTiers {
				set.Checks = nil // unchanged from the guard's own
			}
		}
	}
	if err := replyguard.Put(set); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	if set.Note == "" {
		replyguard.ClearPart(id, scope, "note")
	}
	if set.Retries == 0 {
		replyguard.ClearPart(id, scope, "retries")
	}
	if len(set.Checks) == 0 {
		replyguard.ClearPart(id, scope, "checks")
	}
	Log("[orchestrate.replyguard] %s on %s edited", id, scope)
	recordGuardChange(r, c.User, id, scope, guardSettingWords(set))
	return map[string]any{"ok": true}, nil
}

// recordGuardChange writes a change to a reply check's settings to the
// activity log, by the check's name: what a check catches and lets through
// is an administrator's change worth a record of who made it.
func recordGuardChange(r *http.Request, user, id, scope, what string) {
	RecordActivity(r, activity.Settings, user, fmt.Sprintf("reply check %q on %s: %s", guardName(id), guardScopeWords(scope), what))
}

// guardName is a reply check as the admin page names it.
func guardName(id string) string {
	if a, ok := replyguard.LoadAuthored(id); ok && strings.TrimSpace(a.Name) != "" {
		return a.Name
	}
	if g, ok := replyguard.Lookup(id); ok && strings.TrimSpace(g.Name) != "" {
		return g.Name
	}
	return id
}

func guardScopeWords(scope string) string {
	if scope == "" || scope == replyguard.AllTiers {
		return "all tiers"
	}
	return "the " + scope + " tier"
}

func guardModeWord(mode string) string {
	if mode == "" {
		return "follow the scope above"
	}
	return mode
}

func guardTripWord(trip string) string {
	switch trip {
	case replyguard.TripAsk:
		return "ask first"
	case replyguard.TripCorrect:
		return "correct"
	}
	return "follow the scope above"
}

// guardSettingWords says what a settings edit left in place: a note,
// retries and checks of the scope's own, or each one following the scope
// above.
func guardSettingWords(set replyguard.Setting) string {
	var parts []string
	if set.Note != "" {
		parts = append(parts, "its own correction note")
	}
	if set.Retries > 0 {
		parts = append(parts, fmt.Sprintf("%d retries", set.Retries))
	}
	if len(set.Checks) > 0 {
		parts = append(parts, fmt.Sprintf("%d check(s) of its own", len(set.Checks)))
	}
	if len(parts) == 0 {
		return "settings edited, all following the scope above"
	}
	return "settings edited: " + strings.Join(parts, ", ")
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// handleReplyGuardClear removes a tier's own settings (Remove), or puts a
// built-in guard back as shipped (?revert=1). POST ?id=<guard>|<scope>.
func (T *OrchestrateApp) handleReplyGuardClear(c *jsonapi.Call, _ struct{}) (any, error) {
	r := c.R
	if err := T.requireAdmin(c); err != nil {
		return nil, err
	}
	id, scope := guardScope(r)
	g, ok := replyguard.Lookup(id)
	if !ok {
		return nil, jsonapi.NotFound("no such guard")
	}
	if r.URL.Query().Get("revert") == "1" {
		if g.Authored {
			return nil, jsonapi.BadRequest("a drafted guard has no shipped version to revert to")
		}
		replyguard.Revert(id)
		Log("[orchestrate.replyguard] %s reverted to default", id)
	} else {
		replyguard.Clear(id, scope)
		Log("[orchestrate.replyguard] %s on %s cleared", id, scope)
	}
	return map[string]any{"ok": true}, nil
}

// replyGuardModeOptions is the three-way control on each row.
func replyGuardModeOptions() []ui.SelectOption {
	return []ui.SelectOption{
		{Value: string(replyguard.On), Label: "On"},
		{Value: string(replyguard.Shadow), Label: "Shadow"},
		{Value: string(replyguard.Off), Label: "Off"},
	}
}

func init() {
	for _, s := range replyGuardSections() {
		sections.RegisterAdminSection(sections.AdminSectionEntry{App: "/orchestrate", Section: s})
	}
}

// subheading labels one table among several in a section: a table carries no
// heading of its own to say which question it answers.
func subheading(text string) ui.Card {
	return ui.Card{HTML: `<div style="font-size:var(--fs-xs, 0.74rem);letter-spacing:0.05em;text-transform:uppercase;color:var(--text-mute);margin:0.9rem 0 0.25rem">` +
		html.EscapeString(text) + `</div>`}
}

// replyGuardControls is the guard table, shown at the top of Correction
// checks (judge_records.go): every guard for all tiers and on the lead and the
// worker, what it caught there, and how it is set.
func replyGuardControls() []ui.Component {
	guards := orchPath("api/console/reply-guards")
	return []ui.Component{
		subheading("Guards, by tier"),
		ui.Table{Source: guards, RowKey: "_id", GroupBy: "group",
			Columns: []ui.Col{
				{Field: "scope_label", Label: "Tier", Flex: 2},
				{Field: "acted", Label: "Corrected", Format: "thousands"},
				{Field: "fixed", Label: "Done (recent)", Format: "thousands"},
				{Field: "misfired", Label: "Misfired (recent)", Format: "thousands"},
				{Field: "shadowed", Label: "Shadow", Format: "thousands"},
				{Field: "retries", Label: "Retries"},
				{Field: "last", Label: "Last", Format: "reltime", Mute: true},
				{Field: "follows", Label: "", Mute: true},
				{Field: "warning", Label: "", Flex: 3, Line: 2},
				{Field: "suggest", Label: "", Flex: 3, Line: 2},
				{Field: "change", Label: "", Flex: 3, Line: 2},
				{Field: "desc", Label: "", Flex: 4, Mute: true, Line: 2},
			},
			RowActions: []ui.RowAction{
				{Type: "segmented", Field: "_mode", PostTo: guards + "/mode?id={_id}", Options: replyGuardModeOptions()},
				{Type: "segmented", Field: "_on_trip", OnlyIf: "_can_ask", PostTo: guards + "/trip?id={_id}", Options: replyGuardTripOptions()},
				{Type: "button", Label: "Edit", Compact: true, Method: "client", PostTo: "reply_guard_edit"},
				{Type: "button", Label: "Remove", Compact: true, OnlyIf: "_override", PostTo: guards + "/clear?id={_id}",
					Confirm: "Remove this tier's own settings? It follows All tiers again."},
				ui.Expand("Detail", ui.RecordView{Pairs: []ui.DisplayPair{
					{Label: "What the model is told", Field: "note_value", Block: true},
					{Label: "When it was asked first", Field: "asks"},
					{Label: "When it fires", Field: "fires", Block: true},
					{Label: "Recent replies it caught, and what each came to", Field: "samples", Block: true},
					{Label: "Its misfires as test cases, so the guard can be fixed and stay fixed", Field: "cases", Block: true, Copy: true, HideEmpty: true},
				}}),
			},
			// Under the guard's three rows, in its card, since it acts on the
			// whole guard (every tier) rather than on one row. Read against the
			// group's first row, which is the All tiers row.
			GroupActions: []ui.RowAction{
				{Type: "button", Label: "Revert to default", OnlyIf: "_can_revert", PostTo: guards + "/clear?id={_id}&revert=1",
					Confirm: "Put this guard back as it shipped? Every setting on it, for all tiers and each tier, is removed."},
			},
			EmptyText: "No reply guards are registered."},
	}
}

func replyGuardSections() []ui.Section {
	flags := orchPath("api/console/reply-flags")
	flagDetail := ui.RecordView{Pairs: []ui.DisplayPair{
		{Label: "What was wrong", Field: "evaluation", Block: true},
		{Label: "They asked", Field: "asked", Block: true},
		{Label: "The reply", Field: "reply", Block: true},
		{Label: "Agent", Field: "agent"},
		{Label: "Model", Field: "model", Mono: true},
		{Label: "User", Field: "user", Mono: true},
		{Label: "Session", Field: "session_id", Mono: true},
	}}
	status := func(to, label, variant string, onlyIf string) ui.RowAction {
		return ui.RowAction{Type: "button", Label: label, Variant: variant, Compact: true, OnlyIf: onlyIf,
			PostTo: flags + "/status?id={id}&status=" + to}
	}
	return []ui.Section{
		{
			Group:    "Agents",
			Title:    "Flagged Replies",
			Subtitle: "Replies people marked with a thumbs-down, with what they said was wrong. The cases a new reply guard would be built from.",
			Detail: "Keep one that shows a pattern worth a guard; dismiss one that does not. A kept case is what a future guard is tested against: it must catch it.\n\n" +
				"Good examples are replies marked with a thumbs-up. A future guard must NOT catch the ones you keep; one you have not kept counts for nothing, so a thumbs-up pressed on a bad reply cannot teach a guard to let it through.\n\n" +
				"A thumbs on someone's own agent, or one shared with them, goes first to whoever looks after the agent: only what they send on lands here. Thumbs on gohort's own agents come here directly.",
			Wide: true,
			Body: ui.Stack{Children: []ui.Component{
				ui.Table{Source: flags, RecordsField: "review", RowKey: "id",
					Columns: []ui.Col{
						{Field: "at", Label: "When", Format: "reltime", Mute: true},
						{Field: "status", Label: "Status", Type: "badge", Badges: []ui.BadgeMapping{
							{Value: flagNew, Label: "to review", Color: "warning"},
							{Value: flagKept, Label: "kept", Color: "success"},
							{Value: flagDismissed, Label: "dismissed", Color: "mute"},
						}},
						{Field: "agent", Label: "Agent"},
						{Field: "model", Label: "Model", Mute: true},
						{Field: "label", Label: "What was wrong", Flex: 4, Line: 2},
					},
					RowActions: []ui.RowAction{
						ui.Expand("Detail", flagDetail),
						{Type: "button", Label: "✨ Draft a guard", Compact: true, PostTo: orchPath("api/console/reply-guards/draft?flag={id}"),
							Confirm: "Draft a reply guard from this flagged reply? A model drafts it and it is tested against everything flagged; it appears under Drafted guards, and nothing runs until you enable it."},
						status(flagKept, "Keep", "success", ""),
						status(flagDismissed, "Dismiss", "", ""),
						{Type: "button", Label: "Delete", Variant: "danger", Compact: true, PostTo: flags + "/status?id={id}&status=delete",
							Confirm: "Delete this flag? The reply and what was said about it are gone."},
					},
					Search: true, SearchPlaceholder: "Filter by agent, model or what was wrong",
					EmptyText: "Nothing flagged yet. A thumbs-down on any reply lands here."},
				ui.Table{Source: flags, RecordsField: "good", RowKey: "id",
					Columns: []ui.Col{
						{Field: "at", Label: "When", Format: "reltime", Mute: true},
						{Field: "status", Label: "Status", Type: "badge", Badges: []ui.BadgeMapping{
							{Value: flagGood, Label: "to review", Color: "warning"},
							{Value: flagKept, Label: "kept", Color: "success"},
							{Value: flagDismissed, Label: "dismissed", Color: "mute"},
						}},
						{Field: "agent", Label: "Agent"},
						{Field: "model", Label: "Model", Mute: true},
						{Field: "label", Label: "Good example", Flex: 4, Line: 2},
					},
					RowActions: []ui.RowAction{
						ui.Expand("Detail", flagDetail),
						status(flagKept, "Keep", "success", ""),
						status(flagDismissed, "Dismiss", "", ""),
						{Type: "button", Label: "Delete", Variant: "danger", Compact: true, PostTo: flags + "/status?id={id}&status=delete"},
					},
					EmptyText: "No good examples yet. A thumbs-up on one of gohort's own agents, or one an agent's owner sends on, lands here for you to keep or not."},
			}},
		},
	}
}
