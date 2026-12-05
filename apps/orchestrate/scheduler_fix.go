package orchestrate

// ✨ Fix in a Scheduler item's View: the shared assist (core/assist,
// ui.AssistPanel), the schedule's own words on the left and on the right the
// worker, already told what the schedule is for, why its card says it is in
// trouble (parked, failing again and again, stopped by a guardrail), and what
// its last runs said. Offered on every item, not only a flagged one: a run
// can end OK and fall short the same way every time (out of rounds, a step it
// never reaches), which no flag counts and the owner sees run after run.
//
// It proposes, the owner saves. What it suggests fills the form; the form's
// Save changes the schedule. Its one tool reads a run of this schedule. So it
// either rewrites what the schedule does, or says what only the owner can
// fix and where: a deleted agent (Relink on the row), a credential that
// lapsed, a site refused by outbound control, a guardrail rule, the timing or
// the goal (Edit on the row).
//
// The form holds only what a schedule DOES (a recurring task's name and
// directive, a scheduled agent's mission, a monitor's check and brief) and
// saves through schedFixFormSave, which sends those fields, with the
// schedule's STORED timing and goal, to the row's own update. The whole
// record its edit endpoint reads back is not safe to post back: a recurring
// task is refused (its empty active window), a monitor refuses fields its
// kind does not own, and a scheduled agent's timing is rewritten. A recurring
// task is found by its lasting identity (its uid), since every save
// reschedules it under a new task id.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/assist"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/timing"
	"github.com/cmcoffee/gohort/core/ui"
)

// schedFixAsk is what the window opens on: why it keeps failing when its card
// says it does, else what keeps going wrong in its runs.
const (
	schedFixAsk       = "Why does this keep failing, and what would fix it?"
	schedFixAskRepeat = "What keeps going wrong in its runs, and what would fix it?"
)

// schedFixRuns is how many recent runs the assistant is shown.
const schedFixRuns = 5

// schedFixRunChars bounds one run's output in what the assistant is shown;
// schedule_run reads one whole.
const schedFixRunChars = 1500

// schedFixTarget is one Scheduler item being fixed, found fresh on every
// request.
type schedFixTarget struct {
	kind string
	key  string // what the fix's URLs name it by: a recurring task's uid, else its name
	id   string // what its row and edit endpoints name it by now
	row  map[string]any

	recurring orchUpdatePayload
	standing  StandingAgent
	monitor   EventMonitor
}

// findSchedFix finds user's item kind/key. A recurring task is found by its
// task id or its uid.
func findSchedFix(user string, udb Database, kind, key string) (schedFixTarget, bool) {
	key = strings.TrimSpace(key)
	t := schedFixTarget{kind: kind, key: key, id: key}
	if user == "" || key == "" {
		return t, false
	}
	var row any
	switch kind {
	case schedKindRecurring:
		found := false
		for _, rt := range listAgentRecurringTasks(user, "") {
			if rt.TaskID == key || recurringTaskUID(rt.Payload) == key {
				t.recurring, t.id, t.key, found = rt.Payload, rt.TaskID, recurringTaskUID(rt.Payload), true
				break
			}
		}
		if !found {
			return t, false
		}
		for _, r := range consoleRecurringRows(user, "") {
			if r.ID == t.id {
				row = r
			}
		}
	case schedKindStanding:
		sa, ok := GetStandingAgent(RootDB, user, key)
		if !ok {
			return t, false
		}
		t.standing = sa
		for _, r := range consoleAgentRows(user, udb, "", newStandingRunIndex(user)) {
			if r.ID == sa.Name {
				row = r
			}
		}
	case schedKindMonitor:
		m, ok := GetEventMonitor(RootDB, user, key)
		if !ok {
			return t, false
		}
		t.monitor = m
		for _, r := range consoleMonitorRows(user, "") {
			if r.ID == m.Name {
				row = r
			}
		}
	default:
		return t, false
	}
	if row != nil {
		t.row = schedulerRow(row, "", kind)
	}
	return t, true
}

// flagged reports whether the item's card says it needs attention.
func (t schedFixTarget) flagged() bool { return schedStr(t.row, "_warn_why") != "" }

// trouble is why the item needs attention, as its card says it, for the
// assistant.
func (t schedFixTarget) trouble() string {
	if why := schedStr(t.row, "_warn_why"); why != "" {
		return why
	}
	return "its card says nothing is wrong, so look in its last runs for a problem that repeats"
}

// subtitle is the window's line under its title.
func (t schedFixTarget) subtitle() string {
	if t.flagged() {
		return schedStr(t.row, "_warn_why")
	}
	return "Its last runs, read for what keeps going wrong."
}

// ask is what the window opens on.
func (t schedFixTarget) ask() string {
	if t.flagged() {
		return schedFixAsk
	}
	return schedFixAskRepeat
}

// name is the item's title as the Scheduler shows it.
func (t schedFixTarget) name() string {
	switch t.kind {
	case schedKindRecurring:
		return recurringName(t.recurring)
	case schedKindStanding:
		return t.standing.Name
	}
	return t.monitor.Name
}

// agentID is the agent the schedule runs as or wakes.
func (t schedFixTarget) agentID() string {
	switch t.kind {
	case schedKindRecurring:
		return t.recurring.AgentID
	case schedKindStanding:
		return firstNonEmptyStr(t.standing.AgentID, t.standing.ReportAgentID)
	}
	return t.monitor.WakeAgent
}

