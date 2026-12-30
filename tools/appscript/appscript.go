// Package appscript runs a custom-app script (a data source or an action) as a
// sandboxed shell TempTool. It is the single execution seam shared by the host
// that serves /custom/<slug>/data|action/<name> (apps/customapps) and the
// authoring tool's test action (apps/orchestrate) — so a script a developer
// "tests" runs through byte-identical machinery to the one a user triggers, and
// a test pass can never disagree with production behavior.
//
// It lives in tools/ (a leaf importing core + temptool) rather than core/
// because temptool imports core, and rather than customapps because customapps
// imports orchestrate — either placement would cycle.
package appscript

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/applocal"
	"github.com/cmcoffee/gohort/core/appstores"
	"github.com/cmcoffee/gohort/core/bgrun"
	"github.com/cmcoffee/gohort/core/recquery"
	"github.com/cmcoffee/gohort/core/safefile"
	"github.com/cmcoffee/gohort/core/sandbox"
	"github.com/cmcoffee/gohort/tools/temptool"
)

// Run executes one custom-app script and returns its stdout. The script is just
// a TempTool the framework dispatches on the app owner's behalf: it runs in the
// owner's workspace under the bwrap sandbox, reaches external data only through
// the gohort hook (fetch/log/...), and receives args as environment variables.
// The script file is named per (kind, slug, name) so concurrent apps/scripts
// don't collide in the owner's workspace.
func Run(user string, db Database, slug, kind, name, language, script string, caps []string, args map[string]any) (string, error) {
	return Job{Owner: user, DB: db, Slug: slug, Kind: kind, Name: name, Language: language, Script: script, Caps: caps, Args: args}.Run()
}

// Job is one script run. Caller is who the run is for (the person who
// clicked or is viewing; the owner when empty), which is whose daily
// allowance a model call from the script is charged to.
type Job struct {
	Owner    string
	DB       Database
	Slug     string
	Kind     string
	Name     string
	Language string
	Script   string
	Caps     []string
	Args     map[string]any
	Caller   string
	// CallerKey is the key of the outside client (MCP, HTTP) the run is for,
	// "" for the app's page: a conversation the script continues with its
	// agent is kept per person and key (agenthost.AppThread).
	CallerKey string
	// Libs are the app's shared Python modules (AppSpec.Libraries), which a
	// Python script imports by name.
	Libs map[string]string
	// Spec is the app as the run should see it, for a check of an app not
	// saved yet (a folder's run). Nil: the saved app.
	Spec *AppSpec
	// Interactive is a person waiting on this run: a page loading, a button
	// pressed. Its ask and run_agent then go out in the person's lane rather
	// than waiting behind that same person's chat. A timer's run leaves it
	// false and stays background.
	Interactive bool
	// Long runs the script with no fixed time limit, for an action that may
	// take minutes (a download, an extraction): it is stopped only when it
	// prints nothing for the no-output limit, or would fill the disk, the
	// same limits as an agent's background command (core/bgrun), and
	// OnProgress hears its latest output line every two seconds. Off, the
	// run keeps the ordinary short limit.
	Long bool
	// Ctx stops the run when it ends, a long run or a short one: Stop on
	// work that runs a script many times (a search of the records for the
	// one that breaks a data source) kills the run going, not only the next.
	// Nil: the run has only its limit.
	Ctx        context.Context
	OnProgress func(line string)
	// OnLog hears each gohort.log the script makes (level, message), which
	// otherwise reaches only the server log: a check hands it to the author.
	OnLog func(level, msg string)
	// OnNotify hears that the run sent the person a notice of its own
	// (gohort.notify), so the host does not send a second when it ends.
	OnNotify func()
	// CredentialLend says how the owner lends a credential of theirs to the
	// person a run is for, when that is not the owner (ToolSession
	// .CredentialLend; nil: for reads). OnConnectNeeded hears each
	// credential a call waited on their own account for, so the host can say
	// so where they will read it.
	CredentialLend  func(name string) string
	OnConnectNeeded func(owner, name string)
	// CredentialsOff are the owner's credentials kept out of the app, its
	// owner's own runs included; CredentialUsed hears each of the owner's
	// that a call goes out through, so the app can list what it uses.
	CredentialsOff []string
	CredentialUsed func(name string)
	// DeploymentLend is how an administrator lends the deployment's
	// credentials to the app (ToolSession.DeploymentLend), for every run of
	// the version they were lent on, its owner's included; nil otherwise.
	DeploymentLend func(name string) string
	// Reads is the part of the records the script is handed (the script's
	// declared reads): applied to Args["records"] before it runs. Nil hands
	// it every record. KeyField is what the records are keyed by ("id" when
	// empty).
	Reads    *recquery.Query
	KeyField string
	// Records is the store of the person the run is for, whose records the
	// script's records input was read from: gohort.query searches it too.
	// Nil: DB, as an owner's own run has it. DB is the owner's, so a query
	// over it handed a shared app's caller the owner's records.
	Records Database
	// Check marks a run made by an app check (docs/design/app-checks.md):
	// it reads, and changes nothing outside the run. Every outbound write is
	// refused (ToolSession.CheckRun), and so are the calls whose effects a
	// check cannot hold to scratch data: tools, agents and pipelines (each
	// can act on its own), store commands and actions (they run on the host),
	// and notifications (they reach people). ask, the app's agent with no
	// tools, is allowed.
	Check bool
}

