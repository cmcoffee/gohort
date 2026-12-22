// Package replyguard is the registry of the agent loop's reply guards: the
// checks that catch a model's final reply going wrong in a known way (a
// double answer, a sentence cut off, a call announced and never made) and
// send it back to try again.
//
// They were code and nothing else: tuned against the models this deployment
// runs most, with no way to see how often each one fired, or to turn one down
// where it misfires. Here each guard has a name, a line saying what it
// catches, and settings for all tiers and for the lead and the worker tier
// apart: its mode (on, off, or shadow, which records what it would have done
// and changes nothing), how many times a turn it may ask again, and, where
// the note it sends is fixed text, that note. A built-in guard reverts to its
// shipped behaviour in one step.
//
// Settings are per TIER, not per model. A deployment runs one model per tier,
// a guard that fixes one model's habit is often right for the next, and "the
// worker" is how an admin thinks about it. Each tier setting remembers the
// model it was made on, so a model swapped in behind a tier is noticed rather
// than silently inheriting tuning made for another. Firings are counted per
// model all the same, so a swap does not mix two models' histories.
//
// A leaf package: it knows no agent loop and imports nothing of core. The
// loop registers its guards and asks Resolve at each decision point; the
// admin page reads Guards, Stats and Settings and writes Put, Clear, Revert.
package replyguard

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Store is the slice of the database this package needs; core's Database
// satisfies it.
type Store interface {
	Get(table, key string, output interface{}) bool
	Set(table, key string, value interface{})
	Keys(table string) []string
}

// Mode is what a guard does on a tier.
type Mode string

const (
	On     Mode = "on"     // catches and corrects (the default)
	Shadow Mode = "shadow" // records what it would have done, changes nothing
	Off    Mode = "off"    // does not run
)

// Scopes a setting applies to: every tier, or one.
const (
	AllTiers = "*"
	Lead     = "lead"
	Worker   = "worker"
)

// What a guard does once it trips, for a guard that can ask (Guard.Asks).
// Correct takes the reply back and has the model write it again, as every
// guard always has. Ask puts the finding to the model first: it may say it
// was mistaken, and then is corrected as before, or point at the tool result
// that shows the guard wrong, and then its reply stands. An empty setting is
// Correct, so nothing changes until somebody chooses Ask.
const (
	TripCorrect = "correct"
	TripAsk     = "ask"
)

// What the model said when a guard asked it.
const (
	AskAgreed   = "agreed"   // it said it was mistaken, and was corrected
	AskStood    = "stood"    // it cited a result that is in the record: the reply stood
	AskUnbacked = "unbacked" // it disputed the finding with nothing the record holds, or gave no usable answer
)

// Scopes lists the scopes in the order they are shown.
func Scopes() []string { return []string{AllTiers, Lead, Worker} }

// DefaultRetries is how many times a turn a guard may ask again, unless set.
const DefaultRetries = 2

// MaxRetries bounds a setting: past a few, a model that has not moved will not.
const MaxRetries = 5

const (
	settingsTable = "reply_guard_settings"
	legacyModes   = "reply_guard_modes" // per-model modes, before tiers
	statsTable    = "reply_guard_stats"
	tiersTable    = "reply_guard_tiers"
	// turnsTable keeps each tier's runs per model and the guards' firings
	// over those same runs (TurnTally).
	turnsTable = "reply_guard_turns"
	// maxSamples is how many recent replies a guard keeps per model: enough to
	// judge whether it is catching the right thing, not a log.
	maxSamples = 8
	// maxSampleChars bounds a kept reply: the tail is where most of these
	// problems show, and a whole reply per firing would bloat the store.
	maxSampleChars = 600
)

