package ui

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A heading with no field under it is a menu entry that opens onto nothing.
// The form drops it as it is served, a trailing one included, and keeps every
// heading that has fields.
func TestAFormDropsAHeadingWithNothingUnderIt(t *testing.T) {
	fields := []FormField{
		{Field: "name", Label: "Name"},
		{Type: "header", Label: "Delegation"},
		{Type: "header", Label: "Intake form"},
		{Field: "intake_form", Label: "Intake form (JSON)"},
		{Type: "header", Label: "Leftover"},
	}
	if got := EmptyHeadings(fields); strings.Join(got, ",") != "Delegation,Leftover" {
		t.Fatalf("EmptyHeadings = %v", got)
	}
	b, err := json.Marshal(FormPanel{Fields: fields, Steps: []FormStep{{Fields: fields}}})
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if strings.Contains(s, `"Delegation"`) || strings.Contains(s, `"Leftover"`) {
		t.Errorf("an empty heading was served: %s", s)
	}
	if strings.Count(s, `"Intake form"`) != 2 || strings.Count(s, `"intake_form"`) != 2 {
		t.Errorf("a heading with fields, or a field, went missing: %s", s)
	}
}

// A subheading sits inside a header's group, so a header followed by one is
// not empty; a subheading with nothing before the next heading is, and a
// header whose subheadings are all empty is empty with them.
func TestASubheadingIsInsideItsHeadersGroup(t *testing.T) {
	fields := []FormField{
		{Type: "header", Label: "Advanced", Collapsed: true},
		{Type: "subheading", Label: "Kept"},
		{Field: "a", Label: "A"},
		{Type: "subheading", Label: "Bare"},
		{Type: "header", Label: "Hollow"},
		{Type: "subheading", Label: "Inner"},
		{Type: "header", Label: "Last"},
		{Field: "b", Label: "B"},
		{Type: "subheading", Label: "Trailing"},
	}
	if got := EmptyHeadings(fields); strings.Join(got, ",") != "Bare,Hollow,Inner,Trailing" {
		t.Fatalf("EmptyHeadings = %v", got)
	}
	b, err := json.Marshal(FormPanel{Fields: fields})
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, gone := range []string{"Bare", "Hollow", "Inner", "Trailing"} {
		if strings.Contains(s, `"`+gone+`"`) {
			t.Errorf("%s was served: %s", gone, s)
		}
	}
	for _, kept := range []string{"Advanced", "Kept", "Last"} {
		if !strings.Contains(s, `"`+kept+`"`) {
			t.Errorf("%s went missing: %s", kept, s)
		}
	}
}

// A form's Actions reach the browser under the names the runtime reads.
func TestAFormActionIsServedAsTheRuntimeReadsIt(t *testing.T) {
	b, err := json.Marshal(FormPanel{TestURL: "t", Actions: []FormAction{{Label: "Go", PostTo: "p", Method: "POST",
		Confirm: "c", ProgressSource: "s", CancelTo: "x", Invalidate: []string{"i"}, ShowWhen: "w"}}})
	if err != nil {
		t.Fatal(err)
	}
	want := `"actions":[{"label":"Go","post_to":"p","method":"POST","confirm":"c","progress_source":"s","cancel_to":"x","invalidate":["i"],"show_when":"w"}]`
	if !strings.Contains(string(b), want) {
		t.Errorf("served %s", b)
	}
	src := readRuntimeFile(t, "10_basics.js")
	for _, name := range []string{"cfg.actions", "a.label", "a.post_to", "a.method", "a.confirm", "a.progress_source", "a.cancel_to", "a.invalidate", "a.show_when"} {
		if !strings.Contains(src, name) {
			t.Errorf("the runtime does not read %s", name)
		}
	}
}

// A named heading shows and hides by its show_when, as a field does: a form
// that shows one group of fields at a time hides that group's headings with
// it. An unnamed one is not registered, so it always shows.
func TestANamedHeadingFollowsItsShowWhen(t *testing.T) {
	basics := mustRuntimePart(t, "10_basics.js")
	at := strings.Index(basics, "if (t === 'header' || t === 'subheading') {")
	if at < 0 {
		t.Fatal("the heading branch is gone")
	}
	end := strings.Index(basics[at:], "return fieldWrap;")
	if end < 0 || !strings.Contains(basics[at:at+end], "if (f.field) fieldEls[f.field] = fieldWrap;") {
		t.Error("a named heading is not registered, so its show_when never applies")
	}
}

