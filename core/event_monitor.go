// Event monitors: standing triggers that WAKE the Operator when something
// happens, as opposed to standing agents (which RUN on a wall-clock schedule).
// Two kinds:
//
//   - "webhook": mints a tokenized URL an external system POSTs to. Each POST
//     wakes the Operator with the posted summary. This is the TeamSpeak model —
//     an outside watcher notices an event and pokes gohort.
//   - "poll": runs a checker agent on an interval; when the checker's answer
//     begins with the match string, the Operator is woken with that answer. This
//     is "watch X and tell me when Y" with no external integration needed.
//
// Split mirrors standing_agent.go: the STORE + SCHEDULE + LEDGER glue live here
// in core (domain-agnostic); the agent-aware halves — actually waking the
// Operator and running a checker agent — are supplied by orchestrate via
// RegisterEventWaker / RegisterEventPoller. core can't import AgentRecord, so
// it calls the registered closures and only owns the lifecycle around them.

package core

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/cmcoffee/gohort/core/notes"
	"github.com/cmcoffee/gohort/core/timing"

	"github.com/cmcoffee/gohort/core/textutil"
)

// EventPollKind is the scheduler task kind for interval poll monitors. Exported
// so a task-describer (admin scheduler view / scheduler logs) can key on it
// without duplicating the literal.
const EventPollKind = "event.poll"

const (
	eventMonitorsTable = "event_monitors" // <owner>:<name> -> EventMonitor
	eventPollKind      = EventPollKind

	// The monitor kinds, cheapest-first:
	//   webhook   = external POST wakes it (push, no polling).
	//   http_poll = fetch a URL, extract a value, compare to a threshold. No
	//               LLM — deterministic; best for numeric/value conditions.
	//   watch     = invoke a captured TOOL each interval, hash its output, and
	//               wake ONLY when the hash changes. No LLM until something
	//               changes; the cheap "tell me when X changes" path.
	//   poll      = run an LLM checker agent every interval. Most expensive;
	//               reserve for FUZZY conditions a value/hash can't capture.
	EventKindWebhook = "webhook"
	EventKindPoll    = "poll"
	EventKindHTTP    = "http_poll"
	EventKindWatch   = "watch"
	// timer = the clock is the trigger. Nothing is fetched or checked: it
	// fires at FireAt, once, and stops. "Remind me at 3pm" is this kind, and
	// it was the kind that did not exist: an agent asked for a 1:10pm alert
	// polled a public time API every 20s and compared an ISO datetime string
	// as a number, which failed on every check and parked the monitor before
	// 1:10 arrived.
	EventKindTimer = "timer"

	// Notify modes — where a fire is delivered.
	//   channel (default): wake the channel agent in its home thread (an LLM
	//                      turn reacts there).
	//   direct:            post the change verbatim into the channel home
	//                      thread, NO LLM — it just shows up in the thread (and
	//                      lights the unread dot). Cheapest in-app delivery.
	//   text:              deliver the event straight to the owner's phone via
	//                      the phantom bridge, no LLM.
	EventNotifyChannel = "channel"
	// direct: post the change verbatim, no LLM, WHERE the watcher was created —
	// into its phantom conversation (DeliverChatID, e.g. a group) when set, else
	// the Agency channel thread. Origin-aware, not hardcoded to one surface.
	EventNotifyDirect = "direct"
	EventNotifyText   = "text"
	// bulletin: post the change to a bulletin board (EventMonitor.Bulletin),
	// no LLM: every agent following the board sees it on its next turn.
	// Unexported to keep core's export count down; orchestrate, which posts,
	// matches the same word.
	eventNotifyBulletin = "bulletin"

	// minPollInterval floors the poll cadence so a misconfigured monitor can't
	// hammer the checker agent.
	minPollInterval = 30
)

// EventMonitor is one standing trigger. Name is unique per owner.
type EventMonitor struct {
	Name        string `json:"name"`
	Owner       string `json:"owner"`
	Kind        string `json:"kind"`                   // EventKindWebhook | EventKindPoll
	WakeBrief   string `json:"wake_brief"`             // guidance handed to the woken agent on each wake
	WakeAgent   string `json:"wake_agent,omitempty"`   // channel agent woken when this fires; empty = deployment default channel agent
	WakeSession string `json:"wake_session,omitempty"` // session the monitor was created in; the wake lands here. Empty = the agent's channel home thread
	Notify      string `json:"notify,omitempty"`       // delivery: EventNotifyChannel (default) wakes the agent in-thread; EventNotifyText texts the owner (no LLM)
	Token       string `json:"token,omitempty"`        // webhook secret (URL path segment)

	// DeliverChatID is the phantom conversation a notify=direct alert posts into
	// (the chat the watcher was created in — e.g. a group). Empty for a monitor
	// created in the Agency console, where direct posts to the channel thread.
	DeliverChatID string `json:"deliver_chat_id,omitempty"`

	// Bulletin is the board a notify=bulletin fire posts to: one short post
	// every following agent sees on its turns, with no model in the loop.
	Bulletin string `json:"bulletin,omitempty"`

	// WakeChannel is the CHANNEL a bridge/monitor delivers into (Stage B of the
	// unified-bridge model: a source → a channel). When set, the fire runs the
	// channel's BOUND agent on the channel's thread with the change as an inbound
	// — so the alert lands in that conversation and, if the channel has a live
	// transport (iMessage/etc), the agent's reaction flows back out it. Takes
	// precedence over the default cortex-thread wake. Empty = wake the agent's
	// own home thread as before.
	WakeChannel string `json:"wake_channel,omitempty"`

	// Surface controlled WHERE this monitor's fire landed for the agent: its trace
	// card, rail badge, and (for a channel wake) its LLM turn all followed it:
	// the home session, the agent's cortex, or nowhere. No longer read: every
	// fire reports into the wake agent's cortex. Kept so records and bundles
	// made before still decode.
	Surface string `json:"surface,omitempty"`

	// poll kind
	CheckAgent      string `json:"check_agent,omitempty"`    // agent run each interval to check the condition
	Check           string `json:"check,omitempty"`          // the brief/question given to the checker
	MatchContains   string `json:"match_contains,omitempty"` // fire when the answer begins with this (default "YES")
	IntervalSeconds int    `json:"interval_seconds,omitempty"`
	// DailyAt checks at set times of day instead of on the interval: minutes
	// since midnight in the owner's zone, ascending. A watch feeding a morning
	// bulletin looks at 08:00, not every N seconds from whenever it was made.
	DailyAt []int `json:"daily_at,omitempty"`

	// OnlyDays / OnlyWindow restrict checks to set time periods: the days in
	// the mask (zero = every day) and, with OnlyWindow, OnlyFrom to OnlyTo
	// minutes after local midnight. A check that would fall outside waits for
	// the next opening. Neither set is continuous, which is the default: the
	// cadence itself stays "every N", and this only says when it applies.
	OnlyDays   uint8 `json:"only_days,omitempty"`
	OnlyWindow bool  `json:"only_window,omitempty"`
	OnlyFrom   int   `json:"only_from,omitempty"`
	OnlyTo     int   `json:"only_to,omitempty"`

	// StopAt ends it on a date: the first check on or after it stops the
	// monitor instead of running. Zero is no end date.
	StopAt time.Time `json:"stop_at,omitzero"`

	// timer kind: the one moment it fires. A timer is created OneShot, so
	// fireWake removes it once it has gone off: a fired timer has nothing to
	// resume, and the run ledger row says it went off. One edited out of that
	// is stopped by executeTimer instead.
	FireAt time.Time `json:"fire_at,omitempty"`

	// http_poll kind
	URL       string `json:"url,omitempty"`        // endpoint fetched each interval
	JSONPath  string `json:"json_path,omitempty"`  // dotted path into the JSON response (arrays by index), e.g. "result.0.price"
	Regex     string `json:"regex,omitempty"`      // alternative extraction: first capture group (or whole match)
	CompareOp string `json:"compare_op,omitempty"` // < > <= >= == != contains
	Threshold string `json:"threshold,omitempty"`  // value compared against the extracted one
	// InternalReach lets the poll reach internal addresses. SaveEventMonitor
	// works it out (GrantsInternalReach in sharing.go), never the caller: granted by a save
	// that proved its administrator owner, kept while the URL's origin
	// stays. Not in JSON, so no import or body sets it.
	InternalReach bool `json:"-"`
	// provedSave is this save having proved an administrator (WithProvedSave).
	// Unexported: never stored.
	provedSave bool

	// watch kind — capture a tool call, hash its output, wake on change.
	ToolName string         `json:"tool_name,omitempty"` // tool invoked each interval; its output is hashed
	ToolArgs map[string]any `json:"tool_args,omitempty"` // args passed to the tool every invocation
	// SourceKind labels HOW a bridge's watched info is generated, so the UI and
	// list/get can show it and future logic can branch without parsing ToolName:
	//   "url"      — a raw call through a credential (ToolName = bridge_cred_<cred>,
	//                ToolArgs = {url, method, body}). The legacy default; empty
	//                also reads as "url" for back-compat.
	//   "tool"     — a named, testable api/toolbox tool (ToolName = that tool).
	//   "pipeline" — a declarative pipeline (ToolName = run_<pipeline>).
	// A tool/pipeline source is a first-class, verifiable artifact; the raw-url
	// source is verified at create time by a hard probe (see bridgeCreate).
	SourceKind string `json:"source_kind,omitempty"`
	LastHash   string `json:"last_hash,omitempty"` // sha256 of the last output (the change baseline)
	LastBody   string `json:"last_body,omitempty"` // prior output (capped) — diffed against the new output to show WHAT changed
	// FormatScript (watch kind, optional) is sandboxed python that shapes the
	// alert. It receives {"prior":...,"current":...} JSON on stdin (both STRINGS —
	// the raw tool output, not parsed) and prints the notification text to stdout.
	// Empty stdout FAILS OPEN to the built-in diff (so a broken script can't
	// silently eat a change); print the sentinel "SKIP" (or {"skip":true}) to
	// intentionally drop a change. No network, no LLM. Empty field = built-in diff.
	FormatScript string `json:"format_script,omitempty"`

	// MatchNew (watch kind, optional) scopes the fire: when set, a change only
	// wakes if the NEWLY-added output contains this substring (case-insensitive);
	// otherwise the baseline advances silently. For an await on a chat this is the
	// sender's name, so a busy group only wakes on THAT person's reply, not on
	// every message (including the agent's own outbound). Empty = fire on any
	// change. Generic: any watched tool whose output labels the thing you care
	// about can be scoped this way.
	MatchNew string `json:"match_new,omitempty"`

	// OneShot monitors fire exactly ONCE and then remove themselves (see
	// fireWake). This is the substrate for "await a deferred result": the caller
	// asked to be woken WHEN a result arrives (a reply, a call outcome, a job
	// finishing), not on every subsequent change, so after the first wake the
	// monitor is done. Standing monitors leave this false and keep watching.
	OneShot bool `json:"one_shot,omitempty"`

	// MaxFires bounds how many times this monitor may fire before it stops
	// itself. 0 = unbounded, which is what every monitor was until now: the
	// only stopping condition the record could express was OneShot, and only
	// await_result ever set it. So "watch this, but only tell me twice" had
	// nowhere to go — the monitor was created, reported as set up, and then
	// polled forever. A cap that cannot be written down is a cap the owner
	// has to enforce by hand, and they only find out it was never there when
	// the alerts keep coming.
	//
	// Reaching it PAUSES the monitor rather than deleting it (see
	// stopFiredOutMonitor): the record stays visible, says what it did, and
	// resumes with one click. OneShot keeps its own delete-on-fire path — an
	// await is transient and nobody wants its corpse in the list.
	MaxFires int `json:"max_fires,omitempty"`
	// FireCount is every fire this monitor has ever delivered. It only climbs.
	FireCount int `json:"fire_count,omitempty"`
	// FiresBase is where the CURRENT allowance began, so resuming a monitor
	// that stopped at its cap gives it a fresh one instead of stopping again on
	// its very next fire. Same shape as a recurring objective's AttemptsBase,
	// and for the same reason: the lifetime count is worth keeping, the
	// allowance is worth restarting.
	FiresBase int `json:"fires_base,omitempty"`

	// Until is a goal in the owner's own words, judged after each fire from
	// what the fire OBSERVED. A monitor's own condition says when to alert;
	// this says when to stop — "keep telling me about this PR, and stop when
	// it's merged". Empty for an ordinary monitor, which alerts until somebody
	// stops it. Judged by the app (core owns the record, not the policy),
	// which pauses the monitor through StopEventMonitor when the goal is met.
	Until string `json:"until,omitempty"`
	// Attempts is what each judged fire came to, newest last. Same record as
	// the other two scheduling surfaces keep, so a goal reads the same way
	// wherever it was set.
	Attempts []ObjectiveAttempt `json:"attempts,omitempty"`

	// Pacing (docs/design/objective-pacing.md): the agent this monitor woke may say
	// when the next CHECK should happen — "still in review, don't look again
	// until tomorrow". Consumed by ScheduleEventMonitor, which is where the
	// next poll is armed, the same way a standing agent's is.
	//
	// It moves one check. The cadence is untouched, and so is everything that
	// bounds the monitor: a paced check still counts a fire when it delivers,
	// so MaxFires is not something an agent can defer its way past.
	NextAttemptAt  time.Time `json:"next_attempt_at,omitempty"`
	NextAttemptWhy string    `json:"next_attempt_why,omitempty"`

	Paused bool `json:"paused"`
	// StopReason says WHY this monitor is at rest, which Paused alone cannot.
	// Four things stop a monitor and only two of them are anybody's problem:
	// a person paused it, it finished, it went quiet long enough to stop
	// watching, or it broke. Read off a bare bool they are one state, so a row
	// can only say "paused" and leave the reader to find out which — the same
	// silence that let a monitor with a dead endpoint look healthy for hours.
	// One of the MonitorStop* causes; empty while the monitor is running, and
	// cleared on resume. StopCause() reads it, with a fallback for
	// records written before this field existed.
	StopReason string `json:"stop_reason,omitempty"`
	// Broken marks a monitor whose dependency is gone — its wake agent deleted,
	// or (re-checked at fire time) a credential/tool/connector it needs removed.
	// A broken monitor is auto-paused and unscheduled but KEPT, not silently
	// deleted, so the owner can relink it to a live target or remove it
	// deliberately. Distinct from a user Pause; BrokenReason records why.
	Broken       bool   `json:"broken,omitempty"`
	BrokenReason string `json:"broken_reason,omitempty"`
	// ConsecutiveFailures counts back-to-back FAILED polls (a tool error or a
	// failure-shaped result — traceback / non-zero exit / timeout). A failed poll
	// is never delivered (so a direct-channel monitor can't spam a traceback into
	// a human chat) and doesn't advance the baseline; the streak resets on any
	// success or resume. While it runs, the checks back off (notePollFailure).
	ConsecutiveFailures int `json:"consecutive_failures,omitempty"`
	// PauseAfterFailures is the owner's choice to pause the monitor after this
	// many failed checks in a row. 0, the default, never pauses for failing
	// checks: it keeps checking, further apart, and is back at its own pace
	// at the first check that works. A removed dependency still pauses it,
	// whatever this says (MarkEventMonitorBroken).
	PauseAfterFailures int       `json:"pause_after_failures,omitempty"`
	Created            time.Time `json:"created"`
	NextCheck          time.Time `json:"next_check,omitempty"`
	LastFired          time.Time `json:"last_fired,omitempty"`
	LastChecked        time.Time `json:"last_checked,omitempty"` // last time the poll ran (every interval) — proves liveness even with no change
	LastResult         string    `json:"last_result,omitempty"`  // last answer/value seen (poll debounce / http display)
	// RecentChecks is what the last few checks found and did, newest last:
	// fired, no match (with the value seen), held because the condition is
	// still true from a fire, re-armed, unchanged, a change a filter or the
	// format script skipped, a failure. A monitor that never fires otherwise
	// looks exactly like one that is broken; this says which, and shows the
	// checks that WOULD have fired and why they did not.
	RecentChecks []monitorCheck `json:"recent_checks,omitempty"`
	// StuckMatches counts checks that found the condition STILL true while the
	// monitor was already tripped. Both polled kinds are edge-triggered: they
	// fire on the crossing and re-arm only when a check finds the condition
	// false again. So a condition that can never go false fires exactly once
	// and then goes silent forever, while the schedule keeps running — and for
	// the poll kind, keeps paying for an LLM checker every interval. Nothing
	// said so. Live, a checker written to end every answer with the match word
	// produced one wake, an unreachable second attempt and an unreachable
	// stop_after, all of which looked from outside like a monitor quietly
	// working. Reset by the fire and by the re-arm; see noteStuckMonitor.
	StuckMatches int    `json:"stuck_matches,omitempty"`
	LastBreached bool   `json:"last_breached,omitempty"` // http_poll edge-trigger: was the condition met last check
	LastMatched  bool   `json:"last_matched,omitempty"`  // poll edge-trigger: did the checker answer match last check
	SchedulerID  string `json:"scheduler_id,omitempty"`
}

