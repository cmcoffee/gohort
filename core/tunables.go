// Operator-set tunables — a registry of formerly-hardcoded knobs the admin UI
// exposes (Site Settings → generated category sections). Each knob registers a
// TunableSpec (usually from an init() co-located with the value it replaces)
// and is read through a typed accessor (TuneInt / TuneFloat / TuneDuration).
// Stored in the main DB's WebTable; the admin handlers write them and call
// InvalidateTunables.
//
// Registry-driven on purpose: adding a knob is one RegisterTunable call plus
// swapping the const for the accessor at its use site — the admin form,
// GET/UPDATE/reset, and validation all derive from the registry, so the admin
// surface never grows by hand.
//
// Deliberately curated: only operator-meaningful knobs register here. Internal
// quality thresholds (memory dedup similarity, supersession band, hybrid score
// weights, temporal-decay halflife, agent-loop state machine) stay code
// constants — an operator can't judge a good value and a bad one silently
// corrupts behavior.
//
// Values are cached after first read (the main DB can sit on NFS, so a Get per
// call would add latency); the cache is cleared on any admin write.

package core

import (
	"slices"
	"sort"
	"sync"
	"time"
)

// TunableKind sets a knob's type and, for durations, its unit (so an operator
// enters "30" days, not 2592000 seconds).
type TunableKind int

const (
	KindInt     TunableKind = iota // plain integer
	KindFloat                      // float (uses Decimals for display)
	KindSeconds                    // duration, entered in seconds
	KindMinutes                    // duration, entered in minutes
	KindHours                      // duration, entered in hours
	KindDays                       // duration, entered in days
	KindBool                       // on/off flag; stored as 0/1, rendered as a toggle
	KindChoice                     // one of Choices; stored as its index, rendered as a select
)

// TunableSpec describes one operator knob: its storage key, the admin category
// it groups under, display copy, type/unit, default, and validation bounds.
type TunableSpec struct {
	Key      string
	Category string // admin section this knob groups under: one of TunableCategories
	Label    string
	Help     string
	// Detail is the long explanation, shown behind an ⓘ icon beside the
	// label. Help is the one-line version. A knob usually needs both: an
	// operator scanning Site Settings wants the line, and an operator
	// about to change a number wants the paragraph about what it costs.
	Detail   string
	Kind     TunableKind
	Default  float64 // numeric default in the knob's natural unit
	Min      float64
	Max      float64
	Decimals int // float display precision (KindFloat only)
	// Choices are a KindChoice knob's options, in stored-index order.
	Choices []string
	// FormerKey is the knob this one replaced. While this one has no
	// stored value, a value stored under FormerKey that Former maps is
	// read as this one's, so a setting carried over without rewriting
	// anything. Saving this knob removes the former one (the admin form).
	FormerKey string
	Former    map[float64]float64
	// App names the app this knob belongs to, as its WebPath. Empty means a
	// framework-level knob owned by no single app — which is every knob today,
	// since Category groups them by SUBJECT (Retrieval, Model calls) rather than
	// by owner. Declared, never inferred; see RouteStage.App.
	App string
	// PriorDefaults are values this knob's default used to be. A stored value
	// equal to one reads as unset, so it follows the default: the settings
	// page once saved every field, defaults included, and a value pinned that
	// way stayed behind when the default moved (a graph cap read 500 of 500
	// after its default went to 2000). Read-time, so nothing stored is
	// rewritten. Someone who deliberately chose an old default gets the new
	// one, which nobody does on purpose.
	PriorDefaults []float64
}

var (
	tunablesMu  sync.RWMutex
	tunablesDB  Database
	tunSpecs    = map[string]TunableSpec{}
	tunRegOrder []string // registration order, for stable display
	tunCache    = map[string]float64{}
)