// AppRunAgent and AppRunPipeline answer a script's gohort.run_agent and
// gohort.run_pipeline: one of the app's agents with its tools, or its pipeline
// to the end, under the same daily caps as ask. AppRunAgent also returns what
// the agent's tools made or attached, as paths in the script's folder. Set by
// the custom-apps host; nil, and refused.
var (
	AppRunAgent    func(ctx context.Context, spec AppSpec, caller, agent, prompt string) (string, []string, error)
	AppRunPipeline func(ctx context.Context, spec AppSpec, caller, pipeline, input string) (string, error)
	// AppKnowledgeAdd answers gohort.knowledge_add: a document added to one
	// of the app's own collections. Set by the app that keeps collections;
	// nil, and refused.
	AppKnowledgeAdd func(ctx context.Context, spec AppSpec, caller, collection, title, text string) (string, error)
)

// longRunSecs is the run cap of a script that runs an agent or a pipeline: a
// whole turn with its tools does not fit the ordinary 90 seconds.
const longRunSecs = 300

// AppAsk answers a script's gohort.ask: the app's agent, no tools, the owner
// paying under the app's daily caps. Set by the custom-apps host, which owns
// the caps; nil, and ask is refused.
var AppAsk func(ctx context.Context, spec AppSpec, caller, prompt string, jsonMode bool) (string, error)

// limit is the time the job's script has before it is killed: none for a
// long run, the long limit for one that may run an agent or a pipeline, else
// the ordinary one. As Run sets it.
func (j Job) limit() time.Duration {
	if j.Long {
		return 0
	}
	for _, c := range j.Caps {
		if c == "run_agent" || c == "run_pipeline" {
			return longRunSecs * time.Second
		}
	}
	return temptool.CommandTimeout
}