// WakeFunc wakes the Operator with an event. Provided by orchestrate; it injects
// the event into the Operator's ongoing thread and runs a turn so it reacts.
// It reports whether the event was DELIVERED anywhere, and when it was not, one
// sentence saying why. Before that, fireWake recorded RunOK unconditionally as
// soon as the waker returned — so a wake that dropped (the monitor deleted
// mid-flight, no wake agent, every notify destination refusing) filed a run
// saying "Woke the Operator". A ledger row that reports a delivery which did
// not happen is worse than no row: the silence at least prompts a question.
type WakeFunc func(ctx context.Context, owner, monitorName, eventSummary string) (delivered bool, detail string)

// PollCheckFunc runs a checker agent against a brief and returns its answer.
// Provided by orchestrate.
type PollCheckFunc func(ctx context.Context, owner, agentID, check string) (string, error)

var (
	eventWaker   WakeFunc
	eventPoller  PollCheckFunc
	eventMu      sync.RWMutex
	eventStarted bool
)

// EventMonitorFiresPerMinute is how often one monitor may be woken from
// outside (its token URL, a webhook feeding it), together: generous for an
// integration reporting real events, tight against anything systematic.
const EventMonitorFiresPerMinute = 12

// EventMonitorFires is the one budget every outside door into a monitor
// spends, keyed by owner + ":" + name: the monitor carries it, so two doors
// into it do not double what one leaked secret could spend.
var EventMonitorFires = NewRateLimiter(EventMonitorFiresPerMinute, time.Minute)

// RegisterEventWaker installs the Operator-wake closure. Call once at startup.
func RegisterEventWaker(fn WakeFunc) {
	eventMu.Lock()
	eventWaker = fn
	eventMu.Unlock()
}

// RegisterEventPoller installs the checker-agent closure. Call once at startup.
func RegisterEventPoller(fn PollCheckFunc) {
	eventMu.Lock()
	eventPoller = fn
	eventMu.Unlock()
}

// --- duplicate detection (soft warning at creation) --------------------------

// monitorSignature returns a (source, delivery) pair identifying WHAT a monitor
// watches and WHERE its alert lands. Two monitors with the same pair fire on the
// same event and deliver to the same place, so a second one just doubles the
// notification (the cross-agent case: two agents each watching the same feed
// into the same chat). Deliberately keyed on the WATCHED thing + the RESOLVED
// destination, NOT the agent — for notify=direct/text the agent is irrelevant to
// where the message goes. Webhook monitors have no pollable source (an external
// POST drives them), so they never match. ok=false means "not comparable".
func monitorSignature(m EventMonitor) (source, delivery string, ok bool) {
	switch m.Kind {
	case EventKindWatch:
		args, _ := json.Marshal(m.ToolArgs) // encoding/json sorts map keys → stable
		source = "watch:" + m.ToolName + ":" + string(args)
	case EventKindHTTP:
		source = "http:" + m.URL + "|" + m.JSONPath + "|" + m.Regex + "|" + m.CompareOp + "|" + m.Threshold
	case EventKindPoll:
		source = "poll:" + m.CheckAgent + ":" + strings.TrimSpace(m.Check)
	case EventKindTimer:
		source = "timer:" + m.FireAt.UTC().Format(time.RFC3339) + ":" + strings.TrimSpace(m.WakeBrief)
	default: // webhook / unknown — no comparable polling source
		return "", "", false
	}
	switch m.Notify {
	case EventNotifyText:
		delivery = "text" // the owner's phone — same target regardless of agent
	case EventNotifyDirect:
		delivery = "direct:" + m.DeliverChatID
	case eventNotifyBulletin:
		delivery = "bulletin:" + m.Bulletin
	default: // channel (and the empty default): wakes an agent in a thread
		delivery = "channel:" + m.WakeAgent + ":" + m.WakeSession
	}
	return source, delivery, true
}

// FindDuplicateMonitors returns the names of the owner's EXISTING monitors that
// watch the same source AND deliver to the same place as candidate m (m itself
// excluded by name). Empty when none. This powers a soft WARNING at creation —
// never a block: a monitor watching the same source with a different intent is
// legitimate, so the caller informs and proceeds.
func FindDuplicateMonitors(db Database, m EventMonitor) []string {
	src, del, ok := monitorSignature(m)
	if !ok || db == nil {
		return nil
	}
	var dups []string
	for _, k := range db.Keys(eventMonitorsTable) {
		var e EventMonitor
		if !getEventMonitorRecord(db, k, &e) {
			continue
		}
		if e.Owner != m.Owner || e.Name == m.Name {
			continue
		}
		if esrc, edel, eok := monitorSignature(e); eok && esrc == src && edel == del {
			dups = append(dups, e.Name)
		}
	}
	sort.Strings(dups)
	return dups
}

// --- store -------------------------------------------------------------------

func eventKey(owner, name string) string { return owner + ":" + name }

// NewEventToken mints a webhook secret (the only thing guarding the public
// /api/operator/event/<token> endpoint, so it must be unguessable).
func NewEventToken() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// eventTokensTable keeps each webhook monitor's token, encrypted, apart from
// its record. The token is the only thing guarding the public event endpoint,
// and in the record, written plainly, a copy of the database file held every
// one in clear. Apart, a padlock reset drops only the token (the monitor stays,
// its webhook needing a new one) where an encrypted record would take the
// whole monitor with it.
const eventTokensTable = "event_monitor_tokens"

// getEventMonitorRecord reads the monitor stored at key with its token. A
// record from before the tokens were kept apart still carries its own: it is
// moved to its encrypted entry here, the first time it is read.
func getEventMonitorRecord(db Database, key string, m *EventMonitor) bool {
	if !db.Get(eventMonitorsTable, key, m) {
		return false
	}
	if m.Token != "" {
		rec := *m
		rec.Token = ""
		db.CryptSet(eventTokensTable, key, m.Token)
		db.Set(eventMonitorsTable, key, rec)
		return true
	}
	var tok string
	if db.Get(eventTokensTable, key, &tok) {
		m.Token = tok
	}
	return true
}

// SaveEventMonitor upserts a monitor definition. Its token goes to its own
// encrypted entry (eventTokensTable), and a monitor saved with none has none.
func SaveEventMonitor(db Database, m EventMonitor) {
	if db == nil || m.Owner == "" || m.Name == "" {
		return
	}
	if f := ScheduleAgentFor; f != nil && m.WakeAgent != "" {
		m.WakeAgent, m.WakeBrief = f(m.Owner, m.WakeAgent, m.WakeBrief)
	}
	key := eventKey(m.Owner, m.Name)
	m.InternalReach = monitorReachOnSave(db, key, m)
	tok := m.Token
	m.Token = ""
	db.Set(eventMonitorsTable, key, m)
	if tok != "" {
		db.CryptSet(eventTokensTable, key, tok)
	} else {
		db.Unset(eventTokensTable, key)
	}
}

// WithProvedSave marks m's save as one that proved an administrator (a
// request from an address on admin_allowed_ips, or a turn that carried that
// proof), which grants its owner's poll internal reach.
func (m EventMonitor) WithProvedSave(proved bool) EventMonitor {
	m.provedSave = proved
	return m
}

// monitorReachOnSave is the internal-reach mark a save stores: granted by a
// proved administrator's save, kept from the stored record while the URL's
// origin stays, otherwise off.
func monitorReachOnSave(db Database, key string, m EventMonitor) bool {
	if GrantsInternalReach(m.Owner, m.provedSave) {
		return true
	}
	var prev EventMonitor
	if db.Get(eventMonitorsTable, key, &prev) {
		return KeepsInternalReach(prev.InternalReach, prev.URL, m.URL)
	}
	return false
}

// GetEventMonitor fetches one definition, owner-scoped.
func GetEventMonitor(db Database, owner, name string) (EventMonitor, bool) {
	if db == nil || owner == "" || name == "" {
		return EventMonitor{}, false
	}
	var m EventMonitor
	if !getEventMonitorRecord(db, eventKey(owner, name), &m) {
		return EventMonitor{}, false
	}
	return m, true
}

// ListEventMonitors returns the owner's monitors.
func ListEventMonitors(db Database, owner string) []EventMonitor {
	if db == nil || owner == "" {
		return nil
	}
	prefix := owner + ":"
	var out []EventMonitor
	for _, k := range db.Keys(eventMonitorsTable) {
		if len(k) < len(prefix) || k[:len(prefix)] != prefix {
			continue
		}
		var m EventMonitor
		if getEventMonitorRecord(db, k, &m) {
			out = append(out, m)
		}
	}
	return out
}

// ListAllEventMonitors returns every owner's monitors — the admin
// management surface's view (enable/disable any user's bridge or
// watcher). Per-user surfaces use ListEventMonitors.
func ListAllEventMonitors(db Database) []EventMonitor {
	if db == nil {
		return nil
	}
	var out []EventMonitor
	for _, k := range db.Keys(eventMonitorsTable) {
		var m EventMonitor
		if getEventMonitorRecord(db, k, &m) {
			out = append(out, m)
		}
	}
	return out
}

// FindEventMonitorByToken resolves a webhook monitor from its token across all
// owners (the public endpoint has no session to scope by). The token is a long
// random secret, so a scan match is the authorization.
func FindEventMonitorByToken(db Database, token string) (EventMonitor, bool) {
	if db == nil || strings.TrimSpace(token) == "" {
		return EventMonitor{}, false
	}
	// Constant-time, every record checked. This token is the ONLY thing
	// guarding /api/operator/event/<token>, which wakes an agent, so the
	// comparison gets the same treatment core/peer_key.go gives a peer key
	// rather than the == it had.
	var found EventMonitor
	ok := false
	for _, k := range db.Keys(eventMonitorsTable) {
		var m EventMonitor
		if !getEventMonitorRecord(db, k, &m) || m.Token == "" {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(m.Token), []byte(token)) == 1 {
			found, ok = m, true
		}
	}
	// A monitor whose owner's account is gone answers for nobody, like a key
	// of theirs would (revokeUserEventMonitors clears the token on deletion;
	// this holds for one deleted before that did).
	if ok && !peerKeyOwnerExists(found.Owner) {
		return EventMonitor{}, false
	}
	return found, ok
}

// DeleteEventMonitor removes a definition and cancels its poll task.
func DeleteEventMonitor(db Database, owner, name string) {
	if db == nil {
		return
	}
	if m, ok := GetEventMonitor(db, owner, name); ok && m.SchedulerID != "" {
		UnscheduleTask(m.SchedulerID)
	}
	db.Unset(eventMonitorsTable, eventKey(owner, name))
	db.Unset(eventTokensTable, eventKey(owner, name))
	// The task's notes go with the task. They describe work that no longer
	// exists, and a notes row nobody can reach from a record is exactly the
	// orphan the memory audit was built to hunt. Parking is different and does
	// NOT come through here: a parked schedule is kept, and what it had worked
	// out is most of what makes resuming different from starting over.
	SaveOperatingNotes(db, notes.TaskNamespace(notes.TaskSurfaceMonitor, owner, name), "")
}

// MarkEventMonitorBroken flags a monitor as no longer usable (a dependency was
// removed), pauses it, and cancels its live poll — but KEEPS the record so the
// owner can relink or delete it deliberately instead of losing it silently.
// Idempotent; returns false if the monitor is missing.
func MarkEventMonitorBroken(db Database, owner, name, reason string) bool {
	return parkEventMonitor(db, owner, name, MonitorStopBroken, reason)
}

