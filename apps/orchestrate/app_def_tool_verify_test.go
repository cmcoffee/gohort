package orchestrate

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appcheck"
	"github.com/cmcoffee/gohort/tools/appscript"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A test param naming a setting used to win, so test ran a value the served
// app throws away: live, a setting is applied after the query params because
// anyone holding a link can set a param. The report also has to say which
// params reached the scripts, since the author cannot see the env otherwise.
func TestScriptArgsLetASettingBeatAParam(t *testing.T) {
	spec := AppSpec{Settings: []AppSetting{{Name: "difficulty", Default: "normal"}, {Name: "", Default: "x"}}}
	args, applied, shadowed := appScriptArgs(spec, "[]", map[string]any{"mode": "scene", "probe": 1, "difficulty": "hard"}, nil)
	if args["records"] != "[]" || args["mode"] != "scene" || args["probe"] != "1" {
		t.Fatalf("records and params must reach the scripts: %v", args)
	}
	if args["difficulty"] != "normal" {
		t.Errorf("a setting beats a param, as it does live; got difficulty=%v", args["difficulty"])
	}
	if strings.Join(applied, ", ") != `mode="scene", probe="1"` {
		t.Errorf("applied must list what reached the scripts, sorted: %v", applied)
	}
	if len(shadowed) != 1 || shadowed[0] != "difficulty" {
		t.Errorf("shadowed must name the param a setting overrode: %v", shadowed)
	}

	// A declared setting with no param is still present at its default.
	args, applied, shadowed = appScriptArgs(spec, "[]", nil, nil)
	if args["difficulty"] != "normal" || len(applied) != 0 || len(shadowed) != 0 {
		t.Errorf("no params: settings at their defaults and nothing to report; got %v %v %v", args, applied, shadowed)
	}
}

// The OK lines show what was printed. A script that catches its own failure
// prints a valid object, and a build ran test three times seeing only
// "printed a JSON object", never whether it was a scene or an error.
func TestOutputPreviewIsOneCappedLine(t *testing.T) {
	pretty := "{\n  \"error\": \"model refused\",\n  \"detail\": \"rate limited\"\n}"
	if got := appOutputPreview(pretty, 600); got != `{"error":"model refused","detail":"rate limited"}` {
		t.Errorf("JSON is compacted onto one line: %q", got)
	}
	long := `{"scene":"` + strings.Repeat("a", 700) + `"}`
	got := appOutputPreview(long, 600)
	if !strings.HasPrefix(got, `{"scene":"aaa`) || !strings.Contains(got, "... (112 more chars;") {
		t.Errorf("a long output is capped and says how much was cut: %q", got[len(got)-40:])
	}
	if got := appOutputPreview("not\n  json\tat all", 600); got != "not json at all" {
		t.Errorf("non-JSON folds its whitespace: %q", got)
	}
}

// Past the cap the rest is reachable: a build needing the counts at the end
// of a feed's JSON edited the live script four times to move them forward.
func TestOutputPreviewKeepsTheRestForReadOutput(t *testing.T) {
	long := `{"stories":["` + strings.Repeat("s", 700) + `"],"source_counts":{"Al Jazeera":7}}`
	got := appOutputPreview(long, 600)
	m := regexp.MustCompile(`output_id="([^"]+)"`).FindStringSubmatch(got)
	if m == nil {
		t.Fatalf("a capped preview names an output_id: %q", got[len(got)-200:])
	}
	hit, err := OutputPage{ID: m[1], Tool: "read_output", Grep: "Al Jazeera"}.Read()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(hit, `"Al Jazeera": 7`) || strings.Contains(hit, strings.Repeat("s", 50)) {
		t.Errorf("the kept output is indented, so grep lands on the one field: %q", hit)
	}
}

