// AppSpec is a stored, data-driven app: a Page (the client-shaped pageConfig
// JSON the runtime renders) plus a per-app record store key. It lives in core so
// BOTH the host that serves it (apps/customapps) and the authoring tool that
// writes it (the app_def Builder tool in apps/orchestrate) can reach the type +
// its storage without importing each other. The Page bytes are built once from
// ui.Page types (by whoever authors the spec) and stored verbatim — core itself
// needs no ui dependency here, only json.RawMessage.
//
// IMPORTANT — specs live in a SHARED, deployment-root store keyed by owner, NOT
// in either app's per-app bucket. Each app's AppCore.DB is global.db.Bucket(app
// name), so a spec written through orchestrate's DB would be invisible to
// customapps' DB and vice-versa. Routing all spec storage through RootDB (the
// bucket-less deployment root) under user:<owner> gives both apps one place to
// read and write, so an app authored by app_def actually shows up + serves in
// customapps.
package core

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/cmcoffee/gohort/core/appcheck"
	"github.com/cmcoffee/gohort/core/recquery"
)

// AppSpecTable is the per-user kvlite table holding AppSpecs, keyed by slug.
const AppSpecTable = "app_specs"

// appSpecSchema is the spec's wire schema, stamped on every save and carried
// in exports. Bump it ONLY when a field's MEANING changes (a rename, a value
// that reads differently), never for an added field — unknown fields already
// decode away and a missing one reads as its zero value, so additions cost an
// importer nothing. What an importer cannot do is read a schema it has never
// seen: a recipe stamped higher than this refuses to land, rather than landing
// with sections it would render empty. 0 on a stored spec means "written
// before the stamp existed" and reads as 1. Read through SchemaVersion.
const appSpecSchema = 1

// appNotesCap bounds the notes field (runes). It is deliberately small: notes
// are rewritten as a whole, and a cap is what keeps them a summary someone
// reads before editing rather than a log nobody does. Read through NotesCap.
const appNotesCap = 3000