// MarkEventMonitorFailing parks a monitor whose CHECKS keep failing while
// everything it depends on is still there. Same stop, different repair: the
// endpoint or the tool is what needs fixing, and no relink would touch it.
func MarkEventMonitorFailing(db Database, owner, name, reason string) bool {
	return parkEventMonitor(db, owner, name, MonitorStopFailing, reason)
}

func parkEventMonitor(db Database, owner, name, cause, reason string) bool {
	m, ok := GetEventMonitor(db, owner, name)
	if !ok {
		return false
	}
	if m.SchedulerID != "" {
		UnscheduleTask(m.SchedulerID)
		m.SchedulerID = ""
	}
	m.Broken = true
	m.BrokenReason = reason
	m.Paused = true // stops firing against the missing dependency
	m.StopReason = cause
	m.NextCheck = time.Time{}
	SaveEventMonitor(db, m)
	return true
}

func init() {
	RegisterTunable(TunableSpec{
		Key:      "tune_watch_idle_days",
		Category: "Scheduling",
		Label:    "Watch monitor idle-pause (days)",
		Help: "Pause a watch monitor that has gone this many days with no change to report. " +
			"Nothing is broken when this fires (the watched source stopped moving), so the monitor is PAUSED and kept, not deleted, and one click resumes it. " +
			"The clock runs from the last real change, or from creation for a watch that has never seen one. 0 disables the guard.",
		Kind:    KindInt,
		Default: 30,
		Min:     0,
		Max:     365,
	})
}

// watchIdleDays is how long a watch may report no change before it stops
// polling. 0 disables the guard. Registered here rather than by an app: the
// behavior is this package's, and a knob whose default arrives only when some
// other package happens to be linked is a guard that silently isn't running.
func watchIdleDays() int { return TuneInt("tune_watch_idle_days") }

// idleWatchDue reports whether a watch has gone quiet long enough to stop.
// The clock runs from the last real change, or from creation for a watch that
// has never seen one — a monitor pointed at something that never moves is the
// case this exists for.
func idleWatchDue(m EventMonitor, now time.Time, days int) bool {
	if days <= 0 || m.Kind != EventKindWatch || m.Paused || m.Broken {
		return false
	}
	since := m.LastFired
	if since.IsZero() {
		since = m.Created
	}
	if since.IsZero() {
		return false // no clock to judge by; leave it alone
	}
	return now.Sub(since) >= time.Duration(days)*24*time.Hour
}

// pauseIdleWatch stops a watch that has had nothing to say, and says so where
// the owner will look. Paused, not deleted: the thread it watches may come
// back to life, and Resume is one click. A ledger row makes the stop visible
// in Activity rather than leaving a monitor that silently isn't watching.
func pauseIdleWatch(db Database, m EventMonitor, days int) {
	cur, ok := GetEventMonitor(db, m.Owner, m.Name)
	if !ok || cur.Paused {
		return
	}
	if cur.SchedulerID != "" {
		UnscheduleTask(cur.SchedulerID)
		cur.SchedulerID = ""
	}
	cur.Paused = true
	cur.StopReason = MonitorStopIdle
	cur.NextCheck = time.Time{}
	SaveEventMonitor(db, cur)
	reason := fmt.Sprintf(
		"Paused: %d days with no change to report. Nothing is broken: the watched source simply stopped moving, so it is no longer being polled. Resume it if you still want it watched, or delete it.", days)
	Log("[event] watch %s/%s paused: no change in %d days", m.Owner, m.Name, days)
	RecordRun(db, RunRecord{
		Owner: m.Owner, Agent: m.Name, Trigger: "watch", Task: m.Name,
		Status: RunAttention, Summary: reason,
		Started: time.Now(), Ended: time.Now(),
	}.AboutMonitor(m.Name))
}

// monitorStuckMatchNotice is how many consecutive still-true checks pass
// before the monitor says it has nothing left to detect. Three is long enough
// that an ordinary condition riding out a few intervals says nothing, and
// short enough to catch one that will never clear before it has spent much.
const monitorStuckMatchNotice = 3

// noteStuckMonitor says, once, that an edge-triggered monitor has fired and
// cannot fire again until its condition goes false.
//
// It does NOT pause the monitor, and that restraint is the point: "the checker
// was written to always match" and "the condition genuinely persists" are
// indistinguishable from here, and pausing the second would stop watching for
// exactly the recovery-then-recur cycle the monitor exists for. So this tells
// the owner and leaves the decision with them.
func noteStuckMonitor(db Database, m EventMonitor) {
	when := "its last fire"
	if !m.LastFired.IsZero() {
		when = m.LastFired.Local().Format("Jan 2 3:04 PM")
	}
	Log("[event] %s %s/%s has matched every check since %s: it cannot fire again until one does not match",
		m.Kind, m.Owner, m.Name, when)
	RecordRun(db, RunRecord{
		Owner: m.Owner, Agent: m.Name, Trigger: m.Kind, Task: m.Name,
		Status: RunAttention,
		Summary: "Fired once, and its condition has been true at every check since " + when +
			". It will NOT fire again until a check finds the condition false, that is what re-arms it. If the condition cannot go false (a checker told to always answer the match word, a threshold that will never recover), this monitor has nothing left to detect, and work that should simply repeat on a clock is a scheduled run rather than a monitor.",
		Started: time.Now(), Ended: time.Now(),
	}.AboutMonitor(m.Name))
}

// StuckLabel is the same thing in one line, for a listing. Empty until
// the notice threshold, so an ordinary condition holding for a check or two
// says nothing.
func (m EventMonitor) StuckLabel() string {
	if m.StuckMatches < monitorStuckMatchNotice {
		return ""
	}
	when := "its last fire"
	if !m.LastFired.IsZero() {
		when = m.LastFired.Local().Format("Jan 2 3:04 PM")
	}
	return "armed but silent: matched every check since " + when
}

// --- why a monitor is at rest ------------------------------------------------

// The causes a monitor can be stopped for. Two of them are outcomes (it did
// what it was asked, or somebody asked it to stop) and two are conditions the
// owner may want to act on.
const (
	MonitorStopOwner    = "owner"    // a person paused it
	MonitorStopFinished = "finished" // it spent the fire allowance it was created with
	MonitorStopMet      = "met"      // the condition it was watching for came true
	MonitorStopIdle     = "idle"     // it went long enough with nothing to report that it stopped watching
	MonitorStopBroken   = "broken"   // a dependency it needs is gone — relink it
	MonitorStopFailing  = "failing"  // it can still reach everything it needs; the checks themselves keep failing
)

// StopCause is why a monitor is at rest, or empty while it is running.
//
// Falls back for records written before StopReason existed: broken and spent
// are both derivable, and anything else that is paused reads as owner-paused,
// which is what a paused monitor meant when a person was the only thing that
// could pause one.
func (m EventMonitor) StopCause() string {
	if !m.Paused && !m.Broken {
		return ""
	}
	if r := strings.TrimSpace(m.StopReason); r != "" {
		return r
	}
	switch {
	case m.Broken:
		return MonitorStopBroken
	case m.firedOut():
		return MonitorStopFinished
	}
	return MonitorStopOwner
}

// StopLabel is the cause in the owner's words, for a row that has space
// for a few. Empty for a running monitor.
func (m EventMonitor) StopLabel() string {
	switch m.StopCause() {
	case MonitorStopOwner:
		return "paused"
	case MonitorStopFinished:
		return "finished: it fired the number of times it was created with"
	case MonitorStopMet:
		return "finished: what it was watching for happened"
	case MonitorStopIdle:
		return "stopped: nothing to report for long enough that it stopped watching"
	case MonitorStopBroken:
		// A missing dependency is the one case a relink actually fixes.
		if r := strings.TrimSpace(m.BrokenReason); r != "" {
			return "needs relink: " + r
		}
		return "needs relink"
	case MonitorStopFailing:
		// Nothing is unlinked: the target is failing. Pointing this monitor at
		// a different agent would not touch the hostname that will not resolve.
		if r := strings.TrimSpace(m.BrokenReason); r != "" {
			return "needs attention: " + r
		}
		return "needs attention"
	}
	return ""
}

// --- fire allowance ----------------------------------------------------------

// FiresUsed is how many fires the CURRENT allowance has spent. Reads 0
// for an uncapped monitor's fresh allowance and never goes negative, so a
// record edited or restored out from under the count still renders.
func (m EventMonitor) FiresUsed() int {
	if n := m.FireCount - m.FiresBase; n > 0 {
		return n
	}
	return 0
}

// firedOut reports whether a capped monitor has spent its allowance.
func (m EventMonitor) firedOut() bool {
	return m.MaxFires > 0 && m.FiresUsed() >= m.MaxFires
}

// FireLabel renders the allowance for a listing — "fired 1 of 2". Empty
// for an uncapped monitor, which has nothing to count toward. This is the half
// of the fix the owner actually sees: a bounded monitor that shows no bound is
// indistinguishable from one that will run forever, which is exactly how a cap
// that silently did not exist stayed invisible.
func (m EventMonitor) FireLabel() string {
	if m.MaxFires <= 0 {
		return ""
	}
	return fmt.Sprintf("fired %d of %d", m.FiresUsed(), m.MaxFires)
}

// RearmMonitorFires restarts a spent allowance, and reports whether it did.
// Called on resume: the owner turning a stopped monitor back on means "watch
// again", not "fire once more and stop". A monitor that has NOT spent its
// allowance is left alone, so an ordinary unpause keeps its remaining fires.
//
// A resume also starts the failure streak over. Kept, the first failed check
// after resuming a monitor paused at its limit was already past the limit, and
// paused it again at once.
func RearmMonitorFires(m *EventMonitor) bool {
	if m == nil {
		return false
	}
	m.ConsecutiveFailures = 0
	if !m.firedOut() {
		return false
	}
	m.FiresBase = m.FireCount
	return true
}

// StopEventMonitor ends a monitor that is finished, for the reason given.
//
// Paused, not deleted, and not broken: nothing failed — the monitor did what it
// was asked to do. It keeps the record, its history and its settings, states
// the stop in the run ledger where Activity shows it, and Resume turns it back
// on. Reports whether it stopped anything (false for a missing or already
// stopped monitor), so a caller racing another stop does not report twice.
//
// Exported because the two things that finish a monitor sit on opposite sides
// of the package line: the fire limit is counted here, and an objective is
// judged by the app that owns the model.
func StopEventMonitor(db Database, owner, name, cause, reason string) bool {
	cur, ok := GetEventMonitor(db, owner, name)
	if !ok || cur.Paused {
		return false
	}
	if cur.SchedulerID != "" {
		UnscheduleTask(cur.SchedulerID)
		cur.SchedulerID = ""
	}
	cur.Paused = true
	cur.StopReason = cause
	cur.NextCheck = time.Time{}
	SaveEventMonitor(db, cur)
	Log("[event] monitor %s/%s stopped (%s): %s", owner, name, cause, reason)
	RecordRun(db, RunRecord{
		Owner: owner, Agent: name, Trigger: cur.Kind, Task: name,
		Status: RunOK, Summary: reason,
		Started: time.Now(), Ended: time.Now(),
	}.AboutMonitor(name))
	return true
}

// stopFiredOutMonitor ends a monitor that has spent its fire allowance.
func stopFiredOutMonitor(db Database, m EventMonitor) {
	reason := fmt.Sprintf(
		"Stopped: fired %d time(s), which is the limit it was created with. Nothing is broken: it reached its bound and stopped watching. Resume it for another %d, or delete it.",
		m.FiresUsed(), m.MaxFires)
	// A monitor that also had a condition to watch for ran out of fires
	// WITHOUT reaching it. Said here because the two stops look identical from
	// the outside, and only one of them means the thing was waited out.
	if until := strings.TrimSpace(m.Until); until != "" {
		reason += " It stopped without seeing what it was watching for: " + until
	}
	StopEventMonitor(db, m.Owner, m.Name, MonitorStopFinished, reason)
}

// ClearEventMonitorBroken lifts the broken flag once the dependency is restored
// (e.g. a relink to a live agent). It deliberately LEAVES the monitor paused:
// recovery is never an automatic restart — the owner must explicitly Resume it.
// Returns false if the monitor is missing.
func ClearEventMonitorBroken(db Database, owner, name string) bool {
	m, ok := GetEventMonitor(db, owner, name)
	if !ok {
		return false
	}
	m.Broken = false
	m.BrokenReason = ""
	// Paused stays true on purpose — resume is an explicit owner action. The
	// cause moves with it: the monitor is no longer broken, it is a monitor
	// waiting for its owner to turn it back on.
	m.StopReason = MonitorStopOwner
	SaveEventMonitor(db, m)
	return true
}

// EventMonitorDependencyError, when set by the orchestrate app at startup,
// returns a non-empty reason if a monitor can no longer run because a dependency
// it needs — its wake/check agent, a credential, or a tool — has been removed.
// The poll handler consults it right before firing and marks the monitor broken
// instead of firing into a missing dependency. nil = no check (fire as before).
// The resolver reads agents from the per-user DB and credentials/tools from
// RootDB itself, so it takes only the monitor.
var EventMonitorDependencyError func(m EventMonitor) string

// --- poll match --------------------------------------------------------------

// eventMatch reports whether a checker answer should fire the monitor: its
// LEADING word or phrase is the match string (default "YES"), case-insensitive,
// after any markdown emphasis or quoting.
//
// Only the lead counts. A checker that finds nothing answers NONE and then
// says why, and the why is about the very thing it watches for: "NONE: the
// vendor announced the model but has not released it" contains RELEASED.
// Matched anywhere, that fired the monitor, texted the owner on a no, and
// spent a once-only monitor's one fire. pollQuestion tells the checker the
// lead is its verdict.
func eventMatch(answer, match string) bool {
	want := strings.ToUpper(matchWord(match))
	lead := strings.ToUpper(strings.TrimLeft(answer, " \t\r\n*_#>`\"'"))
	if !strings.HasPrefix(lead, want) {
		return false
	}
	// A whole word: YES leads "YES, two new CVEs" and not "YESTERDAY".
	next, _ := utf8.DecodeRuneInString(lead[len(want):])
	return next == utf8.RuneError || !(unicode.IsLetter(next) || unicode.IsDigit(next))
}

// The three ways an agent-judged (poll) monitor's last check can have gone,
// as the Scheduler shows it.
const (
	PollTrue  = "True"  // the answer began with the match word: it is so
	PollFalse = "False" // the answer began with NONE: it is not
	PollIssue = "Issue" // neither, or the check itself failed
)