func TestJSONBreakNoteNamesTheStrayLine(t *testing.T) {
	out := `{"stories":[]}` + "\nSUMMARY count=15"
	got := jsonBreakNote(out)
	if !strings.Contains(got, "SUMMARY count=15") || !strings.Contains(got, "char 15") {
		t.Errorf("the note names where the JSON stops and what follows: %q", got)
	}
	if jsonBreakNote("Traceback (most recent call last):") != "" {
		t.Error("output that never started as JSON gets no break note")
	}
}

func TestScriptFailureHintStagedAlone(t *testing.T) {
	tb := "Traceback (most recent call last):\nFileNotFoundError: [Errno 2] No such file or directory: 'headlines.py'"
	if h := scriptFailureHint(tb); !strings.Contains(h, "staged ALONE") || !strings.Contains(h, "lib/") {
		t.Errorf("a sibling-file miss says the script runs alone and points at lib/: %q", h)
	}
	if h := scriptFailureHint("ModuleNotFoundError: No module named 'requests'"); strings.Contains(h, "staged ALONE") {
		t.Errorf("a missing package is not a sibling-file miss: %q", h)
	}
}

// verifyDataSourceSpec is an app whose only data source is fetched from an
// html section's code, the way a click-driven game asks for its next step.
func verifyDataSourceSpec(t *testing.T, html string) AppSpec {
	t.Helper()
	secs, err := json.Marshal([]map[string]any{{"kind": "html", "html": html}})
	if err != nil {
		t.Fatal(err)
	}
	return AppSpec{Slug: "the-game", Name: "The Game", Sections: secs,
		DataSources: []AppDataSource{{Name: "balance-step", Script: "print('{}')"}}}
}

// A source the page's code names but only calls on a click is not unwired:
// a page load never clicks. Failing it sent a build into a load-time warm-up
// fetch, a probe branch, and an extra section, all to satisfy the check.
// A source nothing references at all is still the failure it always was.
func TestInteractionOnlyDataSourceWarnsInsteadOfFailing(t *testing.T) {
	framed := `<!doctype html><html><body><button id="go">Go</button><script>
document.getElementById('go').onclick = function() {
  fetch('data/balance-step?mode=scene').then(function(r) { return r.json(); });
};
</script></body></html>`
	var b strings.Builder
	n, classes := appVerifyDataSources(&b, verifyDataSourceSpec(t, framed), &PageCheckReport{})
	if n != 0 || len(classes) != 0 {
		t.Fatalf("a source the page references must not fail: %d %v\n%s", n, classes, b.String())
	}
	if !strings.HasPrefix(b.String(), `OK   data source "balance-step"`) || !strings.Contains(b.String(), "on interaction") {
		t.Errorf("say it is referenced but only fetched on interaction:\n%s", b.String())
	}

	b.Reset()
	n, classes = appVerifyDataSources(&b, verifyDataSourceSpec(t, `<div>no fetch here, metadata/balance-step is not a path</div>`), &PageCheckReport{})
	if n != 1 || len(classes) != 1 || classes[0] != "source-unwired" {
		t.Fatalf("nothing references the source: still a failure, got %d %v\n%s", n, classes, b.String())
	}
	if !strings.HasPrefix(b.String(), `FAIL data source "balance-step"`) {
		t.Errorf("unwired source must FAIL:\n%s", b.String())
	}

	// Fetched on load is still OK, whatever the html says.
	b.Reset()
	rep := &PageCheckReport{Requests: []PageRequest{{URL: "http://127.0.0.1:8080/apps/the-game/data/balance-step", Status: 200}}}
	if n, _ := appVerifyDataSources(&b, verifyDataSourceSpec(t, ""), rep); n != 0 || !strings.HasPrefix(b.String(), "OK   data source") {
		t.Errorf("a fetched source is OK: %d\n%s", n, b.String())
	}
}