// RegisterTunable adds a knob to the registry. Call once per knob, typically
// from an init() in the file that owns the value it replaces. A duplicate key
// overwrites (last registration wins) so a knob is defined exactly once.
func RegisterTunable(spec TunableSpec) {
	if spec.Key == "" {
		return
	}
	tunablesMu.Lock()
	if _, exists := tunSpecs[spec.Key]; !exists {
		tunRegOrder = append(tunRegOrder, spec.Key)
	}
	tunSpecs[spec.Key] = spec
	delete(tunCache, spec.Key)
	tunablesMu.Unlock()
}

// SetTunablesDB wires the DB that holds the tunables (WebTable). Call once at
// startup with the main DB. A nil DB leaves every getter on its spec default.
func SetTunablesDB(db Database) {
	tunablesMu.Lock()
	tunablesDB = db
	tunCache = map[string]float64{}
	tunablesMu.Unlock()
}

// InvalidateTunables clears the value cache so the next read reflects a
// just-written value. The admin update handler calls this after a change.
func InvalidateTunables() {
	tunablesMu.Lock()
	tunCache = map[string]float64{}
	tunablesMu.Unlock()
}

// tuneValue resolves a knob's effective numeric value (stored override or spec
// default), cached. Unknown keys return 0.
func tuneValue(key string) float64 {
	tunablesMu.RLock()
	if v, ok := tunCache[key]; ok {
		tunablesMu.RUnlock()
		return v
	}
	spec, known := tunSpecs[key]
	db := tunablesDB
	tunablesMu.RUnlock()
	val := spec.Default // 0 for an unknown key
	if known && db != nil {
		var v float64
		switch {
		case db.Get(WebTable, key, &v):
			if (v != 0 || spec.Min <= 0) && !slices.Contains(spec.PriorDefaults, v) {
				// Accept a stored 0 only when 0 is a legal value for this knob
				// (Min <= 0, e.g. "off"); otherwise treat 0 as unset → default.
				// A stored prior default is unset too (PriorDefaults).
				val = v
			}
		case spec.FormerKey != "" && db.Get(WebTable, spec.FormerKey, &v):
			if mapped, ok := spec.Former[v]; ok {
				val = mapped
			}
		}
	}
	tunablesMu.Lock()
	tunCache[key] = val
	tunablesMu.Unlock()
	return val
}

// TuneInt returns an integer knob's effective value.
func TuneInt(key string) int { return int(tuneValue(key)) }

// TuneBool returns a KindBool knob's effective value (any nonzero stored value
// is true). A stored 0 persists as false because a bool's Min is 0, so
// tuneValue accepts the stored zero rather than falling back to the default.
func TuneBool(key string) bool { return tuneValue(key) != 0 }

// TuneFloat returns a float knob's effective value.
func TuneFloat(key string) float64 { return tuneValue(key) }

// TuneDuration returns a duration knob as a time.Duration, converting from the
// spec's unit (seconds / minutes / hours / days).
func TuneDuration(key string) time.Duration {
	tunablesMu.RLock()
	kind := tunSpecs[key].Kind
	tunablesMu.RUnlock()
	v := tuneValue(key)
	var unit time.Duration
	switch kind {
	case KindSeconds:
		unit = time.Second
	case KindMinutes:
		unit = time.Minute
	case KindHours:
		unit = time.Hour
	case KindDays:
		unit = 24 * time.Hour
	default:
		unit = time.Second
	}
	return time.Duration(v * float64(unit))
}

// --- admin-facing introspection (registry is the single source of truth) ---