// PollVerdict is how a poll monitor's last check went, in the words the
// Scheduler shows: True, False or Issue, and a note (what the checker added
// after its first word, what it said that was neither, or how the check
// failed). It reads the answer by the same rule the check fires by
// (eventMatch), so the card cannot disagree with what the monitor did. Both
// are empty for a monitor of another kind, or one not checked yet.
//
// The raw answer used to stand on the card on its own, and a lone "NONE"
// among a card's values read as the monitor being attached to nothing.
func PollVerdict(m EventMonitor) (verdict, note string) {
	if m.Kind != EventKindPoll {
		return "", ""
	}
	if m.ConsecutiveFailures > 0 {
		why := "the check failed"
		for i := len(m.RecentChecks) - 1; i >= 0; i-- {
			if c := m.RecentChecks[i]; c.Outcome == "failed" {
				if d := strings.TrimSpace(c.Detail); d != "" {
					why += ": " + d
				}
				break
			}
		}
		return PollIssue, why
	}
	answer := strings.TrimSpace(m.LastResult)
	if answer == "" {
		return "", ""
	}
	after := func(word string) string {
		lead := strings.TrimLeft(answer, " \t\r\n*_#>`\"'")
		return strings.TrimSpace(strings.TrimLeft(lead[len(word):], " \t\r\n.,:;!-*_"))
	}
	switch {
	case eventMatch(answer, m.MatchContains):
		return PollTrue, after(matchWord(m.MatchContains))
	case eventMatch(answer, "NONE"):
		return PollFalse, after("NONE")
	}
	return PollIssue, "answered neither " + quoteMatch(m.MatchContains) + " nor \"NONE\": " + truncateEvent(oneLine(answer), 120)
}

// matchWord is a poll's match string, "YES" when none was set.
func matchWord(match string) string {
	if want := strings.TrimSpace(match); want != "" {
		return want
	}
	return "YES"
}

// pollQuestion is the check a checker agent is asked: the monitor's own
// question, and what its answer has to start with, since only the lead is
// read (eventMatch).
func pollQuestion(check, match string) string {
	return strings.TrimRight(check, "\n") + "\n\nBegin your answer with " + strconv.Quote(matchWord(match)) +
		" if it is so, or with NONE if it is not. Anything you add goes after that first word."
}

// isScheduledKind reports whether a monitor runs on the interval scheduler
// (poll, http_poll, and watch do; webhook is push-only).
func isScheduledKind(kind string) bool {
	return kind == EventKindPoll || kind == EventKindHTTP || kind == EventKindWatch || kind == EventKindTimer
}

// IsScheduledEventKind is the exported predicate for the above — a webhook
// monitor is push-triggered and has no interval to edit, so the Scheduler UI
// uses this to decide whether a monitor's schedule is editable.
func IsScheduledEventKind(kind string) bool { return isScheduledKind(kind) }

func nextPoll(m EventMonitor, from time.Time) time.Time {
	if m.Kind == EventKindTimer && !m.FireAt.IsZero() {
		// A moment already behind us is due now, not never: the scheduler
		// fires a past RunAt on its next pass.
		return m.FireAt
	}
	iv := m.IntervalSeconds
	if iv < minPollInterval {
		iv = minPollInterval
	}
	if m.OnlyDays != 0 || m.OnlyWindow {
		spec := timing.Spec{How: timing.HowEvery, EverySeconds: iv, Days: m.OnlyDays,
			HasWindow: m.OnlyWindow, WindowFrom: m.OnlyFrom, WindowTo: m.OnlyTo}
		if len(m.DailyAt) > 0 {
			spec = timing.Spec{How: timing.HowTimes, Times: m.DailyAt, Days: m.OnlyDays}
		}
		if next, err := spec.Next(from.In(UserLocation(m.Owner)), nil); err == nil {
			return next
		}
	}
	if len(m.DailyAt) > 0 {
		return nextDailyTime(m.DailyAt, from.In(UserLocation(m.Owner)))
	}
	return from.Add(time.Duration(iv) * time.Second)
}

// --- schedule + run ----------------------------------------------------------

type eventPollPayload struct {
	Owner string `json:"owner"`
	Name  string `json:"name"`
}

// EventMonitorForTaskPayload decodes an event.poll scheduler payload and returns
// the monitor it points at, so a task-describer can label the task by monitor
// name + wake agent without knowing the payload shape. ok=false for a malformed
// payload or a monitor that no longer exists (a stale task about to no-op).
func EventMonitorForTaskPayload(payload json.RawMessage) (EventMonitor, bool) {
	var p eventPollPayload
	if json.Unmarshal(payload, &p) != nil || p.Name == "" {
		return EventMonitor{}, false
	}
	return GetEventMonitor(RootDB, p.Owner, p.Name)
}

// ScheduleEventMonitor (re)schedules a poll monitor's next check (cancel-and-
// replace). No-op for webhook monitors (they have no timer).
func ScheduleEventMonitor(db Database, m EventMonitor) error {
	if !isScheduledKind(m.Kind) {
		return nil
	}
	next := nextPoll(m, time.Now())
	// A wake that asked to be left alone until later wins over the cadence, for
	// this check only. The ask is CONSUMED as it is honoured and the reason
	// outlives it by exactly one check — it explains the check now armed, and
	// the arming after that clears it.
	//
	// Only ever LATER than the cadence would have been: nextPoll is the floor,
	// so a paced check cannot be used to poll something faster than its owner
	// set it to.
	if !m.NextAttemptAt.IsZero() && m.NextAttemptAt.After(next) {
		next = m.NextAttemptAt
		m.NextAttemptAt = time.Time{}
	} else {
		m.NextAttemptAt = time.Time{}
		m.NextAttemptWhy = ""
	}
	return armEventMonitorAt(db, m, next)
}

// armEventMonitorAt queues m's next check for at, replacing any it had.
func armEventMonitorAt(db Database, m EventMonitor, at time.Time) error {
	if m.SchedulerID != "" {
		UnscheduleTask(m.SchedulerID)
	}
	id, err := ScheduleTask(eventPollKind, eventPollPayload{Owner: m.Owner, Name: m.Name}, at)
	if err != nil {
		return err
	}
	m.SchedulerID = id
	m.NextCheck = at
	SaveEventMonitor(db, m)
	return nil
}

// liveEventPolls is the monitors (owner:name) with a check queued.
func liveEventPolls() map[string]bool {
	live := map[string]bool{}
	for _, t := range ListScheduledTasks(eventPollKind) {
		var p eventPollPayload
		if json.Unmarshal(t.Payload, &p) == nil {
			live[p.Owner+":"+p.Name] = true
		}
	}
	return live
}

// RearmEventMonitorsAtBoot gives every active scheduled monitor with no check
// queued its next one, and leaves the rest alone. Queued checks are stored, so
// they survive a restart and keep their time. Re-arming those from the boot
// moment instead pushed each one a whole interval out on every restart: a
// 6-hour monitor on a server restarted every few hours never checked at all,
// sixteen hours after its last check.
//
// One with no check queued gets its stored NextCheck when that is still ahead,
// and a check now when it is past (missed while the server was down), which is
// what a queued check that came due during the downtime gets too.
func RearmEventMonitorsAtBoot(db Database) int {
	if db == nil {
		return 0
	}
	live := liveEventPolls()
	now := time.Now()
	rearmed := 0
	for _, k := range db.Keys(eventMonitorsTable) {
		var m EventMonitor
		if !getEventMonitorRecord(db, k, &m) {
			continue
		}
		if m.Paused || !isScheduledKind(m.Kind) || live[m.Owner+":"+m.Name] {
			continue
		}
		var err error
		switch {
		case m.NextCheck.IsZero():
			err = ScheduleEventMonitor(db, m)
		case m.NextCheck.After(now):
			err = armEventMonitorAt(db, m, m.NextCheck)
		default:
			err = armEventMonitorAt(db, m, now)
		}
		if err != nil {
			Log("[event] boot re-arm failed for %s/%s: %v", m.Owner, m.Name, err)
			continue
		}
		rearmed++
	}
	return rearmed
}

// eventRearmGrace is how stale a NextCheck must be before the reconciler treats
// a taskless active monitor as stranded rather than mid-tick or mid-create. A
// poll's LLM checker can run for a minute or two; this stays comfortably above
// that (a tick holds no queued task while it runs) and below any real cadence.
const eventRearmGrace = 15 * time.Minute

// RearmStrandedEventMonitors reschedules active (non-paused) scheduled monitors
// that have no live poll task — the "tick fired, but the re-arm never
// completed" state that freezes NextCheck and silently kills the monitor. It is
// the ongoing (reconciler) counterpart to the one-shot boot self-heal in
// StartEventMonitorScheduler, and mirrors RearmStrandedStandingAgents: it
// re-arms ONLY stranded monitors, leaving healthy ones (which already hold a
// live task) on their own cadence. Missed checks are not backfilled; each is
// rescheduled from now. Returns the count revived.
func RearmStrandedEventMonitors(db Database) int {
	if db == nil {
		return 0
	}
	live := liveEventPolls()
	now := time.Now()
	revived := 0
	for _, k := range db.Keys(eventMonitorsTable) {
		var m EventMonitor
		if !getEventMonitorRecord(db, k, &m) {
			continue
		}
		if m.Paused || !isScheduledKind(m.Kind) || live[m.Owner+":"+m.Name] {
			continue
		}
		// Future or only-just-passed NextCheck: leave it to the normal path so
		// we never cancel an imminent legitimate tick.
		if !m.NextCheck.IsZero() && !m.NextCheck.Before(now.Add(-eventRearmGrace)) {
			continue
		}
		frozen := m.NextCheck
		if err := ScheduleEventMonitor(db, m); err != nil {
			Log("[event] re-arm failed for %s/%s: %v", m.Owner, m.Name, err)
			continue
		}
		revived++
		Log("[event] re-armed stranded monitor %s/%s (NextCheck was frozen at %s)",
			m.Owner, m.Name, frozen.Format(time.RFC3339))
	}
	if revived > 0 {
		Log("[event] reconciler revived %d stranded monitor(s)", revived)
	}
	return revived
}

// StartEventMonitorScheduler registers the event.poll handler. Idempotent;
// call once at startup. Reads/writes RootDB so its view matches the console's.
func StartEventMonitorScheduler() {
	eventMu.Lock()
	if eventStarted {
		eventMu.Unlock()
		return
	}
	eventStarted = true
	eventMu.Unlock()

	// Ongoing self-heal, symmetric with standing agents: the boot pass below
	// revives stranded monitors once at startup, but a monitor that strands
	// while running (a tick that dies before its deferred re-arm) would sit
	// dead until the next restart. This reconciler runs at scheduler start AND
	// every 30 minutes, re-arming only genuinely stranded monitors so healthy
	// ones keep their own cadence untouched.
	RegisterReconciler("event_monitor_rearm", func(ctx context.Context) error {
		RearmStrandedEventMonitors(RootDB)
		return nil
	})

	RegisterScheduleHandler(eventPollKind, func(ctx context.Context, raw json.RawMessage) {
		var p eventPollPayload
		if err := json.Unmarshal(raw, &p); err != nil {
			Log("[event] bad poll payload: %v", err)
			return
		}
		m, ok := GetEventMonitor(RootDB, p.Owner, p.Name)
		if !ok || !isScheduledKind(m.Kind) {
			return
		}
		// ALWAYS re-arm the next tick — even if this check panics or errors. The
		// recurring run is a self-rescheduling chain: each tick schedules the next.
		// Before this, a single panicking tick (e.g. an external tool call blowing
		// up) died BEFORE the reschedule and left the monitor "active" but dead
		// forever, needing a manual pause/resume to revive. Deferred so it runs no
		// matter how the check exits; recover() stops one bad tick from taking down
		// the scheduler goroutine; the re-read honors a pause/edit/delete that
		// happened during the check.
		defer func() {
			if r := recover(); r != nil {
				Log("[event] monitor %s/%s check PANICKED: %v, re-arming next tick anyway", p.Owner, p.Name, r)
			}
			if cur, ok := GetEventMonitor(RootDB, p.Owner, p.Name); ok && !cur.Paused && isScheduledKind(cur.Kind) {
				if err := ScheduleEventMonitor(RootDB, cur); err != nil {
					Log("[event] reschedule failed for %s/%s: %v", p.Owner, p.Name, err)
				}
			}
		}()
		if !m.Paused && !m.StopAt.IsZero() && !time.Now().Before(m.StopAt) {
			StopEventMonitor(RootDB, m.Owner, m.Name, MonitorStopFinished,
				"Stopped: reached its end date, "+m.StopAt.Add(-time.Second).Format("Jan 2")+".")
			return
		}
		if !m.Paused {
			// Dependency guard: if the monitor's wake/check agent, credential, or
			// tool was removed since the last tick, DON'T fire into the void (and
			// don't fail-loop forever) — mark it broken, which pauses + unschedules
			// it and surfaces a "needs relink" state. The deferred re-arm above
			// re-reads and honors the fresh Paused, so it won't reschedule.
			if EventMonitorDependencyError != nil {
				if reason := EventMonitorDependencyError(m); reason != "" {
					MarkEventMonitorBroken(RootDB, m.Owner, m.Name, reason)
					return
				}
			}
			// Record liveness every poll (even when nothing changes) so a
			// healthy-but-quiet monitor is visibly alive in the console. Saved
			// before execute* re-reads, so its own save preserves it.
			m.LastChecked = time.Now()
			SaveEventMonitor(RootDB, m)
			switch m.Kind {
			case EventKindPoll:
				executeEventPoll(ctx, RootDB, m)
			case EventKindHTTP:
				executeHTTPPoll(ctx, RootDB, m)
			case EventKindWatch:
				executeWatchPoll(ctx, RootDB, m)
			case EventKindTimer:
				executeTimer(ctx, RootDB, m)
			}
		}
	})

	// Boot self-heal: a monitor whose chain a prior panicking tick broke has
	// no next check and would stay dead; it gets one. Healthy chains keep the
	// check they had queued.
	rearmed := RearmEventMonitorsAtBoot(RootDB)
	if rearmed > 0 {
		Log("[event] startup self-heal: re-armed %d active scheduled monitor(s)", rearmed)
	}
}