// Run executes the job.
func (j Job) Run() (string, error) {
	if j.Reads != nil {
		read, err := readsApplied(j.Args, *j.Reads, j.KeyField)
		if err != nil {
			return "", fmt.Errorf("%s %q: its reads: %v", j.Kind, j.Name, err)
		}
		j.Args = read
	}
	user, db, slug, kind, name, language, script, caps, args := j.Owner, j.DB, j.Slug, j.Kind, j.Name, j.Language, j.Script, j.Caps, callerArgs(j.Args)
	ws, err := EnsureWorkspaceDir(user)
	if err != nil {
		return "", fmt.Errorf("workspace: %w", err)
	}
	interp, ext := "python3", "py"
	if l := strings.ToLower(strings.TrimSpace(language)); l == "bash" || l == "sh" {
		interp, ext = "bash", "sh"
	}
	scriptName := fmt.Sprintf("%s_%s_%s.%s", kind, SanitizeName(slug), SanitizeName(name), ext)
	if caps == nil {
		caps = []string{"fetch", "log"} // sensible default: read external data + log
	} else if onlyAddedCaps(caps) {
		// Naming a tool to call is a grant on top of the defaults, not instead
		// of them: a script that declared tool:get_weather to reuse the
		// owner's forecast must not lose fetch for everything else it reads.
		caps = append([]string{"fetch", "log"}, caps...)
	}
	// Auto-grant fetch_via for every credential the app OWNER may use. A custom-
	// app script always runs in the owner's context (handleData/handleAction pass
	// the owner as `user`), and the owner can already call fetch_via on these
	// credentials from a hand-authored temptool — so an app data source shouldn't
	// have to redeclare capabilities:["fetch_via:<cred>"] just to reach one. The
	// omission failed SILENTLY: the hook denied fetch_via, the script's try/except
	// swallowed the error, and the panel rendered an empty table that even passed
	// verify (the roster-app trap). fetch_url already reaches a credential-covered
	// host via auto-routing; this brings fetch_via to the same parity. Merged +
	// deduped so an explicit declaration is preserved and never doubled.
	caps = mergeCaps(caps, ownerFetchViaCaps(user))
	// The file stores an admin granted this app: their folders are mounted
	// for the run (read, or read and write), their paths handed over in
	// GOHORT_STORES for gohort.store_path, and the app may ask for their
	// commands and pulls (the store checks which). See core/appstores.
	var grants []appstores.Grant
	if appstores.Provider != nil {
		grants = appstores.Provider.GrantsFor(j.storeApp())
	}
	// An action may tell the person it ran for something (notify.go); a data
	// source runs on every page load and may not.
	if kind == "action" {
		caps = mergeCaps(caps, []string{"notify"})
	}
	// Both may ask for the app's records in part (gohort.query), and reach
	// its database (gohort.database: a data source reads, an action writes).
	if kind == "action" || kind == "data" {
		caps = mergeCaps(caps, []string{"query", "db"})
	}
	// log reaches no network and no data, and every check hint tells the
	// author to log what an API returned: a script that declared only
	// ["fetch"] lost it with the defaults, and that advice then raised.
	caps = mergeCaps(caps, []string{"log"})
	if len(grants) > 0 {
		caps = mergeCaps(caps, []string{"store_command", "store_action", "store_pull", "store_space"})
		byStore := map[string]appstores.Grant{}
		for _, g := range grants {
			byStore[g.Store] = g
		}
		// A store the app names that is mapped to one of the owner's here
		// (an imported app's) is found under the app's name for it.
		for _, n := range applocal.LoadAppNeeds(user, slug) {
			if n.Kind == "store" && n.Map != "" {
				if g, ok := byStore[n.Map]; ok {
					byStore[n.Name] = g
				}
			}
		}
		b, _ := json.Marshal(byStore)
		args = withArg(args, "GOHORT_STORES", string(b))
	}
	params := map[string]ToolParam{}
	for k := range args {
		params[k] = ToolParam{Type: "string"}
	}
	command := interp + " {workspace_dir}/" + scriptName
	if interp == "python3" && len(j.Libs) > 0 {
		dir, err := deployLibs(ws, slug, j.Libs)
		if err != nil {
			return "", err
		}
		// Ahead of what the sandbox already puts there (the gohort helper).
		command = "PYTHONPATH={workspace_dir}/" + dir + `:"$PYTHONPATH" ` + command
	}
	tt := &TempTool{
		Name:             "app_" + kind + ":" + slug + ":" + name,
		Description:      "custom app " + kind,
		Mode:             "shell",
		ScriptBody:       script,
		ScriptName:       scriptName,
		CommandTemplate:  command,
		HookCapabilities: caps,
		Params:           params,
	}
	for _, g := range grants {
		if g.Path == "" {
			continue // a per-person store with nobody to give a folder of
		}
		if g.Write {
			tt.GrantWrite = append(tt.GrantWrite, g.Path)
		} else {
			tt.GrantRead = append(tt.GrantRead, g.Path)
		}
	}
	for _, c := range caps {
		// A long run has no fixed limit to raise.
		if (c == "run_agent" || c == "run_pipeline") && !j.Long {
			tt.TimeoutSec = longRunSecs
		}
	}
	sess := &ToolSession{
		Username:     user,
		WorkspaceDir: ws,
		DB:           db,
		// The owner is acting in their own app — allow the hook's fetch/browse to
		// reach the network (the sandbox itself stays network-isolated).
		Network: NewNetworkConnector(false),
	}
	base := context.Background()
	if j.Ctx != nil {
		base = j.Ctx
	}
	// Its reply is read by the app, not shown to a model: kept whole rather
	// than trimmed to a model's view (tools/temptool parsed_output.go).
	base = temptool.WithParsedOutput(base)
	sess.Ctx = base
	if j.Interactive {
		sess.Ctx = WithRunLane(base, LaneInteractive)
	}
	caller := strings.TrimSpace(j.Caller)
	if caller == "" {
		caller = user
	}
	j.credentialsFor(sess, user, caller, slug)
	// What the app's names mean here (an imported app's mappings): its
	// credentials and the tools it calls.
	sess.CredentialAlias = applocal.AppCredentialAlias(user, slug)
	sess.CallTool = func(name string, args map[string]any) (string, error) {
		to, off := applocal.AppNeedAlias(user, slug, "tool", name)
		if off {
			return "", applocal.AppNeedRefusal(user, slug, "tool", name)
		}
		return temptool.CallToolForScript(sess, to, args)
	}
	app := func() (AppSpec, error) {
		if j.Spec != nil {
			return *j.Spec, nil
		}
		spec, ok := LoadAppSpec(user, slug)
		if !ok {
			return AppSpec{}, fmt.Errorf("no app %q", slug)
		}
		return spec, nil
	}
	// The model hooks run on the context of the session they are called on. A
	// long run calls them on its own session, whose context carries the run's
	// activity, so an agent or pipeline the script is waiting on keeps the run
	// alive while it works.
	bindModel := func(s *ToolSession) {
		s.Ask = func(prompt string, jsonMode bool) (string, error) {
			if AppAsk == nil {
				return "", fmt.Errorf("ask is not available here")
			}
			spec, err := app()
			if err != nil {
				return "", err
			}
			return AppAsk(s.Context(), spec, caller, prompt, jsonMode)
		}
		s.RunAgent = func(agent, prompt, thread string, fresh bool) (string, []string, error) {
			if AppRunAgent == nil {
				return "", nil, fmt.Errorf("run_agent is not available here")
			}
			spec, err := app()
			if err != nil {
				return "", nil, err
			}
			ctx := agenthost.WithAppThread(s.Context(), agenthost.AppThread{Name: thread, Key: j.CallerKey, Fresh: fresh})
			return AppRunAgent(ctx, spec, caller, agent, prompt)
		}
		s.RunPipeline = func(pipeline, input string) (string, error) {
			if AppRunPipeline == nil {
				return "", fmt.Errorf("run_pipeline is not available here")
			}
			spec, err := app()
			if err != nil {
				return "", err
			}
			return AppRunPipeline(s.Context(), spec, caller, pipeline, input)
		}
		s.KnowledgeAdd = func(collection, title, text string) (string, error) {
			if AppKnowledgeAdd == nil {
				return "", fmt.Errorf("knowledge_add is not available here")
			}
			spec, err := app()
			if err != nil {
				return "", err
			}
			return AppKnowledgeAdd(s.Context(), spec, caller, collection, title, text)
		}
	}
	bindModel(sess)
	storeFuncs(sess, j.storeApp())
	if kind == "action" {
		sess.Notify = notifier(caller, user, slug, j.OnNotify)
	}
	if kind == "action" || kind == "data" {
		sess.RecordQuery = j.queryRecords
		sess.AppDatabase = j.appDatabase(kind)
	}
	sess.ScriptLog = j.OnLog
	if j.Check {
		holdToCheck(sess)
	}
	var out string
	if j.Long {
		out, err = j.runLong(sess, tt, args, bindModel)
	} else {
		out, err = temptool.DispatchTempToolDirect(sess, tt, args)
	}
	names := scriptPathNames(ws, scriptName, slug, kind, name, ext)
	out = names.Replace(out)
	if err != nil {
		if msg := names.Replace(err.Error()); msg != err.Error() {
			err = renamedError{msg: msg, err: err}
		}
	}
	return out, err
}