// TunableCategories is every category a knob may be filed under, in the order
// the Tuning tab lists them. A category is what the knob is ABOUT, never its
// unit: "Limits" and "Timeouts" once held 88 of the knobs, with password reset
// expiry beside an MCP handshake, and nobody found anything by subject. The
// app-named ones close the list: their knobs are on that app's page too.
//
// The category is display only (a knob is stored under its Key), so moving a
// knob between categories changes where it is shown and nothing stored.
var TunableCategories = []string{
	"Model calls",             // LLM timeouts, stream guards, retries, sampling, vision input
	"Turns & context",         // thread tails, compaction, coalescing, sub-sessions, gap checks
	"Tools & background work", // spills, detaching, tool limits, desktop bridge, fan-out
	"Integrations",            // SecureAPI, MCP, geocode downloads, outbound HTTP
	"Images",                  // generation budgets and render deadlines
	"Memory",
	"Retrieval",
	"Ingest & autofill",
	"Scheduling",          // cron, scheduled updates, watches, run sweeps
	"Storage & retention", // disk floors and how long things are kept
	"Sign-in & security",
	"External contacts", // ceilings over everyone an agent serves outside gohort
	"Exports",
	"Bridges",
	"Scribe",
	"Servitor",
}

// AllTunableSpecs returns every registered spec, ordered by category (the
// order of TunableCategories, then any other category by first appearance)
// then registration order within the category.
func AllTunableSpecs() []TunableSpec {
	tunablesMu.RLock()
	defer tunablesMu.RUnlock()
	catOrder := map[string]int{}
	for i, c := range TunableCategories {
		catOrder[c] = i
	}
	next := len(TunableCategories)
	out := make([]TunableSpec, 0, len(tunRegOrder))
	for _, k := range tunRegOrder {
		s := tunSpecs[k]
		if _, seen := catOrder[s.Category]; !seen {
			catOrder[s.Category] = next
			next++
		}
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return catOrder[out[i].Category] < catOrder[out[j].Category]
	})
	return out
}

// TunablesForApp returns the knobs an app has CLAIMED, in registration order.
func TunablesForApp(appPath string) []TunableSpec {
	if appPath == "" {
		return nil
	}
	var out []TunableSpec
	for _, s := range AllTunableSpecs() {
		if s.App == appPath {
			out = append(out, s)
		}
	}
	return out
}

// TunableEffectiveValue returns a knob's current effective numeric value (for
// the admin GET, which shows what's actually in force).
func TunableEffectiveValue(key string) float64 { return tuneValue(key) }

// LookupTunable returns a spec by key.
func LookupTunable(key string) (TunableSpec, bool) {
	tunablesMu.RLock()
	defer tunablesMu.RUnlock()
	s, ok := tunSpecs[key]
	return s, ok
}

// --- Retrieval knobs (the first batch; registered here, co-located with the
// accessor names the orchestrate recall code already calls). ---

const (
	TunableKnowledgeTopK  = "tune_knowledge_topk"
	TunableKnowledgeMaxK  = "tune_knowledge_max_k"
	TunableReferenceK     = "tune_reference_k"
	TunableRecallMinScore = "tune_recall_min"
	TunableChunkChars     = "tune_chunk_chars"
	TunableLLMMaxRetries  = "tune_llm_retries"

	// Recall-hint knobs — the per-turn "you already have relevant material"
	// nudge (scored pointers injected next to the user message, opt-in per
	// agent). Distinct from the recall FLOOR above: these gate the HINT, not
	// what knowledge_search itself returns.
	TunableRecallHintThreshold   = "tune_recall_hint_threshold"
	TunableRecallHintMax         = "tune_recall_hint_max"
	TunableRecallHintMinChars    = "tune_recall_hint_minchars"
	TunableRecallHintAutoPromote = "tune_recall_hint_autopromote"
	TunableRecallHintTimeout     = "tune_recall_hint_timeout"
)