// A form's plain inputs are settings, never a sign-in: the browser is told
// not to fill a saved login into them. A text box just above a password box
// otherwise reads to it as a username, and a saved sign-in landed in a
// settings field that changed what the field meant.
func TestAFormFieldIsNeverFilledWithASavedLogin(t *testing.T) {
	i := strings.Index(runtimeJS, "// text, tel, anything else")
	if i < 0 {
		t.Fatal("the generic input branch moved; find it and keep this check on it")
	}
	branch := runtimeJS[i:min(i+1200, len(runtimeJS))]
	if !strings.Contains(branch, `input.setAttribute('autocomplete', t === 'password' ? 'new-password' : 'off');`) {
		t.Errorf("the generic form input no longer turns the browser's login fill off:\n%s", branch)
	}
}

// A form with FieldsSource reads its fields as it opens, before its record,
// in place of the ones the page was built with: a row added since the page
// loaded has its own fields. A failed read falls back to declared fields, or
// says it failed when there are none, as a failed Source does.
func TestAFormReadsItsFieldsAsItOpens(t *testing.T) {
	if raw, _ := json.Marshal(FormPanel{FieldsSource: "api/f?name={name}"}); !strings.Contains(string(raw), `"fields_source":"api/f?name={name}"`) {
		t.Fatalf("fields_source is not on the wire: %s", raw)
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	src := readRuntimeFile(t, "10_basics.js")
	start, end := strings.Index(src, "    function loadFields() {"), strings.Index(src, "    // RefreshOn")
	if start < 0 || end < start {
		t.Fatal("the form's load is not found")
	}
	harness := `
function run(cfg, answers, done) {
  var stepsMode = false, order = [];
  var wrap = {uiForm: {}, textContent: ''};
  var current;
  function fetchJSON(url) {
    order.push(url);
    var a = answers[url];
    return a instanceof Error ? Promise.reject(a) : Promise.resolve(a);
  }
  function loadOptionSources() { order.push('options'); return Promise.resolve(); }
  function render() { order.push('render:' + (cfg.fields || []).map(function(f){ return f.field; }).join(',')); }
` + src[start:end] + `
  load();
  setTimeout(function(){ done(order, wrap); }, 20);
}
function want(cond, msg) { if (!cond) { console.log('FAIL ' + msg); process.exitCode = 1; } }
run({fields_source: 'f', source: 's', fields: [{field: 'old'}]},
  {f: [{field: 'key'}, {field: 'model'}], s: {}},
  function(order) {
    want(order.join(' ') === 'f options s render:key,model', 'fields read first, then the record: ' + order.join(' '));
  });
run({fields_source: 'f', source: 's'}, {f: {fields: [{field: 'a'}]}, s: {}},
  function(order) { want(order[order.length-1] === 'render:a', '{fields: [...]} is read too: ' + order.join(' ')); });
run({fields_source: 'f', source: 's', fields: [{field: 'old'}]}, {f: new Error('down'), s: {}},
  function(order) { want(order[order.length-1] === 'render:old', 'a failed read keeps declared fields: ' + order.join(' ')); });
run({fields_source: 'f', source: 's'}, {f: new Error('down'), s: {}},
  function(order, wrap) {
    want(wrap.textContent === 'Failed to load: down' && order.indexOf('s') < 0, 'no fields to fall back on says it failed: ' + wrap.textContent + ' ' + order.join(' '));
  });
run({source: 's', fields: [{field: 'plain'}]}, {s: {}},
  function(order) { want(order.join(' ') === 'options s render:plain', 'a form without it is as it was: ' + order.join(' ')); });
setTimeout(function(){ if (!process.exitCode) console.log('OK'); }, 60);
`
	tmp := filepath.Join(t.TempDir(), "fields_source.js")
	if err := os.WriteFile(tmp, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("node", tmp).CombinedOutput(); err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("the form's fields read:\n%s", out)
	}
}

// A form can show a link beside its Test button, to a fuller test elsewhere,
// and a subsection can carry the id such a link scrolls to.
func TestATestLinkSitsBesideTheTestButton(t *testing.T) {
	b, _ := json.Marshal(FormPanel{TestURL: "api/x/test", TestLink: &FormLink{Label: "More tests", Href: "#more"}})
	if !strings.Contains(string(b), `"test_link":{"label":"More tests","href":"#more"}`) {
		t.Errorf("the form's test link: %s", b)
	}
	if b, _ := json.Marshal(Subsection{ID: "more", Title: "More"}); !strings.Contains(string(b), `"id":"more"`) {
		t.Errorf("the subsection's id: %s", b)
	}
	basics := mustRuntimePart(t, "10_basics.js")
	for _, want := range []string{"buildTestRow(cfg.test_url, cfg.test_label, cfg.test_link)", "link.href", "scrollIntoView", "if (cfg.id) wrap.id = cfg.id;"} {
		if !strings.Contains(basics, want) {
			t.Errorf("the runtime lost %q", want)
		}
	}
}

// A subheading is a card inside the group it is in: its title, then its
// fields, up to the next heading, so the kinds of setting under one closed
// header read as separate boxes. A header ends the card; a named
// subheading's show_when hides the whole card, not only its title. Run in
// node against the real grouping code.
func TestASubheadingOpensACardInsideItsGroup(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	src := readRuntimeFile(t, "10_basics.js")
	i := strings.Index(src, "      function renderFieldsInto(host, fields) {")
	if i < 0 {
		t.Fatal("renderFieldsInto is gone")
	}
	end := strings.Index(src[i:], "\n      }\n")
	if end < 0 {
		t.Fatal("could not bound renderFieldsInto")
	}
	fn := src[i : i+end+len("\n      }\n")]
	harness := `
function node(cls) {
  var n = {cls: cls, kids: [], style: {}, classList: {add: function(c) { n.cls += ' ' + c; }, toggle: function() {}},
    setAttribute: function() {}, addEventListener: function() {}};
  n.appendChild = function(c) { n.kids.push(c); };
  return n;
}
function el(tag, attrs) { return node((attrs && attrs.class) || tag); }
var fieldEls = {};
function renderField(f) {
  var n = node(f.label);
  if (f.field) fieldEls[f.field] = n;
  return n;
}
function must(ok, msg) { if (!ok) throw new Error(msg); }
function names(n) { return n.kids.map(function(k) { return k.cls.split(' ')[0]; }).join(','); }
` + fn + `
var host = node('host');
renderFieldsInto(host, [
  {label: 'Top'},
  {type: 'header', label: 'Advanced', collapsed: true},
  {type: 'subheading', label: 'Thinks'},
  {label: 'budget'},
  {type: 'subheading', label: 'Off', field: '_off'},
  {label: 'kwarg'},
  {label: 'prepend'},
  {type: 'header', label: 'Plain'},
  {label: 'after'},
  {type: 'subheading', label: 'Loose'},
  {label: 'inner'}
]);
must(names(host) === 'Top,Advanced,ui-form-collapse-body,Plain,after,ui-form-subcard', 'host: ' + names(host));
var body = host.kids[2];
must(names(body) === 'ui-form-subcard,ui-form-subcard', 'closed group: ' + names(body));
must(names(body.kids[0]) === 'Thinks,budget', 'first card: ' + names(body.kids[0]));
must(names(body.kids[1]) === 'Off,kwarg,prepend', 'second card: ' + names(body.kids[1]));
must(fieldEls['_off'] === body.kids[1], 'a named subheading does not hide its whole card');
must(names(host.kids[5]) === 'Loose,inner', 'a card outside a closed group: ' + names(host.kids[5]));
console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "subcard.js")
	if err := os.WriteFile(tmp, []byte(harness), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", tmp).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("subheading cards:\n%s", out)
	}
}

// A form's Test row sits above its first closed group, with the settings it
// tests, rather than after everything folded away below them; a form with
// no closed group keeps it at the end. Run in node against the real
// placement code.
func TestTheTestRowSitsAboveTheClosedGroups(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	src := readRuntimeFile(t, "10_basics.js")
	i := strings.Index(src, "        var fold = null;\n")
	end := strings.Index(src, "        else host.appendChild(testRow);\n")
	if i < 0 || end < i {
		t.Fatal("the Test row's placement moved")
	}
	place := src[i : end+len("        else host.appendChild(testRow);\n")]
	harness := `
function node(cls) {
  var n = {cls: cls, kids: [], classList: {contains: function(c) { return cls.split(' ').indexOf(c) >= 0; }}};
  n.appendChild = function(c) { n.kids.push(c); link(n); };
  n.insertBefore = function(c, ref) { n.kids.splice(n.kids.indexOf(ref), 0, c); link(n); };
  return n;
}
function link(n) {
  n.firstChild = n.kids[0] || null;
  n.kids.forEach(function(k, i) { k.nextSibling = n.kids[i + 1] || null; });
}
function names(n) { return n.kids.map(function(k) { return k.cls.split(' ')[0]; }).join(','); }
function place(host, testRow) {
` + place + `
}
var host = node('host');
['model', 'ui-form-section', 'ui-form-section ui-form-collapsible', 'body'].forEach(function(c) { host.appendChild(node(c)); });
place(host, node('test'));
if (names(host) !== 'model,ui-form-section,test,ui-form-section,body') throw new Error('with a closed group: ' + names(host));
var plain = node('host');
plain.appendChild(node('model'));
place(plain, node('test'));
if (names(plain) !== 'model,test') throw new Error('without one: ' + names(plain));
console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "testrow.js")
	if err := os.WriteFile(tmp, []byte(harness), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", tmp).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("Test row placement:\n%s", out)
	}
}