// storeApp is the app this run is, for the file stores: whose app, and who it
// runs for, so a store that gives each person their own folder hands over the
// caller's.
func (j Job) storeApp() appstores.App {
	caller := strings.TrimSpace(j.Caller)
	if caller == "" {
		caller = j.Owner
	}
	return appstores.App{Owner: j.Owner, Slug: j.Slug, Caller: caller}
}

// storeFuncs gives a run's session the store calls, on its own context, so a
// long command or pull reports to (and is stopped with) that run.
func storeFuncs(sess *ToolSession, app appstores.App) {
	if appstores.Provider == nil {
		return
	}
	owner, slug := app.Owner, app.Slug
	// A store the app names means the owner's store it is mapped to here.
	mapped := func(store string) (string, error) {
		to, off := applocal.AppNeedAlias(owner, slug, "store", store)
		if off {
			return "", applocal.AppNeedRefusal(owner, slug, "file store", store)
		}
		return to, nil
	}
	sess.StoreCommand = func(store, folder, command, input string) (string, error) {
		store, err := mapped(store)
		if err != nil {
			return "", err
		}
		return appstores.Provider.RunCommand(sess.Context(), app, store, folder, command, input)
	}
	sess.StoreAction = func(store, command, action string, values map[string]any) (string, error) {
		store, err := mapped(store)
		if err != nil {
			return "", err
		}
		return appstores.Provider.RunAction(sess.Context(), app, store, command, action, values)
	}
	sess.StorePull = func(store, item string, replace bool) (string, error) {
		store, err := mapped(store)
		if err != nil {
			return "", err
		}
		return appstores.Provider.Pull(sess.Context(), app, store, item, replace)
	}
	if sr, ok := appstores.Provider.(appstores.SpaceReader); ok {
		sess.StoreSpace = func(store string) (int64, int64, int64, error) {
			store, err := mapped(store)
			if err != nil {
				return 0, 0, 0, err
			}
			sp, err := sr.Space(app, store)
			return sp.Used, sp.Cap, sp.Left, err
		}
	}
}

