package orchestrate

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

// TestTheRowMarkSaysWHYNotJustTHAT. Four things stop a monitor and only one of
// them is anybody's problem; a single "stopped" mark would put the broken one
// and the finished one on the same footing, which is the state the bare Paused
// bool already left the UI in.
func TestTheRowMarkSaysWHYNotJustTHAT(t *testing.T) {
	cases := []struct {
		name     string
		monitor  EventMonitor
		wantIcon string
		wantTone string
		wantSays string
	}{
		{"running", EventMonitor{Name: "live"}, "", "", ""},
		{"owner paused", EventMonitor{Name: "m", Paused: true, StopReason: MonitorStopOwner}, "pause", "muted", "paused"},
		{"spent its fires", EventMonitor{Name: "m", Paused: true, StopReason: MonitorStopFinished}, "check", "muted", "fired the number of times"},
		{"condition met", EventMonitor{Name: "m", Paused: true, StopReason: MonitorStopMet}, "check", "muted", "what it was watching for happened"},
		{"went quiet", EventMonitor{Name: "m", Paused: true, StopReason: MonitorStopIdle}, "off", "muted", "stopped watching"},
		{"broken", EventMonitor{Name: "m", Paused: true, Broken: true, StopReason: MonitorStopBroken, BrokenReason: "no such host"}, "alert", "warn", "no such host"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := monitorRowState(c.monitor)
			if c.wantIcon == "" {
				if st != nil {
					t.Fatalf("a running monitor got a mark: %v", st)
				}
				return
			}
			if st == nil {
				t.Fatal("a stopped monitor got no mark")
			}
			if st["icon"] != c.wantIcon || st["tone"] != c.wantTone {
				t.Errorf("icon=%v tone=%v, want %s/%s", st["icon"], st["tone"], c.wantIcon, c.wantTone)
			}
			title, _ := st["title"].(string)
			if !strings.Contains(title, c.wantSays) {
				t.Errorf("the tooltip does not explain itself: %q", title)
			}
		})
	}

	// The one that must never be muted: an owner scanning a rail is looking
	// for the row that needs them.
	if st := monitorRowState(EventMonitor{Name: "m", Paused: true, Broken: true}); st["tone"] != "warn" {
		t.Errorf("a broken monitor reads as tone %v — it is the only one that needs the owner", st["tone"])
	}
}

// TestALegacyPausedMonitorStillReadsSensibly: records written before
// StopReason existed carry an empty one, and must not render as a blank or a
// wrong state.
func TestALegacyPausedMonitorStillReadsSensibly(t *testing.T) {
	if got := (EventMonitor{Paused: true}).StopCause(); got != MonitorStopOwner {
		t.Errorf("a legacy paused monitor reads as %q, want owner-paused — the only thing that could pause one back then", got)
	}
	if got := (EventMonitor{Paused: true, Broken: true}).StopCause(); got != MonitorStopBroken {
		t.Errorf("a legacy broken monitor reads as %q", got)
	}
	// Spent is derivable, so a legacy capped monitor reads as finished rather
	// than as something the owner did.
	spent := EventMonitor{Paused: true, MaxFires: 2, FireCount: 2}
	if got := spent.StopCause(); got != MonitorStopFinished {
		t.Errorf("a legacy spent monitor reads as %q, want finished", got)
	}
	// And a running one is not at rest at all.
	if got := (EventMonitor{}).StopCause(); got != "" {
		t.Errorf("a running monitor has a stop cause %q", got)
	}
}

