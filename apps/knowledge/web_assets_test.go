package knowledge

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The description's ✨ is the shared assistant, on the collection's own
// assist: the conversation every other ✨ Get assistance opens, not a
// one-shot that writes a description and cannot be steered. Empty, it opens
// already asking for a suggestion; what is kept waits for Save.
func TestTheDescriptionGetsTheSharedAssistant(t *testing.T) {
	page := documentsDetailBody + documentsDetailAssets
	if !strings.Contains(page, `id="docs-desc-suggest"`) || !strings.Contains(page, "✨ Get assistance</button>") {
		t.Error("the description's button is not Get assistance")
	}
	if strings.Contains(page, "suggest-description") || strings.Contains(page, "Suggest with AI</button>") {
		t.Error("the one-shot suggestion is still wired")
	}
	js := page[strings.Index(page, "$('#docs-desc-suggest').addEventListener"):]
	js = js[:strings.Index(js, "\n  });\n")]
	for _, want := range []string{"window.uiOpenAssist(", "'/api/collections/' + encodeURIComponent(cid) + '/assist'",
		"ask: cur.trim() ? '' :", "onAccept:", "$('#docs-desc-save').disabled"} {
		if !strings.Contains(js, want) {
			t.Errorf("the button does not %s", want)
		}
	}
	if strings.Contains(js, "saveDescription(") || strings.Contains(js, "method: 'PATCH'") {
		t.Error("keeping a draft saves it; Save is the person's")
	}
}

// The collection's header says who keeps it current and jumps to the setting,
// which sits far down the page under everything done by hand.
func TestTheHeaderSaysWhoKeepsTheCollection(t *testing.T) {
	page := documentsDetailBody + documentsDetailAssets
	for _, want := range []string{`<div id="docs-keeper"`, `c.auto_curation`, `'Auto-Curation every '`, `'Curation ↓'`, `scrollIntoView`} {
		if !strings.Contains(page, want) {
			t.Errorf("the collection page is missing %s", want)
		}
	}
}

// The Knowledge pages speak to people: no "chunks", no "RAG", no "LLM judge".
func TestKnowledgeSaysPassagesNotChunks(t *testing.T) {
	for name, page := range map[string]string{"list": documentsListBody, "detail": documentsDetailBody + documentsDetailAssets} {
		for _, jargon := range []string{" chunks'", "' chunks", "RAG", "LLM judge", "cited synthesis", "judge will decide"} {
			if strings.Contains(page, jargon) {
				t.Errorf("the %s page still says %q", name, jargon)
			}
		}
	}
}

// The collection pages' scripts parse. One stray quote in a string stops the
// whole script, and with it everything the page draws by hand: the documents
// list went blank when a "plan's" closed a single-quoted string early.
func TestTheCollectionPagesScriptsParse(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	scripts := regexp.MustCompile(`(?s)<script>(.*?)</script>`)
	pages := map[string]string{"list": documentsListBody + documentsListAssets, "detail": documentsDetailBody + documentsDetailAssets}
	for name, page := range pages {
		found := scripts.FindAllStringSubmatch(page, -1)
		if len(found) == 0 {
			t.Errorf("the %s page has no script", name)
		}
		for i, m := range found {
			f := filepath.Join(t.TempDir(), name+".js")
			if err := os.WriteFile(f, []byte(m[1]), 0o600); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command(node, "--check", f).CombinedOutput(); err != nil {
				t.Errorf("the %s page's script %d does not parse: %v\n%s", name, i, err, out)
			}
		}
	}
}

// The page offers each viewer only what their level may do (the record's
// "access"): every control is marked with the level it needs, and the styles
// hide it from anyone below, and from everyone until the record says.
func TestTheCollectionPageOffersOnlyWhatTheViewerMayDo(t *testing.T) {
	page := documentsDetailBody + documentsDetailAssets
	for _, want := range []string{
		`.docs-detail:not([data-access]) [data-need],`,
		`.docs-detail[data-access="read"] [data-need],`,
		`.docs-detail[data-access="add"] [data-need="maintain"],`,
		`.docs-detail[data-access="add"] [data-need="owner"],`,
		`.docs-detail[data-access="maintain"] [data-need="owner"] { display: none !important; }`,
		`id="docs-rename" class="ui-row-btn" data-need="owner"`,
		`id="docs-delete" class="ui-row-btn danger" data-need="owner"`,
		`<div class="docs-desc-actions" data-need="maintain">`,
		`id="docs-keeper" class="docs-detail-meta" data-need="owner"`,
		`<div class="docs-section" data-need="add">
    <div class="docs-section-title">Upload</div>`,
		`<div class="docs-section" data-need="add">
    <div class="docs-section-title">From the web</div>`,
		`id="docs-articles-input" data-need="maintain"`,
		`id="docs-articles-add" class="ui-row-btn" data-need="maintain"`,
		`id="docs-audit" class="ui-row-btn" data-need="maintain"`,
		`id="docs-bulk-bar" data-need="maintain"`,
		"header.setAttribute('data-need', 'maintain');",
		"sel.setAttribute('data-need', 'maintain');",
		"del.textContent = 'Remove';\n          del.setAttribute('data-need', 'maintain');",
		"del.setAttribute('data-need', 'maintain');",
		"document.querySelector('.docs-detail').setAttribute('data-access', access);",
		"descBox.readOnly = (access === 'read' || access === 'add');",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the collection page is missing %s", want)
		}
	}
	// Export and search are reads: nothing hides them.
	for _, id := range []string{`id="docs-export" class="ui-row-btn" title=`, `<input id="docs-q" type="text"`} {
		if !strings.Contains(page, id) {
			t.Errorf("a reader's control is marked or gone: %s", id)
		}
	}
}