// withArg is args with one more, in a copy, so the caller's map is left as it
// was.
// callerArgs is args without the names a caller may not choose. A run's
// arguments come from whoever reached the app (its page's query string and
// body, its MCP and HTTP API, an agent's inputs) and become the script's
// environment, so a name like BASH_ENV or GOHORT_HOOK_PATH would run a
// caller's command, or mount a host path, with the owner's reach
// (sandbox.CallerEnvNameRefused). Dropped before the run adds its own
// GOHORT_STORES, so a caller cannot supply one for an app with no stores.
func callerArgs(args map[string]any) map[string]any {
	out := make(map[string]any, len(args))
	for k, v := range args {
		if sandbox.CallerEnvNameRefused(k) {
			continue
		}
		out[k] = v
	}
	return out
}

func withArg(args map[string]any, k string, v any) map[string]any {
	out := make(map[string]any, len(args)+1)
	for key, val := range args {
		out[key] = val
	}
	out[k] = v
	return out
}

// runLong runs the script under the background-run limits. The session has no
// conversation to deliver into, so the run never detaches: it stays here, as
// the caller's own job, with the fixed limit replaced by the no-output and disk
// limits. The script's hooks (call_tool, ask, run_agent) ride the session the
// run is handed, which outlives nothing but has the job's context.
func (j Job) runLong(sess *ToolSession, tt *TempTool, args map[string]any, bindModel func(*ToolSession)) (string, error) {
	return bgrun.BackgroundRun{Tool: tt.Name, Run: func(work *ToolSession) (string, error) {
		work.CallTool = func(name string, a map[string]any) (string, error) {
			return temptool.CallToolForScript(work, name, a)
		}
		bindModel(work)
		work.Notify = sess.Notify
		work.ScriptLog = sess.ScriptLog
		// The app's records and database, as the short run has them: left
		// off, an action that ran long found neither (gohort.query and
		// gohort.database answered that they were not for its kind).
		work.RecordQuery = sess.RecordQuery
		work.AppDatabase = sess.AppDatabase
		storeFuncs(work, j.storeApp())
		// The long run works on a session of its own, so a check holds it
		// as well, after everything above has been bound.
		if j.Check {
			holdToCheck(work)
		}
		if j.OnProgress != nil {
			if act := bgrun.RunActivityFrom(work.Context()); act != nil {
				stop := make(chan struct{})
				defer close(stop)
				go func() {
					tick := time.NewTicker(2 * time.Second)
					defer tick.Stop()
					for {
						select {
						case <-stop:
							return
						case <-tick.C:
							if line := act.Summary(); line != "" {
								j.OnProgress(line)
							}
						}
					}
				}()
			}
		}
		return temptool.DispatchTempToolDirect(work, tt, args)
	}}.Start(sess)
}

