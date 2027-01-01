// Web assets for the Knowledge app — embedded HTML + CSS + JS for
// the two pages: list (collections grid) and detail (per-collection
// upload + documents + search).
//
// CSS/DOM IDs intentionally keep their original "docs-" prefix so
// no styles need to be renamed during the Documents → Knowledge rename.
// The user-visible labels say "collection" / "knowledge"; the internals
// stay docs-prefixed for git-history sanity.

package knowledge

const documentsListBody = `
<div class="docs-page">
  <div class="docs-hdr">
    <p class="docs-intro">Reusable document collections. Create a named bundle of documents, then attach it to whichever agents or experts need it via their Knowledge picker. When one of them answers, it searches the collection and works from what it finds. Use this for domain-scoped reference material that more than one agent might want; for files private to a single agent, use that agent's own Knowledge button instead.</p>
    <button id="docs-import" class="ui-row-btn" title="Preview a collection somebody exported, then bring it into your own knowledge">Import...</button>
    <button id="docs-new" class="ui-row-btn primary">+ New collection</button>
  </div>
  <div id="docs-status" class="docs-status"></div>
  <div id="docs-list"></div>
</div>
`

const documentsListAssets = `<style>
.docs-page { padding: 0.5rem; }
/* The section after the collections (Bulletins) lines up with their cards:
   they sit inside the card's 0.2rem and this page's 0.5rem, so the section
   is inset by the same 0.7rem instead of running past them on both sides. */
.ui-card:has(.docs-page) ~ .ui-section { margin-left: 0.7rem; margin-right: 0.7rem; }
.docs-hdr { display: flex; align-items: flex-start; gap: 1rem; margin-bottom: 1rem; flex-wrap: wrap; }
.docs-intro { flex: 1; min-width: 260px; margin: 0; color: var(--text-mute); font-size: var(--fs-md, 0.88rem); line-height: 1.45; }
.docs-status { font-size: var(--fs-sm, 0.8rem); color: var(--text-mute); margin-bottom: 0.6rem; min-height: 1.2em; }
/* Collection cards. A card's colour says how you hold the collection: the accent for your own, the theme's second accent for one you
   maintain for its owner, its third for one shared with you or with everyone
   here. The card is washed with that colour from the corner. Whose it is, and how you have it, sits under
   the name. The card is a link, so it opens in a new tab and takes the
   keyboard like one. */
.docs-list { display: grid; grid-template-columns: repeat(auto-fill, minmax(260px, 1fr)); gap: 0.85rem; }
.docs-card {
  --tone: var(--accent);
  position: relative; display: flex; flex-direction: column; gap: 0.7rem;
  padding: 1rem 1rem 0.85rem; border-radius: calc(var(--btn-radius) * 7 / 3);
  background: linear-gradient(155deg, color-mix(in srgb, var(--tone) 10%, var(--bg-1)) 0%, var(--bg-1) 60%);
  border: 1px solid var(--border);
  color: inherit; text-decoration: none;
  transition: transform 0.15s ease, border-color 0.15s ease, box-shadow 0.15s ease;
}
.docs-card:hover {
  transform: translateY(calc(var(--lift, 2px) * -1));
  border-color: color-mix(in srgb, var(--tone) 55%, var(--border));
  box-shadow: 0 12px 28px -18px var(--lift-glow, color-mix(in srgb, var(--tone) 80%, transparent));
}
.docs-card:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px; }
.docs-card.held-maintain { --tone: var(--accent-2, var(--accent)); }
.docs-card.held-shared { --tone: var(--accent-3, var(--accent)); }
.docs-card-title { min-width: 0; }
.docs-card-name {
  font-weight: 600; color: var(--text-hi); font-size: var(--fs-lg, 1rem); line-height: 1.25; overflow-wrap: anywhere;
  display: block; max-height: calc(2 * 1lh); overflow: hidden; animation: ui-cut-fade-y linear both; animation-timeline: scroll(self block);
}
.docs-card-sub { margin-top: 0.1rem; font-size: var(--fs-xs, 0.78rem); color: var(--text-mute); overflow: hidden; text-overflow: clip; animation: ui-cut-fade-x linear both; animation-timeline: scroll(self inline); white-space: nowrap; }
.docs-card-desc {
  color: var(--text-mute); font-size: var(--fs-sm, 0.84rem); line-height: 1.45; min-height: 2.9em;
  display: block; max-height: calc(2 * 1lh); overflow: hidden; animation: ui-cut-fade-y linear both; animation-timeline: scroll(self block);
}
.docs-card-desc.none { font-style: italic; opacity: 0.7; }
/* The counts and the date wrap rather than run off the card: at a card's
   narrowest, two large counts leave no room, and the date was pushed past the
   right edge. A count keeps its word; the date takes the next line, right. */
.docs-card-foot { display: flex; flex-wrap: wrap; align-items: baseline; gap: 0.25rem 1rem; margin-top: auto; font-size: var(--fs-xs, 0.78rem); color: var(--text-mute); }
.docs-card-stat { white-space: nowrap; }
.docs-card-stat b { margin-right: 0.25rem; font-size: var(--fs-md, 0.9rem); font-weight: 600; color: var(--text); font-variant-numeric: tabular-nums; }
.docs-card-when { margin-left: auto; white-space: nowrap; }
.docs-empty { color: var(--text-mute); font-style: italic; padding: 2rem; text-align: center; border: 1px dashed var(--border); border-radius: calc(var(--btn-radius) * 7 / 3); }
</style>
<script>
(function() {
  function api(path) { return '/orchestrate' + path; }
  function $(sel) { return document.querySelector(sel); }
  var list = $('#docs-list');
  var status = $('#docs-status');
  var newBtn = $('#docs-new');

  function load() {
    if (status) {
      status.textContent = 'Loading...';
      if (window.uiLoading) { status.textContent = ''; status.appendChild(window.uiLoading()); }
    }
    fetch(api('/api/collections'), {credentials: 'same-origin'}).then(function(r) {
      if (!r.ok) return r.text().then(function(t){ throw new Error(t || ('HTTP ' + r.status)); });
      return r.json();
    }).then(function(d) {
      status.textContent = '';
      render(d && d.collections || []);
    }).catch(function(err) {
      status.style.color = 'var(--danger,#ff7b72)';
      status.textContent = 'Failed to load: ' + (err && err.message || err);
    });
  }

  function render(cols) {
    list.innerHTML = '';
    if (cols.length === 0) {
      var empty = document.createElement('div');
      empty.className = 'docs-empty';
      empty.textContent = 'No collections yet. Click "+ New collection" to create your first.';
      list.appendChild(empty);
      return;
    }
    var grid = document.createElement('div');
    grid.className = 'docs-list';
    list.appendChild(grid);
    cols.forEach(function(c) { grid.appendChild(card(c)); });
  }

  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text != null) e.textContent = text;
    return e;
  }

  // held is how this person holds the collection, which is what its colour
  // says: their own, one they maintain, or one shared with them.
  function held(c) {
    if (c.role === 'yours') return '';
    return c.role === 'maintain' ? 'held-maintain' : 'held-shared';
  }

  function ago(iso) {
    var t = iso ? new Date(iso).getTime() : 0;
    if (!t || t <= 0) return '';
    var s = Math.max(0, Math.round((Date.now() - t) / 1000));
    if (s < 3600) return 'just now';
    if (s < 86400) return Math.round(s / 3600) + 'h ago';
    if (s < 86400 * 60) return Math.round(s / 86400) + 'd ago';
    return new Date(t).toLocaleDateString(undefined, {month: 'short', year: 'numeric'});
  }

  // whose says who it belongs to and how this person has it.
  function whose(c) {
    var deploy = c.scope === 'deployment';
    if (c.role === 'yours') return deploy ? 'Yours, for everyone here' : 'Yours';
    if (c.role === 'maintain') return 'You maintain it for ' + c.owner;
    if (deploy) return 'For everyone here';
    return c.owner ? 'Shared by ' + c.owner : 'Shared with you';
  }

  function stat(n, one, many) {
    var s = el('span', 'docs-card-stat');
    s.appendChild(el('b', '', (n || 0).toLocaleString()));
    s.appendChild(document.createTextNode(n === 1 ? one : many));
    return s;
  }

  function card(c) {
    var a = el('a', 'docs-card');
    var h = held(c);
    if (h) a.classList.add(h);
    a.href = '/knowledge/c/' + encodeURIComponent(c.id);

    var name = (c.name || '').trim();
    var title = el('div', 'docs-card-title');
    title.appendChild(el('div', 'docs-card-name', name || '(unnamed)'));
    title.appendChild(el('div', 'docs-card-sub', whose(c)));
    a.appendChild(title);

    var desc = (c.description || '').trim();
    a.appendChild(el('div', 'docs-card-desc' + (desc ? '' : ' none'), desc || 'No description yet.'));

    var foot = el('div', 'docs-card-foot');
    foot.appendChild(stat(c.documents, 'document', 'documents'));
    foot.appendChild(stat(c.chunks, 'passage', 'passages'));
    var when = ago(c.updated || c.created);
    if (when) foot.appendChild(el('span', 'docs-card-when', when));
    a.appendChild(foot);
    return a;
  }

  // Import goes through the shared bundle client (core ArtifactClientJS,
  // loaded in the page head) against the person's own account endpoints.
  var importBtn = $('#docs-import');
  if (importBtn) importBtn.addEventListener('click', function() {
    if (!window.gohortArtifacts) return;
    window.gohortArtifacts.importFlow({
      previewURL: '/account/api/artifacts/preview',
      importURL: '/account/api/artifacts/import',
      subtitle: 'A collection lands as your own, and its documents are indexed again in the background, so search reaches them a little after the import finishes. A name you already have is skipped.',
      onDone: function() { load(); }
    });
  });

  // + New collection: the framework's form (newCollectionForm) in the
  // framework's dialog, as a ModalButton opens one: its Create, which posts
  // and opens the new collection, sits in the footer beside Close, and its
  // ✨ Draft with AI stays by the fields. There is no close on a click
  // outside it (a drag-select copy would dismiss it mid-copy); Close closes.
  newBtn.addEventListener('click', function() {
    window.uiOpenComponentDialog({
      title: 'New collection',
      subtitle: 'A named bundle of documents your agents and skills can search. Say what it is for, and a few questions set it up.',
      width: 'min(760px, 96vw)',
      component: window.knowledgeNewCollectionForm,
    });
  });

  load();
})();
</script>`