// monitorFields are the words a monitor's form holds: its check when an agent
// judges it, its brief when it wakes one. A monitor refuses an edit to a
// field its kind does not own, so only these are sent.
func monitorFields(m EventMonitor) (check, brief bool) {
	return strings.TrimSpace(m.CheckAgent) != "", monitorWakesAgent(m)
}

// formRecord is what the Fix form edits, read fresh.
func (t schedFixTarget) formRecord() map[string]any {
	switch t.kind {
	case schedKindRecurring:
		return map[string]any{"name": strings.TrimSpace(t.recurring.Name), "prompt": t.recurring.Prompt}
	case schedKindStanding:
		return map[string]any{"mission": t.standing.Mission}
	}
	out := map[string]any{}
	check, brief := monitorFields(t.monitor)
	if check {
		out["check"] = t.monitor.Check
	}
	if brief {
		out["wake_brief"] = t.monitor.WakeBrief
	}
	return out
}

// formFields are the Fix form's fields.
func (t schedFixTarget) formFields() []ui.FormField {
	switch t.kind {
	case schedKindRecurring:
		return []ui.FormField{
			{Field: "name", Type: "text", Label: "Name", Help: "The card's title. Left empty, the directive's first line."},
			{Field: "prompt", Type: "textarea", Label: "What it does each time", Help: "The directive the agent is given on every run."},
		}
	case schedKindStanding:
		return []ui.FormField{
			{Field: "mission", Type: "textarea", Label: "What it does each time", Help: "The mission the agent is given on every run."},
		}
	}
	var out []ui.FormField
	check, brief := monitorFields(t.monitor)
	if check {
		out = append(out, ui.FormField{Field: "check", Type: "textarea", Label: "What it checks", Help: "The question its checker agent answers each time."})
	}
	if brief {
		out = append(out, ui.FormField{Field: "wake_brief", Type: "textarea", Label: "What the woken agent is told", Help: "The guidance handed to the agent it wakes."})
	}
	if len(out) == 0 {
		out = append(out, ui.FormField{Type: "header", Label: "Nothing here is written in words to change: the assistant says what to change, and where."})
	}
	return out
}

// updatePath is the row's own update endpoint, for its current id.
func (t schedFixTarget) updatePath() string {
	switch t.kind {
	case schedKindRecurring:
		return "/api/console/recurring/update"
	case schedKindStanding:
		return "/api/console/agents/update"
	}
	return "/api/console/monitors/update"
}

// saveBody is the body the row's update takes for the edited fields: those
// fields from what was posted, and the timing and goal as stored, so a save
// here changes what the schedule does and nothing about when.
func (t schedFixTarget) saveBody(posted map[string]any) map[string]any {
	str := func(k string) (string, bool) {
		v, ok := posted[k].(string)
		return v, ok
	}
	out := map[string]any{}
	switch t.kind {
	case schedKindRecurring:
		if v, ok := str("name"); ok {
			out["name"] = v
		}
		if v, ok := str("prompt"); ok {
			out["prompt"] = v
		}
		out["timing"] = recurringTimingOut(t.recurring)
		out["until"] = recurringUntilOut(t.recurring)
	case schedKindStanding:
		if v, ok := str("mission"); ok {
			out["mission"] = v
		}
		out["timing"] = standingTimingOut(t.standing)
		out["until"] = standingUntilOut(t.standing, true)
	case schedKindMonitor:
		check, brief := monitorFields(t.monitor)
		if v, ok := str("check"); ok && check {
			out["check"] = v
		}
		if v, ok := str("wake_brief"); ok && brief {
			out["wake_brief"] = v
		}
	}
	return out
}

// fixQuery is the query every Fix URL carries.
func (t schedFixTarget) fixQuery() string {
	return "kind=" + url.QueryEscape(t.kind) + "&id=" + url.QueryEscape(t.key)
}