// AppSpec is one data-driven app. Page holds the pageConfig JSON (from
// ui.Page.ConfigJSON) served verbatim — no Go Component round-trip. RecordKey is
// the primary-key field of the per-app record store. AgentID optionally binds an
// agent that powers the app's chat surface.
type AppSpec struct {
	Slug    string `json:"slug"`
	Name    string `json:"name"`
	Desc    string `json:"desc"`
	Owner   string `json:"owner"`
	AgentID string `json:"agent_id,omitempty"`
	// PipelineID optionally binds a stored PipelineDef that a `pipeline`
	// section runs: the app's page becomes a submit form + streaming stage
	// transcript + run history, served by the host proxying to orchestrate's
	// existing run surface. The agent binding's counterpart — AgentID is "a
	// conversation lives here", PipelineID is "a multi-stage RUN lives here".
	// Resolved against the OWNER's pipelines (like scripts, which run in the
	// owner's sandbox); the run TRANSCRIPTS are per calling user, so a shared
	// app gives everyone the same recipe and their own history.
	PipelineID string `json:"pipeline_id,omitempty"`
	// OwnTools marks an app that holds its own tools: its agents load the
	// app's own tool space, gohort's tools and the deployment's MCP servers,
	// and not their owner's pool (docs/design/app-history.md, piece D). Set
	// when Builder or Anvil saves the app and none of its agents is allowed
	// every tool; an app without it still loads the pool beside its space.
	OwnTools bool `json:"own_tools,omitempty"`
	// Memory says whether the app's agents remember the people using it:
	// "on" (a memory of the app's own, one per person, in that person's
	// store, shared by all its agents), "off" (they remember nobody), or ""
	// for an app not yet saved since this existed, whose agents keep the
	// memory of their own they always had (docs/design/app-history.md,
	// piece E). Part of the blueprint: Builder or Anvil set it.
	Memory string `json:"memory,omitempty"`
	// StartingFacts are what the app's agents know from the start, written
	// in on purpose ("prices are in euros"): given to each of them every
	// turn as what they know from the app, apart from what they learn, and
	// changed only with the app.
	StartingFacts []string `json:"starting_facts,omitempty"`
	// ExposePipeline offers the app's pipeline (PipelineID) as a tool beyond
	// its page: <slug>_run_pipeline, taking an input and returning the run's
	// final output, for the owner's agents (ticked in an agent's tools) and
	// their MCP clients. See AppAction.Expose.
	ExposePipeline bool            `json:"expose_pipeline,omitempty"`
	Page           json.RawMessage `json:"page"`
	// UserPage is the page the app's ordinary users see when some of its
	// sections are for managers only: Page without them, and without the
	// buttons of managers-only actions. Empty when the app keeps nothing for
	// managers, and then everyone sees Page.
	UserPage json.RawMessage `json:"user_page,omitempty"`
	// Sections is the AUTHORING form of the page — the declarative sections
	// array the author passed to app_def, stored verbatim alongside the Page it
	// compiled into. Page is the RENDERED shape (bodies keyed by component
	// type); it is not valid authoring input, so without this an author who
	// reads a spec back has nothing to edit and every revision is a blind
	// re-write from scratch. Keeping the source next to the artifact makes
	// get → edit → update a real round trip. Empty for specs written before
	// this field existed (the reader reconstructs what it can and says so).
	Sections  json.RawMessage `json:"sections,omitempty"`
	RecordKey string          `json:"record_key"`
	// BodyField is the record field a workbench's viewer renders + its co-author
	// tool appends to (the document body). Empty for non-workbench apps.
	BodyField string `json:"body_field,omitempty"`
	// FullWidth renders the app's page edge-to-edge (MaxWidth 100%) instead of the
	// default centered ~900px column. The author opts in for data-heavy surfaces
	// (wide tables, dashboards). A workbench app is always full-width regardless.
	FullWidth bool `json:"full_width,omitempty"`
	// Narrow keeps the centered column for a page made only of html
	// sections, which is otherwise full width (an app with its own layout is
	// designed for the room it has). FullWidth wins when both are set.
	Narrow bool `json:"narrow,omitempty"`
	// PrivateDB opts this app into its OWN dedicated, padlocked kvlite
	// database file (via OpenCustomAppDB) instead of the shared customapps store.
	// Its records live in an isolated, independently disposable file. A new
	// app gets one by default (OwnFileByDefault); an app from before keeps
	// the store it has, since moving it would mean copying its records.
	PrivateDB bool `json:"private_db,omitempty"`
	// SharedCollections are record collections every user of the app reads in
	// common: a leaderboard, a lobby, a shared list. The app's ordinary
	// records are each user's own; these live once, in the owner's store. A
	// page reads one at shared/<name>; only the app's ACTION scripts write
	// them (they run as the owner and can validate what a player sends), by
	// returning {"shared": {"<name>": [records]}}. Undeclared names are
	// refused, so a script cannot create a collection the review never saw.
	SharedCollections []string `json:"shared_collections,omitempty"`
	// GlobalPageWrite names the shared collections, the app's global tables
	// (docs/design/app-database.md), its page may write as well as its
	// actions: app.json's global: [{"table": "board", "write": "page"}]. A
	// row written from the page is changed or removed only by whoever wrote
	// it, a manager or the owner. Every name here is in SharedCollections.
	GlobalPageWrite []string `json:"global_page_write,omitempty"`
	// AskDailyUSD and AskUserDailyUSD cap what the app's page may spend asking
	// its agent (POST ask), per day, in the whole app and per user. The owner
	// pays, so a shared app cannot burn their budget; 0 means the default.
	AskDailyUSD     float64 `json:"ask_daily_usd,omitempty"`
	AskUserDailyUSD float64 `json:"ask_user_daily_usd,omitempty"`
	// DataSources are script-backed data endpoints (see AppDataSource), referenced
	// by a table/display section's source_script. Served at /apps/<slug>/data/<name>.
	// This is the "logic" seam: structure stays declarative, computation/integration
	// is a sandboxed script.
	DataSources []AppDataSource `json:"data_sources,omitempty"`
	// Actions are script-backed buttons (see AppAction) — the write-side of the
	// logic seam. Served at /apps/<slug>/action/<name>; surfaced by an "actions"
	// section.
	Actions []AppAction `json:"actions,omitempty"`
	// Libraries are Python modules the app's scripts share, by module name
	// (engine -> `from engine import price`). Each script ran standalone, so a
	// game's price table and helpers were copied into three files and drifted.
	Libraries map[string]string `json:"libraries,omitempty"`
	// Settings are the app's declared tunables — the knobs a person would
	// plausibly change without re-authoring the app (an interval, a threshold,
	// a unit, which source). Declared by the author, stored per app (and per
	// user for Scope "user"), edited on the app's Settings page, and handed
	// to every script as environment variables named after each setting. The
	// declaration is part of the app's shape and exports with it; the VALUES
	// are deployment-local and do not.
	Settings []AppSetting `json:"settings,omitempty"`
	// Disabled blocks the app from serving (the host 403s every sub-route) until
	// the owner enables it from the My Apps index. It exists as the bundle-
	// import review gate: a spec can carry sandboxed data-source/action scripts,
	// so an imported app lands disabled and nothing it brought can run before
	// the owner has looked. A local mute, not part of the app's shape — export
	// clears it.
	Disabled bool `json:"disabled,omitempty"`
	// Shared marks the app shared to every AUTHENTICATED user as a "per-user
	// copy": the definition + scripts are shared (scripts run in the OWNER's
	// sandbox), but each user gets their OWN record store — nobody sees anyone
	// else's data. A global shared-slug index in the customapps store is the
	// discovery source of truth; this bool mirrors it for the owner's list and
	// export stripping. Deployment-local — cleared on export.
	Shared bool `json:"shared,omitempty"`
	// SharedGroups are the groups (app-group IDs) the owner shared the app
	// with: the owner's call, no administrator, and only groups the owner is
	// in whose administrator let members share. Membership is read when the
	// app is opened. Per-user copies, like Shared. Deployment-local, cleared on
	// export.
	SharedGroups []string `json:"shared_groups,omitempty"`
	// SharedWith are the people (usernames) the owner shared the app with by
	// name: the owner's call, like a group, with no administrator in it.
	// Deployment-local, cleared on export.
	SharedWith []string `json:"shared_with,omitempty"`
	// OfferMCPToShared offers what the app offers beyond its page over MCP to
	// the people it is shared with, each with a key of their own, on their own
	// records, as the page does (apps/customapps/app_mcp.go). Off by default:
	// a call runs the app's scripts as the owner, with the owner's
	// connections, and an outside client can call far more often than a
	// person clicks. The owner's call. Deployment-local, cleared on export.
	OfferMCPToShared bool `json:"offer_mcp_to_shared,omitempty"`
	// Maintainers are the people (usernames) who keep the app working for
	// its owner: they change its sections and wording through Builder, in
	// the owner's copy, and every save keeps the version it replaced under
	// their name. Its scripts, page code, sharing and settings stay the
	// owner's (docs/design/app-maintainers.md). Naming one also shares the
	// app with them. Deployment-local, cleared on export.
	Maintainers []string `json:"maintainers,omitempty"`
	// Managers are the people (usernames) the owner trusts to run the app for
	// its users: they get what the app keeps for managers (an action, a data
	// source or a section marked managers_only), and its scripts see them as
	// caller_role "manager" (Role). Like Maintainers, naming one shares the
	// app with them, and they are deployment-local, cleared on export.
	Managers []string `json:"managers,omitempty"`
	// Checks are what the app is supposed to do, as tests that live with it:
	// written as each feature is built, run on every save, and a save that
	// breaks one that passed is refused (docs/design/app-checks.md). They
	// travel with the app.
	Checks []appcheck.Check `json:"checks,omitempty"`
	// DataOwner is whose name a PrivateDB app's database file was made under,
	// set when the app moves to someone else, so its data stays where it is
	// rather than the new owner's name pointing at an empty file. Read through
	// PrivateDBOwner. Deployment-local, cleared on export.
	DataOwner string `json:"data_owner,omitempty"`
	// PublicToken, when non-empty, publishes the app at /apps/pub/<token>/ as a
	// STATELESS, read/compute-only CAPABILITY URL: anyone with the (unguessable)
	// link loads the page and runs its data sources — in the OWNER's sandbox,
	// input via query params — but nothing is stored and every write endpoint is
	// refused. The token IS the access control; unpublishing clears it and
	// revokes the link. Regenerated on each publish. Deployment-local — cleared
	// on export.
	PublicToken string `json:"public_token,omitempty"`
	Created     string `json:"created"`
	Updated     string `json:"updated"`
	// ChangeNote is the author's one-line reason for the edit that PRODUCED this
	// revision ("added a city filter", "fixed the empty-array bug"). It travels
	// into history with the spec, so the revision listing reads as intent rather
	// than as a column of verbs, and a later author — a different session, a
	// different agent — can tell a deliberate choice from an accident before
	// undoing it. Cleared by any edit that gives no note: a note that outlives
	// the revision it described would describe the wrong one.
	ChangeNote string `json:"change_note,omitempty"`
	// ChangedBy is who made this revision (the owner, or a maintainer), and
	// ChangedVia the agent that made it for them ("Builder", "Anvil"), empty
	// for a change the person made themselves. The app's history
	// (orchestrate/app_history.go) commits each person's work under their
	// own name and credits the agent. Unset is the owner, by their own hand.
	// Bookkeeping: neither changes what the app serves or how it is tested.
	ChangedBy  string `json:"changed_by,omitempty"`
	ChangedVia string `json:"changed_via,omitempty"`
	// Notes is the author's standing account of the app, for whoever revises it
	// next: what it is for, the decisions made and why, and what the owner asked
	// for that is not done. Rewritten as a whole, never appended, bounded by
	// AppNotesCap. ChangeNote is the per-revision half of this; Notes is the
	// per-app half. Part of the app's shape — it travels with an export.
	Notes string `json:"notes,omitempty"`
	// Schema is the wire schema the spec was last saved under (appSpecSchema).
	Schema int `json:"schema,omitempty"`
	// RecordFields is the record schema DERIVED from the sections at save time:
	// field name → the form type that writes it ("text", "number", "select"...),
	// or "column" for a field a table reads that no form writes, or "key" for
	// the record key. Nothing declares it; the host computes it so a later
	// author can see what the records look like without parsing the sections,
	// and so an update that drops a field can be checked against the records
	// that still carry it before it strands them.
	RecordFields map[string]string `json:"record_fields,omitempty"`
	// Sample is the last example-record set an author handed to test or verify,
	// kept on the app so the next run — and the auto-check on every save —
	// exercises the same form→record→data-source chain without inventing
	// records again. It doubles as documentation of what a record holds. Part
	// of the app's shape: it exports.
	Sample []map[string]any `json:"sample,omitempty"`
	// Verify is the last verify outcome, pinned to the revision it ran against.
	// Verify used to print "if you updated after this, this report is about the
	// OLD revision" and trust the author to remember; nothing stored the answer,
	// so a get could not say whether the app serving now had ever passed, and an
	// author who batched an update and a verify shipped the unverified one.
	// Deployment-local — a browser load on one host says nothing about another —
	// so export and import both clear it.
	Verify *AppVerifyState `json:"verify,omitempty"`
}

