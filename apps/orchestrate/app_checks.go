package orchestrate

// App checks: what an app is supposed to do, as tests that live with it
// (docs/design/app-checks.md). Builder writes one with each feature; they run
// on app_def test and on every save.
//
// A script check runs one data source or action with records and inputs of its
// own, in a run that writes nothing (appscript.Job.Check): no outbound write,
// no tool, agent or pipeline, no store command, no notification. Its records
// are scratch: a store made for the run and dropped after, so a check never
// reads or changes anyone's data.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/appcheck"
	"github.com/cmcoffee/gohort/core/appdraft"
	"github.com/cmcoffee/gohort/core/bgrun"
	"github.com/cmcoffee/gohort/tools/appscript"
	"github.com/cmcoffee/snugforge/kvlite"

	"github.com/cmcoffee/gohort/core/recquery"
)

// appChecksBudget is how long all of an app's checks may take on one run.
const appChecksBudget = 60 * time.Second

// appChecksAtOnce is how many script checks run side by side.
const appChecksAtOnce = 4

// appCheckResult is one check's outcome.
type appCheckResult struct {
	Name string
	Page bool
	// Ran is false for a check that did not run (the budget ran out, or a
	// page check with no browser); Pass is meaningful only when it ran.
	Ran  bool
	Pass bool
	// Why is what a failing check saw, or why one did not run.
	Why string
}

// appCheckScripts is the app's data sources and actions by name, for
// appcheck.Validate: each under the name given and its slugified form, the
// two ways a check may name one.
func appCheckScripts(spec AppSpec) map[string]bool {
	out := map[string]bool{}
	for _, d := range spec.DataSources {
		out[d.Name], out[slugify(d.Name)] = true, true
	}
	for _, a := range spec.Actions {
		out[a.Name], out[slugify(a.Name)] = true, true
	}
	return out
}

// appCheckScript finds the data source or action a script check names.
func appCheckScript(spec AppSpec, name string) (kind string, ds *AppDataSource, act *AppAction) {
	name = strings.TrimSpace(name)
	for i := range spec.DataSources {
		if spec.DataSources[i].Name == name || slugify(spec.DataSources[i].Name) == slugify(name) {
			return "data", &spec.DataSources[i], nil
		}
	}
	for i := range spec.Actions {
		if spec.Actions[i].Name == name || slugify(spec.Actions[i].Name) == slugify(name) {
			return "action", nil, &spec.Actions[i]
		}
	}
	return "", nil, nil
}

// validateAppChecks refuses checks that cannot run against spec as it is
// about to be saved: the shape (appcheck.Validate), and every script a check
// names still being one of the app's. Run on every save, so an update that
// drops a script a check runs is refused naming the check.
func validateAppChecks(spec AppSpec) error {
	if len(spec.Checks) == 0 {
		return nil
	}
	// A check finds its script the way a run does (appCheckScript: by name
	// or by its slug), so my_cases names the data source my-cases. Checked
	// on the exact names alone, a check that ran was refused at install.
	scripts := appCheckScripts(spec)
	for _, c := range spec.Checks {
		if s := strings.TrimSpace(c.Script); s != "" {
			if kind, _, _ := appCheckScript(spec, s); kind != "" {
				scripts[s] = true
			}
		}
	}
	if err := appcheck.Validate(spec.Checks, scripts); err != nil {
		return fmt.Errorf("NOT SAVED: %v", err)
	}
	for _, c := range spec.Checks {
		if !c.IsAgent() {
			continue
		}
		if strings.TrimSpace(spec.AgentID) == "" {
			return fmt.Errorf("NOT SAVED: check %q asks the app's agent, and the app has none: set agent_id, or make it a script or page check", c.Name)
		}
		if !appCheckNamesAgent(spec, c.Agent) {
			return fmt.Errorf("NOT SAVED: check %q asks the agent %q, which is not the app's (%s): name the app's agent", c.Name, c.Agent, spec.AgentID)
		}
	}
	declared := map[string]bool{}
	for _, name := range spec.SharedCollections {
		declared[name] = true
	}
	for _, c := range spec.Checks {
		for name := range c.Shared {
			if !declared[name] {
				return fmt.Errorf("NOT SAVED: check %q gives shared collection %q, which the app does not declare (shared_collections: %s)", c.Name, name, strings.Join(spec.SharedCollections, ", "))
			}
		}
		for name := range c.Database["global"] {
			if !declared[name] {
				return fmt.Errorf("NOT SAVED: check %q gives global table %q, which the app does not declare (app.json global: [{\"table\": %q}])", c.Name, name, name)
			}
		}
		for _, e := range c.Expect {
			if tier, name, ok := appcheck.TableOf(e.Table); ok && tier == "global" && !declared[name] {
				return fmt.Errorf("NOT SAVED: check %q tests global table %q, which the app does not declare (app.json global: [{\"table\": %q}])", c.Name, name, name)
			}
		}
	}
	return nil
}