func init() {
	RegisterTunable(TunableSpec{Key: TunableKnowledgeTopK, Category: "Retrieval", Label: "Knowledge recall top-k (default)",
		Help: "Passages pulled per knowledge_search when the agent doesn't specify one.", Kind: KindInt, Default: 5, Min: 1, Max: 100})
	RegisterTunable(TunableSpec{Key: TunableKnowledgeMaxK, Category: "Retrieval", Label: "Knowledge recall max-k (ceiling)",
		Help: "Largest k an agent may request per search.", Kind: KindInt, Default: 20, Min: 1, Max: 200})
	RegisterTunable(TunableSpec{Key: TunableReferenceK, Category: "Retrieval", Label: "Reference-memory recall k",
		Help: "Default passages for memory_search (reference memory).", Kind: KindInt, Default: 5, Min: 1, Max: 100})
	RegisterTunable(TunableSpec{Key: tunableRecallPerDoc, Category: "Retrieval", Label: "Recall passages per document (0 = off)",
		Help:   "How many passages one document may hold before other documents rank ahead of it.",
		Detail: "Nothing is dropped: the extras fill whatever slots the other documents leave. This stops one long document filling every slot when a second relevant document exists.", Kind: KindInt, Default: 2, Min: 0, Max: 20})
	RegisterTunable(TunableSpec{Key: TunableRecallMinScore, Category: "Retrieval", Label: "Recall min score (0 = off)",
		Help:   "Cosine floor below which a recall hit is dropped.",
		Detail: "0 keeps every top-k hit. Raise it to trade recall for precision.", Kind: KindFloat, Default: 0, Min: 0, Max: 1, Decimals: 2})
	RegisterTunable(TunableSpec{Key: TunableRecencyWeight, Category: "Retrieval", Label: "Recency weight (0 = off)",
		Help:   "How much recall down-weights aged facts and findings against their semantic score.",
		Detail: "0 is pure semantic, ignoring age; 1 is full bite. It never drops a hit: a stale one is scaled by at least (1-weight). It reuses the fact staleness half-lives, and stable facts and curated knowledge never decay.", Kind: KindFloat, Default: 0.3, Min: 0, Max: 1, Decimals: 2})
	RegisterTunable(TunableSpec{Key: TunableChunkChars, Category: "Retrieval", Label: "Embedding chunk size (chars)",
		Help:   "Max characters per embedded chunk.",
		Detail: "Applies to NEW ingestions only. Existing documents keep their chunking until they are re-ingested.", Kind: KindInt, Default: 1000, Min: 200, Max: 8000})
	RegisterTunable(TunableSpec{Key: TunableLLMMaxRetries, Category: "Model calls", Label: "LLM retry attempts",
		Help: "Retries for a failed LLM call before giving up (per-call override still applies).", Kind: KindInt, Default: 5, Min: 0, Max: 20})
	RegisterTunable(TunableSpec{Key: tunePromptCache, Category: "Model calls", Label: "Prompt cache lifetime",
		Help:    "How long a Claude model keeps a cached prompt: 5 minutes, an hour, or Auto (an hour for the tools and system prompt, and for the conversation on a person's turn).",
		Choices: []string{"5 minutes everywhere", "Auto", "1 hour everywhere"},
		Detail: "Claude reads a cached prompt at a tenth of the input price, and writes one at 1.25x input to keep it 5 minutes or 2x to keep it an hour. A conversation whose next turn comes after the cache expired writes its whole prompt again.\n\n" +
			"Auto keeps the tools and system prompt an hour, since every call of the same agent starts with them. The conversation is kept an hour on a turn a person sent from their browser, because their next message often comes after a pause of a few minutes, and one such pause writes the whole conversation again; that costs many times what the hour adds to the turn's own writes. Every other run (a schedule, a background or delegated run) keeps its conversation 5 minutes: it is rarely continued, so an hour's 2x would be paid for writes nobody reads.\n\n" +
			"1 hour everywhere puts every call on the long cache, scheduled ones included. 5 minutes everywhere is how gohort cached before this setting. Only Claude models (direct or on Bedrock) cache this way; it changes nothing for other providers. The cost estimate prices each write at its own lifetime.",
		Kind: KindChoice, Default: promptCacheAuto, Min: 0, Max: 2,
		// The on/off switch this replaces: on meant an hour everywhere.
		FormerKey: "tune_prompt_cache_1h", Former: map[float64]float64{1: promptCacheAlways}})
	RegisterTunable(TunableSpec{Key: TunableRecallHintThreshold, Category: "Retrieval", Label: "Recall-hint threshold",
		Help:   "Cosine floor a knowledge hit must clear to be surfaced as a per-turn recall hint.",
		Detail: "It applies to agents with recall hints on. Higher means fewer, more confident hints.", Kind: KindFloat, Default: 0.7, Min: 0, Max: 1, Decimals: 2})
	RegisterTunable(TunableSpec{Key: TunableRecallHintMax, Category: "Retrieval", Label: "Recall-hint max count",
		Help:   "Most recall-hint pointers injected per turn, deduped by document.",
		Detail: "Keeps the nudge compact, so it does not crowd the worker's context.", Kind: KindInt, Default: 4, Min: 1, Max: 12})
	RegisterTunable(TunableSpec{Key: TunableRecallHintMinChars, Category: "Retrieval", Label: "Recall-hint min query chars",
		Help: "Skip recall hints when the user message is shorter than this: a greeting shouldn't trigger a corpus search.", Kind: KindInt, Default: 12, Min: 0, Max: 200})
	RegisterTunable(TunableSpec{Key: TunableRecallHintTimeout, Category: "Retrieval", Label: "Recall-hint budget (seconds)",
		Help:   "How long a turn may spend building recall hints before sending the prompt without them.",
		Detail: "Hints are an optional nudge, so this is a LATENCY cap, not a correctness one: exceeding it costs a hint, while a generous value costs the user their turn.\n\nIt was previously borrowing the knowledge-INGEST timeout, which is sized for bulk work and made a slow embedding backend stall every message for up to a minute.", Kind: KindSeconds, Default: 3, Min: 1, Max: 60})
	RegisterTunable(TunableSpec{Key: TunableRecallHintAutoPromote, Category: "Retrieval", Label: "Recall-hint auto-promote score (0 = off)",
		Help:   "Score at which a curated-knowledge hit has its BODY injected, not just a pointer.",
		Detail: "This is the one opt-in to automatic RAG. 0 is off, meaning pointers only, and is the safe default; around 0.92 promotes only near-certain matches. Only curated knowledge is ever auto-injected, never derived memory.", Kind: KindFloat, Default: 0, Min: 0, Max: 1, Decimals: 2})
}