// RunEventMonitorCheck runs one check of a scheduled monitor immediately — the
// same work a scheduled tick does (record liveness, then execute the kind's
// check, firing the wake/notify if the condition matches) — off the normal
// cadence. It backs the console "Test" action so a monitor can be exercised on
// demand without waiting for its next poll. It does NOT re-arm or alter the
// monitor's schedule: the recurring chain keeps its own cadence untouched. A
// paused monitor still runs (a manual test is explicit intent). Returns an error
// for a missing monitor or a push-only (webhook) kind, which has no check to run.
func RunEventMonitorCheck(ctx context.Context, db Database, owner, name string) error {
	m, ok := GetEventMonitor(db, owner, name)
	if !ok {
		return fmt.Errorf("no such event monitor")
	}
	if !isScheduledKind(m.Kind) {
		return fmt.Errorf("this monitor is push-triggered: it has no check to run")
	}
	m.LastChecked = time.Now()
	SaveEventMonitor(db, m)
	switch m.Kind {
	case EventKindPoll:
		executeEventPoll(ctx, db, m)
	case EventKindHTTP:
		executeHTTPPoll(ctx, db, m)
	case EventKindWatch:
		executeWatchPoll(ctx, db, m)
	case EventKindTimer:
		executeTimer(ctx, db, m)
	}
	return nil
}

// executeTimer is a timer going off. There is no condition to test and no
// value to compare: the check IS the fire. The summary names the moment in
// the owner's zone, since "it is 1:10pm" is the whole message; the brief
// says what the agent does with it. A timer is created OneShot, so fireWake
// removes it after this (the ledger row keeps the outcome); the stop below
// covers a record edited out of that, because a timer that fires on every
// re-arm is an alarm nobody can switch off.
func executeTimer(ctx context.Context, db Database, m EventMonitor) {
	now := time.Now().In(UserLocation(m.Owner))
	summary := fmt.Sprintf("Timer %q went off: it is %s.", m.Name, now.Format("3:04 PM MST, Mon Jan 2"))
	cur, ok := GetEventMonitor(db, m.Owner, m.Name)
	if !ok {
		return
	}
	cur.LastFired = now
	cur.LastResult = now.Format(time.RFC3339)
	SaveEventMonitor(db, cur)
	fireWake(ctx, db, m.Owner, m.Name, summary, EventKindTimer)
	if cur, ok := GetEventMonitor(db, m.Owner, m.Name); ok && !cur.Paused && !cur.FireAt.IsZero() {
		StopEventMonitor(db, m.Owner, m.Name, MonitorStopFinished,
			"Went off at "+now.Format("3:04 PM")+" and stopped. Nothing is broken: a timer fires once. Resume it to fire again now, or set a new one.")
	}
}

// executeEventPoll runs the checker agent and, when its answer matches and
// differs from the last answer that fired (debounce), wakes the Operator.
// Factored out so it's unit-testable without the scheduler loop.
// executeEventPoll runs the checker agent and wakes the Operator on the
// TRANSITION into a match — edge-triggered, mirroring executeHTTPPoll. It fires
// once when the checker's answer first matches and will NOT fire again until a
// later answer does NOT match, which re-arms it.
//
// This bounds the damage a loose match_contains can do: a checker whose "no
// news" answers happen to contain the match token produces at most one wake,
// not one per interval. The old path was level-triggered with a byte-exact
// debounce — any answer that matched and differed textually from the last fired
// one re-fired, so a verbose checker (slightly different build refs each poll)
// flooded the Operator's single pinned thread with near-duplicate wakes.
//
// The contract the checker must honor (see the create_event_monitor guidance):
// answer the NON-match word (e.g. NONE) whenever the condition is absent, so the
// monitor re-arms between real onsets. A checker that keeps emitting the match
// token will fire once and then stay silent until it stops.
func executeEventPoll(ctx context.Context, db Database, m EventMonitor) {
	eventMu.RLock()
	poller := eventPoller
	eventMu.RUnlock()
	if poller == nil {
		Log("[event] poll %s/%s fired but no poller is registered", m.Owner, m.Name)
		return
	}
	answer, err := poller(ctx, m.Owner, m.CheckAgent, pollQuestion(m.Check, m.MatchContains))
	if err != nil {
		// The model not answering is not the check failing: it waits for the
		// model, checking again at its next interval, and never counts toward
		// the pause a broken check earns.
		if ModelUnavailable(err) {
			noteModelWait(db, m, truncateEvent(strings.TrimSpace(err.Error()), 200))
			return
		}
		notePollFailure(db, m, truncateEvent(strings.TrimSpace(err.Error()), 200))
		return
	}
	matched := eventMatch(answer, m.MatchContains)
	cur, ok := GetEventMonitor(db, m.Owner, m.Name)
	if !ok {
		return
	}
	clearPollFailures(db, &cur)
	switch {
	case matched && !cur.LastMatched:
		cur.LastMatched = true
		cur.LastResult = answer
		cur.LastFired = time.Now()
		cur.StuckMatches = 0
		SaveEventMonitor(db, cur)
		fireWake(ctx, db, m.Owner, m.Name, answer, "poll")
	case !matched && cur.LastMatched:
		// Condition cleared — re-arm so the next onset fires again. No wake.
		cur.LastMatched = false
		cur.LastResult = answer
		cur.StuckMatches = 0
		noteCheck(&cur, "re-armed", "no longer matches "+quoteMatch(m.MatchContains)+": "+answer)
		SaveEventMonitor(db, cur)
	case !matched:
		// The common case, which used to save nothing: the last answer seen
		// stayed whatever an older check returned.
		cur.LastResult = answer
		noteCheck(&cur, "no match", "answer lacks "+quoteMatch(m.MatchContains)+": "+answer)
		SaveEventMonitor(db, cur)
	case matched && cur.LastMatched:
		// Still true, so nothing fires. Counted, because a condition that never
		// goes false means this monitor has already done everything it will
		// ever do — while still running a checker agent every interval.
		cur.StuckMatches++
		cur.LastResult = answer
		noteCheck(&cur, "held", "still matches since it fired; fires again once an answer stops matching: "+answer)
		SaveEventMonitor(db, cur)
		if cur.StuckMatches == monitorStuckMatchNotice {
			noteStuckMonitor(db, cur)
		}
	}
}

// quoteMatch is a poll's match word as a check outcome names it.
func quoteMatch(match string) string {
	if strings.TrimSpace(match) == "" {
		match = "YES"
	}
	return strconv.Quote(match)
}

// executeHTTPPoll fetches the monitor's URL, extracts a value, compares it to
// the threshold, and wakes the Operator on the TRANSITION into a breach
// (edge-triggered, so "notify me when NVDA goes below 150" fires once when it
// crosses, not every interval while it stays below). Fully self-contained in
// core — no LLM, no checker agent.
func executeHTTPPoll(ctx context.Context, db Database, m EventMonitor) {
	val, err := fetchAndExtract(ctx, m)
	if err != nil {
		notePollFailure(db, m, truncateEvent(strings.TrimSpace(err.Error()), 200))
		return
	}
	// A comparison that cannot be made is a failure too, and a permanent one:
	// the threshold and the operator were written when the monitor was created
	// and will not fix themselves on the next interval.
	breached, cerr := compareValues(val, m.CompareOp, m.Threshold)
	if cerr != nil {
		notePollFailure(db, m, truncateEvent(strings.TrimSpace(cerr.Error()), 200))
		return
	}
	cur, ok := GetEventMonitor(db, m.Owner, m.Name)
	if !ok {
		return
	}
	clearPollFailures(db, &cur)
	switch {
	case breached && !cur.LastBreached:
		cur.LastBreached = true
		cur.LastResult = val
		cur.LastFired = time.Now()
		cur.StuckMatches = 0
		SaveEventMonitor(db, cur)
		summary := fmt.Sprintf("Monitor %q tripped: observed value %s %s %s (from %s).",
			m.Name, val, m.CompareOp, m.Threshold, m.URL)
		fireWake(ctx, db, m.Owner, m.Name, summary, "http_poll")
	case !breached && cur.LastBreached:
		// Recovered — reset so the next breach fires again. No wake.
		cur.LastBreached = false
		cur.LastResult = val
		cur.StuckMatches = 0
		noteCheck(&cur, "re-armed", fmt.Sprintf("%s is no longer %s %s", val, m.CompareOp, m.Threshold))
		SaveEventMonitor(db, cur)
	case !breached:
		cur.LastResult = val
		noteCheck(&cur, "no match", fmt.Sprintf("%s is not %s %s", val, m.CompareOp, m.Threshold))
		SaveEventMonitor(db, cur)
	case breached && cur.LastBreached:
		// Still over the line. The same silence as the poll kind, cheaper: no
		// LLM runs here, but the owner is just as entitled to know the monitor
		// has nothing left to tell them.
		cur.StuckMatches++
		cur.LastResult = val
		noteCheck(&cur, "held", fmt.Sprintf("%s is still %s %s since it fired; fires again once it recovers and crosses again", val, m.CompareOp, m.Threshold))
		SaveEventMonitor(db, cur)
		if cur.StuckMatches == monitorStuckMatchNotice {
			noteStuckMonitor(db, cur)
		}
	}
}

// monitorFailingNotice is the failed check, in a row, at which the owner is
// told the monitor is failing: past a blip, which the next check heals without
// anyone needing to hear of it.
const monitorFailingNotice = 3

// monitorBackoffCeiling is the furthest apart failing checks get. A host that
// comes back is noticed within the hour; a monitor whose own interval is longer
// keeps that, since a backoff only ever moves a check later.
const monitorBackoffCeiling = time.Hour

// monitorFailureBackoff is how long after now the next check of a failing
// monitor waits: its interval doubled for each failure in a row, up to 16
// times, and no more than monitorBackoffCeiling.
func monitorFailureBackoff(m EventMonitor) time.Duration {
	iv := m.IntervalSeconds
	if iv < minPollInterval {
		iv = minPollInterval
	}
	n := m.ConsecutiveFailures
	if n > 4 {
		n = 4
	}
	if d := time.Duration(iv) * time.Second << uint(n); d < monitorBackoffCeiling {
		return d
	}
	return monitorBackoffCeiling
}

// notePollFailure records one failed check. A monitor its owner set to pause
// after so many failures is parked when the streak reaches that number, and
// it reports whether it parked. Any other keeps checking, further apart each
// time, and the owner is told once that its checks are failing.
//
// Every polled kind goes through here. Only watch used to: an http_poll whose
// URL never resolved logged its error and returned, so it retried every
// interval forever with NOTHING to show for it — no ledger row, no state
// change, a console row still reading "active" with a freshly-stamped
// last-checked time. Live, that ran for three hours against a hostname in a
// reserved TLD that cannot resolve by definition, and the only symptom
// available to the owner was that the monitor never fired.
//
// A failure is never delivered anywhere and never advances a baseline, so
// without a bound the failing state IS the silence.
func notePollFailure(db Database, m EventMonitor, reason string) bool {
	cur, ok := GetEventMonitor(db, m.Owner, m.Name)
	if !ok {
		return false
	}
	cur.ConsecutiveFailures++
	n, limit := cur.ConsecutiveFailures, cur.PauseAfterFailures
	of := ""
	if limit > 0 {
		of = fmt.Sprintf("/%d", limit)
	}
	Log("[event] %s %s/%s failed check %d%s: %s", cur.Kind, m.Owner, m.Name, n, of, reason)
	noteCheck(&cur, "failed", reason)
	if limit <= 0 || n < limit {
		// Read by the re-arm after this check (ScheduleEventMonitor), which
		// takes it only when it is later than the monitor's own next check.
		cur.NextAttemptAt = time.Now().Add(monitorFailureBackoff(cur))
		cur.NextAttemptWhy = fmt.Sprintf("its last %d check(s) failed, so it waits longer before the next", n)
		SaveEventMonitor(db, cur)
		// Once, and only on a monitor still checking: one with a limit at or
		// below this has been paused by now, which says so itself.
		if n == monitorFailingNotice {
			RecordRun(db, RunRecord{
				Owner: m.Owner, Agent: m.Name, Trigger: cur.Kind, Task: m.Name,
				Status:  RunAttention,
				Summary: fmt.Sprintf("Its checks are failing (%d in a row): %s. It keeps checking, less often, and goes back to its usual pace when a check works.", n, reason),
				Started: time.Now(), Ended: time.Now(),
			}.AboutMonitor(m.Name))
		}
		return false
	}
	SaveEventMonitor(db, cur)
	MarkEventMonitorFailing(db, m.Owner, m.Name, cur.Kind+" checks are failing: "+reason)
	// The row is the half the owner can actually see. Written once, when the
	// monitor stops trying — a row per failed check would bury the feed under
	// the same sentence every interval.
	RecordRun(db, RunRecord{
		Owner: m.Owner, Agent: m.Name, Trigger: cur.Kind, Task: m.Name,
		Status: RunAttention,
		Summary: fmt.Sprintf("Paused after %d failed checks in a row, the limit set on it: %s. Fix what it points at, then resume it.",
			cur.ConsecutiveFailures, reason),
		Started: time.Now(), Ended: time.Now(),
	}.AboutMonitor(m.Name))
	return true
}

// noteModelWait records a check that could not run because the model did not
// answer: on the monitor's recent checks, so the owner sees why nothing
// happened, and in the log; the failure streak is left as it is.
func noteModelWait(db Database, m EventMonitor, reason string) {
	cur, ok := GetEventMonitor(db, m.Owner, m.Name)
	if !ok {
		return
	}
	Log("[event] %s %s/%s waiting for the model, checking again at its next interval: %s", cur.Kind, m.Owner, m.Name, reason)
	noteCheck(&cur, "waiting", "the model did not answer, so this check waits for it: "+reason)
	SaveEventMonitor(db, cur)
}

// clearPollFailures resets an accumulated streak on the caller's copy and
// persists it, so a transient blip self-heals on the next good check. A
// monitor whose owner was told it was failing is said to be working again, in
// the same place.
func clearPollFailures(db Database, m *EventMonitor) {
	if m == nil || m.ConsecutiveFailures == 0 {
		return
	}
	if n := m.ConsecutiveFailures; n >= monitorFailingNotice {
		Log("[event] %s %s/%s checks work again after %d failed", m.Kind, m.Owner, m.Name, n)
		RecordRun(db, RunRecord{
			Owner: m.Owner, Agent: m.Name, Trigger: m.Kind, Task: m.Name,
			Status:  RunOK,
			Summary: fmt.Sprintf("Its checks work again, after %d failed in a row. It is back at its usual pace.", n),
			Started: time.Now(), Ended: time.Now(),
		}.AboutMonitor(m.Name))
	}
	m.ConsecutiveFailures = 0
	SaveEventMonitor(db, *m)
}