// appChecksArg reads the checks an app_def call passes.
func appChecksArg(raw any) ([]appcheck.Check, error) {
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	if err := appcheck.UnknownKeys(b); err != nil {
		return nil, err
	}
	var out []appcheck.Check
	if err := json.Unmarshal(b, &out); err != nil {
		var one appcheck.Check
		if json.Unmarshal(b, &one) != nil {
			return nil, fmt.Errorf("checks must be a list of {name, script, records?, database?, inputs?, expect} or {name, records?, database?, steps}: %v", err)
		}
		out = []appcheck.Check{one}
	}
	return out, nil
}

// runAppChecks runs every check spec keeps, script checks side by side and
// page checks after them, one at a time on the one browser, all of them
// inside appChecksBudget. Page checks drive the page as served, so they run
// only when served is set: spec is the version serving now.
// reportProgress says where the turn's work is, in a short line, to whoever
// waits on it as background work (bgrun.ReportTaskProgress): an Anvil
// install shows it beside its spinner. No-op otherwise.
func (t *chatTurn) reportProgress(line string) {
	if t != nil && t.ctx != nil {
		bgrun.ReportTaskProgress(t.ctx, line)
	}
}

func (t *chatTurn) runAppChecks(spec AppSpec, served ...bool) []appCheckResult {
	pages := len(served) > 0 && served[0]
	results := make([]appCheckResult, len(spec.Checks))
	deadline := time.Now().Add(appChecksBudget)
	slots := make(chan struct{}, appChecksAtOnce)
	var wg sync.WaitGroup
	// How far, for whoever waits on this as background work (an Anvil
	// install): the script checks done of those run, then each page check.
	scripts := 0
	for _, c := range spec.Checks {
		if !c.IsPage() && !c.IsAgent() {
			scripts++
		}
	}
	var finished atomic.Int32
	if scripts > 0 {
		t.reportProgress(fmt.Sprintf("running its checks: 0 of %d", scripts))
	}
	for i, c := range spec.Checks {
		results[i] = appCheckResult{Name: c.Name, Page: c.IsPage()}
		if c.IsPage() {
			results[i].Why = "page checks run once the version is saved"
			continue
		}
		if c.IsAgent() {
			results[i].Why = "agent checks run at verify and test, not on every save"
			continue
		}
		wg.Add(1)
		go func(i int, c appcheck.Check) {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			if time.Now().After(deadline) {
				results[i].Why = fmt.Sprintf("not run: the checks' %s ran out", appChecksBudget)
				return
			}
			results[i] = t.runScriptCheck(spec, c)
			t.reportProgress(fmt.Sprintf("running its checks: %d of %d", finished.Add(1), scripts))
		}(i, c)
	}
	wg.Wait()
	if pages {
		for i, c := range spec.Checks {
			if !c.IsPage() {
				continue
			}
			if time.Now().After(deadline) {
				results[i].Why = fmt.Sprintf("not run: the checks' %s ran out", appChecksBudget)
				continue
			}
			t.reportProgress("checking its page: " + c.Name)
			results[i] = t.runPageCheck(spec, c)
		}
	}
	return results
}

