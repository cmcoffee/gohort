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

	"github.com/cmcoffee/gohort/core/textutil"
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

// ✨ Get assistance in the Scheduler's New task dialog: the shared assist
// (core/assist) beside the dialog, told the runs are unattended, what the
// agent's tools can do and which machines can be scheduled, so what it drafts
// can be carried out with nobody there to answer. A task is one of two kinds:
// the agent works on something (a recurring task, a directive) or a machine
// runs (a machine and the subject each run works on). The assistant picks the
// kind from what the person asks for. It proposes; the person checks the form
// and clicks Create.
//
// The model proposes timing in the words the schedule tool already takes
// ("weekdays 08:00", "every 15 minutes"), never the dialog's stored shape (a
// weekday bit mask, minutes after midnight), and Parse turns those words into
// the shape the dialog's timing and Until sections are built from, through
// the same parsers the tool uses. A part that cannot be read is said in the
// reply, and the check_timing tool reads a timing the same way before it is
// proposed.

// scheduleAssistRoute is the assist's route key: its model calls, its turns in
// the log.
const scheduleAssistRoute = "app.orchestrate.scheduler_new"

// The three kinds of task, as the dialog and a proposal name them.
const (
	taskKindAgent   = "agent"
	taskKindMachine = "machine"
	taskKindMonitor = "monitor"
)

// scheduleAssistWords are the fields a proposal carries as they are: the kind
// and each kind's own; the timing and stop fields below are shared.
var scheduleAssistWords = []string{"kind", "name", "prompt", "machine_id", "subject",
	"watch", "url", "json_path", "regex", "compare_op", "threshold", "tool_name", "tool_args", "format_script",
	"check", "match_contains", "check_every", "daily_at", "wake_brief", "notify"}

// Of the shared fields, the ones that set when it runs, and the ones that set
// when it stops.
var (
	scheduleAssistTimingKeys = []string{"time", "days", "random", "times_per_day", "min_gap_minutes", "max_gap_minutes", "active_from", "active_to"}
	scheduleAssistUntilKeys  = []string{"stop_on", "stop_after", "goal", "max_attempts", "work_hours"}
)

// registerScheduleAssists puts the assist on its route, outside the console's
// JSON routes for the same reason as the Fix (registerSchedFixAssist): the
// assist protocol answers GET as well as POST.
func (T *OrchestrateApp) registerScheduleAssists() {
	T.HandleFunc("/api/console/schedule/assist", T.handleScheduleAssist)
}

// handleScheduleAssist is the New task assist:
// POST /api/console/schedule/assist?agent_id= (GET: whether help is
// available). Signed out is refused before anything, and another person's
// agent is not found.
func (T *OrchestrateApp) handleScheduleAssist(w http.ResponseWriter, r *http.Request) {
	user := AuthCurrentUser(r)
	if user == "" {
		http.Error(w, "sign in first", http.StatusUnauthorized)
		return
	}
	udb := UserDB(T.DB, user)
	agentID := strings.TrimSpace(r.URL.Query().Get("agent_id"))
	assist.Handler(assist.Spec{
		Route: scheduleAssistRoute, Label: "Scheduler: set up a task", App: "/orchestrate",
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
			return scheduleAssistAbout(user, rec, agentCatalogPreview(user, rec), T.PreflightAutonomous(user, rec.ID), runnableMachinesFor(udb, user), time.Now()), nil
		},
		Tools: func(r *http.Request) []AgentToolDef {
			return []AgentToolDef{scheduleAssistCheckTool(user), scheduleAssistTestMonitorTool(user, agentID, RequestIsAdmin(r))}
		},
		Parse: func(req assist.Request, raw string) assist.Reply {
			return scheduleAssistParse(user, req, raw, scheduleAssistWords, func(fields map[string]any) []string {
				return vetProposedTask(fields, runnableMachinesFor(udb, user))
			})
		},
	})(w, r)
}