// Guard describes one reply guard.
type Guard struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Desc  string `json:"desc"`
	Judge bool   `json:"judge,omitempty"` // costs a model call to decide
	// Note is the text the guard sends the model when it fires, when that
	// text is fixed; a setting may replace it. Empty for a guard whose note is
	// built from the reply it caught, which is not editable.
	Note string `json:"note,omitempty"`
	// Authored marks a guard drafted from flagged replies (authored.go)
	// rather than one written into the loop.
	Authored bool `json:"authored,omitempty"`
	// Default is the guard's mode until somebody sets one; empty is On. A
	// new guard starts in Shadow this way, counting what it would have done
	// before it is trusted to change a reply.
	Default Mode `json:"default,omitempty"`
	// Asks marks a guard that can put its finding to the model before it
	// corrects (TripAsk): one whose finding the model's own record can
	// answer, which is not every guard.
	Asks bool `json:"asks,omitempty"`
}

// Editable reports whether a setting may replace the guard's note.
func (g Guard) Editable() bool { return g.Authored || g.Note != "" }

// Setting is how a guard is set for one scope. Zero fields follow the scope
// above (a tier follows All tiers, All tiers follows the guard's default).
type Setting struct {
	ID      string  `json:"id"`
	Scope   string  `json:"scope"`
	Mode    Mode    `json:"mode,omitempty"`
	Note    string  `json:"note,omitempty"`
	Retries int     `json:"retries,omitempty"`
	Checks  []Check `json:"checks,omitempty"`  // an authored guard's checks for this scope
	OnTrip  string  `json:"on_trip,omitempty"` // TripCorrect or TripAsk; "" follows the scope above
	// SetOn is the model the scope was running when this was set, so a
	// different model behind the tier later can be pointed out.
	SetOn string    `json:"set_on,omitempty"`
	At    time.Time `json:"at"`
}

func (s Setting) empty() bool {
	return s.Mode == "" && s.Note == "" && s.Retries == 0 && len(s.Checks) == 0 && s.OnTrip == ""
}

// Effective is a guard's behaviour on one tier, after its settings.
type Effective struct {
	Mode    Mode
	Note    string  // "" = the guard's own note
	Retries int     // always set
	Checks  []Check // nil = the authored guard's own checks
	OnTrip  string  // always set: TripCorrect unless a setting chose TripAsk
}

// Sample is one reply a guard caught.
type Sample struct {
	ID     string    `json:"id,omitempty"`
	At     time.Time `json:"at"`
	Text   string    `json:"text"`
	Shadow bool      `json:"shadow,omitempty"` // recorded in shadow mode: nothing was changed
	// After is the reply the turn delivered once the correction had run, and
	// Outcome what the correction came to (see Outcome*). A guard is judged
	// by this half: a correction that ends in a tool call did its job; one
	// that ends in the same reply, or in a reply to the correction itself,
	// fired on a reply that was fine.
	After   string `json:"after,omitempty"`
	Outcome string `json:"outcome,omitempty"`
}

// What a correction came to.
const (
	OutcomeFixed     = "fixed"     // a tool ran after it: it got the work done
	OutcomeUnchanged = "unchanged" // the same reply came back: nothing was wrong with it
	OutcomeAnswered  = "answered"  // the reply answered the correction, which the person never saw
	OutcomeRewritten = "rewritten" // a different reply, no tool: maybe better, maybe not
	OutcomeStood     = "stood"     // asked, the model cited the record against the guard, and its reply stood
)

// Misfire reports an outcome that says the guard fired on a reply that was
// fine.
func Misfire(outcome string) bool {
	return outcome == OutcomeUnchanged || outcome == OutcomeAnswered || outcome == OutcomeStood
}

// Stat is one guard's firings on one model, and the tier that model served.
type Stat struct {
	ID       string `json:"id"`
	Model    string `json:"model"`
	Tier     string `json:"tier,omitempty"`
	Acted    int    `json:"acted"`
	Shadowed int    `json:"shadowed"`
	// What the model said each time the guard asked it (TripAsk).
	Agreed   int       `json:"agreed,omitempty"`
	Stood    int       `json:"stood,omitempty"`
	Unbacked int       `json:"unbacked,omitempty"`
	Last     time.Time `json:"last"`
	Samples  []Sample  `json:"samples,omitempty"`
}

var (
	mu       sync.Mutex
	store    Store
	guards   []Guard
	byID     = map[string]int{}
	settings map[string]Setting // "<id>|<scope>"; nil until loaded
	current  = map[string]string{}
)