// runPageCheck drives spec's page as served, as its owner, on scratch records
// seeded with the check's own: the browser carries the scratch store's token,
// so every record the page reads or writes, and every script it runs, is the
// check's (customapps check_scratch.go). No browser here, or one that could
// not load the page, is a check that did not run, never one that passed.
func (t *chatTurn) runPageCheck(spec AppSpec, c appcheck.Check) appCheckResult {
	res := appCheckResult{Name: c.Name, Page: true}
	if BrowserCheckPage == nil {
		res.Why = "not run: no browser in this build"
		return res
	}
	token, end := appscript.BeginCheckScratch(spec.Owner, spec.Slug, spec.RecordKey, c.Records, c.Shared)
	defer end()
	if sc, ok := appscript.CheckScratchFor(token); ok {
		appscript.SeedDatabase(sc.DB, spec.Slug, c.Database)
	}
	// The version checked is spec itself: a draft's, or the one before an
	// edit, served through its preview (app_draft.go), or a working copy
	// through a preview of its own for this load.
	cookies, as := t.appCheckCookies(spec)
	if t.folderChecks {
		if appdraft.CheckPreview == nil {
			res.Why = "not run: the working copy cannot be previewed here"
			return res
		}
		pv, endPreview, err := appdraft.CheckPreview(t.user, spec, false, t.folderAssets)
		if err != nil {
			res.Why = "not run: the working copy could not be previewed: " + appOneLine(err.Error(), 300)
			return res
		}
		defer endPreview()
		cookies, as = []PageCheckCookie{pv}, t.user
	}
	cookies = append(cookies, PageCheckCookie{Name: appscript.CheckScratchCookie, Value: token, HTTPOnly: true})
	rep, err := CheckPageAsUser(RootDB, as, "/apps/"+spec.Slug+"/", appcheck.StepsProbe(c.Steps), cookies...)
	if err != nil || rep == nil {
		res.Why = "not run: the browser could not load the page"
		if err != nil {
			res.Why += ": " + appOneLine(err.Error(), 300)
		}
		return res
	}
	res.Ran = true
	var steps appcheck.StepsResult
	if json.Unmarshal([]byte(rep.ProbeJSON), &steps) != nil {
		res.Why = "the browser did not report on the steps"
		return res
	}
	if !steps.OK {
		what := "a step"
		if steps.Step >= 1 && steps.Step <= len(c.Steps) {
			what = fmt.Sprintf("step %d (%s)", steps.Step, c.Steps[steps.Step-1].Describe())
		}
		res.Why = what + " did not hold: " + appOneLine(steps.Saw, 400)
		return res
	}
	var errs []string
	for _, e := range rep.PageErrors {
		if !rep.CheckerMadeIt(e) {
			errs = append(errs, "uncaught JS exception: "+appOneLine(e, 200))
		}
	}
	for _, e := range rep.ConsoleErrors {
		if !rep.CheckerMadeIt(e) {
			errs = append(errs, "console error: "+appOneLine(e, 200))
		}
	}
	for _, e := range rep.FailedRequests {
		errs = append(errs, "failed request: "+appOneLine(e, 200))
	}
	if len(errs) > 0 {
		if len(errs) > 3 {
			errs = append(errs[:3], fmt.Sprintf("and %d more", len(errs)-3))
		}
		res.Why = "the steps held, but the page hit errors along the way: " + strings.Join(errs, "; ")
		return res
	}
	res.Pass = true
	return res
}

// appPageChecksAfterSave runs saved's page checks against it as served. A
// page check that fails and that this save did not change is run again on
// prior, put back to serve for it: if it passed there, the save broke it,
// prior stays serving, and the save is refused. Otherwise saved goes back to
// serving and the failure is reported. report is the outcome, "" with no page
// checks.
func (t *chatTurn) appPageChecksAfterSave(prior *AppSpec, saved AppSpec) (report string, refusal error) {
	hasPage := false
	for _, c := range saved.Checks {
		hasPage = hasPage || c.IsPage()
	}
	if !hasPage {
		return "", nil
	}
	results := t.runAppChecks(saved, true)
	var page []appCheckResult
	var retry []int
	for i, r := range results {
		if !r.Page {
			continue
		}
		page = append(page, r)
		if r.Ran && !r.Pass && prior != nil {
			if old, ok := appCheckNamed(prior.Checks, r.Name); ok && sameAppCheck(old, saved.Checks[i]) {
				retry = append(retry, i)
			}
		}
	}
	if len(retry) > 0 {
		// The live app is put back to serve for the retry; a draft's version
		// before is checked through its preview, and nothing is saved.
		if !t.editsDrafts() {
			SaveAppSpecProved(*prior, AppSaveNoHistory, t.user, t.changedVia(), t.provedAppChange())
		}
		var broke []string
		for _, i := range retry {
			old, _ := appCheckNamed(prior.Checks, results[i].Name)
			if before := t.runPageCheck(*prior, old); before.Ran && before.Pass {
				broke = append(broke, fmt.Sprintf("%q: %s", results[i].Name, results[i].Why))
			}
		}
		if len(broke) > 0 {
			what := "a page check"
			if len(broke) > 1 {
				what = fmt.Sprintf("%d page checks", len(broke))
			}
			return "", fmt.Errorf("NOT SAVED: this change breaks %s that passed on the version serving before, so it was ROLLED BACK and that version is serving again:\n- %s\n\nFix the change, not the check: change a check only when its feature changed on purpose, and say so.", what, strings.Join(broke, "\n- "))
		}
		if !t.editsDrafts() {
			SaveAppSpecProved(saved, AppSaveNoHistory, t.user, t.changedVia(), t.provedAppChange())
		}
	}
	return appChecksReport(page), nil
}