// schedFixAbout is what the assistant is told before anything else.
func schedFixAbout(user string, t schedFixTarget, agentName string) string {
	var b strings.Builder
	b.WriteString("The Scheduler lists the work the owner's agents do on their own: recurring tasks (a directive an agent runs on a cadence), scheduled agents (an agent woken on a schedule with a mission) and monitors (a check run on an interval that wakes an agent when it fires). A schedule that keeps failing is parked after enough failures in a row, and one stopped again and again by a guardrail is flagged; either one needs the owner.\n\n")
	fmt.Fprintf(&b, "The owner is fixing this %s: %q.\n", map[string]string{schedKindRecurring: "recurring task", schedKindStanding: "scheduled agent", schedKindMonitor: "monitor"}[t.kind], t.name())
	if agentName != "" {
		fmt.Fprintf(&b, "It runs as, or wakes, the agent %q.\n", agentName)
	} else if t.agentID() != "" {
		fmt.Fprintf(&b, "The agent it names (%s) no longer exists.\n", t.agentID())
	}
	switch t.kind {
	case schedKindRecurring:
		fmt.Fprintf(&b, "Cadence: %s.\nWhat it does each time:\n%s\n", recurringDetail(t.recurring), strings.TrimSpace(t.recurring.Prompt))
		if lbl := objectiveStateLabel(t.recurring.objective()); lbl != "" {
			b.WriteString("Its goal: " + strings.TrimSpace(t.recurring.objective().Until) + " (" + lbl + ")\n")
		}
	case schedKindStanding:
		fmt.Fprintf(&b, "Schedule: %s.\nWhat it does each time:\n%s\n", StandingScheduleLabel(t.standing), strings.TrimSpace(t.standing.Mission))
		if lbl := objectiveStateLabel(standingObjective(t.standing)); lbl != "" {
			b.WriteString("Its goal: " + lbl + "\n")
		}
	case schedKindMonitor:
		fmt.Fprintf(&b, "Kind: %s.\n", t.monitor.Kind)
		if c := strings.TrimSpace(t.monitor.Check); c != "" {
			b.WriteString("What it checks: " + c + "\n")
		}
		if w := strings.TrimSpace(t.monitor.WakeBrief); w != "" {
			b.WriteString("What the woken agent is told: " + w + "\n")
		}
	}
	b.WriteString("Why it needs attention: " + t.trouble() + ".\n")

	if view, ok := schedulerViewFor(user, t.kind, t.id); ok {
		if runs, _ := view["runs"].([]schedulerViewRun); len(runs) > 0 {
			if len(runs) > schedFixRuns {
				runs = runs[:schedFixRuns]
			}
			b.WriteString("\nIts last runs, newest first (schedule_run reads one whole, with each tool it called and what came back):\n")
			for _, r := range runs {
				fmt.Fprintf(&b, "- %s, %s", r.When, r.Status)
				if r.ID != "" {
					fmt.Fprintf(&b, " (run %s)", r.ID)
				}
				b.WriteString(":\n  " + strings.ReplaceAll(truncateObs(r.Summary, schedFixRunChars), "\n", "\n  ") + "\n")
			}
		}
		if checks, _ := view["checks"].([]schedulerViewCheck); len(checks) > 0 {
			b.WriteString("\nIts last checks:\n")
			for i, c := range checks {
				if i >= schedFixRuns {
					break
				}
				fmt.Fprintf(&b, "- %s %s: %s\n", c.When, c.Verdict, truncateObs(c.Note, 300))
			}
		}
	}

	b.WriteString("\nThe form beside this conversation holds what the schedule does, in its own words. You fill it; the owner saves it, and only then does the schedule change. Saving changes nothing about when it runs. " + t.afterSave() + "\n\n" +
		"How to work: find why it fails from its runs (read one whole with schedule_run when the summary does not say). A run can end OK and still fall short the same way every time (it runs out of rounds, skips a step, says it could not finish): a shortfall that repeats is what to fix, as much as an error. Then do one of two things. " +
		"When its words are the cause (a step it cannot do, a tool it no longer has, an instruction it keeps misreading, a goal it cannot meet as written), propose new words in the form and say what you changed and why. " +
		"When the cause is outside its words, say exactly what the owner has to do and where, and change nothing in the form: an agent that was deleted (Relink on the row); a credential that lapsed or lacks a permission (the owner's credentials, under Extensions); a site the network rules refused (the agent's Security page, Network); a guardrail rule that keeps stopping it (that rule, on the agent's Guardrails); when it runs, or the goal it stops at (Edit on the row). " +
		"Never propose words that hide a failure, such as telling it to ignore errors or to report success.")
	return b.String()
}

// afterSave says what a save does to a parked item, which differs by kind: the
// recurring update reschedules the task, so it runs again; a scheduled agent
// or a monitor stays parked until Resume (or Relink) on its row.
func (t schedFixTarget) afterSave() string {
	if t.kind == schedKindRecurring {
		return "Saving a parked recurring task also puts it back on its schedule; one whose agent is gone parks again on its next run."
	}
	return "A parked one stays parked after a save: Resume on its row starts it again, or Relink when its agent was deleted."
}

// schedFixTools are the assistant's tools: one, reading a run of this
// schedule. Nothing it has saves.
func schedFixTools(user string, t schedFixTarget) []AgentToolDef {
	return []AgentToolDef{{
		Tool: Tool{
			Name:        "schedule_run",
			Description: "One run of the schedule being fixed, whole: its status, its error, each tool it called with the arguments and what came back, and its full output. Give a run id from the list of its last runs.",
			Parameters: map[string]ToolParam{
				"run": {Type: "string", Description: "The run's id, from the list of its last runs."},
			},
			Required: []string{"run"},
			Caps:     []Capability{CapRead},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			id, _ := args["run"].(string)
			if !schedFixOwnsRun(user, t, strings.TrimSpace(id)) {
				return "", fmt.Errorf("run %q is not one of this schedule's recent runs", id)
			}
			rec, ok := GetRun(RootDB, user, strings.TrimSpace(id))
			if !ok {
				return "", fmt.Errorf("run %q was not found", id)
			}
			b, err := json.MarshalIndent(consoleRunDetailOf(rec, UserLocation(user)), "", " ")
			if err != nil {
				return "", err
			}
			return SpillOutput(string(b), 14000, "read_output"), nil
		},
	}}
}

// schedFixOwnsRun reports whether run id is one of the schedule's recent
// runs, so the tool reads this schedule and nothing else of the owner's.
func schedFixOwnsRun(user string, t schedFixTarget, id string) bool {
	if id == "" {
		return false
	}
	view, ok := schedulerViewFor(user, t.kind, t.id)
	if !ok {
		return false
	}
	runs, _ := view["runs"].([]schedulerViewRun)
	for _, r := range runs {
		if r.ID == id {
			return true
		}
	}
	return false
}