// watchPollFailed reports whether a watch tool invocation should be treated as a
// FAILED poll — never delivered, counted toward the broken threshold. It catches
// both a returned error AND the framework's failure-shaped OUTPUT: shell dispatch
// returns a non-zero exit / timeout / traceback as the result string with a nil
// error (so the LLM can see and fix it), so the body must be inspected too.
// Returns a short reason for the log + the broken state.
func watchPollFailed(body string, err error) (bool, string) {
	if err != nil {
		return true, truncateEvent(strings.TrimSpace(err.Error()), 200)
	}
	for _, marker := range []string{"[exit: ", "[TIMED OUT after", "Traceback (most recent call last):"} {
		if strings.Contains(body, marker) {
			return true, truncateEvent(strings.TrimSpace(body), 200)
		}
	}
	return false, ""
}

// executeWatchPoll invokes the captured tool, hashes its output, and wakes the
// channel agent ONLY when the hash differs from the stored baseline — the cheap
// "tell me when X changes" path with zero LLM until something actually changes.
// The first observation just records the baseline (no wake), so creating a
// watch on an already-populated source doesn't spuriously fire. Reuses the
// watcher engine's InvokeWatcherTool + sha256Sum (same core package).
func executeWatchPoll(ctx context.Context, db Database, m EventMonitor) {
	body, err := InvokeWatchTool(m.Owner, m.WakeAgent, m.ToolName, m.ToolArgs)
	cur, ok := GetEventMonitor(db, m.Owner, m.Name)
	if !ok {
		return
	}
	// Failure guard. A tool error OR a failure-shaped result — a Python traceback,
	// a non-zero exit, a timeout (shell dispatch bakes these into the OUTPUT with
	// err=nil) — is NOT monitored content. NEVER deliver it: a direct-channel
	// monitor would otherwise post a raw traceback into a human chat, and a
	// revoked secured-credential binding fails in exactly this shape. Don't advance
	// the baseline (so a genuine recovery still registers as a change), and count
	// the streak, which backs the checks off, or parks the monitor at the limit
	// its owner set (notePollFailure).
	if failed, reason := watchPollFailed(body, err); failed {
		notePollFailure(db, m, reason)
		return
	}
	// Success: clear any accumulated failure streak so a transient blip self-heals.
	clearPollFailures(db, &cur)
	// Hash and diff the COMPARABLE form: JSON re-rendered canonically with
	// presence timestamps dropped (see watchComparable). The failure guard
	// above judged the raw output; everything from here — the baseline, the
	// diff, the format_script's prior/current — sees the comparable one, so a
	// field that only says "this author was active a moment ago" cannot wake
	// anyone.
	body = watchComparable(body)
	hash := sha256Sum(body)
	if hash == cur.LastHash {
		// No change. A watch that has reported nothing for a very long time is
		// usually watching something that has stopped happening — a thread
		// nobody posts to any more — and it will poll forever without the
		// owner ever having a reason to look at it. Stop, visibly.
		noteCheck(&cur, "unchanged", "")
		SaveEventMonitor(db, cur)
		if days := watchIdleDays(); idleWatchDue(cur, time.Now(), days) {
			pauseIdleWatch(db, cur, days)
		}
		return // no change — stay quiet, no LLM
	}
	firstObservation := cur.LastHash == ""
	prior := cur.LastBody
	cur.LastHash = hash
	cur.LastResult = truncateEvent(body, 400)
	cur.LastBody = capBody(body)
	if firstObservation {
		// Baseline only — don't wake on the very first poll.
		Debug("[event] watch %s/%s: first observation, baseline recorded (no wake)", m.Owner, m.Name)
		noteCheck(&cur, "baseline", "first look recorded; the next change fires")
		SaveEventMonitor(db, cur)
		return
	}
	// Sender/content scope: fire only when the NEW lines contain the target
	// substring (e.g. the awaited person's name). The baseline was already
	// advanced above, so an unrelated change (another participant, the agent's
	// own outbound) is absorbed silently and the NEXT change is still watched —
	// exactly the "wake only on Alex's reply, not on every group message" case.
	if strings.TrimSpace(cur.MatchNew) != "" && !addedLinesContain(prior, body, cur.MatchNew) {
		Debug("[event] watch %s/%s: change detected but no new line matched %q, baseline advanced, no wake", m.Owner, m.Name, cur.MatchNew)
		noteCheck(&cur, "skipped", "changed, but no new line contains "+strconv.Quote(cur.MatchNew))
		SaveEventMonitor(db, cur)
		return
	}
	// Build the alert text. A format_script (sandboxed python) shapes the
	// notification; empty stdout is its "skip this change" signal (suppress),
	// while a script error / no script falls back to the built-in diff.
	// No-LLM deliveries (direct-to-channel, or text-to-phone) get the tool's
	// output verbatim; only a channel wake (LLM in the loop) gets the diff
	// wrapper. deliver_to already forces Notify=direct upstream, so Notify
	// alone is the signal.
	direct := m.Notify == EventNotifyDirect || m.Notify == EventNotifyText || m.Notify == eventNotifyBulletin
	summary, suppress := buildWatchSummary(ctx, cur, prior, body, direct)
	if suppress {
		// Intentional skip: the baseline was already advanced above, so persist
		// it and stay quiet. The next poll diffs against THIS body, not the
		// pre-change one, so the same change won't re-trip.
		Debug("[event] watch %s/%s: change detected but format_script suppressed the alert", m.Owner, m.Name)
		noteCheck(&cur, "skipped", "changed, but the format script skipped it")
		SaveEventMonitor(db, cur)
		return
	}
	Debug("[event] watch %s/%s: change detected, firing (%s)", m.Owner, m.Name, m.Notify)
	cur.LastFired = time.Now()
	SaveEventMonitor(db, cur)
	// The summary is for the model: diff plus payload. The card is for the
	// thread the wake lands in, where the same text read as a wall of JSON.
	fireWake(withWatchStep(withWatchCard(ctx, watchCardText(m.Name, prior, body)), m, body, nil),
		db, m.Owner, m.Name, summary, "watch")
}

// A watch fire has two readers. The model gets the summary — the diff and the
// current payload, everything it needs to react. The thread the wake lands
// in used to be handed that same text as its card, so a person scrolling
// their own conversation met "[EVENT — monitor fired] / What changed: +
// {"author":{"avatarUrl":null,..." and twelve hundred characters of the API's
// response, every time. The card rides the wake's context so the waker, in
// another package, can store it in place of the prompt.

type watchCardKey struct{}

func withWatchCard(ctx context.Context, card string) context.Context {
	if strings.TrimSpace(card) == "" {
		return ctx
	}
	return context.WithValue(ctx, watchCardKey{}, card)
}

// The CHECK is a tool call, and it is the only thing that ran.
//
// A watch polls by invoking one captured tool — "the check itself is a poll
// with no turn in it" — so a direct fire, which deliberately runs no LLM,
// leaves a card saying WHAT changed and nothing about what was asked. The
// owner reads "the price moved" with no way to see which endpoint was called
// or what came back, on the one surface where nobody was watching it happen.
//
// Carried as []RunStep, the shape the run ledger already uses for a tool
// trace, so the app side converts it with the same helper it uses for a
// standing run rather than inventing a second mapping. Rides the context for
// the same reason the card does: the waker lives in another package.
type watchStepKey struct{}

func withWatchStep(ctx context.Context, m EventMonitor, body string, err error) context.Context {
	name := strings.TrimSpace(m.ToolName)
	if name == "" {
		return ctx // an http_poll or a plain poll has no captured tool
	}
	step := RunStep{Name: name}
	if len(m.ToolArgs) > 0 {
		if b, jerr := json.Marshal(m.ToolArgs); jerr == nil {
			step.Args = string(b)
		}
	}
	if err != nil {
		step.Err = err.Error()
	} else {
		// Bounded: the card is a trace, and a watch body is routinely the
		// whole of an API response. The card's own text already carries what
		// CHANGED; this says what was asked and roughly what came back.
		step.Result = truncateWatchStep(body)
	}
	return context.WithValue(ctx, watchStepKey{}, []RunStep{step})
}

// WatchStepsFromContext returns the check a watch fire ran, or nil for a fire
// that ran none.
func WatchStepsFromContext(ctx context.Context) []RunStep {
	if ctx == nil {
		return nil
	}
	steps, _ := ctx.Value(watchStepKey{}).([]RunStep)
	return steps
}

// truncateWatchStep bounds a check's result for the card.
func truncateWatchStep(s string) string {
	s = strings.TrimSpace(s)
	const max = 200
	if len([]rune(s)) > max {
		return string([]rune(s)[:max]) + "..."
	}
	return s
}

// EventCardFromContext returns the readable card a watch fire attached for
// the thread, or "" for a wake that carries none.
func EventCardFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	card, _ := ctx.Value(watchCardKey{}).(string)
	return card
}