// A document that a newer one replaced says so on its row, and the owner or a
// maintainer can set or clear which document replaced it.
func TestADocumentShowsAndSetsItsVersion(t *testing.T) {
	page := documentsDetailBody + documentsDetailAssets
	for _, want := range []string{
		"'older version, replaced by ' + (s.superseded_by_name || s.superseded_by)",
		"verBtn.setAttribute('data-need', 'maintain');",
		"'/sources/' + encodeURIComponent(s.id) + '/superseded'",
		"body: JSON.stringify({by: pick.value}),",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the documents list is missing %s", want)
		}
	}
}

// The collection page is one width: its header and frames take the padding
// the page's own sections below use (--sec-px), so the description box and
// the Curation fields end where each other do, on a desktop and a phone.
func TestTheCollectionPageIsOneWidth(t *testing.T) {
	css := documentsDetailAssets
	for what, want := range map[string]string{
		"the frames pad as a section does":            ".docs-section { background: var(--bg-1); border: 1px solid var(--border); border-radius: calc(var(--btn-radius) * 2); padding: var(--sec-py) var(--sec-px); }",
		"the header text sits where a section's does": ".docs-detail-hdr { padding: 0 calc(var(--sec-px) + 1px) 0.8rem;",
		"the card's own side padding is given back":   ".docs-detail { --sec-py: 1rem; --sec-px: 1.15rem; padding: 0.5rem 0; margin: 0 -0.2rem;",
		"a phone uses a section's phone padding":      "@media (max-width: 700px) { .docs-detail { --sec-py: 0.85rem; --sec-px: 0.8rem; } }",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("%s: %q is gone", what, want)
		}
	}
}