// AppVerifyState records one verify run. Against is the Updated stamp of the
// spec it checked — the same value the tool results call "revision" — so a
// reader compares it with the spec's current Updated to know whether the
// verdict still describes what is serving.
type AppVerifyState struct {
	At      string `json:"at"`
	Against string `json:"against"`
	Pass    bool   `json:"pass"`
	// Summary is the verdict line, short enough to quote in a listing.
	Summary string `json:"summary,omitempty"`
}

// Current reports whether the verdict describes the spec as it is now.
func (v *AppVerifyState) Current(spec AppSpec) bool {
	return v != nil && v.Against != "" && v.Against == spec.Updated
}

// VerifyStatus renders the spec's verify standing in one clause, for a tool
// result or a listing: never verified, verified against an earlier revision,
// or a current PASS/FAIL. The phrasing names the action to take, since the
// point of storing the state is that the author no longer has to remember.
func (s AppSpec) VerifyStatus() string {
	v := s.Verify
	switch {
	case v == nil:
		return "never verified: run app_def(action=\"verify\") before telling the user it is ready"
	case !v.Current(s):
		verdict := "FAIL"
		if v.Pass {
			verdict = "PASS"
		}
		return "last verify (" + verdict + ", " + v.At + ") was against an EARLIER revision (" + v.Against + "); the revision serving now (" + s.Updated + ") is unverified: run verify again"
	case v.Pass:
		return "verified PASS at " + v.At + " against this revision"
	default:
		return "verified FAIL at " + v.At + " against this revision: " + v.Summary
	}
}

// RecordVerify stores a verify outcome for THIS revision (Against = the
// spec's Updated stamp) WITHOUT touching Updated or history. It has to bypass
// SaveAppSpecAs: that stamps Updated on every write, and a verdict pinned to
// a stamp that the act of storing it just changed would be stale the moment
// it landed. The saved hooks are skipped too — a verdict changes nothing a
// schedule reconciles against. The receiver is read for its identity and its
// revision only; the stored row is what gets the verdict.
func (s AppSpec) RecordVerify(pass bool, summary string) bool {
	db := appSpecStore(s.Owner)
	if db == nil {
		return false
	}
	var stored AppSpec
	if !db.Get(AppSpecTable, s.Slug, &stored) {
		return false
	}
	stored.Verify = &AppVerifyState{
		At:      time.Now().UTC().Format(time.RFC3339),
		Against: s.Updated,
		Pass:    pass,
		Summary: strings.TrimSpace(summary),
	}
	db.Set(AppSpecTable, s.Slug, stored)
	return true
}

// AppSetting is one tunable an app declares. Type is one of "string" (the
// default), "number", "toggle" or "choice" (Options lists the values). Default
// is the value every script sees until someone sets one; it is a string
// because that is what an environment variable is. Scope decides where a set
// value lives for a SHARED app: "owner" (the default) is one value everybody
// gets, for things that run against the owner's credentials — which repo,
// which calendar; "user" is a value per person, stored beside their own copy
// of the records — their city, their units. Min/Max bound a number when
// Max > Min; both zero means unbounded (a pointer would not survive gob).
type AppSetting struct {
	Name    string   `json:"name"`
	Label   string   `json:"label,omitempty"`
	Type    string   `json:"type,omitempty"`
	Default string   `json:"default,omitempty"`
	Help    string   `json:"help,omitempty"`
	Scope   string   `json:"scope,omitempty"`
	Options []string `json:"options,omitempty"`
	Min     int      `json:"min,omitempty"`
	Max     int      `json:"max,omitempty"`
}