// watchCardText renders a watch's change the way a person would say it: what
// is new, what is gone, and which values moved — one line each, drawn from
// the fields a record is known by (who wrote it, its title or text, its id,
// when) rather than the record's JSON. Lines that are not JSON are shown as
// they are, trimmed.
func watchCardText(name, prior, current string) string {
	added, removed := diffLineSets(prior, current)
	var changed []string
	// A member whose value moved shows up as one removed and one added line
	// with the same `"key": ` prefix. Say it once, as old → new.
	memberKey := func(l string) string {
		if !strings.HasPrefix(l, "\"") {
			return ""
		}
		if i := strings.Index(l, "\": "); i > 0 {
			return l[:i+3]
		}
		return ""
	}
	removedByKey := map[string]int{}
	for i, l := range removed {
		if k := memberKey(l); k != "" {
			removedByKey[k] = i
		}
	}
	usedRemoved := map[int]bool{}
	var adds []string
	for _, l := range added {
		if k := memberKey(l); k != "" {
			if i, ok := removedByKey[k]; ok && !usedRemoved[i] {
				usedRemoved[i] = true
				changed = append(changed, describeMemberChange(removed[i], l))
				continue
			}
		}
		adds = append(adds, describeWatchLine(l))
	}
	var gones []string
	for i, l := range removed {
		if !usedRemoved[i] {
			gones = append(gones, describeWatchLine(l))
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Watch %q changed.", name)
	if len(adds)+len(gones)+len(changed) == 0 {
		b.WriteString(" The output differs, but no line stands out as new or gone.")
		return b.String()
	}
	writeCardGroup(&b, "New", adds)
	writeCardGroup(&b, "Gone", gones)
	writeCardGroup(&b, "Changed", changed)
	return b.String()
}

// writeCardGroup writes one titled bullet list, capped so a bulk change
// stays a card and not a scroll.
func writeCardGroup(b *strings.Builder, title string, lines []string) {
	if len(lines) == 0 {
		return
	}
	const max = 6
	fmt.Fprintf(b, "\n\n%s (%d):", title, len(lines))
	for i, l := range lines {
		if i >= max {
			fmt.Fprintf(b, "\n• ...and %d more", len(lines)-max)
			break
		}
		fmt.Fprintf(b, "\n• %s", l)
	}
}

// describeMemberChange renders `"count": 1` → `"count": 2` as `count: 1 → 2`.
func describeMemberChange(before, after string) string {
	k, oldV := splitWatchMember(before)
	_, newV := splitWatchMember(after)
	return fmt.Sprintf("%s: %s → %s", k, truncateEvent(oldV, 60), truncateEvent(newV, 60))
}

// splitWatchMember splits a canonical `"key": value` line into key and the
// raw value text; ok is false for anything else.
func splitWatchMember(l string) (key, value string) {
	i := strings.Index(l, "\": ")
	if !strings.HasPrefix(l, "\"") || i < 1 {
		return "", l
	}
	return l[1:i], strings.TrimSpace(l[i+3:])
}

// describeWatchLine renders one diff line for a person. A JSON object is
// described by who, what, id and when; a canonical member line by key and
// value; anything else is shown trimmed.
func describeWatchLine(line string) string {
	line = strings.TrimSpace(line)
	if strings.HasPrefix(line, "{") {
		var obj map[string]any
		if json.Unmarshal([]byte(line), &obj) == nil {
			return describeWatchObject(obj)
		}
	}
	if k, v := splitWatchMember(line); k != "" {
		return k + ": " + truncateEvent(v, 120)
	}
	return truncateEvent(line, 160)
}

func describeWatchObject(obj map[string]any) string {
	str := func(v any) string {
		s, _ := v.(string)
		return strings.TrimSpace(s)
	}
	nested := func(v any, keys ...string) string {
		m, ok := v.(map[string]any)
		if !ok {
			return ""
		}
		for _, k := range keys {
			if s := str(m[k]); s != "" {
				return s
			}
		}
		return ""
	}
	first := func(keys ...string) string {
		for _, k := range keys {
			if s := str(obj[k]); s != "" {
				return s
			}
		}
		return ""
	}
	who := nested(obj["author"], "name", "username", "handle")
	if who == "" {
		who = nested(obj["user"], "name", "username", "handle")
	}
	if who == "" {
		who = first("author", "username", "from", "sender")
	}
	title := first("title", "subject")
	text := first("content", "text", "body", "message", "description")
	id := first("id", "ID", "_id", "uuid")
	if len(id) > 12 {
		id = id[:8]
	}
	when := first("created_at", "createdAt", "timestamp", "time", "date")
	if t, err := time.Parse(time.RFC3339Nano, when); err == nil {
		when = t.UTC().Format("2006-01-02 15:04 UTC")
	}
	var parts []string
	if who != "" {
		parts = append(parts, who)
	}
	if title != "" {
		parts = append(parts, truncateEvent(oneLine(title), 100))
	}
	if text != "" && (title == "" || len(parts) < 2) {
		parts = append(parts, "\""+truncateEvent(oneLine(text), 120)+"\"")
	}
	if len(parts) == 0 {
		// Nothing a person names a record by: show a few scalar fields.
		keys := make([]string, 0, len(obj))
		for k, v := range obj {
			switch v.(type) {
			case string, float64, bool:
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for i, k := range keys {
			if i >= 3 {
				break
			}
			parts = append(parts, fmt.Sprintf("%s=%v", k, obj[k]))
		}
		if len(parts) == 0 {
			return "a record with no readable fields"
		}
	}
	out := strings.Join(parts, " - ")
	var tail []string
	if id != "" {
		tail = append(tail, id)
	}
	if when != "" {
		tail = append(tail, when)
	}
	if len(tail) > 0 {
		out += " (" + strings.Join(tail, ", ") + ")"
	}
	return out
}

// oneLine collapses whitespace so a multi-paragraph body fits a bullet.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// buildWatchSummary produces the alert text for a watch fire. With a
// FormatScript it runs the user's sandboxed python ({prior,current} on stdin →
// stdout) and uses its stdout as the alert. Empty stdout suppresses the wake
// (the script's intentional "skip this change" signal, suppress=true); a script
// error or no script falls back to the built-in diff + current-output summary so
// a real change still fires.
// addedLinesContain reports whether any line present in current but NOT in prior
// contains needle (case-insensitive). Used to scope a watch fire to newly-added
// content — e.g. a chat whose stable roster/header repeats every poll, so only
// the genuinely new message lines are considered. A shifting fixed-size window
// (new message in, oldest out) is handled by the set difference: the new line is
// "added", the scrolled-off one is "removed" and ignored.
func addedLinesContain(prior, current, needle string) bool {
	needle = strings.ToLower(strings.TrimSpace(needle))
	if needle == "" {
		return true
	}
	priorLines := make(map[string]bool)
	for _, ln := range strings.Split(prior, "\n") {
		priorLines[strings.TrimSpace(ln)] = true
	}
	for _, ln := range strings.Split(current, "\n") {
		t := strings.TrimSpace(ln)
		if t == "" || priorLines[t] {
			continue
		}
		if strings.Contains(strings.ToLower(t), needle) {
			return true
		}
	}
	return false
}

func buildWatchSummary(ctx context.Context, m EventMonitor, prior, current string, direct bool) (summary string, suppress bool) {
	return formatWatchAlert(ctx, m.Owner, m.Name, m.FormatScript, prior, current, direct)
}

// formatWatchAlert produces the alert text for a change/watch fire, decoupled
// from any record type so both the event monitor and the unified trigger engine
// share it. A formatScript's stdout becomes the alert. Empty stdout (a clean
// exit printing nothing) is the script's intentional "skip this change" signal
// and SUPPRESSES the wake (second return = true). A script error or no script
// falls back to the built-in diff + current-output summary so a real change
// still fires.
//
// direct=true marks a NO-LLM delivery (notify=direct to a channel, or text to a
// phone): nothing downstream reads the text to react — it lands verbatim in
// front of a human. There the "Watch monitor X detected a change / What changed
// / Current output" wrapper is just noise, especially for a tool that already
// emits a finished line ("SouthPawn has left TeamSpeak."). So a direct delivery
// with no format_script posts the tool's current output verbatim (HTTP status
// prefix stripped); an empty current suppresses rather than posting a blank
// line. Agent-wake (notify=channel, direct=false) keeps the diff wrapper — the
// LLM benefits from the before/after context.
func formatWatchAlert(ctx context.Context, owner, name, formatScript, prior, current string, direct bool) (summary string, suppress bool) {
	if strings.TrimSpace(formatScript) != "" {
		res := runWatchFormatScript(ctx, formatScript, prior, current)
		if res.Err != nil {
			Log("[event] watch %s/%s format_script error: %v (stderr=%q), using built-in summary",
				owner, name, res.Err, truncateEvent(res.Stderr, 200))
		} else if out := strings.TrimSpace(res.Stdout); isSkipSentinel(out) {
			// EXPLICIT suppression: the script asked to drop this change (it emitted
			// the skip sentinel). This is the ONLY way a format_script suppresses —
			// so an intentional skip is unmistakable and can't be confused with a bug.
			Debug("[event] watch %s/%s: format_script emitted the skip sentinel, dropping this change", owner, name)
			return "", true
		} else if out != "" {
			return out, false
		} else {
			// Empty stdout no longer suppresses. It USED to (the "empty=skip"
			// contract), but that failed SILENTLY: a broken or unconfirmed script
			// that printed nothing looked identical to one that chose to skip, so
			// real changes were eaten with no trace. Fail OPEN instead — fall
			// through to the built-in diff so a change is always delivered as
			// SOMETHING (ugly-but-visible beats silent). To intentionally drop a
			// change, a script emits the skip sentinel (see isSkipSentinel).
			Log("[event] watch %s/%s: format_script printed nothing, delivering the built-in summary (emit \"SKIP\" to intentionally drop a change)", owner, name)
		}
	}
	// Direct/no-LLM delivery: post the tool's output verbatim, no diagnostic
	// wrapper. Strip any leading "HTTP <code>" line an api-mode tool prepends so
	// a channel post stays clean; an empty body means "nothing to say" — suppress
	// rather than dropping a blank line into the channel.
	if direct {
		_, body := SplitHTTPStatus(current)
		body = strings.TrimSpace(body)
		if body == "" {
			return "", true
		}
		return truncateEvent(body, 1200), false
	}
	// Built-in (agent-wake): lead with WHAT changed (added/removed lines), then
	// the current output for context.
	summary = fmt.Sprintf("Watch monitor %q detected a change.", name)
	if d := diffLines(prior, current); d != "" {
		summary += "\n\nWhat changed:\n" + d
	}
	summary += "\n\nCurrent output:\n" + truncateEvent(current, 1200)
	return summary, false
}

// runWatchFormatScript runs a format script on one change, exactly as a check
// does: the script is handed the body (HTTP status line split off, so
// json.loads works directly) AND the status line separately, so a script that
// wants to react to e.g. a 500 still can. Change detection (the hash + built-in
// diff) still uses the full body, so a status change trips the watch too.
func runWatchFormatScript(ctx context.Context, formatScript, prior, current string) SandboxedScriptResult {
	priorStatus, priorBody := SplitHTTPStatus(prior)
	curStatus, curBody := SplitHTTPStatus(current)
	payload, _ := json.Marshal(map[string]string{
		"prior": priorBody, "current": curBody,
		"prior_status": priorStatus, "current_status": curStatus,
	})
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return RunSandboxedScript(sctx, "python3", formatScript, string(payload))
}

// TryFormatScript runs a format script on a sample change, the way a check
// would, and says what it did: what it printed, whether that drops the change,
// or how it failed. script "" tries m's own. Nothing is saved and nothing
// fires.
//
// A watch whose script drops the wrong change is silent, and silent looks like
// nothing happened: a release watch skipped a stable release for days, and the
// only way to find out what its script does with one was to wait for the next.
// A method, so it adds nothing to what a dot-import of core brings in.
func (m EventMonitor) TryFormatScript(ctx context.Context, script, prior, current string) (out string, skipped bool, failure string) {
	if strings.TrimSpace(script) == "" {
		script = m.FormatScript
	}
	if strings.TrimSpace(script) == "" {
		return "", false, "there is no format script to try"
	}
	res := runWatchFormatScript(ctx, script, prior, current)
	if res.Err != nil {
		failure = res.Err.Error()
		if e := strings.TrimSpace(res.Stderr); e != "" {
			failure += ": " + truncateEvent(e, 600)
		}
		return "", false, failure
	}
	out = strings.TrimSpace(res.Stdout)
	return out, isSkipSentinel(out), ""
}

// isSkipSentinel reports whether a format_script's stdout is the EXPLICIT
// "drop this change" signal. Empty output no longer suppresses (it now fails open
// to the built-in summary, so a broken script can't silently eat a change); a
// script that genuinely wants to ignore a change prints this sentinel instead.
// Accepts a bare SKIP token (case-insensitive) or a JSON object with a truthy
// "skip" field, so both plain-print and JSON-shaped scripts have a clean way to
// say "not this one".
func isSkipSentinel(out string) bool {
	t := strings.TrimSpace(out)
	if t == "" {
		return false
	}
	if strings.EqualFold(t, "SKIP") {
		return true
	}
	var m map[string]any
	if json.Unmarshal([]byte(t), &m) == nil {
		if b, ok := m["skip"].(bool); ok {
			return b
		}
	}
	return false
}

// SplitHTTPStatus splits a tool response into its leading "HTTP <code> <text>"
// status line (the prefix the temptool API path prepends) and the remaining
// body. Returns ("", s) when there's no such prefix. A watch format_script gets
// the body as prior/current (so json.loads works directly) AND the status line
// separately (so a script that wants to react to e.g. a 500 still can).
func SplitHTTPStatus(s string) (status, body string) {
	if strings.HasPrefix(s, "HTTP ") {
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			return s[:i], s[i+1:]
		}
		return s, ""
	}
	return "", s
}

// capBody bounds the stored prior-output snapshot used for diffing.
func capBody(s string) string {
	const max = 4096
	return textutil.HeadBytes(s, max)
}

// diffLines produces a compact line-level diff of two text blobs: lines present
// now but not before (prefixed "+") and lines present before but not now ("-").
// Set-based, so it catches "someone joined / someone left" on a server list and
// "new message" on a chat without caring about order. Capped so a big change
// can't produce a wall of text. Empty when nothing line-level changed.
func diffLines(prior, current string) string {
	added, removed := diffLineSets(prior, current)
	const maxLines = 20
	var b strings.Builder
	for i, l := range added {
		if i >= maxLines {
			fmt.Fprintf(&b, "+ ...and %d more added\n", len(added)-maxLines)
			break
		}
		fmt.Fprintf(&b, "+ %s\n", truncateEvent(l, 200))
	}
	for i, l := range removed {
		if i >= maxLines {
			fmt.Fprintf(&b, "- ...and %d more removed\n", len(removed)-maxLines)
			break
		}
		fmt.Fprintf(&b, "- %s\n", truncateEvent(l, 200))
	}
	return strings.TrimRight(b.String(), "\n")
}

// diffLineSets is the set difference behind diffLines: lines present now but
// not before, in output order, and lines present before but not now, sorted
// so map iteration cannot make two wakes disagree.
func diffLineSets(prior, current string) (added, removed []string) {
	priorSet := map[string]bool{}
	for _, l := range strings.Split(prior, "\n") {
		if t := strings.TrimSpace(l); !punctuationOnlyLine(t) {
			priorSet[t] = true
		}
	}
	curSet := map[string]bool{}
	for _, l := range strings.Split(current, "\n") {
		t := strings.TrimSpace(l)
		if punctuationOnlyLine(t) {
			continue
		}
		curSet[t] = true
		if !priorSet[t] {
			added = append(added, t)
		}
	}
	for l := range priorSet {
		if !curSet[l] {
			removed = append(removed, l)
		}
	}
	sort.Strings(removed)
	return added, removed
}

// punctuationOnlyLine reports a line with nothing to say: empty, or JSON
// structure alone — the "," / "[" / "]" / "{" / "}" lines watchComparable
// renders so that element lines stay stable. Such a line appearing or
// vanishing is not a change anyone needs told about.
func punctuationOnlyLine(t string) bool {
	return strings.Trim(t, ",[]{} \t") == ""
}

// fetchAndExtract GETs the monitor's URL and pulls out the value to compare,
// via JSONPath, then Regex, else the whole (trimmed) body. Body is capped at
// 1 MiB and the request times out at 20s.
//
// Where it may point depends on how it was saved. Watching a machine on the
// LAN is a legitimate thing for an administrator's monitor to do; for anybody
// else a poll is the server fetching a URL of their choosing on a timer, so it
// is public addresses only, checked at the connection. An administrator's
// counts only when a save proved them one (GrantsInternalReach in sharing.go): their name
// alone, from an address off admin_allowed_ips, is anybody's.
func fetchAndExtract(ctx context.Context, m EventMonitor) (string, error) {
	return fetchExtractURLFor(ctx, m.URL, m.JSONPath, m.Regex, monitorMayReachInternal(m))
}

// monitorMayReachInternal decides whether a monitor may poll internal
// addresses: its stored mark, and its owner still an administrator. A var so
// a test polling a loopback test server can stand in.
var monitorMayReachInternal = func(m EventMonitor) bool {
	return m.InternalReach && UserIsAdmin(m.Owner)
}

// fetchExtractURL GETs url and pulls out the value to compare, via jsonPath,
// then regex, else the whole (trimmed) body. Body is capped at 1 MiB and the
// request times out at 20s. Decoupled from any record type so both the event
// monitor and the unified trigger engine share it.
func fetchExtractURL(ctx context.Context, url, jsonPath, regex string) (string, error) {
	return fetchExtractURLFor(ctx, url, jsonPath, regex, false)
}

// fetchExtractURLFor is fetchExtractURL with the reach decided by the caller:
// internal addresses only when allowInternal (an administrator's monitor).
func fetchExtractURLFor(ctx context.Context, url, jsonPath, regex string, allowInternal bool) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "gohort-operator-monitor")
	client := &http.Client{Timeout: 20 * time.Second}
	if !allowInternal {
		if err := RefuseNonPublicHost(url); err != nil {
			return "", err
		}
		client = NewPublicHTTPClient()
		client.Timeout = 20 * time.Second
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	if p := strings.TrimSpace(jsonPath); p != "" {
		return extractJSONPath(body, p)
	}
	if rx := strings.TrimSpace(regex); rx != "" {
		return extractRegex(body, rx)
	}
	return strings.TrimSpace(string(body)), nil
}

// ExtractJSONPath is the value at a dotted path into the JSON document body,
// as a monitor reads one (extractJSONPath).
func ExtractJSONPath(body []byte, path string) (string, error) { return extractJSONPath(body, path) }

// extractJSONPath walks a dotted path into a parsed JSON document. Map keys and
// array indices both use a path segment (e.g. "quoteResponse.result.0.price").
func extractJSONPath(body []byte, path string) (string, error) {
	var data any
	if err := json.Unmarshal(body, &data); err != nil {
		return "", fmt.Errorf("response is not JSON: %w", err)
	}
	cur := data
	for _, seg := range strings.Split(path, ".") {
		switch node := cur.(type) {
		case map[string]any:
			cur = node[seg]
		case []any:
			idx, err := strconv.Atoi(seg)
			if err != nil || idx < 0 || idx >= len(node) {
				return "", fmt.Errorf("json_path index %q out of range", seg)
			}
			cur = node[idx]
		default:
			return "", fmt.Errorf("json_path %q runs past a scalar at %q", path, seg)
		}
		if cur == nil {
			return "", fmt.Errorf("json_path %q has no value at %q", path, seg)
		}
	}
	return fmt.Sprintf("%v", cur), nil
}

// extractRegex returns the first capture group (or the whole match if there are
// no groups) of pattern against the body.
func extractRegex(body []byte, pattern string) (string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", fmt.Errorf("bad regex: %w", err)
	}
	mm := re.FindSubmatch(body)
	if mm == nil {
		return "", fmt.Errorf("regex %q matched nothing", pattern)
	}
	if len(mm) > 1 {
		return strings.TrimSpace(string(mm[1])), nil
	}
	return strings.TrimSpace(string(mm[0])), nil
}

// compareValues evaluates `extracted <op> threshold`. Numeric operators parse
// both sides as floats; ==/!= compare as trimmed strings; contains is substring.
func compareValues(extracted, op, threshold string) (bool, error) {
	switch op {
	case "<", ">", "<=", ">=":
		ev, e1 := strconv.ParseFloat(strings.TrimSpace(extracted), 64)
		tv, e2 := strconv.ParseFloat(strings.TrimSpace(threshold), 64)
		if e1 != nil || e2 != nil {
			return false, fmt.Errorf("numeric compare needs numbers (got %q %s %q)", extracted, op, threshold)
		}
		switch op {
		case "<":
			return ev < tv, nil
		case ">":
			return ev > tv, nil
		case "<=":
			return ev <= tv, nil
		default: // ">="
			return ev >= tv, nil
		}
	case "==":
		return strings.TrimSpace(extracted) == strings.TrimSpace(threshold), nil
	case "!=":
		return strings.TrimSpace(extracted) != strings.TrimSpace(threshold), nil
	case "contains":
		return strings.Contains(extracted, threshold), nil
	}
	return false, fmt.Errorf("unknown compare_op %q (use < > <= >= == != contains)", op)
}

// ValidCompareOp reports whether op is one compareValues understands. The same
// list was written out at every place that accepts a compare_op from a caller
// (the create tool, the console editor), which is how one of them comes to
// accept an operator the comparison then refuses at fire time — hours later,
// into a log nobody is reading.
func ValidCompareOp(op string) bool {
	switch op {
	case "<", ">", "<=", ">=", "==", "!=", "contains":
		return true
	}
	return false
}

// ValidateThreshold reports whether threshold can ever be compared with op.
// The numeric operators parse both sides as floats at every check, so a
// threshold that is not a number fails every check from the first one: the
// monitor is created, reported as set up, and parked as failing a minute
// later with nothing delivered. Refusing it here, with the operator that
// would work, is the difference between a tool error the agent can fix in
// the same turn and an alert that silently never comes.
func ValidateThreshold(op, threshold string) error {
	switch op {
	case "<", ">", "<=", ">=":
		if _, err := strconv.ParseFloat(strings.TrimSpace(threshold), 64); err != nil {
			return fmt.Errorf("compare_op %s needs a numeric threshold, got %q: for text use == or contains; for a time of day, set a timer instead of a monitor", op, threshold)
		}
	}
	return nil
}

// FireEventMonitor wakes the Operator for a webhook event. Public so the
// webhook HTTP handler (orchestrate) can call it.
//
// One fire per monitor at a time. Posts that arrive while one runs are held
// and delivered together as the next fire, so a burst costs one more turn,
// not one each, and none of them is lost. A monitor that has used its fires
// fires no more, checked here, before the turn, rather than only counted after
// it, which let concurrent posts all pass a bound meant to stop them.
func FireEventMonitor(ctx context.Context, db Database, m EventMonitor, summary string) {
	key := m.Owner + "\x00" + m.Name
	eventFireMu.Lock()
	if _, busy := eventFiring[key]; busy {
		q := eventFiring[key]
		if len(q) < eventFireQueueMax {
			eventFiring[key] = append(q, summary)
		} else {
			Log("[event] %s/%s is busy and already holds %d posts: this one recorded only in the log", m.Owner, m.Name, len(q))
		}
		eventFireMu.Unlock()
		return
	}
	eventFiring[key] = nil
	eventFireMu.Unlock()
	for {
		if cur, ok := GetEventMonitor(db, m.Owner, m.Name); ok {
			if cur.firedOut() || cur.Paused {
				break
			}
			cur.LastFired = time.Now()
			SaveEventMonitor(db, cur)
		}
		fireWake(ctx, db, m.Owner, m.Name, summary, "event")
		eventFireMu.Lock()
		held := eventFiring[key]
		eventFiring[key] = nil
		eventFireMu.Unlock()
		if len(held) == 0 {
			break
		}
		summary = fmt.Sprintf("%d posts arrived while the last one was handled:\n\n%s", len(held), strings.Join(held, "\n\n---\n\n"))
	}
	eventFireMu.Lock()
	delete(eventFiring, key)
	eventFireMu.Unlock()
}

// eventFiring holds, per monitor with a fire running, the posts waiting for
// it to finish.
var (
	eventFireMu sync.Mutex
	eventFiring = map[string][]string{}
)

// eventFireQueueMax bounds what one busy monitor holds; the per-minute post
// limit keeps it from being reached in ordinary use.
const eventFireQueueMax = 20

// fireWake invokes the registered waker and records the fire to the run-ledger
// so it shows in the Operator's Activity feed.
func fireWake(ctx context.Context, db Database, owner, name, summary, trigger string) {
	eventMu.RLock()
	waker := eventWaker
	eventMu.RUnlock()

	rec := RunRecord{
		Owner:   owner,
		Agent:   name,
		Trigger: trigger,
		Brief:   summary,
		Started: time.Now(),
	}.AboutMonitor(name)
	// A wake runs an agent turn somewhere below this call, through a waker
	// registered by an app this package cannot see. The context collector is
	// the only seam that reaches it: whatever loop eventually runs writes its
	// digest here, and a waker that runs no loop at all leaves the zero value.
	ctx, promptDigest := WithPromptDigest(ctx)
	if waker == nil {
		rec.Status = RunAttention
		rec.Summary = "Event fired but no Operator waker is registered."
		rec.Ended = time.Now()
		RecordRun(db, rec)
		Log("[event] %s/%s fired but no waker is registered", owner, name)
		return
	}
	delivered, detail := waker(ctx, owner, name, summary)
	if delivered {
		rec.Status = RunOK
		rec.Summary = "Woke the Operator: " + truncateEvent(summary, 200)
		// A delivery that says how it went (a flow the event started, a
		// wake that failed while another destination took the event) says
		// so in place of the default.
		if detail != "" {
			rec.Summary = "Delivered (" + detail + "): " + truncateEvent(summary, 200)
		}
	} else {
		// The fire happened; the delivery did not. Attention rather than failed:
		// nothing errored, the event simply reached nobody, and the owner is the
		// one who can fix that.
		rec.Status = RunAttention
		rec.Summary = "Event fired but was not delivered: " + detail
	}
	rec.Prompt = promptDigest()
	rec.Ended = time.Now()
	RecordRun(db, rec)

	// One-shot await: this monitor asked to be woken WHEN its result arrived, so
	// after firing once it's finished. Remove it (DeleteEventMonitor also cancels
	// any pending scheduler task). The poll handler's defer reschedule re-reads
	// the monitor and skips it when gone, so deleting here ends the chain cleanly
	// without an orphaned timer.
	cur, ok := GetEventMonitor(db, owner, name)
	if !ok {
		return
	}
	if cur.OneShot {
		DeleteEventMonitor(db, owner, name)
		Debug("[event] one-shot await %s/%s fired once: removed", owner, name)
		return
	}
	if delivered {
		noteCheck(&cur, "fired", summary)
	} else {
		noteCheck(&cur, "fired, not delivered", detail)
	}
	// The fire is spent whether or not it reached anybody. Counting only
	// DELIVERED fires would leave a monitor whose delivery is broken running
	// without a bound, which is the shape this exists to end — and the ledger
	// row just written already says which of the two happened. Re-read rather
	// than carry a copy: the executor saved the fire's own state (LastFired,
	// LastBreached) before calling in here.
	cur.FireCount++
	SaveEventMonitor(db, cur)
	if cur.firedOut() {
		stopFiredOutMonitor(db, cur)
	}
}

// monitorCheck is one check's outcome, for EventMonitor.RecentChecks.
type monitorCheck struct {
	At      time.Time `json:"at"`
	Outcome string    `json:"outcome"`
	Detail  string    `json:"detail,omitempty"`
}

// recentChecksKept is how many outcomes a monitor keeps.
const recentChecksKept = 8

// noteCheck records one outcome on m, keeping the last recentChecksKept.
func noteCheck(m *EventMonitor, outcome, detail string) {
	m.RecentChecks = append(m.RecentChecks, monitorCheck{At: time.Now(), Outcome: outcome, Detail: truncateEvent(oneLine(detail), 160)})
	if n := len(m.RecentChecks); n > recentChecksKept {
		m.RecentChecks = append([]monitorCheck(nil), m.RecentChecks[n-recentChecksKept:]...)
	}
}

func truncateEvent(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return strings.TrimSpace(textutil.HeadBytes(s, max)) + "..."
}

// A watch monitor fires when the hash of its tool's output changes. That is
// the right test for a chat log or a server roster, and the wrong one for a
// JSON API that stamps presence into every response: a comments endpoint that
// embeds each author's lastActive changes every time that author does
// anything, so a watch on a thread the agent itself posts in fired every
// cycle with nothing new in it, woke the agent, and cost a turn of "same ping
// again" each time. The agent read it as serialization drift; it was a clock.
//
// watchComparable is the form a watch hashes and diffs. JSON output is
// re-rendered canonically — keys sorted, presence timestamps dropped, one
// array element per line — so the hash ignores what is noise and the
// line-level diff names the element that changed instead of the whole body.
// Anything that is not JSON passes through untouched.

// volatileWatchKeys are fields that report presence or freshness rather than
// content. Matched after lowercasing and dropping separators, so lastActive,
// last_active and last-active are one key. created_at is deliberately NOT
// here: a new element's creation time is part of what makes it new.
var volatileWatchKeys = map[string]bool{
	"lastactive": true, "lastactiveat": true, "lastactivity": true, "lastactivityat": true,
	"lastseen": true, "lastseenat": true, "lastonline": true, "lastonlineat": true,
	"onlineat": true, "activeat": true, "seenat": true,
	"updatedat": true, "modifiedat": true, "lastmodified": true, "lastupdated": true,
	"heartbeat": true, "lastheartbeat": true, "heartbeatat": true,
	"lastcheck": true, "lastchecked": true, "lastcheckedat": true, "lastpolled": true, "lastpolledat": true,
}

// watchComparable returns the text a watch should hash and diff for body.
func watchComparable(body string) string {
	status, rest := SplitHTTPStatus(body)
	trimmed := strings.TrimSpace(rest)
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') {
		return body
	}
	var v any
	if err := json.Unmarshal([]byte(trimmed), &v); err != nil {
		return body
	}
	v = dropVolatileWatchFields(v)
	var b strings.Builder
	if status != "" {
		b.WriteString(status)
		b.WriteByte('\n')
	}
	renderWatchJSON(&b, v)
	return b.String()
}