// What counts as the page naming a data endpoint.
func TestHTMLReferencesData(t *testing.T) {
	for _, tc := range []struct {
		html string
		want bool
	}{
		{`fetch('data/balance-step')`, true},
		{`fetch("./data/balance-step?x=1")`, true},
		{"fetch(`data/balance-step`)", true},
		{`fetch('/apps/the-game/data/balance-step')`, true},
		{`fetch('data/balance_step')`, true}, // served too: the name as saved
		{`fetch('data/balance-steps')`, false},
		{`metadata/balance-step`, false},
		{`fetch('data/' + name)`, false},
		{``, false},
	} {
		if got := appHTMLReferencesData(tc.html, "balance-step"); got != tc.want {
			t.Errorf("appHTMLReferencesData(%q) = %v, want %v", tc.html, got, tc.want)
		}
	}
}

// A check runs as its author, and a param cannot stand in for someone else:
// live no page can set caller, so a test that let it would pass a vote check
// the served app never sees.
func TestScriptArgsCallerIsTheAuthor(t *testing.T) {
	args, applied, shadowed := appScriptArgs(AppSpec{}, "[]", map[string]any{"caller": "mallory"}, map[string]string{"caller": "alice"})
	if args["caller"] != "alice" || len(applied) != 0 || len(shadowed) != 1 || shadowed[0] != "caller" {
		t.Fatalf("args %v applied %v shadowed %v", args, applied, shadowed)
	}
}

// A setting named after a script input would replace it.
func TestSettingCannotTakeAScriptInputName(t *testing.T) {
	got, notes := appSettings([]any{map[string]any{"name": "caller"}, map[string]any{"name": "records"}, map[string]any{"name": "goal"}})
	if len(got) != 1 || got[0].Name != "goal" || len(notes) != 2 || !strings.Contains(notes[0], "IGNORED") {
		t.Fatalf("got %+v notes %v", got, notes)
	}
}

// The check reads the records where the host keeps them. It read RootDB
// once, which is not the host's bucket, so every check ran on an empty store.
func TestCheckReadsTheHostsRecordStore(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = saved })
	spec := AppSpec{Slug: "club", Owner: "alice", SharedCollections: []string{"votes"}}
	UserDB(RootDB, "alice").Set("custom_records:club", "stray", map[string]any{"id": "stray"})
	host := appscript.RecordBase(spec, "alice")
	host.Set("custom_records:club", "b1", map[string]any{"id": "b1", "title": "Dune"})
	host.Set(appscript.SharedTable("club", "votes"), "v1", map[string]any{"id": "v1", "by": "bob"})

	recs := appStoredRecords("alice", spec)
	if len(recs) != 1 || recs[0]["id"] != "b1" {
		t.Fatalf("records = %v, want the host's one", recs)
	}
	if got := appscript.SharedInput(host, spec); got != `{"votes":[{"by":"`+appscript.CallerAlias(spec, "bob")+`","id":"v1"}]}` {
		t.Fatalf("shared = %s", got)
	}
}

// shared is set by the framework, so a check, like the live app, does not
// let a param replace it.
func TestScriptArgsSharedCannotBeSent(t *testing.T) {
	fixed := map[string]string{"caller": "alice", "shared": `{"votes":[]}`}
	args, _, shadowed := appScriptArgs(AppSpec{}, "[]", map[string]any{"shared": `{"votes":[{"by":"x"}]}`}, fixed)
	if args["shared"] != `{"votes":[]}` || len(shadowed) != 1 || shadowed[0] != "shared" {
		t.Fatalf("args %v shadowed %v", args, shadowed)
	}
}

// confirm reads as a switch to an author: false was stored as the prompt
// "false" and asked it before every click.
func TestActionConfirmIsASwitchOrAPrompt(t *testing.T) {
	for in, want := range map[any]string{false: "", "false": "", true: "Are you sure?", "Clear every score?": "Clear every score?", nil: ""} {
		if got := appConfirm(in); got != want {
			t.Errorf("appConfirm(%v) = %q, want %q", in, got, want)
		}
	}
	acts, _ := appActionDefs([]any{map[string]any{"name": "go", "script": "x", "description": "Runs it", "confirm": false}})
	if len(acts) != 1 || acts[0].Desc != "Runs it" || acts[0].Confirm != "" {
		t.Fatalf("%+v", acts)
	}
}