const documentsDetailBody = `
<div class="docs-detail">
  <div class="docs-detail-hdr">
    <div class="docs-detail-name"><span id="docs-name">Loading...</span><button id="docs-rename" class="ui-row-btn" data-need="owner">Rename</button><button id="docs-share" class="ui-row-btn" data-need="owner" title="Who may use this collection: people, a team you are on, or Everyone">Share</button><button id="docs-export" class="ui-row-btn" title="Download this collection as a portable bundle, document text travels, embeddings are rebuilt on import">Export</button><button id="docs-delete" class="ui-row-btn danger" data-need="owner">Delete</button></div>
    <div class="docs-desc-wrap">
      <textarea id="docs-desc" class="docs-detail-desc-edit" placeholder="Describe what this collection should contain. The plan's search terms are written from it: be specific (e.g. &quot;Official Kubernetes API reference, operator best practices, and our cluster runbook&quot;)."></textarea>
      <div class="docs-desc-actions" data-need="maintain">
        <button id="docs-desc-save" class="ui-row-btn" disabled>Save</button>
        <button id="docs-desc-suggest" class="ui-row-btn" title="Work out the description with the assistant: it knows what the collection holds">✨ Get assistance</button>
        <span id="docs-desc-status"></span>
      </div>
    </div>
    <div id="docs-meta" class="docs-detail-meta"></div>
    <div id="docs-keeper" class="docs-detail-meta" data-need="owner"></div>
    <div id="docs-access" class="docs-detail-meta"></div>
  </div>

  <div class="docs-section" data-need="add">
    <div class="docs-section-title">Upload</div>
    <div class="docs-upload-row">
      <input id="docs-file" type="file" accept=".pdf,.docx,.doc,.txt,.md,.log,.csv,.json,.yaml,.yml,.html,.htm,application/pdf,application/vnd.openxmlformats-officedocument.wordprocessingml.document,application/json,text/plain,text/markdown,text/csv,text/html" />
      <button id="docs-upload" class="ui-row-btn primary" disabled>Upload</button>
      <span id="docs-upload-status"></span>
    </div>
    <div class="docs-upload-row" style="margin-top:0.6rem;align-items:center;gap:0.5rem">
      <button id="docs-paste" class="ui-row-btn" title="Add a note, runbook, config or JSON you have on the clipboard as one document">Paste text...</button>
      <span class="docs-section-help" style="margin:0">Markdown, plain text, or a JSON object. Pasting again under the same title replaces the document.</span>
      <span id="docs-paste-status"></span>
    </div>
  </div>

  <div class="docs-section" data-need="add">
    <div class="docs-section-title">From the web</div>
    <div class="docs-section-help">Pages you pick yourself, pages Find sources turns up for you to pick, and topics to research. What you pick is not checked: you chose it. To have pages found and checked for you, use the plan under Curation.</div>
    <label style="display:block;font-size:var(--fs-sm, 0.82rem);font-weight:600;color:var(--text);margin-top:0.6rem">Articles to fetch (optional)</label>
    <div class="docs-section-help" style="margin-top:0.15rem;font-size:var(--fs-xs, 0.74rem)">Particular articles this collection should hold: paste a link, or describe one to search for (e.g. &quot;IRS Publication 17, 2026 edition&quot;). A run of the plan fetches these first; Fetch these only fetches them now. Each is fetched once; taking one off the list keeps its document.</div>
    <div id="docs-articles-list" style="display:flex;flex-direction:column;gap:0.3rem;margin:0.4rem 0"></div>
    <div style="display:flex;align-items:center;gap:0.4rem;flex-wrap:wrap">
      <input id="docs-articles-input" data-need="maintain" type="text" placeholder="A link, or the article to look for"
        style="flex:1;min-width:12rem;background:var(--bg-0);color:var(--text);border:1px solid var(--border);border-radius:4px;padding:0.35rem 0.55rem;font:inherit;font-size:var(--fs-sm, 0.85rem)">
      <button id="docs-articles-add" class="ui-row-btn" data-need="maintain" disabled>+ Add</button>
      <button id="docs-articles-fetch" class="ui-row-btn" disabled title="Fetch the listed articles not fetched yet, without running the plan">Fetch these only</button>
      <span id="docs-articles-status" style="font-size:var(--fs-2xs, 0.72rem);color:var(--text-mute)"></span>
    </div>
    <div id="docs-find-sources" style="margin-top:0.8rem;padding-top:0.6rem;border-top:1px solid var(--border)"></div>
    <div class="docs-upload-row" style="margin-top:0.8rem;align-items:center;gap:0.5rem;padding-top:0.6rem;border-top:1px solid var(--border);flex-wrap:wrap">
      <input id="docs-research-topic" type="text" placeholder="Research a topic and add the write-up, with its sources: e.g. RKE2 agent join + ports"
        style="flex:1;min-width:16rem;background:var(--bg-0);color:var(--text);border:1px solid var(--border);border-radius:4px;padding:0.3rem 0.5rem;font:inherit;font-size:var(--fs-sm, 0.85rem)">
      <button id="docs-research" class="ui-row-btn">Research &amp; add</button>
      <span id="docs-research-status"></span>
    </div>
  </div>

  <div class="docs-section">
    <div class="docs-section-title" style="display:flex;align-items:center;gap:0.6rem">
      <span>Documents</span>
      <button id="docs-audit" class="ui-row-btn" data-need="maintain" style="margin-left:auto;font-weight:600" title="Check the oldest documents for staleness with cited web research">Audit</button>
      <span id="docs-audit-status" style="font-size:var(--fs-xs, 0.74rem);color:var(--text-mute)"></span>
    </div>
    <div id="docs-bulk-bar" data-need="maintain" style="display:none;align-items:center;gap:0.6rem;padding:0.4rem 0.6rem;background:var(--bg-2);border:1px solid var(--border);border-radius:4px;margin-bottom:0.4rem">
      <span id="docs-bulk-count" style="font-size:var(--fs-sm, 0.82rem);color:var(--text);font-weight:600"></span>
      <button id="docs-bulk-delete" class="ui-row-btn danger">Remove selected</button>
      <span id="docs-bulk-status" style="font-size:var(--fs-xs, 0.74rem);color:var(--text-mute);margin-left:auto"></span>
    </div>
    <div id="docs-sources"></div>
  </div>

  <div class="docs-section">
    <div class="docs-section-title">Search</div>
    <div class="docs-search-row">
      <input id="docs-q" type="text" placeholder="Search this collection for..." />
      <button id="docs-go" class="ui-row-btn">Search</button>
    </div>
    <div id="docs-hits"></div>
  </div>
</div>
`