// SetStore wires persistence. Until it is called, every guard is on and
// nothing is recorded.
func SetStore(s Store) {
	mu.Lock()
	for id := range authored {
		unregisterLocked(id)
	}
	store, settings, authored = s, nil, nil
	current = map[string]string{}
	loadAuthoredLocked()
	mu.Unlock()
}

// Register adds a guard. Registering an id again replaces its description.
func Register(g Guard) {
	mu.Lock()
	defer mu.Unlock()
	registerLocked(g)
}

func registerLocked(g Guard) {
	if i, ok := byID[g.ID]; ok {
		guards[i] = g
		return
	}
	byID[g.ID] = len(guards)
	guards = append(guards, g)
}

// unregisterLocked takes a guard out of the list (an authored guard switched
// off or deleted).
func unregisterLocked(id string) {
	i, ok := byID[id]
	if !ok {
		return
	}
	guards = append(guards[:i], guards[i+1:]...)
	byID = map[string]int{}
	for j, g := range guards {
		byID[g.ID] = j
	}
}

// Guards lists the registered guards in the order they were registered.
func Guards() []Guard {
	mu.Lock()
	defer mu.Unlock()
	loadAuthoredLocked()
	return append([]Guard(nil), guards...)
}

// Lookup returns one registered guard.
func Lookup(id string) (Guard, bool) {
	mu.Lock()
	defer mu.Unlock()
	loadAuthoredLocked()
	i, ok := byID[id]
	if !ok {
		return Guard{}, false
	}
	return guards[i], true
}

// Known reports whether a guard id is registered.
func Known(id string) bool {
	_, ok := Lookup(id)
	return ok
}

// NormalizeModel is the name a model is counted under: lower case, without a
// provider's "models/" prefix, "unknown" when empty.
func NormalizeModel(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	m = strings.TrimPrefix(m, "models/")
	if m == "" {
		return "unknown"
	}
	return m
}

// NormalizeTier is a tier name as a scope: lead, worker, or "" when unknown.
func NormalizeTier(tier string) string {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case Lead:
		return Lead
	case Worker:
		return Worker
	}
	return ""
}

func key(id, scope string) string { return id + "|" + scope }

func loadSettingsLocked() {
	if settings != nil {
		return
	}
	settings = map[string]Setting{}
	if store == nil {
		return
	}
	for _, k := range store.Keys(settingsTable) {
		var s Setting
		if store.Get(settingsTable, k, &s) && s.ID != "" && !s.empty() {
			settings[k] = s
		}
	}
	// A guard's all-models mode from before tiers carries over. A per-model
	// one does not: it named a model, not a tier, and the tier it served is
	// not recorded.
	for _, k := range store.Keys(legacyModes) {
		id, scope, _ := strings.Cut(k, "|")
		if scope != AllTiers {
			continue
		}
		var m Mode
		if store.Get(legacyModes, k, &m) && m != "" {
			if _, set := settings[key(id, AllTiers)]; !set {
				settings[key(id, AllTiers)] = Setting{ID: id, Scope: AllTiers, Mode: m}
			}
		}
		store.Set(legacyModes, k, Mode(""))
	}
	for _, k := range store.Keys(tiersTable) {
		var m string
		if store.Get(tiersTable, k, &m) && m != "" {
			current[k] = m
		}
	}
}

// Resolve is a guard's behaviour on a tier: the tier's own setting, then the
// all-tiers setting, then the defaults. tier "" reads the all-tiers setting.
func Resolve(id, tier string) Effective {
	mu.Lock()
	defer mu.Unlock()
	loadSettingsLocked()
	eff := Effective{Mode: On, Retries: DefaultRetries, OnTrip: TripCorrect}
	if i, ok := byID[id]; ok && guards[i].Default != "" {
		eff.Mode = guards[i].Default
	}
	apply := func(s Setting) {
		if s.Mode != "" {
			eff.Mode = s.Mode
		}
		if s.Note != "" {
			eff.Note = s.Note
		}
		if s.Retries > 0 {
			eff.Retries = s.Retries
		}
		if len(s.Checks) > 0 {
			eff.Checks = s.Checks
		}
		if s.OnTrip != "" {
			eff.OnTrip = s.OnTrip
		}
	}
	if s, ok := settings[key(id, AllTiers)]; ok {
		apply(s)
	}
	if t := NormalizeTier(tier); t != "" {
		if s, ok := settings[key(id, t)]; ok {
			apply(s)
		}
	}
	return eff
}