// runScriptCheck runs one script check against scratch records, in a run that
// writes nothing, and judges what it printed.
func (t *chatTurn) runScriptCheck(spec AppSpec, c appcheck.Check) appCheckResult {
	res := appCheckResult{Name: c.Name, Ran: true}
	kind, ds, act := appCheckScript(spec, c.Script)
	var name, lang, script string
	var caps []string
	switch {
	case ds != nil:
		name, lang, script, caps = ds.Name, ds.Language, ds.Script, ds.Capabilities
	case act != nil:
		name, lang, script, caps = act.Name, act.Language, act.Script, act.Capabilities
	default:
		res.Why = fmt.Sprintf("the app has no data source or action %q", c.Script)
		return res
	}
	recs := c.Records
	if recs == nil {
		recs = []map[string]any{}
	}
	recJSON, _ := json.Marshal(recs)
	params := make(map[string]any, len(c.Inputs))
	for k, v := range c.Inputs {
		params[k] = v
	}
	// Scratch: the run's store is made here and dropped with it, so a shared
	// collection holds only what the check gives it and nothing the script
	// writes lands anywhere.
	scratch := &DBase{Store: kvlite.MemStore()}
	appscript.SeedShared(scratch, spec.Slug, c.Shared)
	// caller is the check's to name (appcheck.Check.Inputs): a check writes
	// nothing, so naming someone else here acts for nobody, and without it
	// "a user cannot delete someone else's" had to guess the owner's alias.
	// It is aliased as a shared record's by is when read (ReadShared), so
	// "sam" in both names one person.
	who := strings.TrimSpace(c.Inputs["caller"])
	if who == "" {
		who = t.user
	}
	alias := appscript.CallerAlias(spec, who)
	fixed := map[string]string{"caller": alias}
	// In the check's tables the caller's short name stands for their id, as
	// a shared record's by does: a row keyed "sam" is keyed by sam's id as
	// the script sees it, and reads back as "sam". Seeded with the name, a
	// links table keyed by me()'s id matched nobody, and the checks failed
	// for a reason their author could not see.
	seed, _ := swapCheckName(c.Database, who, alias).(map[string]map[string][]map[string]any)
	appscript.SeedDatabase(scratch, spec.Slug, seed)
	if len(spec.SharedCollections) > 0 {
		fixed["shared"] = appscript.SharedInput(scratch, spec)
	}
	args, _, _ := appScriptArgs(spec, string(recJSON), params, fixed)
	// Caller is the person running the check, not the caller the check names:
	// that is a value a check's author types, and a file store that gives each
	// person their own folder would hand over the named person's. The person
	// running it reaches their own, as they would using the app.
	// The script's declared reads run over the check's records as they would
	// over the store, so a check fails when the query is wrong.
	out, err := appscript.Job{Owner: spec.Owner, DB: scratch, Slug: spec.Slug, Kind: kind, Name: name,
		Language: lang, Script: script, Caps: caps, Args: args, Libs: spec.Libraries, Spec: &spec,
		Interactive: t.inPersonsLane(), Check: true, Caller: t.user,
		Reads: appScriptReads(spec, kind, name), KeyField: appRecordKey(spec)}.Run()
	if err != nil {
		res.Why = "it could not run: " + appOneLine(err.Error(), 400)
		return res
	}
	// A table expectation reads the scratch as the run left it, through the
	// app's database as a script reads it.
	tables := appscript.AppDB{Spec: spec, User: scratch, Global: scratch, UID: who,
		Alias: appscript.CallerAlias(spec, who), Role: "owner"}
	rows := func(tier, table string) ([]map[string]any, error) {
		got, err := tables.Rows(tier, table)
		if err != nil {
			return nil, err
		}
		back, _ := swapCheckName(got, alias, who).([]map[string]any)
		return back, nil
	}
	if why := c.JudgeWith(out, rows); why != "" {
		res.Why = why
		return res
	}
	res.Pass = true
	return res
}