// TestAChannelIsMarkedOnlyByWhatDeliversIntoIt. A monitor that wakes an agent
// in a thread has nothing to do with a channel that agent happens to be bound
// to; marking the channel for it would say something untrue about a
// conversation.
func TestAChannelIsMarkedOnlyByWhatDeliversIntoIt(t *testing.T) {
	ch := Channel{ID: "ch1", Address: "any;+;chat99", AgentID: "agent-1"}

	elsewhere := EventMonitor{Name: "wakes-the-agent", Paused: true, Broken: true, WakeAgent: "agent-1"}
	if st := channelRowState(ch, []EventMonitor{elsewhere}); st != nil {
		t.Errorf("a monitor that only wakes the bound agent marked the channel: %v", st)
	}

	bound := EventMonitor{Name: "feeds-the-channel", Paused: true, StopReason: MonitorStopFinished, WakeChannel: "ch1"}
	if st := channelRowState(ch, []EventMonitor{elsewhere, bound}); st == nil || st["icon"] != "check" {
		t.Errorf("a stopped monitor bound to the channel did not mark it: %v", st)
	}

	// A direct-delivery monitor posts into the conversation itself.
	direct := EventMonitor{Name: "posts-here", Paused: true, StopReason: MonitorStopIdle, DeliverChatID: "any;+;chat99"}
	if st := channelRowState(ch, []EventMonitor{direct}); st == nil || st["icon"] != "off" {
		t.Errorf("a direct-delivery monitor did not mark its own conversation: %v", st)
	}

	// Several feeders: the one worth acting on wins, not the newest or the
	// first — a channel with one broken watcher and three finished ones has a
	// problem, and the problem is what the row should say.
	broken := EventMonitor{Name: "broken", Paused: true, Broken: true, WakeChannel: "ch1", BrokenReason: "no such host"}
	st := channelRowState(ch, []EventMonitor{bound, direct, broken})
	if st == nil || st["tone"] != "warn" {
		t.Errorf("the urgent feeder lost to a finished one: %v", st)
	}

	// Nothing stopped, no mark: most rows, most of the time.
	running := EventMonitor{Name: "fine", WakeChannel: "ch1"}
	if st := channelRowState(ch, []EventMonitor{running}); st != nil {
		t.Errorf("a healthy channel was marked: %v", st)
	}
}

// TestAMetObjectiveDoesNotReadAsAPause. The runner used to stop a schedule
// that reached its goal by setting Paused and nothing else, so the one outcome
// an objective exists to produce rendered exactly like a schedule somebody
// paused by hand. The reason lived in the run ledger and the log — neither of
// which is where you look when scanning a list of schedules.
func TestAMetObjectiveDoesNotReadAsAPause(t *testing.T) {
	met := StandingAgent{Name: "blog", Paused: true, StopCause: StoppedByMet, StopNote: "the post is live and linked"}
	lbl := scheduleStopLabel(StandingStopCause(met), StandingStopNote(met))
	if !strings.Contains(lbl, "done") {
		t.Errorf("a met objective reads as %q", lbl)
	}
	if !strings.Contains(lbl, "the post is live") {
		t.Errorf("the checker's reason is not shown: %q", lbl)
	}
	if lbl == "paused" {
		t.Error("a met objective is still indistinguishable from a manual pause")
	}

	// A person's pause still reads as exactly that, and says nothing more.
	if got := scheduleStopLabel(StandingStopCause(StandingAgent{Paused: true, StopCause: StoppedByOwner}), ""); got != "paused" {
		t.Errorf("an owner pause reads as %q", got)
	}
	// A schedule written before the cause existed reads as an owner pause,
	// which is what a paused schedule used to mean.
	if got := StandingStopCause(StandingAgent{Paused: true}); got != StoppedByOwner {
		t.Errorf("a legacy paused schedule reads as %q", got)
	}
	// And a running one is not stopped at all.
	if got := scheduleStopLabel(StandingStopCause(StandingAgent{}), ""); got != "" {
		t.Errorf("a running schedule shows the state %q", got)
	}
}