// Research and Audit are watched, not waited on: a page that opens while one
// runs rejoins it (spinner, progress line, Stop), one that opens after it ended
// is told how it went, a click starts one and reads its progress, and Stop
// asks it to end. Run as shipped, against a server stood in for by replies.
func TestResearchAndAuditAreWatchedRunsWithAStop(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	fn := func(name string) string {
		i := strings.Index(documentsDetailAssets, "  function "+name+"(")
		if i < 0 {
			t.Fatalf("%s is gone", name)
		}
		j := strings.Index(documentsDetailAssets[i:], "\n  }\n")
		if j < 0 {
			t.Fatalf("%s has no end", name)
		}
		return documentsDetailAssets[i : i+j+4]
	}
	harness := `
function node() {
  return {style: {}, textContent: '', disabled: false, kids: [], listeners: {},
    addEventListener: function(e, f) { this.listeners[e] = f; },
    appendChild: function(c) { this.kids.push(c); },
    insertBefore: function(c) { this.kids.unshift(c); }};
}
var document = {createElement: function() { return node(); }};
var cid = 'c1';
function api(p) { return p; }
var busy = 0, unbusy = 0;
var window = {uiBusyButton: function() { busy++; return {stop: function() { unbusy++; }}; }};
// The two-second timer, ticked by hand.
var ticks = [];
function setInterval(f) { ticks.push(f); return ticks.length; }
function clearInterval(id) { ticks[id - 1] = null; }
function tick() { ticks.forEach(function(f) { if (f) f(); }); }
var replies = {}, sent = [];
function fetch(url, opts) {
  sent.push({url: url, method: (opts && opts.method) || 'GET', body: opts && opts.body});
  var r = replies[url] || {};
  return Promise.resolve({ok: true, json: function() { return Promise.resolve(r); }, text: function() { return Promise.resolve(''); }});
}
function flush() { return new Promise(function(r) { setTimeout(r, 5); }); }
` + fn("collectionJob") + "\n" + fn("outcomeColor") + `
function fail(msg) { console.log(msg); process.exit(1); }
function page() {
  var box = node(), st = node(), btn = node();
  st.parentNode = box;
  return {st: st, btn: btn, stop: function() { return box.kids[0]; }};
}
function posts(url) { return sent.filter(function(x) { return x.url === url && x.method === 'POST'; }); }
(async function() {
  var AP = '/api/collections/c1/audit/progress', RP = '/api/collections/c1/research/progress';

  // Opened while an audit runs: it rejoins, and Stop asks it to end.
  replies[AP] = {progress: 'Auditing - 1 of 6: Setup - 4s'};
  var ended = [];
  var a = page();
  collectionJob('audit', a.btn, a.st, function() { return {}; }, function(p, watched, show) { ended.push([p.outcome, p.report, watched]); show(p.outcome); });
  await flush();
  if (busy !== 1 || a.st.textContent !== 'Auditing - 1 of 6: Setup - 4s' || a.stop().style.display !== '') fail('did not rejoin a running audit: busy ' + busy + ' status ' + a.st.textContent);
  a.stop().listeners.click();
  await flush();
  if (posts('/api/collections/c1/audit/stop').length !== 1 || a.st.textContent !== 'Stopping after the step running now...') fail('Stop: ' + JSON.stringify(sent) + ' ' + a.st.textContent);
  // A tick while it winds down keeps saying it is stopping.
  tick(); await flush();
  if (a.st.textContent !== 'Stopping after the step running now...') fail('the Stopping line was overwritten: ' + a.st.textContent);
  // It ends while watched: the outcome, with the report, and the page idle.
  replies[AP] = {outcome: 'Stopped after 9s.', report: '# R'};
  tick(); await flush();
  if (ended.length !== 1 || ended[0][0] !== 'Stopped after 9s.' || ended[0][1] !== '# R' || ended[0][2] !== true) fail('the end, watched: ' + JSON.stringify(ended));
  if (unbusy !== 1 || a.stop().style.display !== 'none' || a.stop().disabled) fail('an ended run left the page busy');
  sent = [];
  tick(); await flush();
  if (sent.length) fail('the page went on reading after the end: ' + JSON.stringify(sent));

  // Opened after it ended: told how it went, not watched.
  var b = page(); ended = [];
  collectionJob('audit', b.btn, b.st, function() { return {}; }, function(p, watched) { ended.push([p.outcome, watched]); });
  await flush();
  if (ended.length !== 1 || ended[0][1] !== false || b.stop().style.display !== 'none') fail('a page opened after the end: ' + JSON.stringify(ended));

  // A click starts research with the page's body and reads its progress; a
  // second click while it runs starts nothing.
  busy = unbusy = 0; sent = [];
  replies[RP] = {};
  replies['/api/collections/c1/research'] = {running: true};
  var c = page(), endedR = [];
  collectionJob('research', c.btn, c.st, function() { return {topic: 'agent join'}; }, function(p, watched) { endedR.push(watched); });
  await flush();
  if (busy !== 0 || endedR.length) fail('nothing running, yet the page looked busy');
  replies[RP] = {progress: 'Researching - 1 of 1: agent join - 0 documents added - 2s'};
  c.btn.listeners.click();
  await flush();
  var post = posts('/api/collections/c1/research')[0];
  if (!post || JSON.parse(post.body).topic !== 'agent join') fail('start: ' + JSON.stringify(sent));
  if (c.st.textContent.indexOf('Researching - 1 of 1') !== 0 || c.stop().style.display !== '') fail('after the start the page did not read its progress: ' + c.st.textContent);
  c.btn.listeners.click();
  await flush();
  if (posts('/api/collections/c1/research').length !== 1) fail('a click while running started another run');
  replies[RP] = {outcome: 'Done in 40s, 1 document added.'};
  tick(); await flush();
  if (endedR.length !== 1 || endedR[0] !== true) fail('research end, watched: ' + JSON.stringify(endedR));

  // A start the server turns down says why and leaves the page idle.
  replies[RP] = {};
  replies['/api/collections/c1/audit'] = {running: false, message: 'This collection has no documents yet: nothing to audit.'};
  replies[AP] = {};
  var d = page();
  collectionJob('audit', d.btn, d.st, function() { return {}; }, function() {});
  await flush();
  d.btn.listeners.click();
  await flush();
  if (d.st.textContent !== 'This collection has no documents yet: nothing to audit.' || d.stop().style.display !== 'none') fail('a refused start: ' + d.st.textContent);

  // Nothing to start (no topic): nothing is sent.
  var e = page();
  collectionJob('research', e.btn, e.st, function() { return null; }, function() {});
  await flush();
  sent = [];
  e.btn.listeners.click();
  await flush();
  if (sent.length) fail('a click with nothing to start sent ' + JSON.stringify(sent));

  if (outcomeColor({outcome: 'Failed after 3s: x'}).indexOf('danger') < 0 || outcomeColor({outcome: 'Stopped after 3s.'}).indexOf('danger') < 0 || outcomeColor({outcome: 'Done in 3s.'}).indexOf('accent') < 0) fail('outcome colours');
  console.log('ok');
})();
`
	f := filepath.Join(t.TempDir(), "jobs.js")
	if err := os.WriteFile(f, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, f).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("%v: %s", err, out)
	}
}