// registerSchedFixAssist puts the assist on its route. It speaks the assist
// protocol (GET asks whether a worker is there to help, POST is a turn), so
// it is registered here rather than among the console's JSON routes, whose
// test holds every route to one method.
func (T *OrchestrateApp) registerSchedFixAssist() {
	T.HandleFunc("/api/console/scheduler/fix", T.handleSchedFix)
}

// handleSchedFix is the assist: POST /api/console/scheduler/fix?kind=&id=
// (GET: whether help is available). Signed out is refused before anything.
func (T *OrchestrateApp) handleSchedFix(w http.ResponseWriter, r *http.Request) {
	user := AuthCurrentUser(r)
	if user == "" {
		http.Error(w, "sign in first", http.StatusUnauthorized)
		return
	}
	udb := UserDB(T.DB, user)
	q := r.URL.Query()
	assist.Handler(assist.Spec{
		Route: "app.orchestrate.scheduler_fix", Label: "Scheduler: fix a schedule", App: "/orchestrate",
		Core: &T.AppCore, Think: assist.Off, Timeout: 3 * time.Minute,
		Allow: func(w http.ResponseWriter, r *http.Request) bool {
			if _, ok := findSchedFix(user, udb, q.Get("kind"), q.Get("id")); !ok {
				http.Error(w, "schedule not found", http.StatusNotFound)
				return false
			}
			return true
		},
		About: func(*http.Request) (string, error) {
			t, ok := findSchedFix(user, udb, q.Get("kind"), q.Get("id"))
			if !ok {
				return "", assist.Refuse(http.StatusNotFound, "schedule not found")
			}
			name := ""
			if rec, found := loadAgent(udb, t.agentID()); found {
				name = chFirst(rec.Name, rec.ID)
			}
			return schedFixAbout(user, t, name), nil
		},
		Tools: func(*http.Request) []AgentToolDef {
			t, ok := findSchedFix(user, udb, q.Get("kind"), q.Get("id"))
			if !ok {
				return nil
			}
			return schedFixTools(user, t)
		},
	})(w, r)
}

// schedFixPanel is GET /api/console/scheduler/fix-panel?kind=&id=: the
// window a row's ✨ Fix opens, as a component.
func (T *OrchestrateApp) handleSchedFixPanel(c *jsonapi.Call) (any, error) {
	q := c.R.URL.Query()
	t, ok := findSchedFix(c.User, c.UDB, q.Get("kind"), q.Get("id"))
	if !ok {
		return nil, jsonapi.NotFound("schedule not found")
	}
	form := "api/console/scheduler/fix-form?" + t.fixQuery()
	return map[string]any{
		"title":    "Fix: " + t.name(),
		"subtitle": t.subtitle(),
		"width":    ui.AssistWidth,
		"panel": ui.AssistPanel{
			Work: ui.FormPanel{Source: form, PostURL: form, Method: "POST", SubmitLabel: "Save", Fields: t.formFields()},
			URL:  "api/console/scheduler/fix?" + t.fixQuery(),
			Ask:  t.ask(), Web: true,
			Intro:       "It knows this schedule, why it is in trouble and what its last runs said. It either rewrites what the schedule does, in the form, or says what only you can fix and where. Nothing changes until you save.",
			Placeholder: "Ask about it, or say what to try...",
		},
	}, nil
}

// handleSchedFixFormGet is GET /api/console/scheduler/fix-form: what the form
// edits, read fresh.
func (T *OrchestrateApp) handleSchedFixFormGet(c *jsonapi.Call) (any, error) {
	q := c.R.URL.Query()
	t, ok := findSchedFix(c.User, c.UDB, q.Get("kind"), q.Get("id"))
	if !ok {
		return nil, jsonapi.NotFound("schedule not found")
	}
	return t.formRecord(), nil
}

// handleSchedFixFormSave is POST /api/console/scheduler/fix-form: the edited
// fields, with the stored timing and goal, sent on to the row's own update
// for the item's current id, as the caller. Its answer is the update's.
func (T *OrchestrateApp) handleSchedFixFormSave(w http.ResponseWriter, r *http.Request) {
	user := AuthCurrentUser(r)
	if user == "" {
		http.Error(w, "sign in first", http.StatusUnauthorized)
		return
	}
	q := r.URL.Query()
	t, ok := findSchedFix(user, UserDB(T.DB, user), q.Get("kind"), q.Get("id"))
	if !ok {
		http.Error(w, "schedule not found", http.StatusNotFound)
		return
	}
	var posted map[string]any
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&posted); err != nil {
		http.Error(w, "the form's fields, as JSON", http.StatusBadRequest)
		return
	}
	body, err := json.Marshal(t.saveBody(posted))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	fwd := r.Clone(r.Context())
	u := *r.URL
	u.Path = strings.TrimSuffix(r.URL.Path, "/api/console/scheduler/fix-form") + t.updatePath()
	u.RawQuery = "id=" + url.QueryEscape(t.id)
	fwd.URL, fwd.RequestURI = &u, ""
	fwd.Body, fwd.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	fwd.Header.Set("Content-Type", "application/json")
	switch t.kind {
	case schedKindRecurring:
		jsonapi.Post(T.DB, T.handleConsoleRecurringUpdate)(w, fwd)
	case schedKindStanding:
		jsonapi.Post(T.DB, T.handleConsoleAgentUpdate)(w, fwd)
	default:
		jsonapi.Post(T.DB, T.handleConsoleMonitorUpdate)(w, fwd)
	}
}