// TestOnlyTheStopsThatNeedAPersonAreAmber is what makes the rail's attention
// count mean anything: it counts warn-toned marks, so every state that tones
// warn is a claim on someone's time.
func TestOnlyTheStopsThatNeedAPersonAreAmber(t *testing.T) {
	cases := []struct {
		cause    string
		wantIcon string
		wantTone string
	}{
		{StoppedByMet, "check", "muted"},
		{StoppedByOwner, "pause", "muted"},
		{ParkedByObjective, "alert", "warn"},
		{ParkedByDependency, "alert", "warn"},
	}
	for _, c := range cases {
		st := scheduleRowState("nightly", c.cause, "because")
		if st == nil {
			t.Fatalf("%s produced no mark", c.cause)
		}
		if st["icon"] != c.wantIcon || st["tone"] != c.wantTone {
			t.Errorf("%s → %v/%v, want %s/%s", c.cause, st["icon"], st["tone"], c.wantIcon, c.wantTone)
		}
		title, _ := st["title"].(string)
		if !strings.HasPrefix(title, "nightly - ") {
			t.Errorf("%s: the tooltip does not name the schedule: %q", c.cause, title)
		}
		// The glyph symbols belong in the glyph, not in the hover text.
		if strings.ContainsAny(title, "⚠✓") {
			t.Errorf("%s: the tooltip repeats the mark: %q", c.cause, title)
		}
	}
	// A running schedule gets no mark, so it cannot be counted as needing
	// anything.
	if st := scheduleRowState("nightly", "", ""); st != nil {
		t.Errorf("a running schedule was marked: %v", st)
	}
}

// The brief is read only by an agent wake. A monitor that only texts or
// posts directly wakes nobody, so the editor leaves the brief out; a bound
// channel, the channel default, and an unknown mode (which the waker's
// never-drop fallback turns into a wake) all still use it.
func TestOnlyAMonitorThatWakesAnAgentOffersABrief(t *testing.T) {
	for _, c := range []struct {
		m    EventMonitor
		want bool
	}{
		{EventMonitor{}, true},
		{EventMonitor{Notify: EventNotifyChannel}, true},
		{EventMonitor{Notify: EventNotifyText}, false},
		{EventMonitor{Notify: EventNotifyDirect}, false},
		{EventMonitor{Notify: "direct, text"}, false},
		{EventMonitor{Notify: "direct,channel"}, true},
		{EventMonitor{Notify: "pager"}, true},
		{EventMonitor{Notify: EventNotifyText, WakeChannel: "ch-1"}, true},
	} {
		if got := monitorWakesAgent(c.m); got != c.want {
			t.Errorf("notify=%q channel=%q: wakes an agent = %v, want %v", c.m.Notify, c.m.WakeChannel, got, c.want)
		}
	}
}

// The Scheduler's monitor editor switches a monitor to set times and back,
// refuses set times on a push-triggered one, and a change of times re-arms it.
func TestAMonitorCanRunAtSetTimes(t *testing.T) {
	m := EventMonitor{Kind: EventKindWatch, IntervalSeconds: 900}
	at := "08:00,18:30"
	if err := applyMonitorUpdate(&m, monitorUpdateBody{DailyAt: &at}); err != nil {
		t.Fatal(err)
	}
	if len(m.DailyAt) != 2 || monitorCadence(m) != "daily at 08:00, 18:30" {
		t.Errorf("set times: %v %q", m.DailyAt, monitorCadence(m))
	}
	before := m
	before.DailyAt = []int{8 * 60}
	if !monitorNeedsRearm(before, m) {
		t.Error("changing the times re-arms the monitor")
	}
	clear := ""
	if err := applyMonitorUpdate(&m, monitorUpdateBody{DailyAt: &clear, IntervalSeconds: 600}); err != nil {
		t.Fatal(err)
	}
	if m.DailyAt != nil || monitorCadence(m) != "every 600s" {
		t.Errorf("back to an interval: %v %q", m.DailyAt, monitorCadence(m))
	}
	hook := EventMonitor{Kind: EventKindWebhook}
	if err := applyMonitorUpdate(&hook, monitorUpdateBody{DailyAt: &at}); err == nil {
		t.Error("a push-triggered monitor has no schedule for set times")
	}
}