// Retrieval accessors — keep the names the orchestrate recall code already
// calls; bodies now resolve through the registry.

func KnowledgeTopK() int      { return TuneInt(TunableKnowledgeTopK) }
func KnowledgeMaxK() int      { return TuneInt(TunableKnowledgeMaxK) }
func ReferenceRecallK() int   { return TuneInt(TunableReferenceK) }
func RecallMinScore() float64 { return TuneFloat(TunableRecallMinScore) }
func ChunkChars() int         { return TuneInt(TunableChunkChars) }
func LLMMaxRetries() int      { return TuneInt(TunableLLMMaxRetries) }

// tunableRecallPerDoc is the per-document cap hybrid search diversifies by
// (see diversifyHits). Unexported: only the search primitive reads it.
const tunableRecallPerDoc = "tune_recall_per_doc"

func recallPerDocMax() int { return TuneInt(tunableRecallPerDoc) }

func RecallHintThreshold() float64   { return TuneFloat(TunableRecallHintThreshold) }
func RecallHintMax() int             { return TuneInt(TunableRecallHintMax) }
func RecallHintMinChars() int        { return TuneInt(TunableRecallHintMinChars) }
func RecallHintAutoPromote() float64 { return TuneFloat(TunableRecallHintAutoPromote) }

// RecallHintTimeout bounds the whole recall-hint phase. Optional work on the
// critical path needs its own budget; borrowing one sized for ingestion is how
// a hint came to cost a minute.
func RecallHintTimeout() time.Duration { return TuneDuration(TunableRecallHintTimeout) }