// UnmarshalJSON reads min and max quoted or not. A model writing app.json
// quotes them more often than not, since default beside them is a string, and
// a strict int made that a whole-file decode error at the first run instead of
// a number. Anything that is not a whole number is still refused, by name.
func (s *AppSetting) UnmarshalJSON(b []byte) error {
	type plain AppSetting
	var raw struct {
		plain
		Min json.RawMessage `json:"min,omitempty"`
		Max json.RawMessage `json:"max,omitempty"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*s = AppSetting(raw.plain)
	var err error
	if s.Min, err = settingBound("min", raw.Min); err != nil {
		return err
	}
	s.Max, err = settingBound("max", raw.Max)
	return err
}

// settingBound reads one of a setting's bounds: a number, a quoted number, or
// absent (zero).
func settingBound(field string, v json.RawMessage) (int, error) {
	txt := strings.TrimSpace(string(v))
	if txt == "" || txt == "null" {
		return 0, nil
	}
	if strings.HasPrefix(txt, `"`) {
		var q string
		if err := json.Unmarshal(v, &q); err != nil {
			return 0, err
		}
		if txt = strings.TrimSpace(q); txt == "" {
			return 0, nil
		}
	}
	if n, err := strconv.Atoi(txt); err == nil {
		return n, nil
	}
	if f, err := strconv.ParseFloat(txt, 64); err == nil && f == float64(int(f)) {
		return int(f), nil
	}
	return 0, fmt.Errorf("setting %s must be a whole number, got %s", field, string(v))
}

// PerUser reports whether a set value of this setting is one person's own
// (Scope "user") rather than the owner's, shared by every user of the app.
func (s AppSetting) PerUser() bool { return strings.EqualFold(strings.TrimSpace(s.Scope), "user") }

// AppDataSource is a script-backed data endpoint for a custom app: a sandboxed
// script (python by default) that COMPUTES the JSON a table/display section
// renders, instead of the generic record store. It receives the app's stored
// records (JSON) plus the request's query params as environment variables, and
// must print a JSON value to stdout — an array for a table, an object for a
// display. The script may reach out via the gohort sandbox hook (capabilities
// like "fetch", "log") so it can pull + transform external data (an API,
// Confluence, ...). Owner-only: custom apps are per-owner, and the script runs in
// the owner's sandbox with the owner's network gate.
type AppDataSource struct {
	Name         string   `json:"name"`                   // referenced by a section's source_script
	Language     string   `json:"language,omitempty"`     // "python" (default) | "bash"
	Script       string   `json:"script"`                 // the script body
	Capabilities []string `json:"capabilities,omitempty"` // sandbox hook caps: fetch, log, browse_page, fetch_via:<cred>
	// Reads is the part of the records the script is handed, by the same
	// query the page uses (core/recquery): nil hands it every record, as
	// before. docs/design/app-record-queries.md.
	Reads *recquery.Query `json:"reads,omitempty"`
	// Inputs names the query params the data source reads, each with what to
	// give it, as AppAction.Inputs: the app's agent reads every data source
	// as a tool in the app's chat, and is asked for exactly these.
	Inputs map[string]string `json:"inputs,omitempty"`
	// Expose offers the data source as a read tool (read_<slug>_<name>)
	// beyond the app's page and chat, as AppAction.Expose does an action.
	Expose bool `json:"expose,omitempty"`
	// ManagersOnly keeps the data source for the app's owner and managers
	// (AppAction.ManagersOnly): anyone else asking for it is refused.
	ManagersOnly bool `json:"managers_only,omitempty"`
}

// AppAction is a script-backed custom-app action: a sandboxed script a button
// fires. Like AppDataSource it receives the app's stored records (env var
// `records`, JSON) + request params, but it prints a JSON OBJECT to stdout:
// {message?: string, records?: [...]}. The FRAMEWORK upserts any returned records
// into the app's store (so the result reaches the viewer — the script never
// writes the store itself, which keeps the no-workspace-divergence footgun shut)
// and shows the message. The write-side counterpart to AppDataSource.
type AppAction struct {
	Name         string   `json:"name"`                   // referenced by the button (action/<name>)
	Label        string   `json:"label,omitempty"`        // button text (default: humanized name)
	Desc         string   `json:"desc,omitempty"`         // optional sub-label
	Language     string   `json:"language,omitempty"`     // "python" (default) | "bash"
	Script       string   `json:"script"`                 // the script body
	Capabilities []string `json:"capabilities,omitempty"` // sandbox hook caps
	// Reads is the part of the records the script is handed (AppDataSource
	// .Reads): nil, every record.
	Reads   *recquery.Query `json:"reads,omitempty"`
	Confirm string          `json:"confirm,omitempty"` // optional confirm prompt before firing
	// Inputs names the values the action reads beyond the records, each with
	// what to give it ("folder": "the case folder to fetch into"). The page
	// sends them in app.action's body; the app's agent, which gets every
	// action as a tool in the app's chat, is asked for them as the tool's
	// parameters. An action with none takes nothing from the agent.
	Inputs map[string]string `json:"inputs,omitempty"`
	// Expose offers the action as a tool beyond the app's page and chat: to
	// the owner's other agents, which get it when it is ticked in their tools,
	// and to the owner's MCP clients. A call runs the action as a click by the
	// owner would (the same script, records and settings). One with a Confirm
	// prompt asks before an agent's call runs, and is refused over MCP, where
	// nobody here is asked. The page and the app's own chat have every action
	// either way.
	Expose bool `json:"expose,omitempty"`
	// ManagersOnly keeps the action for the app's owner and managers: its
	// button is not on the page an ordinary user sees, a call from one is
	// refused by the host, and the app's chat agent does not get it while
	// answering one. A script that should behave differently by person
	// reads caller_role instead.
	ManagersOnly bool `json:"managers_only,omitempty"`
	// Schedule, when set, makes this action ALSO fire unattended on a timer, with
	// no human clicking it — the seam that lets a custom app keep itself fresh
	// (dashboard / tracker) while nobody has it open. Each fire runs the script in
	// the OWNER's sandbox and upserts the records it returns, identical to a button
	// click (a tracker returns a new-id record to append a row; a dashboard returns
	// a fixed-id record to replace the snapshot). The host registers a
	// ScheduledTrigger per scheduled action on spec save. Part of the app's SHAPE
	// (it exports); the registered trigger is deployment-local and re-registered on
	// import, and only for ENABLED apps, so an imported app runs no unattended
	// script before its owner has reviewed it.
	Schedule *AppSchedule `json:"schedule,omitempty"`
}

// AppSchedule is the cadence for a self-updating AppAction. Exactly one of
// IntervalSeconds / Cron is set. It rides on the unified trigger engine
// (core/trigger.go) as target_kind "customapp_action" — not a parallel
// scheduler, so a scheduled action shows up in the same admin trigger surface as
// every other standing trigger.
type AppSchedule struct {
	IntervalSeconds int    `json:"interval_seconds,omitempty"` // fixed cadence (floored, see MinAppScheduleSeconds)
	Cron            string `json:"cron,omitempty"`             // NextCronOccurrence spec, e.g. "FRI 21:30"
	// MaxIdleDays pauses the schedule after N days with no page view, so a tracker
	// nobody looks at stops burning the sandbox. 0 = never pause. A page load
	// touches the app's last-viewed stamp and re-arms a paused schedule.
	MaxIdleDays int `json:"max_idle_days,omitempty"`
	// Setting names one of the app's owner settings that says when the action
	// runs, so moving a morning refresh from 6:00 to 7:00 is a change on the
	// Settings page rather than a Builder turn. Its value is read by
	// ScheduleFromSetting and, when it reads, replaces IntervalSeconds/Cron;
	// one that does not read falls back to them.
	Setting string `json:"setting,omitempty"`
}