// scheduleAssistAbout is what the assistant is told: the two kinds and how to
// tell which is wanted, how a directive and a subject are written for an
// unwatched run, the words each field takes, what this agent's tools can do,
// what an unattended run would have held back, and the machines that can be
// scheduled with how each uses its subject.
func scheduleAssistAbout(user string, rec AgentRecord, tools []AgentToolDef, preflight []PreflightFinding, machines []runnableMachine, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The owner is setting up a new task on the agent %q's Scheduler: work that runs on its own on a schedule, with nobody watching. Help them choose and fill in the form.\n\n", chFirst(rec.Name, rec.ID))
	b.WriteString("A task is one of three kinds, the form's kind field:\n")
	b.WriteString("- agent: the agent works on something. It runs a directive (prompt) each time, with its own tools, and posts each result into its thread.\n")
	b.WriteString("- machine: one of the owner's machines runs. A machine has a fixed job; each run is handed a subject, which its first step reads as its input.\n")
	b.WriteString("- monitor: watch for a change. It stays silent until what it watches changes or crosses a line, and only then is anyone told.\n")
	b.WriteString("Choose the monitor kind when they want to hear only when something happens (\"tell me when\", \"only if it changes\", \"alert me if\"); the agent kind when they want a result every time it runs; the machine kind when what they describe is the job of a machine listed below. Say which you chose. If it is unclear, ask one short question before filling anything.\n\n")
	b.WriteString("Writing the directive (agent kind): a run cannot ask anyone anything, so the directive names exactly what to act on (which site, which repo, whose order, never \"this\" or \"it\"), what to check or do, what to report, and when to report nothing or a single line, so a run that finds nothing new does not post a wall of text. Ask only for what the agent's tools below can do; if the job needs something none of them can do, say so rather than drafting a directive that will fail. Timing goes in the timing fields, never in the directive.\n\n")
	b.WriteString("Writing the subject (machine kind): what each run is about, the input its first step works on. Read how that machine uses its input below and write what that use expects, naming exactly what it acts on. When the machine needs no real input, leave it empty and the machine's name is used.\n\n")
	fmt.Fprintf(&b, "It is now %s in the owner's time zone; every time is local to it.\n\n", now.In(UserLocation(user)).Format("Monday 2006-01-02 15:04"))
	b.WriteString("What each field takes:\n")
	b.WriteString("- kind: agent or machine.\n")
	b.WriteString("- kind: agent, machine or monitor.\n")
	b.WriteString("- name: short and not already used by one of their schedules or monitors. Required for a machine and a monitor; for an agent task the directive's first line is used when it is empty.\n")
	b.WriteString("- prompt: (agent) the directive, run each time it fires.\n")
	b.WriteString("- machine_id: (machine) the id of one machine below, never a name.\n")
	b.WriteString("- subject: (machine) what each run is about.\n")
	writeScheduleAssistTimingWords(&b)
	writeScheduleAssistMonitorWords(&b)

	if len(tools) > 0 {
		b.WriteString("\nWhat the agent's tools can do (by name):\n")
		for _, td := range tools {
			fmt.Fprintf(&b, "- %s: %s\n", td.Tool.Name, scheduleAssistGist(td.Tool.Description))
		}
	}
	if s := strings.TrimSpace(PreflightSummary(preflight)); s != "" {
		b.WriteString("\n" + s + "\nA directive that leans on one of those will be held back on its runs: say so, and suggest what would work instead.\n")
	}
	if len(machines) == 0 {
		b.WriteString("\nThere is no machine that can be scheduled yet (a machine becomes schedulable when its own page marks it to run rather than converse), so every task here is the agent kind.\n")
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

// vetProposedTask settles a proposal's kind and checks it: a kind left out is
// read from the fields it fills (what to watch is the monitor kind, a machine
// or a subject the machine kind, a directive the agent kind), an unknown kind
// is dropped, a machine_id that is not one this person may schedule is
// dropped and said, and a monitor's fields are checked as its create checks
// them (vetProposedMonitor).
func vetProposedTask(fields map[string]any, machines []runnableMachine) []string {
	var problems []string
	if k, ok := fields["kind"].(string); ok {
		k = strings.ToLower(strings.TrimSpace(k))
		if k != taskKindAgent && k != taskKindMachine && k != taskKindMonitor {
			delete(fields, "kind")
			problems = append(problems, fmt.Sprintf("the kind, %q is not agent, machine or monitor", k))
		} else {
			fields["kind"] = k
		}
	}
	if _, set := fields["kind"]; !set {
		_, machine := fields["machine_id"]
		_, subject := fields["subject"]
		_, prompt := fields["prompt"]
		switch {
		case scheduleAssistHasAny(fields, []string{"watch", "url", "tool_name", "check"}):
			fields["kind"] = taskKindMonitor
		case machine || subject:
			fields["kind"] = taskKindMachine
		case prompt:
			fields["kind"] = taskKindAgent
		}
	}
	if fields["kind"] == taskKindMonitor {
		problems = append(problems, vetProposedMonitor(fields)...)
	}
	return append(problems, vetProposedMachine(fields, machines)...)
}

// writeScheduleAssistTimingWords is the timing and stop fields' words, the
// same for both dialogs.
func writeScheduleAssistTimingWords(b *strings.Builder) {
	b.WriteString("- time: when it runs, in words: \"daily 08:00\", \"weekdays 17:00\", \"FRI 21:30\", \"every 15 minutes\", \"hourly\", set times \"09:00,13:00\", \"monthly on the 28th at 9am\", \"monthly on the last day at 9am\", \"every year on Dec 25 at 9am\".\n")
	b.WriteString("- days: which days, when time does not already say: \"weekdays\", \"weekends\", or \"mon,wed,fri\".\n")
	b.WriteString("- random: true to run at random moments instead: with times_per_day (1 to 96 a day), or with min_gap_minutes and max_gap_minutes between runs.\n")
	b.WriteString("- active_from, active_to: a daily window, HH:MM, for \"every\" and random timings: a run that would land outside it waits for the next opening.\n")
	b.WriteString("- stop_on: the last day it runs, YYYY-MM-DD. stop_after: how many runs, then it stops. goal: what must be true for it to be done (\"the PR is merged\"), judged after each run at the cost of one model call a run, with max_attempts optional. Leave all of these out to run until it is stopped; use a goal only when the work has a real finish.\n")
	b.WriteString("- work_hours: (an agent's task) stop after it has worked this many hours in all, counting only the time its runs take. back_to_back: (an agent's task) true to count an \"every\" gap from when a run ends, so its runs never overlap; with \"every 1 minute\" one run starts as the last one ends. Work that takes hours toward a goal is usually a goal with back_to_back and work_hours: its first run sets a plan, and each run after picks it up where the last one stopped.\n")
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
		d = strings.TrimRight(textutil.HeadBytes(d, cut), " ,;:") + "..."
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
		if _, ok := got["work_hours"]; ok {
			u.MaxHours = oArgInt(got, "work_hours")
		}
		if _, err := stopAtFrom(user, u.StopOn); err != nil {
			problems = append(problems, "when it stops, "+err.Error())
		} else if u.MaxRuns < 0 || u.MaxAttempts < 0 || u.MaxHours < 0 {
			problems = append(problems, "when it stops, a count cannot be negative")
		} else {
			out["until"] = map[string]any{"stop_on": u.StopOn, "max_runs": u.MaxRuns, "goal": u.Goal, "max_attempts": u.MaxAttempts, "max_hours": u.MaxHours}
		}
	}
	// Back to back (schedule_until.go) sits beside the timing in the form.
	if v, ok := got["back_to_back"]; ok {
		on, isBool := v.(bool)
		if !isBool {
			on = strings.EqualFold(strings.TrimSpace(fmt.Sprint(v)), "true")
		}
		out["after_end"] = on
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

// writeScheduleAssistMonitorWords is the monitor kind's fields, in the words
// the create_event_monitor tool takes them.
func writeScheduleAssistMonitorWords(b *strings.Builder) {
	b.WriteString("\nThe monitor kind's fields (time, days and random are not used for a monitor; check_every or daily_at say how often it looks):\n")
	b.WriteString("- watch: what it watches, the cheapest that can tell: http_poll, a value at a URL crossing a line (no model); watch, the output of one of the agent's tools changing (no model until it does); poll, the agent asked a question each check (a model call every check, so only when no value or output can tell); webhook, an outside system posts to a secret URL the owner is shown after Create (no checking).\n")
	b.WriteString("- url, json_path or regex, compare_op, threshold: (http_poll) the address fetched, where the value is (a dotted path into JSON, indices included, or a regex whose first group is the value; neither compares the whole body), the comparison (< > <= >= == != contains) and the value compared against.\n")
	b.WriteString("- tool_name, tool_args, format_script: (watch) one of the agent's tools that only reads, its arguments as a JSON object written as text, and optional python shaping the alert (reads {\"prior\",\"current\"} on stdin, prints the alert, or SKIP).\n")
	b.WriteString("- check, match_contains: (poll) the question asked each check, and the word its answer begins with when it has happened (YES by default).\n")
	b.WriteString("- check_every: how often it looks, \"30 seconds\" at least, \"5 minutes\", \"1 hour\"; match how fast the thing can change. Or daily_at: set times of day, \"08:00,18:00\". days, active_from, active_to: look only on those days or between those hours.\n")
	b.WriteString("- wake_brief: what the agent does when it fires, naming what it acts on.\n")
	b.WriteString("- notify: channel (wake the agent to react in its own words, the default), direct (post the change into the thread, no model), text (text the owner's phone, no model).\n")
	b.WriteString("- stop_after counts alerts for a monitor; goal stops it when true; stop_on is its last day.\n")
	b.WriteString("Before you propose a monitor, call test_monitor with it and tell the owner what it found: the value now and whether it would fire, or what the tool returns now. A path or argument that reads nothing is fixed before you propose it.\n")
}

// vetProposedMonitor checks a proposed monitor the way its create will, so a
// field that would be refused at Create is dropped and said now instead:
// check_every becomes the form's interval_seconds, and a days or hours limit
// read as a timing becomes the monitor's periods.
func vetProposedMonitor(fields map[string]any) []string {
	var problems []string
	drop := func(key, why string) {
		delete(fields, key)
		problems = append(problems, why)
	}
	str := func(key string) string { v, _ := fields[key].(string); return strings.TrimSpace(v) }
	if w := strings.ToLower(str("watch")); w != "" {
		switch w {
		case EventKindHTTP, EventKindWatch, EventKindPoll, EventKindWebhook:
			fields["watch"] = w
		default:
			drop("watch", fmt.Sprintf("what it watches, %q is not http_poll, watch, poll or webhook", w))
		}
	}
	if op := str("compare_op"); op != "" && !ValidCompareOp(op) {
		drop("compare_op", fmt.Sprintf("the comparison, %q is not one of < > <= >= == != contains", op))
	}
	if op, th := str("compare_op"), str("threshold"); op != "" && th != "" {
		if err := ValidateThreshold(op, th); err != nil {
			drop("threshold", "the threshold, "+err.Error())
		}
	}
	if ce := str("check_every"); ce != "" {
		delete(fields, "check_every")
		if secs, err := parseCheckEvery(ce); err != nil {
			problems = append(problems, "how often it checks, "+err.Error())
		} else {
			fields["interval_seconds"] = secs
		}
	}
	if at := str("daily_at"); at != "" {
		if _, err := parseDailyAt(at); err != nil {
			drop("daily_at", "the times of day, "+err.Error())
		}
	}
	if ta := str("tool_args"); ta != "" {
		var obj map[string]any
		if json.Unmarshal([]byte(ta), &obj) != nil || obj == nil {
			drop("tool_args", "the tool's arguments, which are not a JSON object")
		}
	}
	if n := strings.ToLower(str("notify")); n != "" {
		switch n {
		case EventNotifyChannel, EventNotifyDirect, EventNotifyText:
			fields["notify"] = n
		default:
			drop("notify", fmt.Sprintf("how the owner is told, %q is not channel, direct or text", n))
		}
	}
	if t, ok := fields["timing"].(timing.Spec); ok {
		delete(fields, "timing")
		if t.Days != 0 || t.HasWindow {
			fields["periods"] = monitorPeriods{Days: t.Days, HasWindow: t.HasWindow, WindowFrom: t.WindowFrom, WindowTo: t.WindowTo}
		}
	}
	return problems
}

// scheduleAssistTestMonitorTool runs a proposed monitor's check once, for the
// assistant to see what it would see: the value a URL reads now and whether it
// would fire, or what a tool returns now. Nothing is saved or armed. A tool
// that makes changes is refused, as a monitor refuses it, and a credential is
// only read through, never posted to. proved is the asking request having
// proved an administrator: the reach the monitor would get.
func scheduleAssistTestMonitorTool(user, agentID string, proved bool) AgentToolDef {
	return AgentToolDef{
		Tool: Tool{
			Name:        "test_monitor",
			Description: "Runs a monitor's check once, without creating or arming it, and says what it found: for http_poll the value read now and whether it would fire, for watch what the tool returns now. Call it before proposing a monitor.",
			Parameters: map[string]ToolParam{
				"watch":          {Type: "string", Description: "http_poll, watch, poll or webhook."},
				"url":            {Type: "string", Description: "(http_poll) The address fetched."},
				"json_path":      {Type: "string", Description: "(http_poll) Dotted path into the JSON response."},
				"regex":          {Type: "string", Description: "(http_poll) Regex whose first group is the value."},
				"compare_op":     {Type: "string", Description: "(http_poll) < > <= >= == != contains."},
				"threshold":      {Type: "string", Description: "(http_poll) The value compared against."},
				"tool_name":      {Type: "string", Description: "(watch) The tool run each check."},
				"tool_args":      {Type: "string", Description: "(watch) Its arguments, a JSON object as text."},
				"check":          {Type: "string", Description: "(poll) The question asked each check."},
				"match_contains": {Type: "string", Description: "(poll) The word its answer begins with when it has happened."},
			},
			Required: []string{"watch"},
			Caps:     []Capability{CapRead, CapNetwork},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			return scheduleAssistTestMonitor(ctx, user, agentID, proved, args)
		},
	}
}

// scheduleAssistTestMonitor is test_monitor's work, apart from the tool so a
// test can call it.
func scheduleAssistTestMonitor(ctx context.Context, user, agentID string, proved bool, args map[string]any) (string, error) {
	arg := func(k string) string { return strings.TrimSpace(oArgStr(args, k)) }
	switch w := strings.ToLower(arg("watch")); w {
	case EventKindHTTP:
		if arg("url") == "" {
			return "", fmt.Errorf("url is required")
		}
		val, fires, err := ProbeMonitorValue(ctx, user, proved, arg("url"), arg("json_path"), arg("regex"), arg("compare_op"), arg("threshold"))
		if err != nil {
			return "", fmt.Errorf("the check failed: %v", err)
		}
		out := fmt.Sprintf("It reads %q now.", scheduleAssistCut(val, 400))
		if arg("compare_op") != "" {
			if fires {
				out += fmt.Sprintf(" %s %s holds now, so it would fire on its first check.", arg("compare_op"), arg("threshold"))
			} else {
				out += fmt.Sprintf(" %s %s does not hold now, so it would stay quiet until it does.", arg("compare_op"), arg("threshold"))
			}
		}
		return out, nil
	case EventKindWatch:
		name := arg("tool_name")
		if name == "" {
			return "", fmt.Errorf("tool_name is required")
		}
		var targs map[string]any
		if raw := arg("tool_args"); raw != "" {
			if err := json.Unmarshal([]byte(raw), &targs); err != nil {
				return "", fmt.Errorf("tool_args is not a JSON object: %v", err)
			}
		}
		if strings.HasPrefix(name, "call_") {
			if m := strings.ToUpper(StringArg(targs, "method")); m != "" && m != "GET" && m != "HEAD" {
				return "", fmt.Errorf("a monitor only reads: %s is not tested", m)
			}
		}
		body, err := InvokeWatchTool(user, agentID, name, targs)
		if err != nil {
			return "", fmt.Errorf("the tool failed: %v", err)
		}
		return "What it returns now (a change from this is what fires it):\n" + scheduleAssistCut(body, 3000), nil
	case EventKindPoll:
		match := chFirst(arg("match_contains"), "YES")
		return fmt.Sprintf("Nothing is run for a test: each check the agent is asked %q, and it fires when the answer begins with %q.", arg("check"), match), nil
	case EventKindWebhook:
		return "A webhook has nothing to test: after Create the owner is shown its secret URL, once.", nil
	default:
		return "", fmt.Errorf("watch must be http_poll, watch, poll or webhook")
	}
}

// scheduleAssistCut keeps the first n bytes of s, at a rune boundary, saying
// when it cut.
func scheduleAssistCut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return textutil.HeadBytes(s, n) + "\n(cut here; it goes on)"
}