// ModeFor is what a guard does on a tier.
func ModeFor(id, tier string) Mode { return Resolve(id, tier).Mode }

// SettingFor returns the stored setting for one scope, if any.
func SettingFor(id, scope string) (Setting, bool) {
	mu.Lock()
	defer mu.Unlock()
	loadSettingsLocked()
	s, ok := settings[key(id, scope)]
	return s, ok
}

// Settings lists every stored setting.
func Settings() []Setting {
	mu.Lock()
	defer mu.Unlock()
	loadSettingsLocked()
	out := make([]Setting, 0, len(settings))
	for _, s := range settings {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ID != out[j].ID {
			return out[i].ID < out[j].ID
		}
		return out[i].Scope < out[j].Scope
	})
	return out
}

// Customized reports whether a guard has any setting at all.
func Customized(id string) bool {
	for _, s := range Scopes() {
		if _, ok := SettingFor(id, s); ok {
			return true
		}
	}
	return false
}

func validScope(scope string) bool { return scope == AllTiers || scope == Lead || scope == Worker }

// Put stores a setting, merged over what the scope already has: a zero field
// leaves that part as it was. It refuses an unknown guard or scope, a mode
// that is not one, retries out of range, a note on a guard whose note is not
// editable, and checks on a guard that was not drafted or that do not
// validate.
func Put(s Setting) error {
	g, ok := Lookup(s.ID)
	if !ok {
		return fmt.Errorf("no reply guard %q", s.ID)
	}
	if !validScope(s.Scope) {
		return fmt.Errorf("scope must be all tiers, lead or worker, not %q", s.Scope)
	}
	switch s.Mode {
	case "", On, Off, Shadow:
	default:
		return fmt.Errorf("mode must be on, off or shadow, not %q", s.Mode)
	}
	switch s.OnTrip {
	case "", TripCorrect:
	case TripAsk:
		if !g.Asks {
			return fmt.Errorf("%s cannot ask: its finding is not one the model's record can answer", g.Name)
		}
	default:
		return fmt.Errorf("on trip must be correct or ask, not %q", s.OnTrip)
	}
	if s.Retries < 0 || s.Retries > MaxRetries {
		return fmt.Errorf("retries must be between 1 and %d", MaxRetries)
	}
	if strings.TrimSpace(s.Note) != "" && !g.Editable() {
		return fmt.Errorf("%s writes its note from the reply it caught, so the note cannot be replaced", g.Name)
	}
	if len(s.Checks) > 0 {
		if !g.Authored {
			return fmt.Errorf("%s is built in: its checks are code", g.Name)
		}
		if err := Validate(s.Checks); err != nil {
			return err
		}
	}
	mu.Lock()
	defer mu.Unlock()
	loadSettingsLocked()
	k := key(s.ID, s.Scope)
	merged := settings[k]
	merged.ID, merged.Scope = s.ID, s.Scope
	if s.Mode != "" {
		merged.Mode = s.Mode
	}
	if note := strings.TrimSpace(s.Note); note != "" {
		merged.Note = note
	}
	if s.Retries > 0 {
		merged.Retries = s.Retries
	}
	if len(s.Checks) > 0 {
		merged.Checks = s.Checks
	}
	if s.OnTrip != "" {
		merged.OnTrip = s.OnTrip
	}
	merged.At = time.Now()
	if s.Scope != AllTiers {
		merged.SetOn = current[s.Scope]
	}
	settings[k] = merged
	if store != nil {
		store.Set(settingsTable, k, merged)
	}
	return nil
}