// The editor sets whether a monitor pauses after so many failed checks: a
// number turns it on, 0 turns it off, absent leaves it, and a push-triggered
// monitor, which runs no checks, refuses one.
func TestTheEditorSetsWhenFailingChecksPauseAMonitor(t *testing.T) {
	n := func(v int) *int { return &v }
	m := EventMonitor{Kind: EventKindWatch, IntervalSeconds: 60}
	if err := applyMonitorUpdate(&m, monitorUpdateBody{PauseAfterFailures: n(5)}); err != nil || m.PauseAfterFailures != 5 {
		t.Fatalf("set to 5: %v, now %d", err, m.PauseAfterFailures)
	}
	if err := applyMonitorUpdate(&m, monitorUpdateBody{IntervalSeconds: 120}); err != nil || m.PauseAfterFailures != 5 {
		t.Errorf("an edit without it changed it: %v, now %d", err, m.PauseAfterFailures)
	}
	if err := applyMonitorUpdate(&m, monitorUpdateBody{PauseAfterFailures: n(0)}); err != nil || m.PauseAfterFailures != 0 {
		t.Errorf("turned off: %v, now %d", err, m.PauseAfterFailures)
	}
	if err := applyMonitorUpdate(&m, monitorUpdateBody{PauseAfterFailures: n(-1)}); err == nil {
		t.Error("a negative count was taken")
	}
	hook := EventMonitor{Kind: EventKindWebhook}
	if err := applyMonitorUpdate(&hook, monitorUpdateBody{PauseAfterFailures: n(3)}); err == nil {
		t.Error("a push-triggered monitor took a failure limit")
	}
	label := scheduleFailingLabel(2, m.PauseAfterFailures, time.Date(2026, 11, 26, 19, 0, 0, 0, time.UTC), time.UTC)
	if !strings.Contains(label, "next try") || strings.Contains(label, "stops at") {
		t.Errorf("a backing-off monitor's row: %q", label)
	}
}

// An agent-judged monitor's card says how its last check went, in words that
// name themselves: the card shows values without labels, and a bare "NONE"
// read as the monitor being attached to nothing. Other kinds keep the value
// they saw.
func TestAMonitorCardSaysHowItsLastCheckWent(t *testing.T) {
	parkedTestSetup(t)
	SaveEventMonitor(RootDB, EventMonitor{Owner: "u", Name: "quiet", Kind: EventKindPoll, LastResult: "NONE"})
	SaveEventMonitor(RootDB, EventMonitor{Owner: "u", Name: "hit", Kind: EventKindPoll, LastResult: "YES - the deploy finished"})
	SaveEventMonitor(RootDB, EventMonitor{Owner: "u", Name: "odd", Kind: EventKindPoll, LastResult: "Possibly"})
	SaveEventMonitor(RootDB, EventMonitor{Owner: "u", Name: "price", Kind: EventKindHTTP, LastResult: "41.20"})
	seen := map[string]string{}
	for _, r := range consoleMonitorRows("u", "") {
		seen[r.Name] = r.Seen
	}
	for name, want := range map[string]string{
		"quiet": "Last check: False",
		"hit":   "Last check: True (the deploy finished)",
		"odd":   `Last check: Issue (answered neither "YES" nor "NONE": Possibly)`,
		"price": "41.20",
	} {
		if seen[name] != want {
			t.Errorf("%s: %q, want %q", name, seen[name], want)
		}
	}
}