// Any capability list replaces the default fetch+log grant, so an unknown
// name must not silently strip fetch from a script.
func TestUnknownCapabilitiesAreDroppedAndKeepTheDefaults(t *testing.T) {
	caps, notes := appScriptCaps([]any{"json"}, "action \"go\"")
	if caps != nil || len(notes) != 1 || !strings.Contains(notes[0], "json") {
		t.Fatalf("only-unknown: caps %v notes %v", caps, notes)
	}
	caps, notes = appScriptCaps([]any{"fetch", "json", "fetch_via:github", "secret:"}, "action \"go\"")
	if len(caps) != 2 || caps[0] != "fetch" || caps[1] != "fetch_via:github" || len(notes) != 1 {
		t.Fatalf("mixed: caps %v notes %v", caps, notes)
	}
	if caps, notes = appScriptCaps(nil, "x"); caps != nil || notes != nil {
		t.Fatalf("absent: %v %v", caps, notes)
	}
}

// A list argument arrives as an array, as that array in a JSON string, or as
// one object; anything else is refused with a note, never read as "none".
func TestAppListArgsTakeTheShapesModelsSend(t *testing.T) {
	for _, raw := range []any{
		[]any{map[string]any{"name": "a"}},
		`[{"name": "a"}]`,
		map[string]any{"name": "a"},
		` {"name": "a"} `,
	} {
		arr, note, ok := appArrayArg(raw, "data_sources")
		if !ok || note != "" || len(arr) != 1 {
			t.Errorf("%#v: %v %q %v", raw, arr, note, ok)
		}
	}
	for _, raw := range []any{"low_stock", true, 3.0} {
		if _, note, ok := appArrayArg(raw, "actions"); ok || !strings.HasPrefix(note, "actions IGNORED:") || !strings.Contains(note, "stored before is kept") {
			t.Errorf("%#v: %q %v", raw, note, ok)
		}
	}
}

// An OK against an empty store says it only shows the script runs.
func TestAnEmptyStoreOKSaysWhatItProves(t *testing.T) {
	if !strings.Contains(emptyStoreNote(nil), "EMPTY store") || emptyStoreNote([]map[string]any{{"a": 1}}) != "" {
		t.Fatal("empty-store note")
	}
}

// A sample that does not parse is refused, not run as no sample against an
// empty store, which reported OK and tested nothing.
func TestABrokenSampleIsRefused(t *testing.T) {
	if _, err := appSampleRecords(`[{"item": "bolts", "quantity": 5}`); err == nil || !strings.Contains(err.Error(), "did not parse") {
		t.Fatalf("truncated JSON: %v", err)
	}
	if recs, err := appSampleRecords(`[{"item": "bolts", "quantity": 5}]`); err != nil || len(recs) != 1 {
		t.Fatalf("JSON string: %v %v", recs, err)
	}
	if recs, err := appSampleRecords(map[string]any{"item": "nuts"}); err != nil || len(recs) != 1 {
		t.Fatalf("one object: %v %v", recs, err)
	}
	if recs, err := appSampleRecords(nil); err != nil || recs != nil {
		t.Fatalf("no sample: %v %v", recs, err)
	}
}