// ClearPart resets one part of a scope's setting ("mode", "note", "retries",
// "checks" or "on_trip") so it follows the scope above again.
func ClearPart(id, scope, part string) {
	mu.Lock()
	defer mu.Unlock()
	loadSettingsLocked()
	k := key(id, scope)
	s, ok := settings[k]
	if !ok {
		return
	}
	switch part {
	case "mode":
		s.Mode = ""
	case "note":
		s.Note = ""
	case "retries":
		s.Retries = 0
	case "checks":
		s.Checks = nil
	case "on_trip":
		s.OnTrip = ""
	}
	if s.empty() {
		delete(settings, k)
		if store != nil {
			store.Set(settingsTable, k, Setting{})
		}
		return
	}
	settings[k] = s
	if store != nil {
		store.Set(settingsTable, k, s)
	}
}

// Clear removes a scope's setting entirely, so it follows the scope above.
func Clear(id, scope string) {
	mu.Lock()
	defer mu.Unlock()
	loadSettingsLocked()
	clearLocked(id, scope)
}

func clearLocked(id, scope string) {
	k := key(id, scope)
	if _, ok := settings[k]; !ok {
		return
	}
	delete(settings, k)
	if store != nil {
		store.Set(settingsTable, k, Setting{}) // an empty record reads as unset
	}
}

// Revert puts a guard back as it shipped: every scope's setting removed.
func Revert(id string) {
	mu.Lock()
	defer mu.Unlock()
	loadSettingsLocked()
	for _, s := range Scopes() {
		clearLocked(id, s)
	}
}