// scriptPathNames maps where a script and its libraries are staged to run to
// the names its author knows them by, for the output and errors that come back.
//
// The staged copy sits at the owner's workspace root under a generated name
// (data_<app>_<name>.py), which is not in the author's own workspace and is
// named nowhere they wrote: a traceback pointing there sent an author to cd
// into a directory it could not reach, then search the disk for the file. The
// folder layout is fixed (data/, actions/, lib/), so the names are known.
func scriptPathNames(ws, scriptName, slug, kind, name, ext string) *strings.Replacer {
	dir := kind
	switch kind {
	case "data":
		dir = "data"
	case "action":
		dir = "actions"
	}
	shown := dir + "/" + name + "." + ext
	libDir := filepath.Join(".applib", SanitizeName(slug)) + "/"
	// Longest first: the full staged path before its bare file name.
	return strings.NewReplacer(
		filepath.Join(ws, scriptName), shown,
		filepath.Join(ws, libDir)+"/", "lib/",
		libDir, "lib/",
		scriptName, shown,
	)
}

// renamedError is an error whose text names the author's paths, still
// unwrapping to what the run returned.
type renamedError struct {
	msg string
	err error
}

func (e renamedError) Error() string { return e.msg }
func (e renamedError) Unwrap() error { return e.err }

// ownerFetchViaCaps returns a fetch_via:<name> capability for every credential
// the owner may use (their own + globals they're permitted). Empty owner → none.
func ownerFetchViaCaps(owner string) []string {
	if strings.TrimSpace(owner) == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		out = append(out, "fetch_via:"+name)
	}
	for _, c := range Secure().ListUser(owner) {
		add(c.Name)
	}
	for _, c := range Secure().List() {
		// Skip credentials another configuration owns. fetch_via IS a
		// declaring capability, so a secured credential is legitimately
		// usable this way — but the peer key is not a user capability at
		// all. It is an admin resource-sharing arrangement that appears
		// and disappears with its peer, and a script declared against it
		// stops working the day the peer is forgotten.
		if c.ManagedElsewhere() {
			continue
		}
		if Secure().UserMayUse(c, owner) {
			add(c.Name)
		}
	}
	return out
}