// ScheduleFromSetting reads a setting's value as when a scheduled action runs:
// a time of day ("06:00", daily), a schedule in NextCronOccurrence's form
// ("MON,FRI 09:00", "weekdays 07:30"), a whole number of minutes ("30"), or a
// whole number with its unit ("45s", "45 seconds", "5m", "2 hours"). Every
// cadence is floored to MinAppScheduleSeconds. A bare number stays minutes:
// it is what owners have saved, and reading it as seconds would change their
// apps. Exactly one of secs and cron is set when err is nil.
func ScheduleFromSetting(v string) (secs int, cron string, err error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, "", fmt.Errorf("no time is set")
	}
	if m := settingCadence.FindStringSubmatch(strings.ToLower(v)); m != nil {
		n, _ := strconv.Atoi(m[1])
		if n <= 0 {
			return 0, "", fmt.Errorf("%q is not a cadence", v)
		}
		unit := 60
		switch m[2] {
		case "s", "sec", "secs", "second", "seconds":
			unit = 1
		case "h", "hr", "hrs", "hour", "hours":
			unit = 3600
		}
		secs = n * unit
		if secs < MinAppScheduleSeconds {
			secs = MinAppScheduleSeconds
		}
		return secs, "", nil
	}
	if !strings.Contains(v, " ") {
		v = "daily " + v
	}
	if _, cerr := NextCronOccurrence(v, time.Now()); cerr != nil {
		return 0, "", fmt.Errorf("%q is not a time like 06:00, a schedule like MON,FRI 09:00, a number of minutes, or a number with its unit like 45s", strings.TrimPrefix(v, "daily "))
	}
	return 0, v, nil
}

// settingCadence is a cadence a setting gives as a number: bare (minutes) or
// with its unit.
var settingCadence = regexp.MustCompile(`^(\d+)\s*(|s|sec|secs|second|seconds|m|min|mins|minute|minutes|h|hr|hrs|hour|hours)$`)

// MinAppScheduleSeconds floors a background action's cadence: the same 30
// seconds as the trigger engine's floor (minTriggerInterval) and a watch's, so
// an app polling an outside system (a tracker's issues) can look live. A run
// costs about a tenth of a second of sandbox start and script (measured
// 2026-12-10), and a trigger re-arms only when its fire ends, so a slow run
// delays the next rather than piling up. It was 300.
const MinAppScheduleSeconds = 30

// Scheduled reports whether this schedule actually fires (nil-safe: an action
// with no Schedule returns false).
func (s *AppSchedule) Scheduled() bool {
	return s != nil && (s.IntervalSeconds > 0 || s.Cron != "" || strings.TrimSpace(s.Setting) != "")
}

// OpenCustomAppDB returns the dedicated private database for one custom app,
// used when its AppSpec.PrivateDB is set. Keyed by slug plus a short hash of the
// owner so two owners' same-slug apps never share a file. Returns nil when the
// private-DB opener isn't wired (non-serve context) — callers fall back to the
// shared customapps store.
// PrivateDBOwner is the owner a PrivateDB app's database file is named for:
// the one it was made under, which a move to a new owner does not change.
func (s AppSpec) PrivateDBOwner() string {
	if s.DataOwner != "" {
		return s.DataOwner
	}
	return s.Owner
}

func OpenCustomAppDB(owner, slug string) Database {
	return OpenAppDB(customAppDBName(owner, slug))
}

// OwnFileByDefault is s, a NEW app, given its own database file
// (docs/design/data-db-folder.md), unless another app already uses the file
// its owner and slug would name (an app moved to another account keeps the
// file it was made under), where it stays in the shared store.
func (s AppSpec) OwnFileByDefault() AppSpec {
	s.PrivateDB = true
	if s.privateDBClaimed() {
		s.PrivateDB = false
	}
	return s
}

// RemovePrivateDB deletes the database file of s, an app being deleted, once
// no other app uses it: closes its handle, removes the file and the link at
// its old path. An app in the shared store has no file of its own.
func (s AppSpec) RemovePrivateDB() error {
	if !s.PrivateDB || strings.TrimSpace(s.Slug) == "" || s.privateDBClaimed() {
		return nil
	}
	return removeAppDB(customAppDBName(s.PrivateDBOwner(), s.Slug))
}

// privateDBClaimed reports whether a stored app has its records in the file
// s would use: s is a new app not yet saved, or one already deleted, so an app
// still stored, s itself included, always keeps its file. Unknown (no account
// list) reads as claimed, so nothing is deleted on a guess.
func (s AppSpec) privateDBClaimed() bool {
	if AuthDB == nil {
		return true
	}
	authDB := AuthDB()
	if authDB == nil {
		return true
	}
	name := customAppDBName(s.PrivateDBOwner(), s.Slug)
	for _, u := range AuthListUsers(authDB) {
		for _, o := range ListAppSpecs(u.Username) {
			if o.PrivateDB && customAppDBName(o.PrivateDBOwner(), o.Slug) == name {
				return true
			}
		}
	}
	return false
}

// customAppDBName derives the logical (and thus file) name for a custom app's
// private DB. The slug stays readable; the owner is folded in as a short hash so
// the name is filesystem-safe and unique per owner regardless of the raw uid.
func customAppDBName(owner, slug string) string {
	sum := sha256.Sum256([]byte(owner))
	return "customapp_" + slug + "_" + hex.EncodeToString(sum[:6])
}

// appSpecStore returns the shared per-owner spec store (RootDB → user:<owner>),
// or nil when RootDB isn't wired yet / owner is empty. Both the authoring tool
// and the host resolve the store here, so they always agree regardless of which
// app's DB bucket they happen to hold.
func appSpecStore(owner string) Database {
	if RootDB == nil || owner == "" {
		return nil
	}
	return UserDB(RootDB, owner)
}

// LoadAppSpec reads one spec by slug for an owner.
func LoadAppSpec(owner, slug string) (AppSpec, bool) {
	db := appSpecStore(owner)
	if db == nil {
		return AppSpec{}, false
	}
	var s AppSpec
	ok := db.Get(AppSpecTable, slug, &s)
	s.Checks = appcheck.Unpack(s.Checks)
	return s, ok
}