// swapCheckName is v with every string that is exactly from, as a value or a
// key, written as to, in a copy of the same shape.
func swapCheckName(v any, from, to string) any {
	sw := func(s string) string {
		if s == from {
			return to
		}
		return s
	}
	switch t := v.(type) {
	case string:
		return sw(t)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[sw(k)] = swapCheckName(x, from, to)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = swapCheckName(x, from, to)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(t))
		for i, x := range t {
			out[i], _ = swapCheckName(x, from, to).(map[string]any)
		}
		return out
	case map[string][]map[string]any:
		out := make(map[string][]map[string]any, len(t))
		for k, x := range t {
			out[sw(k)], _ = swapCheckName(x, from, to).([]map[string]any)
		}
		return out
	case map[string]map[string][]map[string]any:
		out := make(map[string]map[string][]map[string]any, len(t))
		for k, x := range t {
			out[k], _ = swapCheckName(x, from, to).(map[string][]map[string]any)
		}
		return out
	}
	return v
}

// appChecksReport words results for the author: one line each, then a count.
func appChecksReport(results []appCheckResult) string {
	if len(results) == 0 {
		return ""
	}
	var b strings.Builder
	pass, fail, skipped := 0, 0, 0
	b.WriteString("Checks:\n")
	for _, r := range results {
		switch {
		case !r.Ran:
			skipped++
			fmt.Fprintf(&b, "SKIP %q: %s\n", r.Name, r.Why)
		case r.Pass:
			pass++
			fmt.Fprintf(&b, "PASS %q\n", r.Name)
		default:
			fail++
			fmt.Fprintf(&b, "FAIL %q: %s\n", r.Name, r.Why)
		}
	}
	fmt.Fprintf(&b, "%d passed, %d failed", pass, fail)
	if skipped > 0 {
		fmt.Fprintf(&b, ", %d not run", skipped)
	}
	b.WriteString(".")
	return b.String()
}

// appChecksGate runs next's checks before next is saved. A check that fails
// is run again on prior, the version serving now: if it passed there and is
// unchanged by this save, the save broke it, and the save is refused with
// nothing changed. A check that was already failing, or that this save adds
// or changes, is reported and does not block: it describes something not
// built yet, or a feature changed on purpose. report is the outcome for the
// author, "" with no checks.
func (t *chatTurn) appChecksGate(prior *AppSpec, next AppSpec) (report string, refusal error) {
	if len(next.Checks) == 0 {
		return "", nil
	}
	results := t.runAppChecks(next)
	var broke []string
	for i, r := range results {
		if !r.Ran || r.Pass || prior == nil {
			continue
		}
		old, ok := appCheckNamed(prior.Checks, r.Name)
		if !ok || !sameAppCheck(old, next.Checks[i]) {
			continue
		}
		if before := t.runOneAppCheck(*prior, old); before.Ran && before.Pass {
			broke = append(broke, fmt.Sprintf("%q: %s", r.Name, r.Why))
		}
	}
	if len(broke) > 0 {
		what := "a check"
		if len(broke) > 1 {
			what = fmt.Sprintf("%d checks", len(broke))
		}
		return "", fmt.Errorf("NOT SAVED: this change breaks %s that passed on the version serving now:\n- %s\n\nThe app is unchanged and still serving. Fix the change, not the check: change a check only when its feature changed on purpose, and say so.", what, strings.Join(broke, "\n- "))
	}
	var scripts []appCheckResult
	for _, r := range results {
		if !r.Page {
			scripts = append(scripts, r)
		}
	}
	return appChecksReport(scripts), nil
}