// mergeCaps concatenates two capability lists, dropping duplicates and empties so
// an explicitly-declared cap is preserved but never doubled.
func mergeCaps(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, c := range append(append([]string{}, a...), b...) {
		c = strings.TrimSpace(c)
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}

// SanitizeName reduces a slug/name to a safe filename fragment (alnum + _).
func SanitizeName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	return b.String()
}

// onlyAddedCaps reports a capability list made only of grants that add to the
// defaults rather than replace them: "tool:<name>", "ask", "run_agent" and
// "run_pipeline".
func onlyAddedCaps(caps []string) bool {
	if len(caps) == 0 {
		return false
	}
	for _, c := range caps {
		if !strings.HasPrefix(c, "tool:") && c != "ask" && c != "run_agent" && c != "run_pipeline" && c != "knowledge_add" {
			return false
		}
	}
	return true
}

// deployLibs writes an app's library modules into their own directory in the
// workspace, <ws>/.applib/<slug>/, and removes any the app no longer has.
// Their own directory, not the workspace root where the scripts land: a
// module there would overwrite a file of the owner's by that name, and two
// apps' engine.py would overwrite each other. Returns the directory relative
// to the workspace.
func deployLibs(ws, slug string, libs map[string]string) (string, error) {
	rel := filepath.Join(".applib", SanitizeName(slug))
	dir := filepath.Join(ws, rel)
	// All of it through the workspace as its root: the workspace is the
	// app's scripts' own folder, so .applib, or the folder in it, may be a
	// link a script left, and a write, a list or a removal through it would
	// reach wherever it pointed.
	if err := safefile.MkdirAllIn(ws, dir, 0o700); err != nil {
		return "", fmt.Errorf("app libraries: %w", err)
	}
	for name, src := range libs {
		if name == "" || strings.ContainsAny(name, `/\.`) {
			return "", fmt.Errorf("app library %q: not a module name", name)
		}
		p := filepath.Join(dir, name+".py")
		if have, err := safefile.ReadFileIn(ws, p); err == nil && string(have) == src {
			continue
		}
		// Written aside and renamed in, so a script of the app running at the
		// same moment imports the old module or the new one, never half.
		tmp := filepath.Join(dir, name+"."+UUIDv4()+".tmp")
		f, err := safefile.OpenFileIn(ws, tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return "", fmt.Errorf("app library %q: %w", name, err)
		}
		_, werr := f.WriteString(src)
		cerr := f.Close()
		if werr != nil || cerr != nil {
			safefile.RemoveIn(ws, tmp)
			return "", fmt.Errorf("app library %q: could not write it", name)
		}
		if err := safefile.RenameIn(ws, tmp, p); err != nil {
			safefile.RemoveIn(ws, tmp)
			return "", fmt.Errorf("app library %q: %w", name, err)
		}
	}
	entries, _ := safefile.ReadDirIn(ws, dir)
	for _, e := range entries {
		n := e.Name()
		if strings.HasSuffix(n, ".py") {
			if _, keep := libs[strings.TrimSuffix(n, ".py")]; !keep {
				safefile.RemoveIn(ws, filepath.Join(dir, n))
			}
		}
	}
	return rel, nil
}

// checkRefusal answers a call an app check's run may not make.
func checkRefusal(what string) error {
	return fmt.Errorf("not in a check: %s can act on its own (send, change, run), which a check cannot hold to its scratch data. A check reads; test this part by hand", what)
}