// verify loads the page again with records when the page shows them itself:
// a page that only broke once it had data passed while the store was empty.
// The records are the call's sample, else the one the app kept, else what its
// checks seed; with none of those and nothing saved, the page was only ever
// seen empty, and verify says so instead of passing it.
func TestVerifyLoadsThePageWithRecords(t *testing.T) {
	html := func(script string) json.RawMessage {
		b, _ := json.Marshal([]map[string]any{{"id": "page", "kind": "html", "html": "<!DOCTYPE html><html><body><script>" + script + "</script></body></html>"}})
		return b
	}
	if !appPageReadsRecords(AppSpec{Sections: html("app.records.list().then(draw)")}) {
		t.Error("a page listing app.records does not read records")
	}
	if !appPageReadsRecords(AppSpec{Sections: json.RawMessage(`[{"kind":"table","columns":[]}]`)}) {
		t.Error("a typed table over the store does not read records")
	}
	if appPageReadsRecords(AppSpec{Sections: html("app.data('weather').then(draw)")}) ||
		appPageReadsRecords(AppSpec{Sections: json.RawMessage(`[{"kind":"table","source_script":"rows"}]`)}) {
		t.Error("a page drawing only a data source was taken to read records")
	}

	given := []map[string]any{{"id": "g"}}
	kept := AppSpec{Sample: []map[string]any{{"id": "k"}}}
	checked := AppSpec{Checks: []appcheck.Check{{Name: "c", Steps: []appcheck.Step{{See: "x"}}, Records: []map[string]any{{"id": "c"}}}}}
	if s := verifySeedRecords(kept, given); s[0]["id"] != "g" {
		t.Errorf("the call's sample is not first: %v", s)
	}
	if s := verifySeedRecords(kept, nil); s[0]["id"] != "k" {
		t.Errorf("the kept sample is not next: %v", s)
	}
	if s := verifySeedRecords(checked, nil); len(s) != 1 || s[0]["id"] != "c" {
		t.Errorf("the checks' records are not last: %v", s)
	}

	pinRootDB(t)
	turn := &chatTurn{user: "u"}
	var b strings.Builder
	n, cls := turn.verifyPageWithRecords(&b, AppSpec{Owner: "u", Slug: "fresh", Sections: html("app.records.list()")}, nil, "")
	if n != 1 || len(cls) != 1 || !strings.Contains(b.String(), "only seen empty") || !strings.Contains(b.String(), "sample=") {
		t.Errorf("a page seen only empty was not failed with a request for a sample: %d %v %q", n, cls, b.String())
	}
}

// Verify runs each data source that reads the records once more with
// malformed records added. One that raises on a blank or mistyped field fails
// it, naming the record that broke it; one that skips a bad record passes.
// Skips where the sandbox cannot run.
func TestVerifyRunsDataSourcesOnMalformedRecords(t *testing.T) {
	turn, _ := folderTestTurn(t)
	if root, err := EnsureWorkspaceDir("u"); err == nil {
		os.MkdirAll(root, 0o755)
	}
	recs := []map[string]any{{"id": "1", "name": "Ann", "score": 3}}
	head := "import os, json\nrecs = json.loads(os.environ.get('records','[]'))\n"
	strict := head + "print(json.dumps([{'name': r['name'], 'double': float(r['score']) * 2} for r in recs]))\n"
	tolerant := head + "out = []\nfor r in recs:\n    try:\n        out.append({'name': str(r.get('name') or ''), 'double': float(r.get('score')) * 2})\n    except (TypeError, ValueError):\n        continue\nprint(json.dumps(out))\n"
	check := func(script string, odd bool) (string, int) {
		spec := AppSpec{Name: "Scores", Slug: "scores", RecordKey: "id", DataSources: []AppDataSource{{Name: "board", Script: script}}}
		report, _, _, fail := turn.runScriptChecks(spec, appScriptRun{sample: recs, scriptsOnly: true, oddRecords: odd})
		if strings.Contains(report, "could not run") || strings.Contains(report, "bwrap:") {
			t.Skipf("sandbox unavailable: %s", report)
		}
		return report, fail
	}
	if report, fail := check(strict, true); fail != 1 || !strings.Contains(report, `FAIL data "board" with a malformed record added, a record with every field blank`) || !strings.Contains(report, "Fix the script, not the records") {
		t.Errorf("a source that raises on a blank field, %d failed:\n%s", fail, report)
	}
	if report, fail := check(tolerant, true); fail != 0 || !strings.Contains(report, `OK   data "board" with malformed records added`) {
		t.Errorf("a source that skips a bad record, %d failed:\n%s", fail, report)
	}
	// Only verify asks for it: test and the save check do not.
	if report, fail := check(strict, false); fail != 0 || strings.Contains(report, "malformed") {
		t.Errorf("the check ran unasked, %d failed:\n%s", fail, report)
	}
}