// appSpecSavedHooks / appSpecDeletedHooks let a host react to spec lifecycle
// without core knowing what the reaction is (customapps uses them to keep a
// scheduled action's standing trigger in sync). Domain-agnostic: core owns the
// registry, the app supplies the behavior. Registered once at startup.
var (
	appSpecSavedHooks   []func(AppSpec)
	appSpecDeletedHooks []func(owner, slug string)
)

// RegisterAppSpecSavedHook installs a callback fired after every SaveAppSpec.
func RegisterAppSpecSavedHook(fn func(AppSpec)) {
	if fn != nil {
		appSpecSavedHooks = append(appSpecSavedHooks, fn)
	}
}

// A change to what an app owns (an agent, pipeline or machine made for it,
// owning_app), told to whoever keeps the app's history and its approval
// (orchestrate's app_owned.go). Core saves pipelines and machines and does
// not know what an app's history is, so it says what changed and nothing
// more, as RegisterAppSpecSavedHook does for an app's own saves.

var appOwnedChangeHooks []func(owner, slug, kind, name, appEdit string)

// RegisterAppOwnedChangeHook installs fn, called after each save that
// changed what an app owns: kind is "agent", "pipeline" or "machine", and
// appEdit what made the change ("Builder", "Anvil", "import").
func RegisterAppOwnedChangeHook(fn func(owner, slug, kind, name, appEdit string)) {
	if fn != nil {
		appOwnedChangeHooks = append(appOwnedChangeHooks, fn)
	}
}

// appOwnedKeeper counts and deletes what an app owns, for the delete paths
// (the Delete button, Builder's delete), which do not know where it lives.
// Not a delete hook: moving an app to another account deletes the old copy,
// and what it owns must not go with that.
var appOwnedKeeper struct {
	count  func(owner, slug string) string
	delete func(owner, slug string) (gone, kept []string)
}

// RegisterAppOwnedKeeper installs what counts an app's owned items (as a
// phrase, "2 agents and a pipeline", "" for none) and deletes them.
func RegisterAppOwnedKeeper(count func(owner, slug string) string, del func(owner, slug string) (gone, kept []string)) {
	appOwnedKeeper.count, appOwnedKeeper.delete = count, del
}

// AppOwnedCount says what owner's app slug owns, "" for nothing.
func AppOwnedCount(owner, slug string) string {
	if appOwnedKeeper.count == nil {
		return ""
	}
	return appOwnedKeeper.count(owner, slug)
}

// DeleteAppOwned deletes what owner's app slug owns, for a person deleting
// the app: what went, and what was kept and why.
func DeleteAppOwned(owner, slug string) (gone, kept []string) {
	if appOwnedKeeper.delete == nil {
		return nil, nil
	}
	return appOwnedKeeper.delete(owner, slug)
}

// AppOwnedStopped is why kind name, which owner's app slug owns, may not
// run: the app is switched off (by an administrator, or an import waiting
// for its owner's review), and what it owns stops with it. "" when it may
// run, including when the app is gone: an item kept after its app was
// deleted is nobody's to stop.
func AppOwnedStopped(owner, slug, kind, name string) string {
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return ""
	}
	spec, ok := LoadAppSpec(owner, slug)
	if !ok || !spec.Disabled {
		return ""
	}
	app := spec.Name
	if strings.TrimSpace(app) == "" {
		app = slug
	}
	if strings.TrimSpace(name) == "" {
		name = "this " + kind
	}
	return fmt.Sprintf("%s belongs to the app %q, which is switched off, so it does not run until the app is switched back on", name, app)
}

// AppOwnedChanged tells the hooks that owner's app slug's kind name changed.
func AppOwnedChanged(owner, slug, kind, name, appEdit string) {
	if owner == "" || slug == "" {
		return
	}
	for _, fn := range appOwnedChangeHooks {
		fn(owner, slug, kind, name, appEdit)
	}
}

// RegisterAppSpecDeletedHook installs a callback fired after every DeleteAppSpec.
func RegisterAppSpecDeletedHook(fn func(owner, slug string)) {
	if fn != nil {
		appSpecDeletedHooks = append(appSpecDeletedHooks, fn)
	}
}

// SaveAppSpec writes a spec, stamping Owner/Created/Updated. Owner on the spec
// wins; pass it set. No-op return when RootDB isn't available.
func SaveAppSpec(s AppSpec) AppSpec { return SaveAppSpecAs(s, "") }

// SaveAppSpecAs is SaveAppSpec with a note about what is doing the writing,
// filed against the version being REPLACED so an author reading the history
// sees "update" or "replace_function drawBird" next to each entry instead of a
// column of timestamps.
//
// Snapshotting here rather than at each call site is deliberate: history that
// depends on every writer remembering to ask for it is history with holes in
// exactly the sessions that needed it. Only writes that change what the app
// SERVES are kept — toggling an app disabled is not a revision of its
// document, and letting it push one out of the ring would trade a real version
// for a metadata flip. Pass AppSaveNoHistory to suppress (the rollback paths
// do, so a broken revision never gets filed as history).
func SaveAppSpecAs(s AppSpec, reason string) AppSpec {
	return SaveAppSpecBy(s, reason, s.Owner, "")
}

// SaveAppSpecBy is SaveAppSpecAs naming who made the change and the agent
// that made it for them (ChangedBy, ChangedVia). Said by every save rather
// than carried on the app: one loaded and saved again would otherwise keep
// the last saver's name. The plain saves are the owner's own hand.
func SaveAppSpecBy(s AppSpec, reason, by, via string) AppSpec {
	return SaveAppSpecProved(s, reason, by, via, false)
}