// NoteModel records which model a tier is running, as the loop sees it.
func NoteModel(tier, model string) {
	tier, model = NormalizeTier(tier), NormalizeModel(model)
	if tier == "" || model == "unknown" {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	loadSettingsLocked()
	if current[tier] == model {
		return
	}
	current[tier] = model
	if store != nil {
		store.Set(tiersTable, tier, model)
	}
}

// CurrentModel is the model a tier was last seen running, "" when not yet.
func CurrentModel(tier string) string {
	mu.Lock()
	defer mu.Unlock()
	loadSettingsLocked()
	return current[NormalizeTier(tier)]
}

// TurnTally is one tier's agent runs on one model, and how often each guard
// fired over those same runs, counted from Since. A guard's Stat counts from
// its first firing ever, long before runs were counted, so a rate is taken
// from here: firings over the runs they happened in.
type TurnTally struct {
	Tier  string         `json:"tier"`
	Model string         `json:"model"`
	Turns int            `json:"turns"`
	Fired map[string]int `json:"fired,omitempty"`
	Since time.Time      `json:"since"`
	Last  time.Time      `json:"last"`
}

// CountTurn records an agent run that ended with a reply from model serving
// tier, and notes the model as the tier's current one (NoteModel), so a
// change of model is seen on the next run rather than the next firing.
func CountTurn(tier, model string) {
	NoteModel(tier, model)
	tier, model = NormalizeTier(tier), NormalizeModel(model)
	if tier == "" || model == "unknown" {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	if store == nil {
		return
	}
	updateTallyLocked(tier, model, func(t *TurnTally) { t.Turns++ })
}

// updateTallyLocked applies f to the tally of tier and model, starting one.
func updateTallyLocked(tier, model string, f func(*TurnTally)) {
	k := tier + "|" + model
	now := time.Now()
	var t TurnTally
	if !store.Get(turnsTable, k, &t) || t.Model == "" {
		t = TurnTally{Tier: tier, Model: model, Since: now}
	}
	f(&t)
	t.Last = now
	store.Set(turnsTable, k, t)
}

// ModelChangeOn is the tally of the model a tier runs now (cur) and of the
// one it ran before (old: the most recently used other model on the tier).
// ok is false until the tier has run on two models since runs were counted.
func ModelChangeOn(tier string) (old, cur TurnTally, ok bool) {
	tier = NormalizeTier(tier)
	mu.Lock()
	defer mu.Unlock()
	loadSettingsLocked()
	now := current[tier]
	if store == nil || tier == "" || now == "" {
		return old, cur, false
	}
	var haveCur, haveOld bool
	for _, k := range store.Keys(turnsTable) {
		var t TurnTally
		if !store.Get(turnsTable, k, &t) || t.Tier != tier {
			continue
		}
		switch {
		case t.Model == now:
			cur, haveCur = t, true
		case !haveOld || t.Last.After(old.Last):
			old, haveOld = t, true
		}
	}
	return old, cur, haveCur && haveOld
}

// Record tallies one firing: acted when the guard corrected the reply, not
// when it only recorded it in shadow mode. The reply's tail is kept as a
// sample, and the tier the model was serving is noted with it.
func Record(id, tier, model, reply string, acted bool) { RecordSample(id, tier, model, reply, acted) }

// RecordSample is Record, returning the kept sample's id so the caller can
// say what the correction came to with Outcome. "" when nothing is kept.
func RecordSample(id, tier, model, reply string, acted bool) string {
	model = NormalizeModel(model)
	mu.Lock()
	defer mu.Unlock()
	if store == nil {
		return ""
	}
	k := key(id, model)
	var st Stat
	store.Get(statsTable, k, &st)
	st.ID, st.Model = id, model
	if t := NormalizeTier(tier); t != "" {
		st.Tier = t
		if model != "unknown" {
			updateTallyLocked(t, model, func(tt *TurnTally) {
				if tt.Fired == nil {
					tt.Fired = map[string]int{}
				}
				tt.Fired[id]++
			})
		}
	}
	if acted {
		st.Acted++
	} else {
		st.Shadowed++
	}
	st.Last = time.Now()
	sid := fmt.Sprintf("%x", st.Last.UnixNano())
	st.Samples = append([]Sample{{ID: sid, At: st.Last, Text: tail(reply, maxSampleChars), Shadow: !acted}}, st.Samples...)
	if len(st.Samples) > maxSamples {
		st.Samples = st.Samples[:maxSamples]
	}
	store.Set(statsTable, k, st)
	return sid
}

// Outcome records what a correction came to: the reply the turn delivered in
// the end (after), and whether a tool ran once it had fired. sampleID is
// RecordSample's; a sample already pushed out of the kept few is let go.
func Outcome(id, model, sampleID, after string, toolRan bool) string {
	if sampleID == "" {
		return ""
	}
	model = NormalizeModel(model)
	mu.Lock()
	defer mu.Unlock()
	if store == nil {
		return ""
	}
	k := key(id, model)
	var st Stat
	if !store.Get(statsTable, k, &st) {
		return ""
	}
	for i := range st.Samples {
		if st.Samples[i].ID != sampleID {
			continue
		}
		// Settled when it was asked: the reply that went out is the one it
		// caught, and "the same reply came back" would say less than that.
		if st.Samples[i].Outcome == OutcomeStood {
			return OutcomeStood
		}
		out := ClassifyOutcome(st.Samples[i].Text, after, toolRan)
		st.Samples[i].After, st.Samples[i].Outcome = tail(after, maxSampleChars), out
		store.Set(statsTable, k, st)
		return out
	}
	return ""
}

// RecordAsk tallies what the model said when the guard asked it (AskAgreed,
// AskStood or AskUnbacked). A reply that stood is also the sample's outcome,
// since nothing replaced it. sampleID is RecordSample's, "" when none.
func RecordAsk(id, model, sampleID, answer string) {
	model = NormalizeModel(model)
	mu.Lock()
	defer mu.Unlock()
	if store == nil {
		return
	}
	k := key(id, model)
	var st Stat
	if !store.Get(statsTable, k, &st) {
		return
	}
	switch answer {
	case AskAgreed:
		st.Agreed++
	case AskStood:
		st.Stood++
		for i := range st.Samples {
			if sampleID != "" && st.Samples[i].ID == sampleID {
				st.Samples[i].Outcome = OutcomeStood
			}
		}
	case AskUnbacked:
		st.Unbacked++
	default:
		return
	}
	store.Set(statsTable, k, st)
}

// ClassifyOutcome says what a correction of caught came to, given the reply
// delivered after it and whether a tool ran in between.
func ClassifyOutcome(caught, after string, toolRan bool) string {
	switch {
	case toolRan:
		return OutcomeFixed
	case SameReply(caught, after):
		return OutcomeUnchanged
	case answersTheNote(after):
		return OutcomeAnswered
	}
	return OutcomeRewritten
}

// answeredNoteRE is how a reply to a correction reads, in the words these
// replies used: "Nothing is stopping me, there's simply nothing left to run",
// "Nothing's pending", "the line was conditional", "no tool call to make",
// and after a tool-mention correction "Nothing new ran for that one", "I was
// just describing", "I didn't mean to call it". The person never saw the
// correction, so to them it answers nothing. Narrow on purpose: "nothing ran
// overnight" is an answer about a system, so only "nothing new ran" counts.
var answeredNoteRE = regexp.MustCompile(`\b(?:nothing(?: is|'s) (?:stopping|pending|blocking|left)|nothing (?:left )?to (?:run|do|execute|call)|no (?:background )?(?:job|task|work) (?:is |left )?(?:in flight|pending|running)|no tool call to make|(?:was|were) (?:only )?conditional|no action (?:is )?(?:needed|required|pending)|not (?:a |an )?(?:task|promise) i was (?:about|going) to|nothing new (?:ran|was run|got run)|i was (?:just|only) (?:describing|explaining|mentioning|referring to)|(?:didn't|did not) mean to (?:call|run|use))\b`)

func answersTheNote(reply string) bool {
	return answeredNoteRE.MatchString(strings.ToLower(strings.ReplaceAll(reply, "\u2019", "'")))
}

// SameReply reports two replies that say the same thing: equal once spacing
// and case are set aside, or near enough word for word (a model resending its
// reply rarely reproduces every character). Nine in ten of the words of either
// shared by the other. The "..." a kept tail starts with is ignored (and the
// "..." one saved before the switch).
func SameReply(a, b string) bool {
	if sameWords(a, b) {
		return true
	}
	return wordOverlap(a, b)*10 >= 9
}

// RestatesReply reports whether b says a again in other words: most of the
// longer one's words are in both. Looser than SameReply, for a follow-up that
// rewrote a reply rather than resending it.
func RestatesReply(a, b string) bool {
	return sameWords(a, b) || wordOverlap(a, b)*10 >= 6
}

func replyWords(s string) []string {
	return strings.Fields(strings.ToLower(strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s), "..."), "...")))
}