// dropVolatileWatchFields removes presence/freshness keys at every depth.
func dropVolatileWatchFields(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if volatileWatchKeys[watchKeyNorm(k)] {
				delete(t, k)
				continue
			}
			t[k] = dropVolatileWatchFields(val)
		}
		return t
	case []any:
		for i := range t {
			t[i] = dropVolatileWatchFields(t[i])
		}
		return t
	}
	return v
}

func watchKeyNorm(k string) string {
	k = strings.ToLower(k)
	k = strings.ReplaceAll(k, "_", "")
	k = strings.ReplaceAll(k, "-", "")
	return k
}

// renderWatchJSON writes v as JSON that is valid as a whole and diffable by
// line: a top-level object puts each member on its own line, and an array at
// the top level or directly under it puts each element on its own line
// (compact). Deeper structure stays compact inside its line. encoding/json
// sorts map keys, which is what makes the rendering canonical.
//
// Separating commas sit on lines of their own. A trailing comma on the
// element line would change the previously-last element whenever one is
// appended, and a leading one would change the previously-first whenever
// one is prepended — and a feed lists newest first. A lone "," line carries
// nothing, and diffLines ignores punctuation-only lines, so an element's
// line depends on that element alone.
func renderWatchJSON(b *strings.Builder, v any) {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteString("{\n")
		for i, k := range keys {
			if i > 0 {
				b.WriteString(",\n")
			}
			kj, _ := json.Marshal(k)
			b.Write(kj)
			b.WriteString(": ")
			if arr, ok := t[k].([]any); ok {
				renderWatchArray(b, arr)
			} else {
				b.Write(compactWatchJSON(t[k]))
			}
			b.WriteByte('\n')
		}
		b.WriteString("}")
	case []any:
		renderWatchArray(b, t)
	default:
		b.Write(compactWatchJSON(v))
	}
}

func renderWatchArray(b *strings.Builder, arr []any) {
	if len(arr) == 0 {
		b.WriteString("[]")
		return
	}
	b.WriteString("[\n")
	for i, el := range arr {
		if i > 0 {
			b.WriteString(",\n")
		}
		b.Write(compactWatchJSON(el))
		b.WriteByte('\n')
	}
	b.WriteString("]")
}

func compactWatchJSON(v any) []byte {
	out, err := json.Marshal(v)
	if err != nil {
		return []byte("null")
	}
	return out
}

// nextDailyTime is the first of the set times (minutes since midnight)
// strictly after now, today or tomorrow, in now's zone. From the calendar,
// never from the last check, so a late check still leaves the next on the
// hour; built with time.Date, so a daylight-saving change keeps 08:00 at
// 08:00.
func nextDailyTime(at []int, now time.Time) time.Time {
	for d := 0; d <= 1; d++ {
		y, mo, day := now.AddDate(0, 0, d).Date()
		for _, m := range at {
			if t := time.Date(y, mo, day, m/60, m%60, 0, 0, now.Location()); t.After(now) {
				return t
			}
		}
	}
	return now.Add(24 * time.Hour)
}