// ✨ Get assistance in the Scheduler's two New dialogs, a recurring task and
// a machine run: the shared assist (core/assist) beside the dialog, told the
// runs are unattended and what the agent's tools or the owner's machines can
// do, so what it drafts can be carried out with nobody there to answer. It
// proposes; the person checks the form and clicks Create.
//
// The model proposes timing in the words the schedule tool already takes
// ("weekdays 08:00", "every 15 minutes"), never the dialog's stored shape (a
// weekday bit mask, minutes after midnight), and Parse turns those words into
// the shape the dialog's timing and Until sections are built from, through
// the same parsers the tool uses. A part that cannot be read is said in the
// reply, and the check_timing tool reads a timing the same way before it is
// proposed.

// The assists' route keys: their model calls, their turns in the log.
const (
	recurringAssistRoute  = "app.orchestrate.scheduler_new"
	machineRunAssistRoute = "app.orchestrate.scheduler_new_machine"
)

// The fields each dialog's proposal carries as they are; the timing and stop
// fields below are both dialogs'.
var (
	recurringAssistWords  = []string{"name", "prompt"}
	machineRunAssistWords = []string{"name", "machine_id", "subject"}
)

// Of the shared fields, the ones that set when it runs, and the ones that set
// when it stops.
var (
	scheduleAssistTimingKeys = []string{"time", "days", "random", "times_per_day", "min_gap_minutes", "max_gap_minutes", "active_from", "active_to"}
	scheduleAssistUntilKeys  = []string{"stop_on", "stop_after", "goal", "max_attempts"}
)

// registerScheduleAssists puts the assists on their routes, outside the
// console's JSON routes for the same reason as the Fix (registerSchedFixAssist):
// the assist protocol answers GET as well as POST.
func (T *OrchestrateApp) registerScheduleAssists() {
	T.HandleFunc("/api/console/recurring/assist", T.handleRecurringAssist)
	T.HandleFunc("/api/console/machine-schedule/assist", T.handleMachineRunAssist)
}

// handleRecurringAssist is the recurring task's assist:
// POST /api/console/recurring/assist?agent_id= (GET: whether help is
// available). Signed out is refused before anything.
func (T *OrchestrateApp) handleRecurringAssist(w http.ResponseWriter, r *http.Request) {
	user := AuthCurrentUser(r)
	if user == "" {
		http.Error(w, "sign in first", http.StatusUnauthorized)
		return
	}
	udb := UserDB(T.DB, user)
	agentID := strings.TrimSpace(r.URL.Query().Get("agent_id"))
	assist.Handler(assist.Spec{
		Route: recurringAssistRoute, Label: "Scheduler: set up a recurring task", App: "/orchestrate",
		Core: &T.AppCore, Think: assist.Off, Timeout: 3 * time.Minute,
		Allow: func(w http.ResponseWriter, r *http.Request) bool {
			if _, ok := loadAgent(udb, agentID); !ok {
				http.Error(w, "unknown agent", http.StatusNotFound)
				return false
			}
			return true
		},
		About: func(*http.Request) (string, error) {
			rec, ok := loadAgent(udb, agentID)
			if !ok {
				return "", assist.Refuse(http.StatusNotFound, "unknown agent")
			}
			return recurringAssistAbout(user, rec, agentCatalogPreview(user, rec), T.PreflightAutonomous(user, rec.ID), time.Now()), nil
		},
		Tools: func(*http.Request) []AgentToolDef { return []AgentToolDef{scheduleAssistCheckTool(user)} },
		Parse: func(req assist.Request, raw string) assist.Reply {
			return scheduleAssistParse(user, req, raw, recurringAssistWords, nil)
		},
	})(w, r)
}

// handleMachineRunAssist is the machine run's assist:
// POST /api/console/machine-schedule/assist (GET: whether help is available).
// It knows the machines this person may schedule, and a proposal can name
// only one of those.
func (T *OrchestrateApp) handleMachineRunAssist(w http.ResponseWriter, r *http.Request) {
	user := AuthCurrentUser(r)
	if user == "" {
		http.Error(w, "sign in first", http.StatusUnauthorized)
		return
	}
	udb := UserDB(T.DB, user)
	assist.Handler(assist.Spec{
		Route: machineRunAssistRoute, Label: "Scheduler: set up a machine run", App: "/orchestrate",
		Core: &T.AppCore, Think: assist.Off, Timeout: 3 * time.Minute,
		About: func(*http.Request) (string, error) {
			return machineRunAssistAbout(user, runnableMachinesFor(udb, user), time.Now()), nil
		},
		Tools: func(*http.Request) []AgentToolDef { return []AgentToolDef{scheduleAssistCheckTool(user)} },
		Parse: func(req assist.Request, raw string) assist.Reply {
			return scheduleAssistParse(user, req, raw, machineRunAssistWords, func(fields map[string]any) []string {
				return vetProposedMachine(fields, runnableMachinesFor(udb, user))
			})
		},
	})(w, r)
}