// SaveAppSpecProved is SaveAppSpecBy for a caller that can say whether the
// person making the change proved they are an administrator: a request
// through RequestIsAdmin, a turn through its own send (chatTurn.provedAdmin).
// Only such a change to a shared app keeps it shared without approval; the
// other saves take it out of sharing until an administrator approves it.
func SaveAppSpecProved(s AppSpec, reason, by, via string, proved bool) AppSpec {
	s.ChangedBy, s.ChangedVia = strings.TrimSpace(by), strings.TrimSpace(via)
	db := appSpecStore(s.Owner)
	if db == nil {
		return s
	}
	prior, hadPrior := LoadAppSpec(s.Owner, s.Slug)
	if reason != AppSaveNoHistory {
		if hadPrior && specPageChanged(prior, s) {
			PushAppRevision(prior, reason)
		}
	}
	// A shared app's approval covered what it WAS. Its page runs in every
	// viewer's session and its scripts run with the owner's credentials for
	// each of them, so a non-admin owner changing either takes it back out of
	// sharing until an administrator approves the new version. Keeping the
	// flag across edits let an owner swap in anything once the first version
	// had been approved. A change an administrator makes (a maintainer's,
	// sections and wording) is approved by its making, when they proved they
	// are one (SaveAppSpecProved): by the name alone, an admin's schedule or
	// wake, or a maintainer's change to an admin's app, kept it shared.
	changer := firstNonEmpty(s.ChangedBy, s.Owner)
	if hadPrior && prior.Shared && s.Shared && appServesDifferently(prior, s) && !(proved && UserIsAdmin(changer)) {
		s.Shared = false
		Log("[appspec] %s changed shared app %q: unshared until an administrator approves the new version", s.Owner, s.Slug)
	}
	if s.ChangedBy == "" {
		s.ChangedBy = s.Owner
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if s.Created == "" {
		s.Created = now
	}
	s.Updated = now
	s.Schema = appSpecSchema
	// A verdict is pinned to the Updated stamp this save just moved, so a
	// notes or name edit read back as "unverified" on a page that had passed:
	// the create result asks the author to write notes, and the write it asked
	// for then told it to verify again.
	if hadPrior && prior.Verify.Current(prior) && appVerdictCarries(prior, s) {
		v := *prior.Verify
		v.Against = now
		s.Verify = &v
	}
	// Its checks keep their zero values through the store (appcheck.Pack).
	stored := s
	stored.Checks = appcheck.Pack(s.Checks)
	db.Set(AppSpecTable, s.Slug, stored)
	for _, fn := range appSpecSavedHooks {
		fn(s)
	}
	return s
}

// appVerdictCarries reports whether a verify of prior still describes next:
// only the words about the app and its bookkeeping differ. Anything else,
// including a field added later, counts as a change and drops the verdict.
func appVerdictCarries(prior, next AppSpec) bool {
	strip := func(s AppSpec) []byte {
		s.Name, s.Desc, s.Notes, s.ChangeNote = "", "", "", ""
		s.Created, s.Updated, s.Verify, s.Schema = "", "", nil, 0
		s.ChangedBy, s.ChangedVia = "", ""
		b, _ := json.Marshal(s)
		return b
	}
	return bytes.Equal(strip(prior), strip(next))
}

// appServesDifferently reports whether what an app shows or runs changed.
// Everything counts but the words about it, its bookkeeping, who it is shared
// with, its layout, its spending caps and what the host derives: a field added
// later counts until it is named here. Listing what counts instead missed its
// libraries, so an approved app could swap the module every script imports and
// stay shared.
func appServesDifferently(prior, next AppSpec) bool {
	return !bytes.Equal(appServed(prior), appServed(next))
}

// appServed is what s serves, with who shares it, how it reads and what it
// is tested for set aside: the bytes two specs are compared by.
func appServed(s AppSpec) []byte {
	s.Name, s.Desc, s.Notes, s.ChangeNote = "", "", "", ""
	s.Created, s.Updated, s.Verify, s.Schema = "", "", nil, 0
	s.ChangedBy, s.ChangedVia = "", ""
	s.Shared, s.SharedGroups, s.SharedWith, s.PublicToken, s.Disabled = false, nil, nil, "", false
	s.OfferMCPToShared = false
	s.Maintainers, s.Managers = nil, nil
	s.Checks = nil // what the app is tested for, not what it serves
	s.FullWidth, s.Narrow, s.AskDailyUSD, s.AskUserDailyUSD = false, false, 0, 0
	s.RecordFields, s.Sample = nil, nil
	b, _ := json.Marshal(s)
	return b
}

// ListAppSpecs returns every stored spec owned by the user.
func ListAppSpecs(owner string) []AppSpec {
	db := appSpecStore(owner)
	if db == nil {
		return nil
	}
	var out []AppSpec
	for _, k := range db.Keys(AppSpecTable) {
		var s AppSpec
		if db.Get(AppSpecTable, k, &s) {
			s.Checks = appcheck.Unpack(s.Checks)
			out = append(out, s)
		}
	}
	return out
}

// DeleteAppSpec removes a spec by slug for an owner.
func DeleteAppSpec(owner, slug string) {
	if db := appSpecStore(owner); db != nil {
		db.Unset(AppSpecTable, slug)
	}
	DeleteAppRevisions(owner, slug)
	for _, fn := range appSpecDeletedHooks {
		fn(owner, slug)
	}
}

// SchemaVersion reads the stamp with its pre-stamp default.
func (s AppSpec) SchemaVersion() int {
	if s.Schema <= 0 {
		return 1
	}
	return s.Schema
}

// upgradeAppSpec brings a spec written under an earlier schema up to
// appSpecSchema, one step per version. Every step is a pure rewrite of the
// record; nothing here touches storage. It is the import path's seam for a
// meaning change and today has nothing to do, because no meaning has changed
// yet — the point of having it now is that the first change lands in a switch
// arm rather than as a scattered "if the field is empty, assume" in readers.
// A spec from a NEWER schema is returned untouched with ok=false; the caller
// refuses it.
func upgradeAppSpec(s AppSpec) (AppSpec, bool) {
	from := s.SchemaVersion()
	if from > appSpecSchema {
		return s, false
	}
	for v := from; v < appSpecSchema; v++ {
		switch v {
		// case 1: s = upgradeAppSpecV1toV2(s)
		}
	}
	s.Schema = appSpecSchema
	return s, true
}

// NotesCap is the bound on Notes, in runes, for a caller composing a refusal.
func (AppSpec) NotesCap() int { return appNotesCap }

// NotesOver reports by how many runes Notes exceeds the cap; 0 when it fits.
func (s AppSpec) NotesOver() int {
	if n := len([]rune(s.Notes)); n > appNotesCap {
		return n - appNotesCap
	}
	return 0
}

// RecordSample stores an example-record set on the app WITHOUT touching
// Updated or history, the way RecordVerify stores a verdict: a sample is a
// test fixture, not a revision of the document. nil clears.
func (s AppSpec) RecordSample(sample []map[string]any) bool {
	db := appSpecStore(s.Owner)
	if db == nil {
		return false
	}
	var stored AppSpec
	if !db.Get(AppSpecTable, s.Slug, &stored) {
		return false
	}
	stored.Sample = sample
	db.Set(AppSpecTable, s.Slug, stored)
	return true
}

// ManagedBy reports whether user is one of the app's managers. The owner is
// not: they own it.
func (s AppSpec) ManagedBy(user string) bool {
	user = strings.TrimSpace(user)
	if user == "" || strings.EqualFold(user, s.Owner) {
		return false
	}
	for _, m := range s.Managers {
		if strings.EqualFold(strings.TrimSpace(m), user) {
			return true
		}
	}
	return false
}

// Role is what user is to the app: "owner", "manager" (ManagedBy) or
// "user". Scripts see it as caller_role, and the host gives a "user" none of
// what is kept for managers.
func (s AppSpec) Role(user string) string {
	switch {
	case strings.TrimSpace(user) != "" && strings.EqualFold(strings.TrimSpace(user), s.Owner):
		return "owner"
	case s.ManagedBy(user):
		return "manager"
	}
	return "user"
}

// ServesSameAs reports whether s serves what other does: the same page,
// scripts and settings, whoever shares or governs them. A draft in preview
// does not, so what an administrator lends an app stays with the version it
// was lent on.
func (s AppSpec) ServesSameAs(other AppSpec) bool { return !appServesDifferently(s, other) }

// ServedPrint is a short fingerprint of what s serves (ServesSameAs): kept
// beside a lend, so a change to the page or scripts is seen as one later.
func (s AppSpec) ServedPrint() string {
	sum := sha256.Sum256(appServed(s))
	return hex.EncodeToString(sum[:12])
}

// KeysPrint is a short fingerprint of what in s can use the deployment's
// credentials an administrator lends it: its scripts, their libraries and
// settings, and the agent, pipeline and tools it runs. The page is left out,
// and so is the wording on an action or a setting: the page reaches the
// credentials only through scripts that are already there, so a change to
// its sections or text does not pause a lend.
func (s AppSpec) KeysPrint() string {
	actions := make([]AppAction, len(s.Actions))
	for i, a := range s.Actions {
		a.Label, a.Desc, a.Confirm = "", "", ""
		actions[i] = a
	}
	settings := make([]AppSetting, len(s.Settings))
	for i, st := range s.Settings {
		st.Label, st.Help = "", ""
		settings[i] = st
	}
	b, _ := json.Marshal(struct {
		DataSources []AppDataSource
		Actions     []AppAction
		Libraries   map[string]string
		Settings    []AppSetting
		AgentID     string
		PipelineID  string
		OwnTools    bool
	}{s.DataSources, actions, s.Libraries, settings, s.AgentID, s.PipelineID, s.OwnTools})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:12])
}