const documentsDetailAssets = `<style>
/* What the viewer may do with this collection (its record's "access"): a
   control marked data-need shows only to a level that may use it. Hidden
   until the record arrives, so a control never flashes in for a reader. */
.docs-detail:not([data-access]) [data-need],
.docs-detail[data-access="read"] [data-need],
.docs-detail[data-access="add"] [data-need="maintain"],
.docs-detail[data-access="add"] [data-need="owner"],
.docs-detail[data-access="maintain"] [data-need="owner"] { display: none !important; }
/* One width down the page: the header's text and every frame here line up
   with the page's own sections below them (Curation, Held), which take
   their padding from --sec-py/--sec-px. The card this sits in pads 0.2rem
   at the sides, which the negative margin gives back. */
.docs-detail { --sec-py: 1rem; --sec-px: 1.15rem; padding: 0.5rem 0; margin: 0 -0.2rem; display: flex; flex-direction: column; gap: 1rem; }
@media (max-width: 700px) { .docs-detail { --sec-py: 0.85rem; --sec-px: 0.8rem; } }
/* The paste dialog's form: label over field, the full width of a wide
   dialog, and room to see what was pasted. */
.docs-modal-form { display: flex; flex-direction: column; gap: 0.3rem; width: 820px; max-width: 100%; box-sizing: border-box; }
.docs-modal-form label { font-size: var(--fs-sm, 0.82rem); font-weight: 600; color: var(--text); margin-top: 0.4rem; }
.docs-modal-form input, .docs-modal-form textarea { width: 100%; box-sizing: border-box; background: var(--bg-0); color: var(--text); border: 1px solid var(--border); border-radius: 4px; padding: 0.45rem 0.6rem; font: inherit; font-size: var(--fs-sm, 0.85rem); }
.docs-modal-form textarea { min-height: min(55vh, 34rem); resize: vertical; font-family: var(--font-mono, ui-monospace, monospace); line-height: 1.45; }
.docs-detail-hdr { padding: 0 calc(var(--sec-px) + 1px) 0.8rem; border-bottom: 1px solid var(--border); }
.docs-detail-name { display: flex; align-items: center; gap: 0.5rem; flex-wrap: wrap; margin-bottom: 0.3rem; }
.docs-detail-name span { font-size: 1.3rem; font-weight: 600; color: var(--text); flex: 1; min-width: 200px; }
/* On a phone the name takes its own line, so Rename, Export and Delete stay
   together on the next rather than Delete wrapping off alone. */
@media (max-width: 800px) { .docs-detail-name span { flex-basis: 100%; } }
.docs-detail-desc { color: var(--text-mute); font-size: var(--fs-md, 0.88rem); line-height: 1.45; margin-bottom: 0.5rem; }
.docs-desc-wrap { margin-bottom: 0.5rem; }
.docs-detail-desc-edit { width: 100%; min-height: 4.5rem; resize: vertical; background: var(--bg-0); color: var(--text); border: 1px solid var(--border); border-radius: var(--btn-radius, 6px); padding: 0.5rem 0.6rem; font: inherit; font-size: var(--fs-sm, 0.85rem); line-height: 1.45; }
.docs-detail-desc-edit:focus { border-color: var(--accent, #56d364); outline: none; }
.docs-desc-actions { display: flex; flex-wrap: wrap; align-items: center; gap: 0.5rem; margin-top: 0.4rem; }
.docs-desc-actions span { font-size: var(--fs-xs, 0.74rem); color: var(--text-mute); }
.docs-detail-meta { font-size: var(--fs-xs, 0.74rem); color: var(--text-mute); display: flex; flex-wrap: wrap; gap: 0.3rem 1rem; }
.docs-section { background: var(--bg-1); border: 1px solid var(--border); border-radius: calc(var(--btn-radius) * 2); padding: var(--sec-py) var(--sec-px); }
.docs-section-title { font-weight: 600; color: var(--text); margin-bottom: 0.4rem; }
.docs-section-help { font-size: var(--fs-xs, 0.74rem); color: var(--text-mute); margin-bottom: 0.5rem; }
.docs-upload-row, .docs-search-row { display: flex; gap: 0.5rem; align-items: center; flex-wrap: wrap; }
.docs-upload-row input[type=file] { flex: 1; min-width: 0; font-size: var(--fs-sm, 0.85rem); }
.docs-upload-row span { font-size: var(--fs-xs, 0.74rem); color: var(--text-mute); }
.docs-search-row input { flex: 1; min-width: 0; background: var(--bg-0); color: var(--text); border: 1px solid var(--border); border-radius: var(--btn-radius, 6px); padding: 0.4rem 0.6rem; font: inherit; }
#docs-sources, #docs-hits, #docs-agents { display: flex; flex-direction: column; gap: 0.3rem; margin-top: 0.4rem; }
.docs-row { display: flex; align-items: center; gap: 0.5rem; padding: 0.4rem 0.6rem; background: var(--bg-0); border: 1px solid var(--border); border-radius: var(--btn-radius, 6px); font-size: var(--fs-sm, 0.84rem); }
.docs-row-name { flex: 1; min-width: 0; overflow: hidden; text-overflow: clip; animation: ui-cut-fade-x linear both; animation-timeline: scroll(self inline); white-space: nowrap; }
.docs-row-meta { color: var(--text-mute); font-size: var(--fs-2xs, 0.72rem); }
.docs-hit { padding: 0.6rem; background: var(--bg-0); border: 1px solid var(--border); border-radius: 4px; }
.docs-hit-section { font-weight: 600; color: var(--text); margin-bottom: 0.3rem; font-size: var(--fs-sm, 0.85rem); }
.docs-hit-text { color: var(--text-mute); font-size: var(--fs-sm, 0.82rem); line-height: 1.45; white-space: pre-wrap; }
.docs-empty { color: var(--text-mute); font-style: italic; padding: 0.4rem 0; font-size: var(--fs-sm, 0.84rem); }
.docs-agent-row { display: flex; align-items: center; gap: 0.6rem; padding: 0.3rem 0.5rem; }
.docs-agent-row label { flex: 1; cursor: pointer; }
</style>
<script>
(function() {
  function api(path) { return '/orchestrate' + path; }
  function $(sel) { return document.querySelector(sel); }
  function parseID() {
    var path = window.location.pathname;
    // Accept both /knowledge/c/<id> (current) and /documents/c/<id>
    // (legacy back-compat: the redirect normally handles this but
    // accept it directly too in case the redirect is bypassed).
    var m = path.match(/\/(?:knowledge|documents)\/c\/([^/]+)/);
    return m ? decodeURIComponent(m[1]) : '';
  }
  var cid = parseID();
  if (!cid) {
    document.querySelector('.docs-detail').innerHTML = '<div class="docs-empty">Collection ID missing from URL.</div>';
    return;
  }

  // Find sources, mounted where what it finds goes: under Articles to fetch.
  // The server sends it only to someone who may add documents.
  (function() {
    var host = document.getElementById('docs-find-sources');
    if (!host) return;
    if (window.knowledgeFindSources && window.uiMountComponent) {
      window.uiMountComponent(window.knowledgeFindSources, host);
    } else {
      host.style.display = 'none';
    }
  })();

  var loadedDescription = '';
  // curationHeading is the Curation section's title, on a page that has
  // one (its owner's); curationLink a link that goes to it.
  function curationHeading() {
    return Array.from(document.querySelectorAll('.ui-section-h,h1,h2,h3,h4,[class*=section-title]'))
      .find(function(e) { return /^\s*curation\b/i.test(e.textContent); });
  }
  function curationLink(text) {
    var jump = document.createElement('a');
    jump.href = '#';
    jump.textContent = text;
    jump.addEventListener('click', function(ev) {
      ev.preventDefault();
      var t = curationHeading();
      if (t) t.scrollIntoView({behavior: 'smooth', block: 'start'});
    });
    return jump;
  }

  function loadDetail() {
    fetch(api('/api/collections/' + encodeURIComponent(cid)), {credentials: 'same-origin'})
      .then(function(r){ if (!r.ok) return r.text().then(function(t){ throw new Error(t); }); return r.json(); })
      .then(function(c) {
        document.title = (c.name || 'Collection') + ': Documents';
        $('#docs-name').textContent = c.name || '(unnamed)';
        // What this viewer may do. Controls marked data-need show only to a
        // level that may use them (the rules at the top of the styles); the
        // server still refuses anything else.
        var access = c.access || 'read';
        document.querySelector('.docs-detail').setAttribute('data-access', access);
        var descBox = $('#docs-desc');
        if (descBox) descBox.readOnly = (access === 'read' || access === 'add');
        var accessLine = $('#docs-access');
        if (accessLine) {
          var line = '';
          var viaApp = c.shared_with_app_users && c.owning_app;
          if (!c.owner && access === 'read') line = "The deployment's shared knowledge: everybody can read it, and an administrator changes it.";
          else if (viaApp && access === 'read') line = 'Shared with you by ' + c.owner + ' through the app ' + c.owning_app + ': search it by attaching it to your agents. The app adds to it.';
          else if (viaApp && access === 'owner') line = 'Part of the app ' + c.owning_app + ', open to everyone who can open the app. The app adds to it.';
          else if (access === 'read') line = 'Shared with you to read by ' + c.owner + '.';
          else if (access === 'add') line = 'Shared with you by ' + c.owner + ': you can add documents to it.';
          else if (access === 'maintain') line = 'Shared with you by ' + c.owner + ': you look after what is in it.';
          accessLine.textContent = line;
        }
        loadedDescription = c.description || '';
        // Don't blow away an in-progress edit: only refill the textarea
        // when its current value matches the previously-loaded value.
        var ta = $('#docs-desc');
        if (ta && (ta.value === '' || ta.value === ta.dataset.lastLoaded)) {
          ta.value = loadedDescription;
        }
        if (ta) {
          ta.dataset.lastLoaded = loadedDescription;
          $('#docs-desc-save').disabled = (ta.value === loadedDescription);
        }
        $('#docs-meta').textContent = (c.documents || 0) + ' documents - ' + (c.chunks || 0) + ' passages';
        // Who keeps it current, said at the top: the setting itself is far
        // down the page, under everything you can do by hand.
        var keeper = $('#docs-keeper');
        if (keeper) {
          // How often its plan runs on its own (orchestrate autoCurationOf).
          keeper.textContent = (c.auto_curation && c.auto_curation !== 'never')
            ? 'Auto-Curation every ' + c.auto_curation + '. '
            : 'Auto-Curation off. ';
          keeper.appendChild(curationLink('Curation ↓'));
        }
        loadedArticles = c.articles || [];
        renderArticles(loadedArticles);
      }).catch(function(err) {
        $('#docs-name').textContent = '(failed to load)';
        var ta = $('#docs-desc'); if (ta) ta.value = err && err.message || err;
      });
  }

  // Articles to fetch: an add/remove list, each row
  // saying whether it is in yet and, when it is, where from. The whole list
  // is PATCHed on every change; the server keeps what was fetched for the
  // entries that stay.
  var loadedArticles = [];
  function renderArticles(rows) {
    var host = $('#docs-articles-list');
    if (!host) return;
    host.innerHTML = '';
    var pending = 0;
    if (rows.length === 0) {
      var emp = document.createElement('div');
      emp.style.cssText = 'font-size:var(--fs-xs, 0.78rem);color:var(--text-mute);font-style:italic';
      emp.textContent = '(none listed: the search terms in the plan find the rest)';
      host.appendChild(emp);
    }
    rows.forEach(function(row, idx) {
      var el = document.createElement('div');
      el.style.cssText = 'display:flex;align-items:center;gap:0.4rem;padding:0.3rem 0.55rem;background:var(--bg-0);border:1px solid var(--border);border-radius:4px;font-size:var(--fs-sm, 0.82rem)';
      var label = document.createElement('span');
      label.style.cssText = 'flex:1;min-width:0;word-break:break-word';
      label.textContent = row.article;
      var state = document.createElement('span');
      state.style.cssText = 'font-size:var(--fs-2xs, 0.72rem);flex-shrink:0';
      var from = row.fetched_from || '';
      if (from) {
        var a = document.createElement('a');
        a.textContent = '✓ fetched';
        a.title = from;
        if (/^https?:\/\//i.test(from)) { a.href = from; a.target = '_blank'; a.rel = 'noopener noreferrer'; }
        a.style.color = 'var(--accent,#56d364)';
        state.appendChild(a);
      } else {
        pending++;
        state.textContent = 'not fetched yet';
        state.style.color = 'var(--text-mute)';
      }
      var del = document.createElement('button');
      del.type = 'button';
      del.className = 'ui-icon-btn danger';
      del.textContent = '✕';
      del.title = 'Take this off the list (its document stays)';
      del.setAttribute('data-need', 'maintain');
      del.addEventListener('click', function() {
        var next = rows.map(function(r){ return r.article; });
        next.splice(idx, 1);
        saveArticles(next);
      });
      el.appendChild(label); el.appendChild(state); el.appendChild(del);
      host.appendChild(el);
    });
    var fetchBtn = $('#docs-articles-fetch');
    if (fetchBtn && !fetchBtn.dataset.busy) fetchBtn.disabled = pending === 0;
  }
  function saveArticles(list) {
    var st = $('#docs-articles-status');
    st.style.color = 'var(--text-mute)';
    st.textContent = 'Saving...';
    fetch(api('/api/collections/' + encodeURIComponent(cid)), {
      method: 'PATCH', credentials: 'same-origin',
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({articles: list}),
    }).then(function(r){
      if (!r.ok) return r.text().then(function(t){ throw new Error(t); });
      st.style.color = 'var(--accent,#56d364)';
      st.textContent = 'Saved';
      setTimeout(function(){ if (st.textContent === 'Saved') st.textContent = ''; }, 1800);
      loadDetail();
    }).catch(function(err){
      st.style.color = 'var(--danger,#ff7b72)';
      st.textContent = 'Save failed: ' + (err && err.message || err);
    });
  }
  (function(){
    var inp = $('#docs-articles-input');
    var btn = $('#docs-articles-add');
    if (!inp || !btn) return;
    function refreshBtn(){ btn.disabled = inp.value.trim().length === 0; }
    inp.addEventListener('input', refreshBtn);
    inp.addEventListener('keydown', function(ev) {
      if (ev.key === 'Enter' && !btn.disabled) { ev.preventDefault(); btn.click(); }
    });
    btn.addEventListener('click', function() {
      var v = inp.value.trim();
      if (!v) return;
      var next = loadedArticles.map(function(r){ return r.article; });
      next.push(v);
      saveArticles(next);
      inp.value = '';
      refreshBtn();
      inp.focus();
    });
  })();
  // Fetch these only: the listed articles not in yet, and no searches of
  // auto-fill's own.
  $('#docs-articles-fetch') && $('#docs-articles-fetch').addEventListener('click', function() {
    var btn = $('#docs-articles-fetch');
    var st = $('#docs-articles-status');
    var orig = btn.textContent;
    btn.disabled = true;
    btn.dataset.busy = '1';
    var frames = ['⠋','⠙','⠹','⠸','⠼','⠴','⠦','⠧','⠇','⠏'];
    var fi = 0;
    var started = Date.now();
    var timer = setInterval(function(){
      btn.textContent = frames[fi] + ' Fetching...';
      fi = (fi + 1) % frames.length;
      var secs = Math.round((Date.now() - started) / 1000);
      if (secs >= 3) st.textContent = 'Searching and fetching - ' + secs + 's';
    }, 100);
    st.style.color = 'var(--text-mute)';
    st.textContent = 'Searching and fetching...';
    function done() { clearInterval(timer); btn.textContent = orig; delete btn.dataset.busy; }
    fetch(api('/api/collections/' + encodeURIComponent(cid) + '/autofill'), {
      method: 'POST', credentials: 'same-origin',
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({articles_only: true, max_docs: 50}),
    }).then(function(r){
      if (!r.ok) return r.text().then(function(t){ throw new Error(t); });
      return r.json();
    }).then(function(out) {
      done();
      var missed = (out.results || []).filter(function(it){ return it.status !== 'added' && it.status !== 'already'; });
      var parts = ['Fetched ' + (out.added || 0)];
      if (missed.length) parts.push(missed.length + ' not fetched: ' + missed.map(function(it){ return it.article + ' (' + (it.err || it.status) + ')'; }).join('; '));
      st.style.color = missed.length ? 'var(--warn,#d29922)' : 'var(--accent,#56d364)';
      st.textContent = parts.join(' - ');
      loadSources(); loadDetail();
    }).catch(function(err) {
      done();
      st.style.color = 'var(--danger,#ff7b72)';
      st.textContent = 'Failed: ' + (err && err.message || err);
      loadDetail();
    });
  });

  // Dirty-tracking on the description textarea so Save only activates
  // when there's a real change.
  (function(){
    var ta = $('#docs-desc');
    if (!ta) return;
    ta.addEventListener('input', function(){
      $('#docs-desc-save').disabled = (ta.value === loadedDescription);
    });
  })();

  $('#docs-desc-save').addEventListener('click', function() {
    var ta = $('#docs-desc');
    var newDesc = (ta.value || '').trim();
    var btn = $('#docs-desc-save');
    var st = $('#docs-desc-status');
    btn.disabled = true;
    st.style.color = 'var(--text-mute)';
    st.textContent = 'Saving...';
    fetch(api('/api/collections/' + encodeURIComponent(cid)), {
      method: 'PATCH', credentials: 'same-origin',
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({description: newDesc}),
    }).then(function(r){
      if (!r.ok) return r.text().then(function(t){ throw new Error(t); });
      st.style.color = 'var(--accent,#56d364)';
      st.textContent = 'Saved';
      loadedDescription = newDesc;
      ta.dataset.lastLoaded = newDesc;
      setTimeout(function(){ if (st.textContent === 'Saved') st.textContent = ''; }, 2500);
    }).catch(function(err){
      st.style.color = 'var(--danger,#ff7b72)';
      st.textContent = 'Save failed: ' + (err && err.message || err);
      btn.disabled = false;
    });
  });

  // ✨ Get assistance: the shared assist window on the description, talking
  // to the collection's assist (core/assist), which is told what the
  // collection holds. Empty, it opens already asking for a suggestion, the
  // one click the old Suggest with AI was; with text, it waits to be asked.
  // What is kept goes into the box, and Save saves it, as typing would.
  $('#docs-desc-suggest').addEventListener('click', function() {
    if (!window.uiOpenAssist) return;
    var ta = $('#docs-desc');
    var cur = ta.value || '';
    window.uiOpenAssist({
      title: 'Description: ' + ($('#docs-name').textContent || 'collection'),
      subtitle: 'What this collection is for. The search terms in its plan are written from these words, so name the kinds of source it should hold.',
      initial: cur,
      placeholder: 'The description appears here. Edit it directly, or ask for changes in the conversation.',
      url: api('/api/collections/' + encodeURIComponent(cid) + '/assist'),
      web: true,
      ask: cur.trim() ? '' : 'Suggest a description from its name and the documents in it.',
      onAccept: function(text) {
        ta.value = text;
        $('#docs-desc-save').disabled = (ta.value === loadedDescription);
        var st = $('#docs-desc-status');
        st.style.color = 'var(--text-mute)';
        st.textContent = ta.value === loadedDescription ? '' : 'Kept from the assistant: Save when you are happy with it.';
      },
    });
  });

  // Selection state for the bulk-action toolbar. Cleared on
  // reload so newly-loaded sources start unselected.
  var selectedSources = {};
  function updateBulkBar() {
    var bar = $('#docs-bulk-bar');
    var count = Object.keys(selectedSources).length;
    if (!bar) return;
    if (count === 0) {
      bar.style.display = 'none';
      return;
    }
    bar.style.display = '';
    var label = $('#docs-bulk-count');
    if (label) label.textContent = count + ' selected';
  }
  // Which document replaced this one, if any: the owner's or a maintainer's
  // call, beside the check's (orchestrate collection_submit.go).
  function openVersion(s, sources) {
    var pick = document.createElement('select');
    pick.style.cssText = 'width:100%';
    var none = document.createElement('option');
    none.value = ''; none.textContent = 'Current (not replaced)';
    pick.appendChild(none);
    sources.forEach(function(o) {
      if (o.id === s.id) return;
      var opt = document.createElement('option');
      opt.value = o.id; opt.textContent = 'Replaced by ' + (o.name || o.id);
      pick.appendChild(opt);
    });
    pick.value = s.superseded_by || '';
    var modal = window.uiOpenModal({
      title: 'Version of ' + (s.name || s.id),
      subtitle: 'An older version stays in the collection, ranked below the document that replaced it and labelled as older.',
      actions: [
        {label: 'Cancel'},
        {label: 'Save', primary: true, onClick: function(m, btn) {
          btn.disabled = true;
          fetch(api('/api/collections/' + encodeURIComponent(cid) + '/sources/' + encodeURIComponent(s.id) + '/superseded'), {
            method: 'POST', credentials: 'same-origin',
            headers: {'Content-Type': 'application/json'},
            body: JSON.stringify({by: pick.value}),
          }).then(function(r) {
            if (!r.ok) return r.text().then(function(t){ throw new Error(t); });
            modal.close();
            loadSources();
          }).catch(function(err) {
            btn.disabled = false;
            window.uiAlert('Could not save: ' + (err && err.message || err));
          });
        }},
      ],
    });
    modal.body.appendChild(pick);
  }

  function loadSources() {
    fetch(api('/api/collections/' + encodeURIComponent(cid) + '/sources'), {credentials: 'same-origin'})
      .then(function(r){ return r.ok ? r.json() : null; })
      .then(function(d) {
        var box = $('#docs-sources');
        box.innerHTML = '';
        selectedSources = {};
        updateBulkBar();
        var sources = (d && d.sources) || [];
        if (sources.length === 0) {
          var emp = document.createElement('div'); emp.className = 'docs-empty';
          emp.textContent = '(no documents yet: upload one above';
          // Where the plan can fill it, say how: Run now heads Curation.
          if (curationHeading()) {
            emp.appendChild(document.createTextNode(', or fill it from its plan with Run now under '));
            emp.appendChild(curationLink('Curation ↓'));
          }
          emp.appendChild(document.createTextNode(')'));
          box.appendChild(emp);
          return;
        }
        // Select-all header: checkbox toggles every row's
        // checked state. Reflects partial selection by going
        // unchecked when any row is unchecked, fully checked
        // only when all rows are in selectedSources.
        var header = document.createElement('div');
        header.setAttribute('data-need', 'maintain');
        header.style.cssText = 'display:flex;align-items:center;gap:0.5rem;padding:0.2rem 0.55rem;font-size:var(--fs-xs, 0.78rem);color:var(--text-mute)';
        var allCb = document.createElement('input');
        allCb.type = 'checkbox';
        allCb.title = 'Select all';
        var allLbl = document.createElement('span');
        allLbl.textContent = 'Select all';
        header.appendChild(allCb); header.appendChild(allLbl);
        box.appendChild(header);
        allCb.addEventListener('change', function() {
          // Capture the target state ONCE. Each row's change handler
          // rewrites allCb.checked (allCb.checked = !anyUnchecked), so
          // reading it inside the loop would flip our target back to
          // false after the first row and skip the rest.
          var want = allCb.checked;
          var rows = box.querySelectorAll('.docs-row-select');
          rows.forEach(function(cb){
            if (cb.checked !== want) {
              cb.checked = want;
              cb.dispatchEvent(new Event('change'));
            }
          });
          // Row handlers left allCb in an intermediate state mid-loop;
          // restore it to what the user actually asked for.
          allCb.checked = want;
        });

        sources.forEach(function(s) {
          var row = document.createElement('div'); row.className = 'docs-row';
          var sel = document.createElement('input');
          sel.type = 'checkbox'; sel.className = 'docs-row-select';
          sel.setAttribute('data-need', 'maintain');
          sel.style.marginRight = '0.4rem';
          sel.addEventListener('change', function() {
            if (sel.checked) selectedSources[s.id] = s.name || s.id;
            else delete selectedSources[s.id];
            // Sync the select-all checkbox state.
            var rows = box.querySelectorAll('.docs-row-select');
            var anyUnchecked = false;
            rows.forEach(function(cb){ if (!cb.checked) anyUnchecked = true; });
            allCb.checked = !anyUnchecked;
            updateBulkBar();
          });
          var nm = document.createElement('span'); nm.className = 'docs-row-name';
          nm.textContent = (s.name || s.id || '(unnamed)').replace(/^#+\s*/, '');
          nm.title = nm.textContent;
          var meta = document.createElement('span'); meta.className = 'docs-row-meta';
          meta.textContent = (s.chunks || 0) + ' passage' + (s.chunks === 1 ? '' : 's');
          var del = document.createElement('button'); del.className = 'ui-row-btn danger ui-btn-sm';
          del.textContent = 'Remove';
          del.setAttribute('data-need', 'maintain');
          del.onclick = async function() {
            if (!(await window.uiConfirm('Remove ' + nm.textContent + ' from this collection?'))) return;
            // Optimistic UI: hide the row immediately so the
            // click feels instant. Restore if the DELETE fails.
            var displayWas = row.style.display;
            row.style.display = 'none';
            delete selectedSources[s.id];
            updateBulkBar();
            fetch(api('/api/collections/' + encodeURIComponent(cid) + '/sources/' + encodeURIComponent(s.id)),
                  {method: 'DELETE', credentials: 'same-origin'})
              .then(function(r){
                if (!r.ok) return r.text().then(function(t){ throw new Error(t); });
                // Refresh in the background to pick up chunk-count
                // changes on the metadata line: the row is already
                // gone, so this is just for the counts header.
                loadDetail();
              })
              .catch(function(err){
                row.style.display = displayWas;
                window.uiAlert('Remove failed: ' + (err && err.message || err));
              });
          };
          // An older version says what replaced it; search ranks it below
          // the current one. A maintainer can set or clear that here.
          var ver = null;
          if (s.superseded_by) {
            ver = document.createElement('span'); ver.className = 'docs-row-meta';
            ver.textContent = 'older version, replaced by ' + (s.superseded_by_name || s.superseded_by);
          }
          var verBtn = document.createElement('button'); verBtn.className = 'ui-row-btn ui-btn-sm';
          verBtn.textContent = 'Version';
          verBtn.title = 'Mark this as an older version of another document, or clear that';
          verBtn.setAttribute('data-need', 'maintain');
          verBtn.onclick = function() { openVersion(s, sources); };
          row.appendChild(sel); row.appendChild(nm); if (ver) row.appendChild(ver); row.appendChild(meta); row.appendChild(verBtn); row.appendChild(del);
          box.appendChild(row);
        });
      });
  }

  // Bulk-delete handler: optimistically hide every selected row
  // immediately, then fire DELETEs in parallel (one per source).
  // Failed rows get restored + reported in the status line.
  // Single confirm covers the whole batch.
  document.addEventListener('click', async function(ev) {
    if (!ev.target || ev.target.id !== 'docs-bulk-delete') return;
    var ids = Object.keys(selectedSources);
    if (ids.length === 0) return;
    if (!(await window.uiConfirm('Remove ' + ids.length + ' document' + (ids.length === 1 ? '' : 's') + ' from this collection? This deletes them permanently.'))) return;
    var btn = ev.target;
    var st = $('#docs-bulk-status');
    btn.disabled = true;
    st.style.color = 'var(--text-mute)';
    st.textContent = 'Removing ' + ids.length + '...';
    // Snapshot rows by ID and hide them up front for instant feedback.
    var rowByID = {};
    var box = $('#docs-sources');
    if (box) {
      box.querySelectorAll('.docs-row').forEach(function(row) {
        var sel = row.querySelector('.docs-row-select');
        // No id attribute on the row, but the checkbox owns the
        // truth: find which selected id this row belongs to by
        // matching the row's checkbox checked state at delete
        // time. Walk + map.
      });
    }
    // Easier path: iterate selectedSources, find each row by
    // checkbox-checked state, hide it.
    var rows = box ? box.querySelectorAll('.docs-row') : [];
    rows.forEach(function(row) {
      var sel = row.querySelector('.docs-row-select');
      if (sel && sel.checked) {
        // Find which id this checkbox represents by matching
        // selectedSources entries; safer than threading IDs
        // through the loadSources closure.
        for (var id in selectedSources) {
          // Pair the row's name span text with the stored label
          // for that id.
          var nm = row.querySelector('.docs-row-name');
          if (nm && nm.textContent === (selectedSources[id] || '').replace(/^#+\s*/, '')) {
            rowByID[id] = row;
            row.style.display = 'none';
            break;
          }
        }
      }
    });
    // Clear selection state immediately: the user committed.
    var capturedIds = ids.slice();
    var capturedLabels = {};
    capturedIds.forEach(function(id){ capturedLabels[id] = selectedSources[id]; });
    selectedSources = {};
    updateBulkBar();

    var done = 0, failed = 0;
    var failures = [];
    var pending = capturedIds.length;
    capturedIds.forEach(function(id) {
      fetch(api('/api/collections/' + encodeURIComponent(cid) + '/sources/' + encodeURIComponent(id)),
            {method: 'DELETE', credentials: 'same-origin'})
        .then(function(r){
          if (!r.ok) {
            failed++;
            failures.push(capturedLabels[id] || id);
            // Restore the row visually so the user sees what
            // didn't actually delete.
            if (rowByID[id]) rowByID[id].style.display = '';
          } else {
            done++;
          }
        })
        .catch(function(){
          failed++;
          failures.push(capturedLabels[id] || id);
          if (rowByID[id]) rowByID[id].style.display = '';
        })
        .finally(function(){
          pending--;
          if (pending === 0) {
            btn.disabled = false;
            st.style.color = failed === 0 ? 'var(--accent,#56d364)' : 'var(--danger,#ff7b72)';
            st.textContent = 'Removed ' + done + (failed > 0 ? ', failed ' + failed + ': ' + failures.join(', ') : '');
            loadDetail(); // refresh chunk count
            if (failed === 0) {
              setTimeout(function(){ if (st.textContent.indexOf('Removed') === 0) st.textContent = ''; }, 2500);
            }
          }
        });
    });
  });

  $('#docs-file').addEventListener('change', function() {
    $('#docs-upload').disabled = !($('#docs-file').files && $('#docs-file').files[0]);
  });
  $('#docs-upload').addEventListener('click', function() {
    var f = $('#docs-file').files && $('#docs-file').files[0];
    if (!f) return;
    $('#docs-upload').disabled = true;
    var st = $('#docs-upload-status');
    st.style.color = 'var(--text-mute)';
    st.textContent = 'Extracting + indexing...';
    var reader = new FileReader();
    reader.onload = function() {
      var s = reader.result || '';
      var comma = s.indexOf(',');
      var b64 = comma >= 0 ? s.substring(comma + 1) : s;
      fetch(api('/api/collections/' + encodeURIComponent(cid) + '/upload'), {
        method: 'POST', credentials: 'same-origin',
        headers: {'Content-Type': 'application/json'},
        body: JSON.stringify({name: f.name, mime_type: f.type || '', data: b64}),
      }).then(function(r){
        if (!r.ok) return r.text().then(function(t){ throw new Error(t); });
        return r.json();
      }).then(function(out) {
        st.style.color = 'var(--accent,#56d364)';
        st.textContent = 'Added ' + (out.chunks || 0) + ' passages';
        $('#docs-file').value = '';
        loadSources(); loadDetail();
      }).catch(function(err){
        st.style.color = 'var(--danger,#ff7b72)';
        st.textContent = 'Upload failed: ' + (err && err.message || err);
        $('#docs-upload').disabled = false;
      });
    };
    reader.readAsDataURL(f);
  });

  // Paste: the user's own material, in through THE modal. Format is
  // detected server-side (JSON is flattened, anything else is markdown);
  // the title is the document's handle, so the same title replaces.
  $('#docs-paste').addEventListener('click', function() {
    var form = document.createElement('div');
    form.className = 'docs-modal-form';
    var lblT = document.createElement('label'); lblT.textContent = 'Title'; form.appendChild(lblT);
    var inpT = document.createElement('input'); inpT.type = 'text'; inpT.placeholder = 'e.g. Backup runbook'; form.appendChild(inpT);
    var lblX = document.createElement('label'); lblX.textContent = 'Text'; form.appendChild(lblX);
    var inpX = document.createElement('textarea');
    inpX.placeholder = 'Paste markdown, plain text, or a JSON object / array. Headings (## ...) become sections; JSON keys become sections with path: value lines.';
    form.appendChild(inpX);
    var hint = document.createElement('div');
    hint.style.cssText = 'font-size:var(--fs-xs, 0.74rem);color:var(--text-mute);margin-top:0.3rem';
    form.appendChild(hint);
    function describe() {
      var v = inpX.value.trim();
      if (!v) { hint.textContent = ''; return; }
      var isJSON = false;
      if (v[0] === '{' || v[0] === '[') { try { JSON.parse(v); isJSON = true; } catch (e) {} }
      hint.textContent = v.length.toLocaleString() + ' chars \u2014 will be added as ' + (isJSON ? 'JSON (flattened to sections)' : 'markdown / text');
    }
    inpX.addEventListener('input', describe);
    var modal = window.uiOpenModal({
      title: 'Paste Into This Collection',
      width: 'min(880px, 96vw)',
      subtitle: 'One document, named by its title. Paste again under the same title to replace it.',
      actions: [
        {label: 'Cancel'},
        {label: 'Add to collection', primary: true, onClick: function(m, btn) {
          var title = inpT.value.trim(), text = inpX.value.trim();
          if (!title) { window.uiAlert('Title required \u2014 it names the document.'); return; }
          if (text.length < 20) { window.uiAlert('Paste more than a line or two.'); return; }
          btn.disabled = true;
          var orig = btn.textContent;
          btn.textContent = 'Indexing...';
          fetch(api('/api/collections/' + encodeURIComponent(cid) + '/paste'), {
            method: 'POST', credentials: 'same-origin',
            headers: {'Content-Type': 'application/json'},
            body: JSON.stringify({title: title, text: text}),
          }).then(function(r) {
            if (!r.ok) return r.text().then(function(t){ throw new Error(t); });
            return r.json();
          }).then(function(out) {
            modal.close();
            var st = $('#docs-paste-status');
            st.style.color = 'var(--accent,#56d364)';
            st.textContent = (out.replaced ? 'Replaced ' : 'Added ') + JSON.stringify(out.name) + ' (' + out.format + ', ' + (out.chunks || 0) + ' passages)';
            setTimeout(function(){ st.textContent = ''; }, 4000);
            loadSources(); loadDetail();
          }).catch(function(err) {
            btn.disabled = false;
            btn.textContent = orig;
            window.uiAlert('Paste failed: ' + (err && err.message || err));
          });
        }},
      ],
    });
    modal.body.appendChild(form);
    setTimeout(function(){ inpT.focus(); }, 0);
  });

  // Research and Audit run on the server, past the page: a click starts one,
  // the page reads how far it has got every two seconds, and Stop beside it
  // ends it at its next step. A page opened while one runs rejoins it; one
  // opened soon after it ended says how it went. Both are on the running-work
  // list too (Live, the Monitor), and stop from there the same way.
  function collectionJob(kind, btn, st, startBody, onOutcome) {
    var busy = null, timer = null;
    var stopBtn = document.createElement('button');
    stopBtn.className = 'ui-row-btn';
    stopBtn.textContent = 'Stop';
    stopBtn.style.display = 'none';
    st.parentNode.insertBefore(stopBtn, st);
    function base() { return api('/api/collections/' + encodeURIComponent(cid) + '/' + kind); }
    function show(text, color) { st.style.color = color || 'var(--text-mute)'; st.textContent = text || ''; }
    function end() {
      if (timer) { clearInterval(timer); timer = null; }
      if (busy) { busy.stop(); busy = null; }
      stopBtn.style.display = 'none';
      stopBtn.disabled = false;
    }
    function poll() {
      return fetch(base() + '/progress', {credentials: 'same-origin'})
        .then(function(r){ return r.ok ? r.json() : {}; })
        .then(function(p) {
          if (p.progress) {
            if (!busy) busy = window.uiBusyButton(btn);
            if (!timer) timer = setInterval(poll, 2000);
            stopBtn.style.display = '';
            if (!stopBtn.disabled) show(p.progress);
            return;
          }
          var watched = !!busy;
          end();
          if (p.outcome) onOutcome(p, watched, show);
        }).catch(function(){});
    }
    stopBtn.addEventListener('click', function() {
      stopBtn.disabled = true;
      show('Stopping after the step running now...');
      fetch(base() + '/stop', {method: 'POST', credentials: 'same-origin'}).then(poll);
    });
    btn.addEventListener('click', function() {
      if (busy) return;
      var body = startBody();
      if (body === null) return;
      busy = window.uiBusyButton(btn);
      show('Starting...');
      fetch(base(), {
        method: 'POST', credentials: 'same-origin',
        headers: {'Content-Type': 'application/json'},
        body: JSON.stringify(body),
      }).then(function(r){
        if (!r.ok) return r.text().then(function(t){ throw new Error(t); });
        return r.json();
      }).then(function(out) {
        if (out.running) { poll(); return; }
        end();
        show(out.message || '');
      }).catch(function(err) {
        end();
        show('Failed: ' + (err && err.message || err), 'var(--danger,#ff7b72)');
      });
    });
    // A run going, or just ended, when the page opens.
    poll();
  }
  function outcomeColor(p) {
    return /^(Failed|Stopped)/.test(p.outcome) ? 'var(--danger,#ff7b72)' : 'var(--accent,#56d364)';
  }

  // Research a topic with the seed-research agent (web search, then a write-up
  // with its sources) and add the report to this collection. Higher-quality
  // than a run of the plan (which adds raw pages); slower (an agent loop per
  // topic).
  collectionJob('research', $('#docs-research'), $('#docs-research-status'), function() {
    var topicInput = $('#docs-research-topic');
    var topic = (topicInput && topicInput.value || '').trim();
    if (!topic) { topicInput && topicInput.focus(); return null; }
    return {topic: topic};
  }, function(p, watched, show) {
    show(p.outcome, outcomeColor(p));
    if (watched) {
      var topicInput = $('#docs-research-topic');
      if (topicInput && !/^Failed/.test(p.outcome)) topicInput.value = '';
      loadSources(); loadDetail();
    }
  });

  // Audit the collection: check the oldest documents for staleness with cited
  // web research, one research run per document, and show the report. A page
  // that watched it end opens the report; any page offers it for a while.
  function openAuditReport(report) {
    window.uiOpenSimpleModal({title: 'Collection Audit', width: '720px', mount: function(body) {
      var md = document.createElement('div'); md.className = 'docs-audit-report';
      body.appendChild(md);
      window.uiRenderMarkdown(md, report || '_(no report)_');
    }});
  }
  collectionJob('audit', $('#docs-audit'), $('#docs-audit-status'), function() {
    return {};
  }, function(p, watched, show) {
    show(p.outcome, outcomeColor(p));
    if (!p.report) return;
    var link = document.createElement('a');
    link.href = '#';
    link.textContent = ' View report';
    link.addEventListener('click', function(ev) { ev.preventDefault(); openAuditReport(p.report); });
    $('#docs-audit-status').appendChild(link);
    if (watched) openAuditReport(p.report);
  });

  function runSearch() {
    var q = $('#docs-q').value.trim();
    if (!q) return;
    var box = $('#docs-hits');
    box.innerHTML = '<div class="docs-empty">Searching...</div>';
    fetch(api('/api/collections/' + encodeURIComponent(cid) + '/search?q=' + encodeURIComponent(q)), {credentials: 'same-origin'})
      .then(function(r){ return r.ok ? r.json() : {hits: []}; })
      .then(function(d) {
        box.innerHTML = '';
        var hits = (d && d.hits) || [];
        if (hits.length === 0) {
          var emp = document.createElement('div'); emp.className = 'docs-empty';
          emp.textContent = '(no matches)';
          box.appendChild(emp);
          return;
        }
        hits.forEach(function(h) {
          var card = document.createElement('div'); card.className = 'docs-hit';
          // Same label shape as a tool reply: title, section (locator) [kind].
          var sec = document.createElement('div'); sec.className = 'docs-hit-section';
          var section = (h.section || '').replace(/^#+\s*/, '');
          var label = h.title || section;
          if (h.title && section && section !== h.title) label += ': ' + section;
          if (h.locator) label += ' (' + h.locator + ')';
          if (h.kind) label += ' [' + h.kind + ']';
          sec.textContent = label;
          card.appendChild(sec);
          var txt = document.createElement('div'); txt.className = 'docs-hit-text';
          txt.textContent = h.text || '';
          card.appendChild(txt);
          box.appendChild(card);
        });
      });
  }
  $('#docs-go').addEventListener('click', runSearch);
  $('#docs-q').addEventListener('keydown', function(ev) { if (ev.key === 'Enter') runSearch(); });

  $('#docs-rename').addEventListener('click', async function() {
    var newName = await window.uiPrompt('Rename collection to:', $('#docs-name').textContent || '');
    if (!newName || !newName.trim()) return;
    fetch(api('/api/collections/' + encodeURIComponent(cid)), {
      method: 'PATCH', credentials: 'same-origin',
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({name: newName.trim()}),
    }).then(function(r){ if (!r.ok) return r.text().then(function(t){ throw new Error(t); }); loadDetail(); })
      .catch(function(err){ window.uiAlert('Rename failed: ' + (err && err.message || err)); });
  });

  // Share opens the collection's share list in the framework's dialog;
  // the server only provides it to the owner (window.knowledgeShareDialog).
  // Closing it reloads the header, whose access line says who has it.
  $('#docs-share').addEventListener('click', function() {
    var d = window.knowledgeShareDialog;
    if (!d || !window.uiOpenComponentDialog) return;
    window.uiOpenComponentDialog({title: 'Share', subtitle: d.subtitle, width: '720px', component: d.component,
      onClose: function() { loadDetail(); }});
  });

  $('#docs-export').addEventListener('click', function() {
    // Navigates a hidden anchor at the export endpoint; the server sets
    // Content-Disposition so the browser downloads a gohort.bundle/v1.
    var a = document.createElement('a');
    a.href = api('/api/collections/' + encodeURIComponent(cid) + '/export');
    a.download = '';
    document.body.appendChild(a); a.click(); a.remove();
  });

  $('#docs-delete').addEventListener('click', async function() {
    if (!(await window.uiConfirm('Delete this collection? All documents in it will be removed and detached from any agents using it.'))) return;
    // Fire-and-forget the DELETE so navigation feels instant
    // wiping a many-chunk collection can take several seconds and
    // the detail page is already useless. The list page re-fetches
    // on load, so a ghost row only shows briefly in the rare case
    // the metadata delete loses a race with the list fetch.
    fetch(api('/api/collections/' + encodeURIComponent(cid)),
          {method: 'DELETE', credentials: 'same-origin'})
      .catch(function(err){ console.warn('collection delete failed in background:', err); });
    window.location.href = '/knowledge/';
  });

  // A curation run, a held page added, anything else on the page that
  // changes this collection: redraw the documents when it lands.
  if (window.knowledgeWatchCollection) window.knowledgeWatchCollection('/orchestrate/api/collections/' + encodeURIComponent(cid) + '/', function() { loadDetail(); loadSources(); });
  loadDetail();
  loadSources();
})();
</script>`