// recurringAssistAbout is what the recurring task's assistant is told: what
// a recurring task is, how a directive for an unwatched run is written, the
// words each field takes, what this agent's tools can do, and what an
// unattended run would have held back.
func recurringAssistAbout(user string, rec AgentRecord, tools []AgentToolDef, preflight []PreflightFinding, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The owner is setting up a new recurring task for the agent %q: a directive the agent runs on its own on a schedule, with nobody watching, each result posted into its thread. Help them write it and fill in the form.\n\n", chFirst(rec.Name, rec.ID))
	b.WriteString("Writing the directive (prompt): a run cannot ask anyone anything, so the directive names exactly what to act on (which site, which repo, whose order, never \"this\" or \"it\"), what to check or do, what to report, and when to report nothing or a single line, so a run that finds nothing new does not post a wall of text. Ask only for what the agent's tools below can do; if the job needs something none of them can do, say so rather than drafting a directive that will fail. Timing goes in the timing fields, never in the directive. If what they want is unclear (what counts as worth reporting, how often), ask one short question before filling anything.\n\n")
	fmt.Fprintf(&b, "It is now %s in the owner's time zone; every time is local to it.\n\n", now.In(UserLocation(user)).Format("Monday 2006-01-02 15:04"))
	b.WriteString("What each field takes:\n")
	b.WriteString("- name: short, e.g. \"build-watch\". Optional: the directive's first line is used when it is empty.\n")
	b.WriteString("- prompt: the directive, run each time it fires.\n")
	writeScheduleAssistTimingWords(&b)

	if len(tools) > 0 {
		b.WriteString("\nWhat the agent's tools can do (by name):\n")
		for _, td := range tools {
			fmt.Fprintf(&b, "- %s: %s\n", td.Tool.Name, scheduleAssistGist(td.Tool.Description))
		}
	}
	if s := strings.TrimSpace(PreflightSummary(preflight)); s != "" {
		b.WriteString("\n" + s + "\nA directive that leans on one of those will be held back on its runs: say so, and suggest what would work instead.\n")
	}
	return b.String()
}

// machineRunAssistAbout is what the machine run's assistant is told: what a
// scheduled machine run is, what the subject is for, the words each field
// takes, and each machine that can be scheduled with how its first step uses
// the subject.
func machineRunAssistAbout(user string, machines []runnableMachine, now time.Time) string {
	var b strings.Builder
	b.WriteString("The owner is scheduling a machine run: one of their machines, marked to run on its own, started on a timetable with nobody watching. A machine has a fixed job; each run is handed a subject, which its first step reads as its input. Help them pick the machine, write the subject, and fill in the form. If what they want fits none of the machines below, say so: an agent's recurring task may be the better fit, and only machines marked to run rather than converse can be scheduled.\n\n")
	fmt.Fprintf(&b, "It is now %s in the owner's time zone; every time is local to it.\n\n", now.In(UserLocation(user)).Format("Monday 2006-01-02 15:04"))
	b.WriteString("What each field takes:\n")
	b.WriteString("- name: required, short and not already used by one of their schedules, e.g. \"nightly-digest\".\n")
	b.WriteString("- machine_id: the id of one machine below, never a name.\n")
	b.WriteString("- subject: what each run is about, the input its first step works on. Read how that machine uses its input below and write what that use expects, naming exactly what it acts on, since no one is there to ask. When the machine needs no real input, leave it empty and the machine's name is used.\n")
	writeScheduleAssistTimingWords(&b)

	if len(machines) == 0 {
		b.WriteString("\nThey have no machine that can be scheduled yet: a machine becomes schedulable when its own page marks it to run rather than converse. Say so; there is nothing to pick.\n")
		return b.String()
	}
	b.WriteString("\nThe machines that can be scheduled:\n")
	for _, m := range machines {
		fmt.Fprintf(&b, "- %s (machine_id %s)", m.Label, m.Def.ID)
		if d := scheduleAssistGist(m.Def.Description); d != "" {
			b.WriteString(": " + d)
		}
		b.WriteString("\n")
		if use := machineInputUse(m.Def); use != "" {
			fmt.Fprintf(&b, "  Its first step uses the subject: %q\n", use)
		} else {
			b.WriteString("  Its first step does not name its input.\n")
		}
	}
	return b.String()
}

// writeScheduleAssistTimingWords is the timing and stop fields' words, the
// same for both dialogs.
func writeScheduleAssistTimingWords(b *strings.Builder) {
	b.WriteString("- time: when it runs, in words: \"daily 08:00\", \"weekdays 17:00\", \"FRI 21:30\", \"every 15 minutes\", \"hourly\", set times \"09:00,13:00\", \"monthly on the 28th at 9am\", \"monthly on the last day at 9am\", \"every year on Dec 25 at 9am\".\n")
	b.WriteString("- days: which days, when time does not already say: \"weekdays\", \"weekends\", or \"mon,wed,fri\".\n")
	b.WriteString("- random: true to run at random moments instead: with times_per_day (1 to 96 a day), or with min_gap_minutes and max_gap_minutes between runs.\n")
	b.WriteString("- active_from, active_to: a daily window, HH:MM, for \"every\" and random timings: a run that would land outside it waits for the next opening.\n")
	b.WriteString("- stop_on: the last day it runs, YYYY-MM-DD. stop_after: how many runs, then it stops. goal: what must be true for it to be done (\"the PR is merged\"), judged after each run at the cost of one model call a run, with max_attempts optional. Leave all of these out to run until it is stopped; use a goal only when the work has a real finish.\n")
	b.WriteString("current_timing and current_until show what the form holds now, as stored (days is a weekday mask with Sunday as 1 and 0 for every day; times are minutes after midnight). Never propose those two: propose the fields above, and only the ones that change. Call check_timing on a timing before you propose it.\n")
}