// holdToCheck makes sess an app check's run: no outbound writes, and none of
// the calls that act beyond the run.
func holdToCheck(sess *ToolSession) {
	sess.CheckRun = true
	sess.CallTool = func(name string, _ map[string]any) (string, error) {
		return "", checkRefusal("calling the tool " + name)
	}
	sess.RunAgent = func(agent, _, _ string, _ bool) (string, []string, error) {
		return "", nil, checkRefusal("running an agent")
	}
	sess.RunPipeline = func(_, _ string) (string, error) {
		return "", checkRefusal("running a pipeline")
	}
	sess.KnowledgeAdd = func(collection, _, _ string) (string, error) {
		return "", checkRefusal("adding to the collection " + collection)
	}
	sess.StoreCommand = func(store, _, command, _ string) (string, error) {
		return "", checkRefusal("the store command " + command)
	}
	sess.StoreAction = func(store, command, action string, _ map[string]any) (string, error) {
		return "", checkRefusal("the store action " + action)
	}
	sess.StorePull = func(store, item string, _ bool) (string, error) {
		return "", checkRefusal("pulling from a store")
	}
	sess.Notify = func(title, _ string) (string, error) {
		return "not sent: a check notifies nobody (" + title + ")", nil
	}
}

// credentialsFor sets how sess reaches credentials. A run for someone other
// than the owner reaches them as that person: their own first, then the
// owner's as the app lends them, held to reads unless lent for writes
// (docs/design/app-credentials.md); the rest of the run stays the owner's. A
// write that waits for their own account tells the owner once and the host
// (OnConnectNeeded). The owner's own runs are left as they are.
func (j Job) credentialsFor(sess *ToolSession, owner, caller, slug string) {
	sess.CredentialUsed = j.CredentialUsed
	sess.DeploymentLend = j.DeploymentLend
	if len(j.CredentialsOff) > 0 {
		denied := map[string]bool{}
		for k, v := range sess.DeniedCredentials {
			denied[k] = v
		}
		for _, n := range j.CredentialsOff {
			denied[n] = true
		}
		sess.DeniedCredentials = denied
	}
	if caller == "" || caller == owner {
		return
	}
	sess.CredentialPerson = caller
	sess.CredentialLend = j.CredentialLend
	sess.CredentialConnectPrompt = func(lender, name string) {
		TellOwnerConnectNeeded(lender, slug, caller, name)
		if j.OnConnectNeeded != nil {
			j.OnConnectNeeded(lender, name)
		}
	}
}

// queryRecords answers the script's gohort.query: over the records of the
// person the run is for (Records), the owner's (DB) when it names no one.
func (j Job) queryRecords(raw string) ([]map[string]any, string, error) {
	q, err := recquery.Parse(raw)
	if err != nil {
		return nil, "", err
	}
	from := j.Records
	if from == nil {
		from = j.DB
	}
	keyField := j.KeyField
	if strings.TrimSpace(keyField) == "" {
		keyField = "id"
	}
	return recquery.Run(ReadRecords(from, j.Slug), keyField, q)
}

// readsApplied is args with its "records" (the JSON list a script reads)
// narrowed to what reads asks for. Args without records are left as they are;
// the caller's map is never changed.
func readsApplied(args map[string]any, reads recquery.Query, keyField string) (map[string]any, error) {
	raw, ok := args["records"].(string)
	if !ok {
		return args, nil
	}
	var recs []map[string]any
	if strings.TrimSpace(raw) != "" {
		d := json.NewDecoder(strings.NewReader(raw))
		d.UseNumber()
		if err := d.Decode(&recs); err != nil {
			return nil, fmt.Errorf("the records are not a JSON list: %v", err)
		}
	}
	if strings.TrimSpace(keyField) == "" {
		keyField = "id"
	}
	page, _, err := recquery.Run(recs, keyField, reads)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(page)
	if err != nil {
		return nil, err
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		out[k] = v
	}
	out["records"] = string(b)
	return out, nil
}
