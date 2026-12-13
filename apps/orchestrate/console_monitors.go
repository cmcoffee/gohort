package orchestrate

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/timing"
)

// handleConsoleMonitorRelink re-points a broken monitor's wake agent at a live
// one and clears the broken flag — but LEAVES it paused, so recovery finishes
// with an explicit Resume (which re-checks the now-healthy dependency).
func (T *OrchestrateApp) handleConsoleMonitorRelink(c *jsonapi.Call, _ struct{}) (any, error) {
	r := c.R
	user := c.User
	name := strings.TrimSpace(r.URL.Query().Get("id"))
	newAgent := strings.TrimSpace(r.URL.Query().Get("value"))
	// The agent is OPTIONAL for a monitor: an empty WakeAgent resolves to the
	// deployment default channel agent, and a direct-delivery monitor doesn't use
	// the agent for delivery at all — so "" / the __default__ sentinel means
	// "just use the default", and the picker no longer forces a specific choice.
	// A real id is still validated + used when the user DOES want a specific
	// persona (the case that actually matters, notify=channel).
	useDefault := newAgent == "" || newAgent == "__default__"
	if !useDefault {
		if _, ok := loadAgent(UserDB(T.DB, user), newAgent); !ok {
			return nil, jsonapi.BadRequest("no such agent")
		}
	}
	if useDefault {
		newAgent = "" // deployment default channel agent
	}
	// Paused stays true on purpose — the user resumes explicitly.
	if err := relinkMonitorToAgent(user, name, newAgent, false); err != nil {
		return nil, jsonapi.NotFound(err.Error())
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// handleConsoleMonitorGet returns an event monitor's editable record for the
// Scheduler edit modal: what it watches for, what it hands the agent when it
// fires, and how often it looks. Only scheduled kinds (poll / http_poll /
// watch) carry an interval; a webhook monitor is push-triggered and reports
// schedulable=false — it still has a condition and a brief to edit, which is
// why it now gets an editor at all.
//
// Every kind's condition fields are returned, not just the current kind's: the
// editor shows one kind's section and the rest are absent from the record
// anyway (omitempty on the way in), so branching here would only move the same
// switch to the far side of the wire.
func (T *OrchestrateApp) handleConsoleMonitorGet(c *jsonapi.Call) (any, error) {
	r := c.R
	user := c.User
	m, found := GetEventMonitor(RootDB, user, strings.TrimSpace(r.URL.Query().Get("id")))
	if !found {
		return nil, jsonapi.NotFound("no such monitor")
	}
	// One handed to a sub-agent shows its brief without the handoff line and
	// the sub-agent in the "Who does it" picker; one that wakes no agent has
	// neither.
	brief, forID := m.WakeBrief, ""
	var forOptions []scheduleForOption
	if monitorWakesAgent(m) {
		brief, forID, forOptions = scheduleHandoffView(UserDB(T.DB, user), user, m.WakeAgent, m.WakeBrief)
	}
	return map[string]any{
		"name":             m.Name,
		"kind":             m.Kind,
		"interval_seconds": m.IntervalSeconds,
		"interval_minutes": m.IntervalSeconds / 60,
		"daily_at":         strings.ReplaceAll(fmtDailyAt(m.DailyAt), " ", ""),
		"periods":          monitorPeriodsOut(m),
		"until":            monitorUntilOut(m),
		"schedulable":      IsScheduledEventKind(m.Kind),
		"paused":           m.Paused,
		// 0 keeps checking through failures, backing off; N pauses it after
		// N failed checks in a row.
		"pause_after_failures": m.PauseAfterFailures,
		// What it tells the woken agent — every kind has one, including the
		// push-triggered webhook. A monitor that only texts or posts
		// directly wakes nobody, so the editor leaves the brief out.
		"wake_brief":  brief,
		"for":         forID,
		"for_options": forOptions,
		"notify":      m.Notify,
		"wakes_agent": monitorWakesAgent(m),
		// poll: the question put to the checker agent, and the answer that
		// counts as a yes. check_agent is shown but not edited here; pointing a
		// monitor at a different agent is what Relink is for.
		"check":          m.Check,
		"match_contains": m.MatchContains,
		"check_agent":    m.CheckAgent,
		// http_poll: the fetch, the extraction, and the test.
		"url":        m.URL,
		"json_path":  m.JSONPath,
		"regex":      m.Regex,
		"compare_op": m.CompareOp,
		"threshold":  m.Threshold,
		// watch: the source is the tool call, shown read-only — re-pointing it
		// is a different operation from editing what it watches for. The format
		// script IS editable: it shapes the alert, not the source.
		"tool_name":     m.ToolName,
		"source_kind":   m.SourceKind,
		"format_script": m.FormatScript,
	}, nil
}

// handleConsoleMonitorUpdate edits an event monitor in place and re-arms it:
// its poll interval, the brief handed to the woken agent, and the condition it
// watches for. A paused monitor keeps its edit persisted without re-arming (it
// applies on resume). POST ?id=<name>.
//
// Every editable field but the interval is a POINTER: absent preserves what is
// stored. A monitor's record holds four kinds' worth of fields and the editor
// only ever shows one kind's, so "not sent" has to mean "unchanged" or opening
// the modal on a poll monitor would blank the http_poll half of a record that
// had both.
//
// A field belonging to a different kind is REFUSED by name rather than stored.
// It would be dead weight on the record and live weight in the reader's head:
// a poll monitor carrying a url reads like something that fetches it.
func (T *OrchestrateApp) handleConsoleMonitorUpdate(c *jsonapi.Call, body monitorUpdateBody) (any, error) {
	r := c.R
	user := c.User
	m, found := GetEventMonitor(RootDB, user, strings.TrimSpace(r.URL.Query().Get("id")))
	if !found {
		return nil, jsonapi.NotFound("no such monitor")
	}
	// The editor showed the brief without its handoff line, so the line is
	// rebuilt from the picker.
	brief, err := scheduleHandoffEdit(UserDB(T.DB, user), user, m.WakeAgent, m.WakeBrief, body.WakeBrief, body.For)
	if err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	body.WakeBrief = brief
	before := m
	if err := applyMonitorUpdate(&m, body); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	// The stored edge/baseline state describes the condition that was just
	// replaced. Left alone, an http_poll whose threshold moved past the current
	// value reports a RECOVERY from a breach of a threshold that never existed,
	// and a watch whose source moved reports its first re-read as a change.
	// Clearing it makes the next check a silent re-baseline — the same thing
	// import does when it lands a monitor somewhere new (artifact_types.go).
	if monitorConditionChanged(before, m) {
		m.LastHash, m.LastBody, m.LastResult = "", "", ""
		m.LastBreached, m.LastMatched = false, false
	}
	if m.Paused || !IsScheduledEventKind(m.Kind) || !monitorNeedsRearm(before, m) {
		SaveEventMonitor(RootDB, m)
	} else if err := ScheduleEventMonitor(RootDB, m); err != nil {
		// Put the original back, so a rejected edit does not leave the monitor
		// holding a new condition it is not armed to check.
		if before.Paused {
			SaveEventMonitor(RootDB, before)
		} else {
			_ = ScheduleEventMonitor(RootDB, before)
		}
		return nil, jsonapi.BadRequest(err.Error())
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// monitorWakesAgent reports whether a fire can reach an agent, which is the
// only reader of the brief. A bound channel always does; otherwise notify
// lists the destinations (comma-separated, empty = channel), and a list of
// nothing but text and direct runs no LLM turn. An unknown mode delivers
// nothing, so the waker's never-drop fallback wakes the agent after all.
func monitorWakesAgent(m EventMonitor) bool {
	if strings.TrimSpace(m.WakeChannel) != "" {
		return true
	}
	named := false
	for _, mode := range strings.Split(m.Notify, ",") {
		switch strings.TrimSpace(mode) {
		case "":
		case EventNotifyText, EventNotifyDirect:
			named = true
		default:
			return true
		}
	}
	return !named
}

// monitorUpdateBody is what the Scheduler's monitor editor posts. Interval is a
// plain int because zero has no meaning for it (a monitor polling every zero
// seconds is not a thing to express), so absent and zero can safely mean the
// same "leave it".
type monitorUpdateBody struct {
	IntervalSeconds int `json:"interval_seconds"`
	IntervalMinutes int `json:"interval_minutes"`
	// DailyAt: "08:00,18:00" switches the monitor to set times of day, and
	// "" (sent) switches it back to its interval. Nil leaves it as it is.
	DailyAt *string `json:"daily_at"`
	// Periods, when sent, says when checks apply: {} is continuous, days
	// and/or a window restrict them ("during specified time periods").
	Periods *monitorPeriods `json:"periods"`
	// Until, when sent, is the dialog's Until section (schedule_until.go).
	Until *untilBody `json:"until"`
	// PauseAfterFailures, when sent: 0 keeps the monitor checking through
	// failed checks, N pauses it after N of them in a row.
	PauseAfterFailures *int `json:"pause_after_failures"`

	WakeBrief *string `json:"wake_brief"`
	// For is the "Who does it" picker: "" for the agent itself, or a
	// sub-agent's id. Sent only when it was changed.
	For *string `json:"for"`

	// poll
	Check         *string `json:"check"`
	MatchContains *string `json:"match_contains"`

	// http_poll
	URL       *string `json:"url"`
	JSONPath  *string `json:"json_path"`
	Regex     *string `json:"regex"`
	CompareOp *string `json:"compare_op"`
	Threshold *string `json:"threshold"`

	// watch
	FormatScript *string `json:"format_script"`
}

// applyMonitorUpdate writes the posted fields onto m, refusing anything the
// monitor's kind does not own and anything the fire path could not act on.
// Validation happens BEFORE any assignment where it can, so a body that is
// rejected leaves the caller's monitor exactly as it was.
func applyMonitorUpdate(m *EventMonitor, body monitorUpdateBody) error {
	secs := body.IntervalSeconds
	if secs == 0 && body.IntervalMinutes > 0 {
		secs = body.IntervalMinutes * 60
	}
	if secs != 0 {
		if !IsScheduledEventKind(m.Kind) {
			return Error("this monitor is push-triggered: it has no interval to set")
		}
		if secs < 5 {
			return Error("interval too small: minimum 5 seconds")
		}
	}

	// Which condition fields this kind owns. Anything else sent is a caller
	// bug, and is named rather than dropped.
	var owned map[string]bool
	switch m.Kind {
	case EventKindPoll:
		owned = map[string]bool{"check": true, "match_contains": true}
	case EventKindHTTP:
		owned = map[string]bool{"url": true, "json_path": true, "regex": true, "compare_op": true, "threshold": true}
	case EventKindWatch:
		owned = map[string]bool{"format_script": true}
	default: // webhook — an external POST decides when it fires; only the brief is editable
		owned = map[string]bool{}
	}
	sent := map[string]*string{
		"check": body.Check, "match_contains": body.MatchContains,
		"url": body.URL, "json_path": body.JSONPath, "regex": body.Regex,
		"compare_op": body.CompareOp, "threshold": body.Threshold,
		"format_script": body.FormatScript,
	}
	// Sorted, so a body with two stray fields names the same one every time
	// rather than whichever the map handed back first.
	for _, field := range sortedKeys(sent) {
		if sent[field] != nil && !owned[field] {
			return Error("a " + m.Kind + " monitor has no " + field + " to edit")
		}
	}

	if body.PauseAfterFailures != nil {
		if *body.PauseAfterFailures < 0 {
			return Error("the number of failed checks to pause after cannot be negative: 0 means never pause")
		}
		if !IsScheduledEventKind(m.Kind) {
			return Error("this monitor is push-triggered: it runs no checks that could fail")
		}
		m.PauseAfterFailures = *body.PauseAfterFailures
	}

	if body.WakeBrief != nil {
		// Refuse to BLANK a brief, not to save one that was already blank.
		// An empty WakeBrief is a legal, ordinary state: create_event_monitor
		// requires only a name and a kind, the bridge and connector paths pass
		// whatever the caller gave, and a notify=text monitor never wakes an
		// agent at all so its brief is unused by design. Requiring one here
		// made every such monitor UNEDITABLE: the owner could not change a
		// format script or an interval without inventing a brief first.
		brief := strings.TrimSpace(*body.WakeBrief)
		if brief == "" && strings.TrimSpace(m.WakeBrief) != "" {
			return Error("a monitor that has a brief needs to keep one: it is what the agent is told when this fires")
		}
		m.WakeBrief = brief
	}
	switch m.Kind {
	case EventKindPoll:
		check := strPtrOr(body.Check, m.Check)
		if strings.TrimSpace(check) == "" {
			return Error("a poll monitor needs a check: the question its checker agent answers each interval")
		}
		m.Check = strings.TrimSpace(check)
		if body.MatchContains != nil {
			// Empty is legitimate here: the fire path falls back to "YES", so
			// clearing it restores the default rather than disabling the test.
			m.MatchContains = strings.TrimSpace(*body.MatchContains)
		}
	case EventKindHTTP:
		url := strings.TrimSpace(strPtrOr(body.URL, m.URL))
		if url == "" {
			return Error("an http_poll monitor needs a url to fetch")
		}
		op := strings.TrimSpace(strPtrOr(body.CompareOp, m.CompareOp))
		if !ValidCompareOp(op) {
			return Error("compare_op must be one of < > <= >= == != contains")
		}
		threshold := strPtrOr(body.Threshold, m.Threshold)
		if strings.TrimSpace(threshold) == "" {
			return Error("an http_poll monitor needs a threshold: the value its extracted one is compared against")
		}
		if err := ValidateThreshold(op, threshold); err != nil {
			return Error(err.Error())
		}
		m.URL, m.CompareOp, m.Threshold = url, op, threshold
		if body.JSONPath != nil {
			m.JSONPath = strings.TrimSpace(*body.JSONPath)
		}
		if body.Regex != nil {
			m.Regex = strings.TrimSpace(*body.Regex)
		}
	case EventKindWatch:
		if body.FormatScript != nil {
			// Empty is the documented "use the built-in diff", so it clears.
			m.FormatScript = strings.TrimSpace(*body.FormatScript)
		}
	}
	if secs != 0 {
		m.IntervalSeconds = secs
	}
	if body.DailyAt != nil {
		at := strings.TrimSpace(*body.DailyAt)
		switch {
		case at == "":
			m.DailyAt = nil
		case !IsScheduledEventKind(m.Kind):
			return Error("this monitor is push-triggered: it has no schedule for set times")
		default:
			mins, err := parseDailyAt(at)
			if err != nil {
				return err
			}
			m.DailyAt = mins
		}
	}
	if body.Until != nil {
		if err := applyMonitorUntil(m, *body.Until); err != nil {
			return err
		}
	}
	if p := body.Periods; p != nil {
		if p.Days&^timing.AllDays != 0 {
			return Error("days has an unknown day in it")
		}
		if p.HasWindow && (p.WindowFrom < 0 || p.WindowTo > 24*60 || p.WindowTo <= p.WindowFrom) {
			return Error("the time window has to end after it starts, on the same day")
		}
		if p.Days == timing.AllDays {
			p.Days = 0
		}
		m.OnlyDays, m.OnlyWindow, m.OnlyFrom, m.OnlyTo = p.Days, p.HasWindow, p.WindowFrom, p.WindowTo
		if !p.HasWindow {
			m.OnlyFrom, m.OnlyTo = 0, 0
		}
	}
	return nil
}

// monitorPeriods is when a monitor's checks apply, in the shared timing's
// terms (core/timing): a weekday mask, zero meaning every day, and an
// optional daily window.
type monitorPeriods struct {
	Days       uint8 `json:"days"`
	HasWindow  bool  `json:"has_window"`
	WindowFrom int   `json:"window_from"`
	WindowTo   int   `json:"window_to"`
}

// monitorPeriodsOut is what the editor shows: nil while continuous.
func monitorPeriodsOut(m EventMonitor) *monitorPeriods {
	if m.OnlyDays == 0 && !m.OnlyWindow {
		return nil
	}
	return &monitorPeriods{Days: m.OnlyDays, HasWindow: m.OnlyWindow, WindowFrom: m.OnlyFrom, WindowTo: m.OnlyTo}
}

// monitorConditionChanged reports whether an edit moved what the monitor
// watches or how it decides — as opposed to how often it looks, or what it says
// when it fires, neither of which invalidates the baseline it has stored.
// format_script is deliberately absent: it shapes the alert AFTER the change is
// detected, so rewriting it must not throw away the baseline and silently eat
// the next change.
func monitorConditionChanged(before, after EventMonitor) bool {
	return before.Check != after.Check ||
		before.MatchContains != after.MatchContains ||
		before.URL != after.URL ||
		before.JSONPath != after.JSONPath ||
		before.Regex != after.Regex ||
		before.CompareOp != after.CompareOp ||
		before.Threshold != after.Threshold
}

// strPtrOr is the "absent means unchanged" read: the posted value when one was
// sent, the stored one when it was not.
func strPtrOr(sent *string, stored string) string {
	if sent == nil {
		return stored
	}
	return *sent
}

// sortedKeys returns a map's keys in order, so a message built by walking one
// reads the same on every request.
func sortedKeys(m map[string]*string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

type consoleMonitorRow struct {
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	State string `json:"state"`
	Runs  string `json:"runs,omitempty"` // "for sub-agent X" when the parent hands its work on
	// Objective and Failing are the same two lines the other scheduled kinds
	// carry (schedule_row_state.go). The objective used to be appended to
	// Detail, where it sat behind the url, the operator and the threshold —
	// the one part of that string that changes on its own, at the end of the
	// part that never does.
	Objective string `json:"objective,omitempty"`
	Failing   string `json:"failing,omitempty"`
	// FailStreak is the count behind Failing, for the attention flag.
	FailStreak int    `json:"_fail_streak,omitempty"`
	Detail     string `json:"detail"`
	Script     string `json:"format_script"` // the watch format_script, if any (so you can SEE it)
	// NextRun is when the next check is due, under the same key the other two
	// scheduled kinds use: a monitor's check IS its scheduled run, and the
	// merged Scheduler page orders every section by this one field. Empty for
	// a push-triggered monitor and for one at rest, neither of which has a
	// next anything.
	NextRun string `json:"next_run,omitempty"`
	Checked string `json:"last_checked"` // when the poll last ran (liveness)
	Seen    string `json:"last_seen"`    // last response/value it hashed/observed
	Last    string `json:"last_fired"`
	ID      string `json:"_id"`     // hidden; row-action target (the monitor name)
	Paused  bool   `json:"_paused"` // hidden; gates Pause vs Resume per row
	// Schedulable gates the "Test" row action: only poll / http_poll / watch
	// monitors have a check to run on demand — a webhook is push-only.
	Schedulable bool `json:"_schedulable"`
	Broken      bool `json:"_broken,omitempty"` // hidden; parked and kept — see State for which kind
	// Relinkable gates Relink: a monitor whose dependency is GONE can be
	// re-pointed. One whose checks keep failing cannot be repaired that way —
	// no choice of agent fixes a hostname that does not resolve.
	Relinkable bool   `json:"_relinkable,omitempty"`
	Agent      string `json:"_agent,omitempty"` // hidden; the agent it wakes, named on the fleet Scheduler
	// Bridge: made by the bridge tool, so it can deliver into a channel;
	// Hooked: it does now. They gate Deliver to a channel and Detach.
	Bridge bool `json:"_bridge,omitempty"`
	Hooked bool `json:"_hooked,omitempty"`
	// Done: it stopped because it finished, so the Scheduler files it under
	// Done and the cleanup removes it unless Kept (done_schedules.go).
	Done bool `json:"_done,omitempty"`
	Kept bool `json:"_kept,omitempty"`
}

// handleConsoleMonitors lists the owner's event monitors (webhook / poll /
// http_poll) for the Event-monitors nav pane.
func (T *OrchestrateApp) handleConsoleMonitors(c *jsonapi.Call) (any, error) {
	r := c.R
	user := c.User
	agentID := strings.TrimSpace(r.URL.Query().Get("agent"))
	return consoleMonitorRows(user, agentID), nil
}

// consoleMonitorRows builds the rows for this view. Split off the handler so the
// merged Scheduler page (console_scheduler.go) renders THESE rows rather than
// its own copy of the same logic — a second builder is how the two views
// come to disagree about what is scheduled.
func consoleMonitorRows(user, agentID string) []consoleMonitorRow {
	rows := []consoleMonitorRow{}
	for _, m := range ListEventMonitors(RootDB, user) {
		// A monitor belongs to the agent it wakes. An empty WakeAgent means the
		// default Chat agent (seed-chat) — map it so those monitors show on
		// Chat's pane instead of vanishing from every pane.
		wake := m.WakeAgent
		if wake == "" {
			wake = "seed-chat"
		}
		if agentID != "" && wake != agentID {
			continue
		}
		state := "active"
		if m.Paused {
			// The four ways a monitor comes to rest, told apart. All of them
			// are stopped; only one of them is something the owner did, and
			// only one of them wants their attention.
			switch m.StopCause() {
			case MonitorStopFinished, MonitorStopMet:
				state = "done"
			case MonitorStopIdle:
				state = "stopped: quiet"
			default:
				state = "paused"
			}
		}
		if m.Broken {
			// "needs relink" only when something is actually gone. Checks that
			// keep failing are a target to fix, not a link to re-point — the
			// label says so, and Relink is withheld below.
			state = "⚠ " + m.StopLabel()
			if m.StopCause() == MonitorStopBroken {
				state += parkedDeadlineNote(schedKindMonitor, user, m.Name)
			}
		}
		done := monitorDone(m)
		if done {
			state += doneStateNote(schedKindMonitor, user, m.Name)
		}
		detail := ""
		switch m.Kind {
		case EventKindPoll:
			detail = fmt.Sprintf("%s via %s", monitorCadence(m), m.CheckAgent)
		case EventKindHTTP:
			detail = fmt.Sprintf("%s: %s %s %s", monitorCadence(m), m.URL, m.CompareOp, m.Threshold)
		case EventKindWatch:
			detail = fmt.Sprintf("%s: watch %s", monitorCadence(m), m.ToolName)
			if len(m.ToolArgs) > 0 {
				if b, err := json.Marshal(m.ToolArgs); err == nil {
					detail += " " + string(b)
				}
			}
			detail += " for changes"
			if strings.TrimSpace(m.FormatScript) != "" {
				// A format_script only suppresses now when it emits the explicit
				// SKIP sentinel; empty output fails open to the built-in diff. Flag
				// its presence so a custom-formatted watcher is still visible here.
				detail += " [format_script]"
			}
		case EventKindWebhook:
			detail = "webhook (POST .../event/" + m.Token + ")"
		case EventKindTimer:
			detail = monitorCadence(m)
		}
		if detail != "" {
			var dests []string
			hasWake := false
			for _, mode := range strings.Split(m.Notify, ",") {
				switch strings.TrimSpace(mode) {
				case EventNotifyText:
					dests = append(dests, "texts you")
				case EventNotifyDirect:
					if m.DeliverChatID != "" {
						dests = append(dests, "posts to its chat")
					} else {
						dests = append(dests, "posts here")
					}
				case EventNotifyChannel:
					dests = append(dests, "wakes here")
					hasWake = true
				}
			}
			if len(dests) == 0 {
				dests = append(dests, "wakes here")
				hasWake = true
			}
			detail += " → " + strings.Join(dests, " + ")
			if !hasWake {
				detail += " (no LLM)"
			}
			// A bounded monitor says so in the row. Without this the list shows
			// "active" for a monitor with one fire left and for one that will
			// run forever, which is the whole reason a missing bound went
			// unnoticed until the alerts kept arriving.
			if lbl := m.FireLabel(); lbl != "" {
				detail += " - " + lbl
			}
			// A monitor that has fired and whose condition never went false
			// again is running without being able to do anything. It is not
			// stopped, so it gets no stop mark — it gets told.
			if lbl := m.StuckLabel(); lbl != "" {
				detail += " - " + lbl
			}
		}
		last := ""
		if !m.LastFired.IsZero() {
			last = m.LastFired.Local().Format("Jan 2 3:04 PM")
		}
		checked := ""
		if !m.LastChecked.IsZero() {
			checked = m.LastChecked.Local().Format("Jan 2 3:04 PM")
		}
		seen := strings.ReplaceAll(m.LastResult, "\n", " ")
		if r := []rune(seen); len(r) > 80 {
			seen = string(r[:80]) + "..."
		}
		// An agent-judged monitor's last answer is a verdict, said as one:
		// the card shows values without labels, and its checker's bare
		// "NONE" read as the monitor being attached to nothing.
		if verdict, note := PollVerdict(m); verdict != "" {
			seen = "Last check: " + verdict
			if r := []rune(note); len(r) > 80 {
				note = string(r[:80]) + "..."
			}
			if note != "" {
				seen += " (" + note + ")"
			}
		}
		// Full script — the UI table renders long/multi-line cells with a
		// click-to-expand toggle, so send it whole rather than truncating here.
		script := strings.TrimSpace(m.FormatScript)
		rows = append(rows, consoleMonitorRow{Name: m.Name, Kind: m.Kind, State: state, Runs: subAgentRunsLabel(m.WakeBrief), Detail: detail, Script: script, Checked: checked, Seen: seen, Last: last, ID: m.Name, Agent: wake, Paused: m.Paused, Schedulable: IsScheduledEventKind(m.Kind), Broken: m.Broken,
			// Where its stopping condition stands, in the checker's own words.
			Objective: objectiveStateLabel(monitorObjective(m)),
			// A failing monitor backs off, so the label says when it tries
			// next; one set to pause after so many failures also says what
			// the streak is counting towards.
			Failing:    scheduleFailingLabel(m.ConsecutiveFailures, m.PauseAfterFailures, m.NextCheck, UserLocation(m.Owner)),
			FailStreak: m.ConsecutiveFailures,
			NextRun:    monitorNextRun(m),
			// The monitor vocabulary's own answer to core.RelinkFixesIt: a
			// monitor separates "the thing it needs is gone" (relink) from
			// "everything resolves and the checks keep failing" (does not), and
			// only the first is repaired by re-pointing it. See ParkCauseOf.
			Relinkable: m.StopCause() == MonitorStopBroken,
			Bridge:     isBridgeMonitor(m),
			Hooked:     isBridgeMonitor(m) && strings.TrimSpace(m.WakeChannel) != "",
			Done:       done, Kept: done && doneKept(schedKindMonitor, user, m.Name)})
	}
	return rows
}

// handleConsoleMonitorChannels is the Deliver to a channel picker: the
// person's channels as {value, label}. A bridge delivers into any of them,
// one another bridge delivers into included: it is a destination, not a
// binding.
func (T *OrchestrateApp) handleConsoleMonitorChannels(c *jsonapi.Call) (any, error) {
	out := []map[string]string{}
	for _, ch := range ListChannels(RootDB, c.User) {
		label := strings.TrimSpace(ch.Name)
		if label == "" {
			label = ch.ID
		}
		out = append(out, map[string]string{"value": ch.ID, "label": label})
	}
	return out, nil
}

// handleConsoleMonitorDeliver points a bridge's changes into the channel
// picked (?value=), where that channel's agent reacts to them. The bridge
// tool's update does the same through setBridgeChannel.
func (T *OrchestrateApp) handleConsoleMonitorDeliver(c *jsonapi.Call, _ struct{}) (any, error) {
	name := strings.TrimSpace(c.R.URL.Query().Get("id"))
	channelID := strings.TrimSpace(c.R.URL.Query().Get("value"))
	if name == "" || channelID == "" {
		return nil, jsonapi.BadRequest("id and value (the channel) are required")
	}
	if _, err := setBridgeChannel(c.User, name, channelID); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// handleConsoleMonitorDetach takes a bridge off its channel: its changes
// wake its agent's own thread again.
func (T *OrchestrateApp) handleConsoleMonitorDetach(c *jsonapi.Call, _ struct{}) (any, error) {
	name := strings.TrimSpace(c.R.URL.Query().Get("id"))
	if name == "" {
		return nil, jsonapi.BadRequest("id is required")
	}
	if _, err := setBridgeChannel(c.User, name, ""); err != nil {
		return nil, jsonapi.NotFound(err.Error())
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

func (T *OrchestrateApp) handleConsoleMonitorDelete(c *jsonapi.Call, _ struct{}) (any, error) {
	r := c.R
	user := c.User
	name := strings.TrimSpace(r.URL.Query().Get("id"))
	if name == "" {
		return nil, jsonapi.BadRequest("id is required")
	}
	DeleteEventMonitor(RootDB, user, name)
	return jsonapi.Empty(http.StatusNoContent), nil
}

// setConsoleMonitorPaused pauses/resumes an event monitor. Pausing a scheduled
// monitor (poll/http_poll) cancels its next check; resuming reschedules it. For
// a webhook monitor the Paused flag alone gates the public endpoint.
func (T *OrchestrateApp) setConsoleMonitorPaused(c *jsonapi.Call, paused bool) (any, error) {
	r := c.R
	user := c.User
	m, found := GetEventMonitor(RootDB, user, strings.TrimSpace(r.URL.Query().Get("id")))
	if !found {
		return nil, jsonapi.NotFound("no such monitor")
	}
	m.Paused = paused
	if paused {
		// A person did this, which is one of the four things that stop a
		// monitor and the only one that needs no explanation.
		m.StopReason = MonitorStopOwner
	} else {
		// Resuming a monitor that stopped at its bound means "watch again", not
		// "fire once more and stop immediately". Its lifetime count is kept;
		// only the allowance restarts.
		RearmMonitorFires(&m)
		m.StopReason = ""
	}
	if paused {
		if m.SchedulerID != "" {
			UnscheduleTask(m.SchedulerID)
			m.SchedulerID = ""
			m.NextCheck = time.Time{}
		}
		SaveEventMonitor(RootDB, m)
	} else {
		// Resume — recovery from a broken monitor is a GATED, explicit action:
		// only allow it once the missing dependency is actually back, otherwise
		// we'd resume into a monitor that just re-breaks on its next tick. Re-check
		// here and refuse while it's still missing; clear the broken flag on
		// success so the monitor comes back healthy.
		if m.Broken {
			if reason := eventMonitorDependencyError(m); reason != "" {
				return nil, jsonapi.Status(http.StatusConflict, "can't resume: "+reason+"; relink it to a live agent or delete it")
			}
			m.Broken = false
			m.BrokenReason = ""
		}
		SaveEventMonitor(RootDB, m)
		_ = ScheduleEventMonitor(RootDB, m)
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

func (T *OrchestrateApp) handleConsoleMonitorPause(c *jsonapi.Call, _ struct{}) (any, error) {
	return T.setConsoleMonitorPaused(c, true)
}

func (T *OrchestrateApp) handleConsoleMonitorResume(c *jsonapi.Call, _ struct{}) (any, error) {
	return T.setConsoleMonitorPaused(c, false)
}

// handleConsoleMonitorRun runs a monitor's check immediately from the
// Event-monitors pane's "Test" button — a one-off manual poll that fires the
// wake/notify if the condition matches, without touching the monitor's cadence
// (RunEventMonitorCheck does not re-arm). Rejected for webhook (push-only)
// monitors, which have no check to run. The check runs off-request in a
// goroutine with a background context (a poll can call an external agent/URL and
// must outlive the response); the row's last-checked timestamp updates on
// reload. id = the monitor's name. Returns 202 once the check is launched.
func (T *OrchestrateApp) handleConsoleMonitorRun(c *jsonapi.Call, _ struct{}) (any, error) {
	r := c.R
	user := c.User
	name := strings.TrimSpace(r.URL.Query().Get("id"))
	m, found := GetEventMonitor(RootDB, user, name)
	if !found {
		return nil, jsonapi.NotFound("no such monitor")
	}
	if !IsScheduledEventKind(m.Kind) {
		return nil, jsonapi.BadRequest("this monitor is push-triggered: it has no check to run")
	}
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				Log("[orchestrate/console] test-check panicked for monitor %s/%s: %v", user, name, rec)
			}
		}()
		if err := RunEventMonitorCheck(context.Background(), RootDB, user, name); err != nil {
			Log("[orchestrate/console] test-check failed for monitor %s/%s: %v", user, name, err)
		}
	}()
	return jsonapi.Empty(http.StatusAccepted), nil
}

// --- the row mark ------------------------------------------------------------

// monitorRowState maps a monitor that has come to rest onto the generic state
// mark core/ui draws on a list row, or nil for one that is still running.
//
// core/ui names shapes and nothing else; this is where a shape acquires a
// meaning. Two of the four causes are outcomes the owner asked for and read
// muted; the one that needs them reads as a warning. Idle gets its own shape
// rather than the pause bars because "I stopped watching, nothing was
// happening" is a different sentence from "you paused me", and collapsing them
// is exactly what the bare Paused bool used to do.
func monitorRowState(m EventMonitor) map[string]any {
	cause := m.StopCause()
	if cause == "" {
		return nil
	}
	icon, tone := "pause", "muted"
	switch cause {
	case MonitorStopFinished, MonitorStopMet:
		icon = "check"
	case MonitorStopBroken:
		icon, tone = "alert", "warn"
	case MonitorStopIdle:
		icon = "off"
	}
	return map[string]any{"icon": icon, "tone": tone, "title": m.Name + " - " + m.StopLabel()}
}

// monitorStopUrgency ranks the causes so a row fed by several monitors shows
// the one worth acting on. A channel with one broken watcher and three
// finished ones has a problem, and the problem is what the row should say.
func monitorStopUrgency(cause string) int {
	switch cause {
	case MonitorStopBroken:
		return 4
	case MonitorStopIdle:
		return 3
	case MonitorStopFinished, MonitorStopMet:
		return 2
	case MonitorStopOwner:
		return 1
	}
	return 0
}

// channelRowState is the mark for a channel row: the most urgent stopped
// monitor that DELIVERS INTO this channel, or nil when none has stopped.
//
// Delivery is the test, deliberately. A monitor that wakes an agent in a
// thread has nothing to do with this channel even when the same agent is bound
// to it, and marking the channel for it would say something untrue about a
// conversation.
func channelRowState(ch Channel, monitors []EventMonitor) map[string]any {
	best := 0
	var found EventMonitor
	for _, m := range monitors {
		if !monitorDeliversTo(m, ch) {
			continue
		}
		if u := monitorStopUrgency(m.StopCause()); u > best {
			best, found = u, m
		}
	}
	if best == 0 {
		return nil
	}
	return monitorRowState(found)
}

// monitorDeliversTo reports whether a monitor's alert lands in this channel —
// either bound to it (WakeChannel) or posting into the conversation it sits on
// (DeliverChatID, which is that conversation's own id).
func monitorDeliversTo(m EventMonitor, ch Channel) bool {
	if id := strings.TrimSpace(ch.ID); id != "" && strings.TrimSpace(m.WakeChannel) == id {
		return true
	}
	addr := strings.TrimSpace(ch.Address)
	return addr != "" && strings.TrimSpace(m.DeliverChatID) == addr
}

// scheduleStopLabel is what a standing agent or recurring task shows for the
// state it is in — the same four kinds of stop a monitor has, in the words
// each one earns. A schedule that REACHED its objective reads as done rather
// than as "paused", which is what it looked like when Paused was the only
// thing the record stored.
func scheduleStopLabel(cause, note string) string {
	switch cause {
	case StoppedByMet:
		if strings.TrimSpace(note) != "" {
			return "✓ done, objective met: " + note
		}
		return "✓ done: objective met"
	case StoppedByOwner:
		return "paused"
	case StoppedByEnd:
		if strings.TrimSpace(note) != "" {
			return "✓ done: " + note
		}
		return "✓ done"
	case ParkedByObjective, ParkedByDependency:
		return parkedStateLabel(cause, note)
	}
	return ""
}

// scheduleRowState maps a stopped schedule onto the same generic row mark the
// channel rail and the monitor rows use. Nil for a running one.
//
// The tones carry the only distinction that matters at a glance: amber for the
// two stops that are waiting on a person, muted for the two that are not.
func scheduleRowState(name, cause, note string) map[string]any {
	icon, tone := "", "muted"
	switch cause {
	case StoppedByMet:
		icon = "check"
	case StoppedByOwner:
		icon = "pause"
	case ParkedByObjective, ParkedByDependency:
		icon, tone = "alert", "warn"
	default:
		return nil
	}
	title := name
	if lbl := scheduleStopLabel(cause, note); lbl != "" {
		title += " - " + strings.TrimPrefix(strings.TrimPrefix(lbl, "✓ "), "⚠ ")
	}
	return map[string]any{"icon": icon, "tone": tone, "title": title}
}

// monitorCadence says how often a monitor checks, for the confirmations and
// the Scheduler row: "every 900s", or "daily at 08:00" for set times.
func monitorCadence(m EventMonitor) string {
	if m.Kind == EventKindTimer && !m.FireAt.IsZero() {
		return "goes off " + m.FireAt.In(UserLocation(m.Owner)).Format("Mon Jan 2 3:04 PM MST")
	}
	periods := ""
	if m.OnlyWindow {
		periods += " between " + timing.HHMM(m.OnlyFrom) + " and " + timing.HHMM(m.OnlyTo)
	}
	if m.OnlyDays != 0 {
		periods += ", " + timing.DaysLabel(m.OnlyDays)
	}
	if len(m.DailyAt) > 0 {
		return "daily at " + fmtDailyAt(m.DailyAt) + periods
	}
	return fmt.Sprintf("every %ds", m.IntervalSeconds) + periods
}

// monitorCreateBody is the New task dialog's monitor: the agent and thread it
// belongs to, who is woken (For, a sub-agent), and the fields the
// create_event_monitor tool takes, by the same names.
type monitorCreateBody struct {
	AgentID   string `json:"agent_id"`
	SessionID string `json:"session_id"`
	For       string `json:"for"`

	Name          string         `json:"name"`
	Kind          string         `json:"kind"` // http_poll | watch | poll | webhook
	URL           string         `json:"url"`
	JSONPath      string         `json:"json_path"`
	Regex         string         `json:"regex"`
	CompareOp     string         `json:"compare_op"`
	Threshold     string         `json:"threshold"`
	ToolName      string         `json:"tool_name"`
	ToolArgs      map[string]any `json:"tool_args"`
	FormatScript  string         `json:"format_script"`
	Check         string         `json:"check"`
	MatchContains string         `json:"match_contains"`
	CheckAgent    string         `json:"check_agent"`

	IntervalSeconds int    `json:"interval_seconds"`
	DailyAt         string `json:"daily_at"`
	WakeBrief       string `json:"wake_brief"`
	Notify          string `json:"notify"`

	Periods            *monitorPeriods `json:"periods"`
	Until              *untilBody      `json:"until"`
	PauseAfterFailures *int            `json:"pause_after_failures"`
}

// handleConsoleMonitorCreate makes a monitor from the Scheduler's New task
// dialog. It runs the create_event_monitor tool's own handler, so a monitor
// made here is checked, baselined and armed exactly as one an agent makes:
// one path, one set of refusals. The "when it checks" and Until sections the
// tool does not take are then applied as the editor applies them. The reply
// carries the tool's own words, which for a webhook include its secret URL,
// shown this once.
//
//	POST /api/console/monitors/create
func (T *OrchestrateApp) handleConsoleMonitorCreate(c *jsonapi.Call, body monitorCreateBody) (any, error) {
	user := c.User
	udb := UserDB(T.DB, user)
	agentID := strings.TrimSpace(body.AgentID)
	if _, ok := loadAgent(udb, agentID); !ok {
		return nil, jsonapi.BadRequest("unknown agent")
	}
	args := map[string]any{
		"name": strings.TrimSpace(body.Name), "kind": strings.TrimSpace(body.Kind),
		"url": body.URL, "json_path": body.JSONPath, "regex": body.Regex, "compare_op": body.CompareOp, "threshold": body.Threshold,
		"tool_name": body.ToolName, "format_script": body.FormatScript,
		"check": body.Check, "match_contains": body.MatchContains,
		"interval_seconds": float64(body.IntervalSeconds), "daily_at": body.DailyAt,
		"wake_brief": body.WakeBrief, "notify": body.Notify,
	}
	if body.ToolArgs != nil {
		args["tool_args"] = body.ToolArgs
	}
	if forID := strings.TrimSpace(body.For); forID != "" && forID != agentID {
		args["wake_agent"] = forID
	}
	if strings.TrimSpace(body.Kind) == EventKindPoll {
		args["check_agent"] = chFirst(strings.TrimSpace(body.CheckAgent), chFirst(strings.TrimSpace(body.For), agentID))
	}
	sess := &ToolSession{DB: udb, Username: user, ChatSessionID: strings.TrimSpace(body.SessionID)}
	out, err := createEventMonitorToolDef(sess, user, agentID).Handler(c.R.Context(), args)
	if err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	if body.Periods != nil || body.Until != nil || body.PauseAfterFailures != nil {
		m, found := GetEventMonitor(RootDB, user, strings.TrimSpace(body.Name))
		if !found {
			return map[string]any{"message": out}, nil
		}
		if err := applyMonitorUpdate(&m, monitorUpdateBody{Periods: body.Periods, Until: body.Until, PauseAfterFailures: body.PauseAfterFailures}); err != nil {
			return nil, jsonapi.BadRequest("created, but its timing or Until could not be set: " + err.Error() + ". Edit it on the Scheduler.")
		}
		if m.Paused || !IsScheduledEventKind(m.Kind) {
			SaveEventMonitor(RootDB, m)
		} else if err := ScheduleEventMonitor(RootDB, m); err != nil {
			return nil, jsonapi.BadRequest("created, but rearming it failed: " + err.Error())
		}
	}
	return map[string]any{"message": out}, nil
}