// MaintainedBy reports whether user is one of the app's maintainers. The
// owner is not: they own it.
func (s AppSpec) MaintainedBy(user string) bool {
	user = strings.TrimSpace(user)
	if user == "" || strings.EqualFold(user, s.Owner) {
		return false
	}
	for _, m := range s.Maintainers {
		if strings.EqualFold(strings.TrimSpace(m), user) {
			return true
		}
	}
	return false
}

// PageCode collects every string in an app's page and sections that carries
// HTML or script: what a Card or Frame renders into the viewer's own session.
// The share review lists it beside the sandboxed scripts, and a maintainer's
// edit may not change it, since it runs for everyone who opens the app.
func (s AppSpec) PageCode() []string {
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case string:
			low := strings.ToLower(t)
			if strings.Contains(low, "<script") || strings.Contains(low, "javascript:") ||
				(strings.Contains(t, "<") && strings.Contains(t, ">") && strings.Contains(low, " on")) ||
				strings.Contains(low, "<iframe") || strings.Contains(low, "<html") || strings.Contains(low, "<style") {
				out = append(out, t)
			}
		case []any:
			for _, e := range t {
				walk(e)
			}
		case map[string]any:
			for k, e := range t {
				if str, ok := e.(string); ok && (k == "html" || k == "srcdoc" || k == "script" || k == "js") && strings.TrimSpace(str) != "" {
					out = append(out, str)
					continue
				}
				walk(e)
			}
		}
	}
	for _, raw := range [][]byte{s.Page, s.Sections} {
		var v any
		if len(raw) > 0 && json.Unmarshal(raw, &v) == nil {
			walk(v)
		}
	}
	return out
}

// CopiedFrom names what an app's own copy was made from (an agent, pipeline,
// machine or tool of its owner's), by id and name, and when
// (docs/design/app-history.md, piece C). The original is not changed by the
// copy, and changes to it no longer reach the app.
type CopiedFrom struct {
	ID   string    `json:"id,omitempty"`
	Name string    `json:"name"`
	At   time.Time `json:"at"`
}

// appRefResolver turns a reference in an app's pipeline or machine to an
// agent, pipeline or machine (kind) into the id of the one it means, the
// app's own first; registered by the app that keeps agents.
var appRefResolver func(owner, slug, kind, ref string) string

// RegisterAppRefResolver installs appRefResolver. An app's copy keeps its
// original's name, so a name inside the app has to mean the app's own: a
// save by Builder or Anvil of an app's pipeline or machine stores each such
// reference as the id of what it resolves to.
func RegisterAppRefResolver(fn func(owner, slug, kind, ref string) string) {
	appRefResolver = fn
}

// appRef is ref resolved for owner's app slug, or ref as it was.
func appRef(owner, slug, kind, ref string) string {
	if appRefResolver == nil || strings.TrimSpace(ref) == "" {
		return ref
	}
	return appRefResolver(owner, slug, kind, ref)
}

// appStageRefs is stages with each agent and machine reference resolved for
// owner's app slug, nested stages included. A copy: the caller's are kept.
func appStageRefs(owner, slug string, stages []PipelineStage) []PipelineStage {
	if len(stages) == 0 {
		return stages
	}
	out := append([]PipelineStage(nil), stages...)
	for i := range out {
		out[i].Agent = appRef(owner, slug, "agent", out[i].Agent)
		out[i].Machine = appRef(owner, slug, "machine", out[i].Machine)
		out[i].Body = appStageRefs(owner, slug, out[i].Body)
	}
	return out
}

// appPhaseRefs is phases with each agent, pipeline and machine reference
// resolved for owner's app slug. A copy: the caller's are kept.
func appPhaseRefs(owner, slug string, phases []MachinePhase) []MachinePhase {
	out := append([]MachinePhase(nil), phases...)
	for i := range out {
		out[i].Agent = appRef(owner, slug, "agent", out[i].Agent)
		out[i].Pipeline = appRef(owner, slug, "pipeline", out[i].Pipeline)
		out[i].Machine = appRef(owner, slug, "machine", out[i].Machine)
	}
	return out
}