// joinChecksReports puts the script and page checks' reports together.
func joinChecksReports(parts ...string) string {
	var kept []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "\n\n")
}

// runOneAppCheck runs a single check against spec.
func (t *chatTurn) runOneAppCheck(spec AppSpec, c appcheck.Check) appCheckResult {
	if c.IsPage() {
		return appCheckResult{Name: c.Name, Page: true, Why: "page checks run once the version is saved"}
	}
	return t.runScriptCheck(spec, c)
}

// appCheckNamed finds the check named name.
func appCheckNamed(checks []appcheck.Check, name string) (appcheck.Check, bool) {
	for _, c := range checks {
		if strings.EqualFold(strings.TrimSpace(c.Name), strings.TrimSpace(name)) {
			return c, true
		}
	}
	return appcheck.Check{}, false
}

// sameAppCheck reports whether two checks test the same thing the same way.
func sameAppCheck(a, b appcheck.Check) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// appCheckNamesAgent reports whether name is the app's agent: its id, or the
// name it goes by.
func appCheckNamesAgent(spec AppSpec, name string) bool {
	name = strings.TrimSpace(name)
	if name == "" || spec.AgentID == "" {
		return false
	}
	if strings.EqualFold(name, spec.AgentID) {
		return true
	}
	if o, ok := agenthostApp(); ok {
		if ag, found := o.LookupAppAgent(spec.Owner, name); found {
			return ag.ID == spec.AgentID
		}
	}
	return false
}

// appAgentCheckTimeout bounds one agent check's answer.
var appAgentCheckTimeout = 90 * time.Second

// runAllAppChecks is every check of spec, its agent checks included: what
// verify and test run. A save runs the rest (runAppChecks), since an agent
// check costs a model call.
func (t *chatTurn) runAllAppChecks(spec AppSpec) []appCheckResult {
	results := t.runAppChecks(spec, true)
	for i, c := range spec.Checks {
		if c.IsAgent() {
			results[i] = t.runAgentCheck(spec, c)
		}
	}
	return results
}

// runAgentCheck puts the check's question to the app's agent and judges the
// reply. The agent answers without its tools (appscript.AppAsk, what a
// script's gohort.ask reaches), so the check writes nothing; what it tests
// is what the agent says.
func (t *chatTurn) runAgentCheck(spec AppSpec, c appcheck.Check) appCheckResult {
	res := appCheckResult{Name: c.Name}
	if appscript.AppAsk == nil {
		res.Why = "not run: the app's agent cannot be asked here"
		return res
	}
	ctx := t.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	// A draft's check asks its agent as the draft has it (app_draft.go).
	if d, ok := t.appDraftOf(spec.Owner, spec.Slug); ok && d.Spec.Updated == spec.Updated {
		ctx = appdraft.WithOwned(ctx, d.Owned)
	}
	ctx, cancel := context.WithTimeout(ctx, appAgentCheckTimeout)
	defer cancel()
	reply, err := appscript.AppAsk(ctx, spec, spec.Owner, c.Ask, false)
	if err != nil {
		res.Why = "not run: the agent did not answer: " + err.Error()
		return res
	}
	res.Ran = true
	if why := c.JudgeReply(reply); why != "" {
		res.Why = why
		return res
	}
	res.Pass = true
	return res
}

// agenthostApp is the running orchestrate app, for a check that names an
// agent by name.
func agenthostApp() (*OrchestrateApp, bool) {
	o, ok := agenthost.Get().(*OrchestrateApp)
	return o, ok && o != nil
}

// appScriptReads is the reads the app's script of kind and name declares, nil
// when it declares none or there is no such script.
func appScriptReads(spec AppSpec, kind, name string) *recquery.Query {
	switch kind {
	case "data":
		for _, ds := range spec.DataSources {
			if ds.Name == name {
				return ds.Reads
			}
		}
	case "action":
		for _, a := range spec.Actions {
			if a.Name == name {
				return a.Reads
			}
		}
	}
	return nil
}

// appRecordKey is the field an app's records are keyed by.
func appRecordKey(spec AppSpec) string {
	if k := strings.TrimSpace(spec.RecordKey); k != "" {
		return k
	}
	return "id"
}