// A monitor made in the New task dialog goes through the agent's own create
// tool, so it is checked and armed the same way, and then takes the dialog's
// sections the tool does not: Until, and pausing after failed checks. A name
// already used, or an agent that is not the caller's, is refused.
func TestTheNewTaskDialogMakesAMonitorThroughTheCreateTool(t *testing.T) {
	df := newDispatchFixture(t)
	PreInitScheduler()
	call := func(body monitorCreateBody) (any, error) {
		r := httptest.NewRequest("POST", "/api/console/monitors/create", nil)
		return df.app.handleConsoleMonitorCreate(&jsonapi.Call{W: httptest.NewRecorder(), R: r, User: "u", UDB: df.udb}, body)
	}
	three := 3
	_, err := call(monitorCreateBody{AgentID: df.agent.ID, Name: "deploy-done", Kind: EventKindPoll,
		Check: "has the deploy finished?", IntervalSeconds: 600, WakeBrief: "say it finished",
		Until: &untilBody{MaxRuns: 2}, PauseAfterFailures: &three})
	if err != nil {
		t.Fatal(err)
	}
	m, ok := GetEventMonitor(RootDB, "u", "deploy-done")
	if !ok {
		t.Fatal("no monitor was made")
	}
	if m.Kind != EventKindPoll || m.CheckAgent != df.agent.ID || m.WakeAgent != df.agent.ID || m.IntervalSeconds != 600 || m.WakeBrief != "say it finished" {
		t.Errorf("made %+v", m)
	}
	if m.MaxFires != 2 || m.PauseAfterFailures != 3 {
		t.Errorf("the dialog's sections were not applied: fires %d, pause after %d", m.MaxFires, m.PauseAfterFailures)
	}
	if _, err := call(monitorCreateBody{AgentID: df.agent.ID, Name: "deploy-done", Kind: EventKindPoll, Check: "again?"}); err == nil {
		t.Error("a second monitor took a name already used")
	}
	if _, err := call(monitorCreateBody{AgentID: "not-theirs", Name: "other", Kind: EventKindWebhook}); err == nil {
		t.Error("a monitor was made for an agent that is not the caller's")
	}
	out, err := call(monitorCreateBody{AgentID: df.agent.ID, Name: "hook", Kind: EventKindWebhook})
	if err != nil {
		t.Fatal(err)
	}
	if msg, _ := out.(map[string]any)["message"].(string); !strings.Contains(msg, "/orchestrate/api/operator/event/") {
		t.Errorf("a webhook's reply does not carry its address: %v", out)
	}
}

// A URL monitor made or edited from the console is marked to poll this
// network only when the request proved its administrator owner: made from an
// unlisted address it is not, and an unlisted edit that moves the URL drops a
// mark a proved one gave (0.9.1350).
func TestAConsoleMonitorIsMarkedForThisNetworkOnlyWhenProved(t *testing.T) {
	df := newDispatchFixture(t)
	PreInitScheduler()
	AuthDB().Set(AuthTable, "user:u", AuthUser{Username: "u", Admin: true})
	create := func(name string, listed bool) EventMonitor {
		t.Helper()
		_, err := df.app.handleConsoleMonitorCreate(&jsonapi.Call{W: httptest.NewRecorder(), R: provedRequest(t, "u", listed), User: "u", UDB: df.udb},
			monitorCreateBody{AgentID: df.agent.ID, Name: name, Kind: EventKindHTTP, URL: "https://status.invalid/health", CompareOp: "==", Threshold: "down", IntervalSeconds: 600})
		if err != nil {
			t.Fatal(err)
		}
		m, _ := GetEventMonitor(RootDB, "u", name)
		return m
	}
	if create("far", false).InternalReach {
		t.Error("a monitor made from an unlisted address was marked for this network")
	}
	if !create("near", true).InternalReach {
		t.Fatal("a monitor made from a listed address was not marked for this network")
	}
	edit := func(name, url string, listed bool) EventMonitor {
		t.Helper()
		r := provedRequest(t, "u", listed)
		r.URL.RawQuery = "id=" + name
		if _, err := df.app.handleConsoleMonitorUpdate(&jsonapi.Call{W: httptest.NewRecorder(), R: r, User: "u", UDB: df.udb}, monitorUpdateBody{URL: &url}); err != nil {
			t.Fatal(err)
		}
		m, _ := GetEventMonitor(RootDB, "u", name)
		return m
	}
	if !edit("far", "https://status.invalid/other", true).InternalReach {
		t.Error("a proved edit did not mark the monitor")
	}
	if edit("near", "https://other.invalid/health", false).InternalReach {
		t.Error("an unlisted edit that moved the URL kept the mark")
	}
}