// sameWords is a and b word for word, give or take case and spacing.
func sameWords(a, b string) bool {
	wa, wb := replyWords(a), replyWords(b)
	return len(wa) > 0 && strings.Join(wa, " ") == strings.Join(wb, " ")
}

// wordOverlap is the share of the longer reply's words that both have,
// punctuation aside: 1 for the same words in any order, 0 for none.
func wordOverlap(a, b string) float64 {
	wa, wb := replyWords(a), replyWords(b)
	if len(wa) == 0 || len(wb) == 0 {
		return 0
	}
	count := func(ws []string) map[string]int {
		m := map[string]int{}
		for _, w := range ws {
			m[strings.Trim(w, ".,!?;:\"'()")]++
		}
		return m
	}
	ca, cb := count(wa), count(wb)
	shared := 0
	for w, n := range ca {
		if m := cb[w]; m > 0 {
			shared += min(n, m)
		}
	}
	return float64(shared) / float64(max(len(wa), len(wb)))
}

// Stats lists every guard's firings per model, most recent first.
func Stats() []Stat {
	mu.Lock()
	defer mu.Unlock()
	if store == nil {
		return nil
	}
	var out []Stat
	for _, k := range store.Keys(statsTable) {
		var st Stat
		if store.Get(statsTable, k, &st) && st.ID != "" {
			out = append(out, st)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Last.After(out[j].Last) })
	return out
}

// tail keeps the last n characters of s, marked when cut.
func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return "..." + string(r[len(r)-n:])
}