// scheduleAssistGist is a description cut to its first sentence and a line's
// length, so a long catalogue stays a list rather than a manual.
func scheduleAssistGist(desc string) string {
	d := strings.Join(strings.Fields(desc), " ")
	if i := strings.Index(d, ". "); i > 0 {
		d = d[:i+1]
	}
	if len(d) > 140 {
		cut := strings.LastIndex(d[:140], " ")
		if cut < 80 {
			cut = 140
		}
		d = strings.TrimRight(d[:cut], " ,;:") + "..."
	}
	return d
}

// machineInputUse is the passage of a machine's first step that uses its
// input ({input} or {original_input}), so the subject can be written for what
// that step does with it. "" when the step does not name its input.
func machineInputUse(def MachineDef) string {
	if len(def.Phases) == 0 {
		return ""
	}
	first := def.Phases[0]
	for _, ph := range def.Phases {
		if def.Start != "" && ph.Name == def.Start {
			first = ph
			break
		}
	}
	p := strings.Join(strings.Fields(first.Prompt), " ")
	at := strings.Index(p, "{input}")
	if at < 0 {
		at = strings.Index(p, "{original_input}")
	}
	if at < 0 {
		return ""
	}
	from, to := max(0, at-120), min(len(p), at+120)
	for from > 0 && p[from-1] != ' ' {
		from++
		if from >= at {
			break
		}
	}
	for to < len(p) && p[to] != ' ' && to < at+160 {
		to++
	}
	out := strings.TrimSpace(p[from:to])
	if from > 0 {
		out = "..." + out
	}
	if to < len(p) {
		out += "..."
	}
	return out
}

// runnableMachine is a machine this person may schedule, labelled as the
// dialog's picker shows it.
type runnableMachine struct {
	Def   MachineDef
	Label string
}

// runnableMachinesFor is the machines a schedule may fire for this person:
// their own and those shared with them, marked to RUN, and not an app's own
// (scheduled from inside the app). One list for the dialog's picker and its
// assistant, so the assistant never offers what the picker does not.
func runnableMachinesFor(udb Database, user string) []runnableMachine {
	var out []runnableMachine
	for _, d := range ListMachineDefs(udb, user) {
		if d.OwningApp != "" || !d.Unattended {
			// A conversational machine has a step that waits for a person,
			// and a schedule fires with nobody there.
			continue
		}
		out = append(out, runnableMachine{Def: d, Label: chFirst(strings.TrimSpace(d.Name), d.ID)})
	}
	// And the ones somebody shared, labelled with whose they are: two people
	// can name a machine the same thing.
	for _, sm := range sharedMachinesFor(user) {
		if !sm.Def.Unattended {
			continue
		}
		out = append(out, runnableMachine{Def: sm.Def, Label: chFirst(strings.TrimSpace(sm.Def.Name), sm.Def.ID) + " (shared by " + sm.Owner + ")"})
	}
	return out
}

// vetProposedMachine drops a proposed machine_id that is not one this person
// may schedule, and says so.
func vetProposedMachine(fields map[string]any, machines []runnableMachine) []string {
	id, proposed := fields["machine_id"].(string)
	if !proposed {
		return nil
	}
	for _, m := range machines {
		if m.Def.ID == strings.TrimSpace(id) {
			fields["machine_id"] = m.Def.ID
			return nil
		}
	}
	delete(fields, "machine_id")
	return []string{fmt.Sprintf("the machine, %q is not one that can be scheduled here", id)}
}

// scheduleAssistCheckTool reads a timing the way the form will, so a
// proposal can be checked before it is made.
func scheduleAssistCheckTool(user string) AgentToolDef {
	params := map[string]ToolParam{
		"time":            {Type: "string", Description: "When it runs, in words: \"weekdays 08:00\", \"every 15 minutes\", \"09:00,13:00\"."},
		"days":            {Type: "string", Description: "Optional: \"weekdays\", \"weekends\", or \"mon,wed,fri\"."},
		"random":          {Type: "boolean", Description: "Optional: run at random moments instead."},
		"times_per_day":   {Type: "integer", Description: "With random: runs a day."},
		"min_gap_minutes": {Type: "integer", Description: "With random: the shortest gap."},
		"max_gap_minutes": {Type: "integer", Description: "With random: the longest gap."},
		"active_from":     {Type: "string", Description: "Optional daily window start, HH:MM."},
		"active_to":       {Type: "string", Description: "Optional daily window end, HH:MM."},
	}
	return AgentToolDef{
		Tool: Tool{
			Name:        "check_timing",
			Description: "Reads a timing the way the form will and says how it reads (\"Weekdays at 08:00\"), or why it cannot be read. Nothing is saved.",
			Parameters:  params,
			Caps:        []Capability{CapRead},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			s, err := scheduleAssistTiming(user, args, timing.Spec{})
			if err != nil {
				return "", err
			}
			return "Reads as: " + s.Label() + ".", nil
		},
	}
}

// scheduleAssistParse is the turn's answer: the reply, and the proposal in
// the shape the dialog is built from. words are the dialog's own fields,
// carried as they are; vet, when set, checks them and says what it dropped.
func scheduleAssistParse(user string, req assist.Request, raw string, words []string, vet func(map[string]any) []string) assist.Reply {
	allowed := map[string]bool{}
	for _, keys := range [][]string{words, scheduleAssistTimingKeys, scheduleAssistUntilKeys} {
		for _, k := range keys {
			allowed[k] = true
		}
	}
	reply, got, note := assist.SplitFieldsReply(raw, allowed)
	var cur scheduleAssistNow
	cur.read(req.Values)
	fields, problems := scheduleAssistFields(user, got, cur, words)
	if vet != nil {
		problems = append(problems, vet(fields)...)
	}
	if len(problems) > 0 {
		note = strings.TrimSpace(note + " (Not filled in: " + strings.Join(problems, "; ") + ".)")
	}
	if note != "" {
		reply = strings.TrimSpace(reply + "\n\n" + note)
	}
	if len(fields) == 0 {
		fields = nil
	}
	return assist.Reply{Reply: reply, Fields: fields}
}

// scheduleAssistNow is what the form holds now, as the browser sent it.
type scheduleAssistNow struct {
	Timing timing.Spec
	Until  untilOut
}

func (n *scheduleAssistNow) read(values map[string]any) {
	decode := func(key string, into any) {
		if v, ok := values[key]; ok && v != nil {
			if b, err := json.Marshal(v); err == nil {
				_ = json.Unmarshal(b, into)
			}
		}
	}
	decode("current_timing", &n.Timing)
	decode("current_until", &n.Until)
}

// scheduleAssistFields turns a proposal in the schedule tool's words into the
// dialog's own: its words as they are, timing as a core/timing.Spec, and the
// stops as the Until section holds them. A part that cannot be read is left
// out and named in problems; the rest is still filled.
func scheduleAssistFields(user string, got map[string]any, cur scheduleAssistNow, words []string) (map[string]any, []string) {
	out := map[string]any{}
	var problems []string
	for _, k := range words {
		if v, ok := got[k]; ok {
			if s, isStr := v.(string); isStr {
				out[k] = s
			}
		}
	}
	if scheduleAssistHasAny(got, scheduleAssistTimingKeys) {
		if s, err := scheduleAssistTiming(user, got, cur.Timing); err != nil {
			problems = append(problems, "the timing, "+err.Error())
		} else {
			out["timing"] = s
		}
	}
	if scheduleAssistHasAny(got, scheduleAssistUntilKeys) {
		u := cur.Until
		if _, ok := got["stop_on"]; ok {
			u.StopOn = strings.TrimSpace(oArgStr(got, "stop_on"))
		}
		if _, ok := got["stop_after"]; ok {
			u.MaxRuns = oArgInt(got, "stop_after")
		}
		if _, ok := got["goal"]; ok {
			u.Goal = strings.TrimSpace(oArgStr(got, "goal"))
		}
		if _, ok := got["max_attempts"]; ok {
			u.MaxAttempts = oArgInt(got, "max_attempts")
		}
		if _, err := stopAtFrom(user, u.StopOn); err != nil {
			problems = append(problems, "when it stops, "+err.Error())
		} else if u.MaxRuns < 0 || u.MaxAttempts < 0 {
			problems = append(problems, "when it stops, a count cannot be negative")
		} else {
			out["until"] = map[string]any{"stop_on": u.StopOn, "max_runs": u.MaxRuns, "goal": u.Goal, "max_attempts": u.MaxAttempts}
		}
	}
	return out, problems
}

func scheduleAssistHasAny(got map[string]any, keys []string) bool {
	for _, k := range keys {
		if _, ok := got[k]; ok {
			return true
		}
	}
	return false
}

// scheduleAssistTiming reads a timing in the schedule tool's words. A time
// or random is a new timing, parsed as the tool parses one; days or a window
// alone change the one the form holds. The end date is the Until section's,
// so it is not carried here.
func scheduleAssistTiming(user string, args map[string]any, cur timing.Spec) (timing.Spec, error) {
	timeSpec := strings.TrimSpace(oArgStr(args, "time"))
	random := oArgBool(args, "random")
	var s timing.Spec
	if timeSpec != "" || random {
		var cron string
		var interval int
		var times []int
		if mm := timesListRe.FindStringSubmatch(timeSpec); mm != nil {
			mins, err := parseDailyAt(mm[1])
			if err != nil {
				return timing.Spec{}, err
			}
			times = mins
		} else if timeSpec != "" {
			var err error
			if cron, interval, err = parseEverySpec(timeSpec); err != nil {
				return timing.Spec{}, err
			}
		}
		plain := map[string]any{}
		for _, k := range scheduleAssistTimingKeys {
			if v, ok := args[k]; ok {
				plain[k] = v
			}
		}
		spec, ok, err := everyTiming(user, plain, cron, interval, times)
		if err != nil {
			return timing.Spec{}, err
		}
		if !ok {
			return timing.Spec{}, Error(fmt.Sprintf("%q cannot be set in this dialog", timeSpec))
		}
		s = spec
	} else {
		if !cur.Set() {
			return timing.Spec{}, Error("days or a window need a time to go with")
		}
		s = cur
		if d := strings.TrimSpace(oArgStr(args, "days")); d != "" {
			mask, err := scheduleDaysArg(d)
			if err != nil {
				return timing.Spec{}, err
			}
			s.Days = mask
		}
		if _, f := args["active_from"]; f {
			has, from, to, err := standingWindowFrom(oArgStr(args, "active_from"), oArgStr(args, "active_to"))
			if err != nil {
				return timing.Spec{}, err
			}
			s.HasWindow, s.WindowFrom, s.WindowTo = has, from, to
		}
		if err := s.Validate(); err != nil {
			return timing.Spec{}, err
		}
	}
	s.StopAt = time.Time{}
	s.MaxRuns = 0
	return s, nil
}
