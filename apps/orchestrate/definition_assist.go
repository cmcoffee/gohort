// ✨ Get assistance on a machine's or a pipeline's editor, and + New on their
// lists: Builder's conversation about one record, beside a review of what it
// proposes (docs/design/record-conversations.md).
//
// It replaced a drafter of its own: a worker that talked a change through
// and then had it redrafted in one shot, with no tools and nothing kept once
// the page closed. Builder has the reach the drafter lacked (a tool the
// machine needs, a step worth trying), and the conversation is a Builder
// session, kept and continued in Agents.
//
// Apply starts from the definition AS STORED and takes only what a revision
// may change (name, description, and the steps or stages), so a proposal
// never drops the definition's sharing, its deny list or its flags, and
// never touches who it is shared with.
//
// One ✨ per page, as on the agent editor: the per-step and per-stage helpers
// are gone, and a step is reached through this one ("rewrite the triage
// step's instructions").

package orchestrate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/ui"
)

// defChange is one entry in a proposal's review: a part of the definition
// as it is and as the change would leave it, shown as a line diff.
type defChange struct {
	Label   string `json:"label"`
	Current string `json:"current"`
	Value   string `json:"value"`
}

// definitionFingerprint identifies a definition's content, so applying a
// proposal can tell the definition changed after it was drafted (an edit in
// another tab, a second proposal applied) and refuse rather than overwrite.
func definitionFingerprint(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:12])
}

// blankedInstructions names the parts (steps or stages, by name) whose
// instructions a proposal would empty: written now, and missing from what was
// proposed. A proposal is the whole record, so a prompt left out of it reads
// as a prompt removed, and a model asked to change one line of one step has
// left out another step's prompt and proposed it blank. Refused, as any edit
// path refuses blanking a value that is set.
func blankedInstructions(was, is map[string]string) []string {
	var out []string
	for name, prompt := range is {
		if strings.TrimSpace(prompt) == "" && strings.TrimSpace(was[name]) != "" {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// definitionJSON is a part of a definition as indented JSON, for a review
// entry whose diff should read line by line. "" for nothing.
func definitionJSON(v any) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil || string(b) == "null" {
		return ""
	}
	return string(b)
}

// definitionAssist is one page's window: the record conversation's endpoints,
// and its words.
type definitionAssist struct {
	Noun string `json:"noun"`
	// Base is the record conversation's endpoint
	// (api/{machines,pipelines}/{id}/conversation, or .../new/conversation).
	Base        string   `json:"base"`
	Intro       string   `json:"-"`
	Placeholder string   `json:"-"`
	Starters    []string `json:"-"`
	// Create is the window for a new one, with nothing saved yet: Create
	// saves the draft, and the page goes to Next with the new id on the end.
	// It opens at once.
	Create bool   `json:"create,omitempty"`
	Next   string `json:"next,omitempty"`
	// Blank is where Start blank instead goes, in the create window's
	// footer: a small one that already runs, to edit by hand.
	Blank string `json:"blank,omitempty"`
	// Panel is the conversation: Builder's chat, as in Agents, without the
	// session list. The window fills in where it sends and which
	// conversation it opens.
	Panel ui.AgentLoopPanel `json:"panel"`
}

// createHead is the Extensions page's part of + New machine and + New
// pipeline: the window itself, opened in a dialog over the list by the client
// actions orchestrate_new_machine and orchestrate_new_pipeline, so making one
// starts where the list is rather than on a page of its own. Create lands in
// the new one's editor. Arriving with ?new=machine or ?new=pipeline (an old
// + New link, which now redirects here) opens that window as the page loads.
//
// Both sections carry it, so either one alone still works; with both on the
// page the second copy finds the ?new= already taken off by the first, and
// the window script returns at once when it is already there.
func createHead() string {
	h := ui.NewHead().CSS(definitionAssistCSS).JS(definitionAssistJS)
	for _, d := range []definitionAssist{machineCreateAssist(), pipelineCreateAssist()} {
		d.Panel = d.panel()
		cfg, _ := json.Marshal(d)
		h.ClientAction("orchestrate_new_"+d.Noun, "function(){ window.orchDefinitionCreate("+string(cfg)+"); }")
		// Once the page is there to open it over; the ?new= comes off so a
		// reload does not open it again.
		h.JS("if (new URLSearchParams(location.search).get('new') === " + strconv.Quote(d.Noun) + ") {" +
			" history.replaceState(null, '', location.pathname + location.hash);" +
			" var go = function(){ window.orchDefinitionCreate(" + string(cfg) + "); };" +
			" if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', go); else go(); }")
	}
	return h.Render()
}

// js mounts the window's button on the page.
func (d definitionAssist) js() string {
	d.Panel = d.panel()
	cfg, _ := json.Marshal(d)
	return "(function(){ function go(){ if(!window.orchDefinitionAssist){ setTimeout(go, 50); return; } window.orchDefinitionAssist(" +
		string(cfg) + "); } go(); })();"
}

// panel is the window's conversation pane: Builder's own session endpoints,
// so loading, cancelling, approvals and a run that outlives the page work
// as they do in Agents.
func (d definitionAssist) panel() ui.AgentLoopPanel {
	p := ui.AgentLoopPanel{
		LoadURL:         orchPath("api/sessions/{id}?agent_id=" + builderID),
		CancelURL:       orchPath("api/cancel"),
		ConfirmURL:      orchPath("api/confirm"),
		RunsURLBase:     orchPath("api/runs/"),
		BlockResolveURL: orchPath("api/sessions/{id}/blocks/{block_id}/resolve?agent_id=" + builderID),
		InjectURL:       orchPath("api/inject"),
		// As in Agents: a note sent mid-turn goes on as the next message,
		// and each tool call is a line in the conversation, so there is no
		// activity pane taking half the window.
		ResendUnreadNotes: true,
		ShowSteps:         true,
		LockActivity:      true,
		AgentLabel:        "Builder",
		Markdown:          true,
		Height:            "min(58vh, 34rem)",
		EmptyText:         d.Intro,
		Placeholder:       d.Placeholder,
	}
	for _, s := range d.Starters {
		p.Actions = append(p.Actions, ui.ToolbarAction{Label: s, Prompt: s})
	}
	return p
}

// recordPage is a machine's or a pipeline's own page while Builder can be
// asked (docs/design/record-conversations.md, The record's page): Builder's
// conversation, and beside it the record's name and description, the latest
// proposal with Apply, and the picture. Under them, the editor's sections
// that are not building it (Keep, by title): trying or running it, Undo, the
// agents that carry it and who may run it. A machine or pipeline is many
// parts wired together, so the parts are not on this page: they are built in
// the conversation, and the full editor (Hand) is one click away.
type recordPage struct {
	Chat    definitionAssist
	Hand    string
	Name    ui.FormPanel
	Picture ui.Component
	Tools   []ui.ToolbarAction
	Keep    []string
	// Parts is what each box in the picture points at and how it is named
	// (machineParts, pipelineParts): a click on one puts the conversation's
	// focus on it.
	Parts map[string]string
}

// recordPageWanted is whether a request for a record's page gets the
// conversation: Builder has a model to answer with, and the person did not
// ask for the editor (?hand=1).
func (T *OrchestrateApp) recordPageWanted(r *http.Request) bool {
	return T.LLM != nil && r.URL.Query().Get("hand") != "1"
}

// from is the record's page made from its editor's: the same title, way
// back and head (the client actions Try, Undo, Export and Duplicate use),
// and the sections Keep names, in the editor's order. The conversation and
// the record beside it are one region the window script lays out, above the
// kept sections, which stack as they do on the editor.
func (rp recordPage) from(editor ui.Page) ui.Page {
	head := editor.Head
	if head == nil {
		head = ui.NewHead()
	}
	d := rp.Chat
	d.Panel = d.panel()
	d.Panel.Height = "min(70vh, 46rem)"
	part := map[string]string{"machine": "step", "pipeline": "stage"}[d.Noun]
	tools := append([]ui.ToolbarAction{{Label: "Edit by hand", Method: "GET", URL: rp.Hand,
		Title: "The full editor: every " + part + " and setting as a form"}}, rp.Tools...)
	head.CSS(recordPageCSS).ClientAction("orchestrate_record_page", "function(ctx){ window.orchRecordPage(ctx.args, ctx.host); }")
	page := ui.Page{
		Title: editor.Title, ShowTitle: true, BackURL: editor.BackURL, Nav: editor.Nav,
		MaxWidth: "100%", Head: head,
		Sections: []ui.Section{{NoChrome: true, Body: ui.ClientRegion{Action: "orchestrate_record_page", Args: map[string]any{
			"cfg": struct {
				definitionAssist
				Hand string `json:"hand"`
			}{d, rp.Hand},
			"chat_sub": "Ask about this " + d.Noun + ", or for a change to any part of it. A change is shown beside the conversation first; nothing is saved until you apply it.",
			"side_sub": "Its name and what it is for. Everything else, ask Builder, or edit it by hand.",
			"name":     rp.Name,
			"tools":    ui.Toolbar{Actions: tools},
			"picture":  rp.Picture,
			"parts":    rp.Parts,
			"map_cap":  "Click a " + part + " to talk about it with Builder.",
		}}}},
	}
	keep := map[string]bool{}
	for _, t := range rp.Keep {
		keep[t] = true
	}
	for _, sec := range editor.Sections {
		if keep[sec.Title] {
			page.Sections = append(page.Sections, sec)
		}
	}
	return page
}

// recordPageCSS lays the region out: the conversation in the wider column,
// the record beside it, stacked on a narrow screen.
const recordPageCSS = `
.rp-wrap{display:grid;grid-template-columns:minmax(0,1.4fr) minmax(0,1fr);gap:1rem;align-items:start;margin-bottom:1rem}
.rp-wrap > .ui-section{margin-bottom:0;min-width:0}
@media (max-width: 900px){.rp-wrap{grid-template-columns:1fr}}
.rp-review.da-review{max-height:min(60vh, 36rem);margin-top:.6rem}
.da-actions{display:flex;flex-wrap:wrap;gap:.5rem;justify-content:flex-end;margin-top:.5rem}
.da-actions:empty{display:none}
.rp-wrap .machine-map-cap{display:none}
.rp-map-cap{font-size:var(--fs-sm, .85rem);color:var(--text-mute);margin:.8rem 0 .2rem;text-align:center}
.rp-focus{display:flex;flex-wrap:wrap;align-items:center;gap:.5rem;margin:0 0 .5rem;padding:.35rem .6rem;border:1px solid var(--accent, #6366f1);border-radius:6px;background:var(--bg-2)}
.rp-focus[hidden]{display:none}
.rp-focus-text{flex:1 1 auto;min-width:0;overflow-wrap:anywhere}
.machine-map a.rp-here rect{stroke:var(--accent, #6366f1);stroke-width:3}
`

// definitionAssistCSS styles the window: the conversation beside the review,
// stacked on a phone.
const definitionAssistCSS = `
@media (pointer: coarse){#definition-assist{min-height:var(--btn-h-sm, 2.25rem)}}
.da-wrap{display:grid;grid-template-columns:minmax(0,1.3fr) minmax(0,1fr);gap:.85rem;align-items:start}
.da-chat{min-width:0}
.da-review{min-width:0;max-height:min(58vh, 34rem);overflow-y:auto;border:1px solid var(--border);border-radius:8px;padding:.55rem .65rem;background:var(--bg-0)}
.da-head{font-weight:600;margin:.1rem 0 .4rem}
.da-summary{margin:.2rem 0 .5rem 1.1rem;padding:0}
.da-change{border:1px solid var(--border);border-radius:6px;padding:.5rem .6rem;margin:.4rem 0;background:var(--bg-2)}
.da-change-label{font-weight:600;margin-bottom:.3rem}
.da-change .editor-diff{margin:0;max-height:14rem}
.da-change .editor-diff-text{white-space:pre-wrap;overflow-wrap:anywhere}
.da-val{font-size:var(--fs-sm, .85rem);white-space:pre-wrap;max-height:9rem;overflow:auto;padding:.4rem;background:var(--bg-1);border:1px solid var(--border);border-radius:4px}
.da-warn{color:var(--text-mute);font-size:var(--fs-sm, .85rem)}
.da-error{color:var(--danger, #c33)}
@media (max-width: 760px){.da-wrap{grid-template-columns:1fr}.da-review{max-height:none}}
`

// definitionAssistJS is the window: Builder's conversation about the record
// on one side, and on the other the latest proposal, as it changes what is
// saved. Create or Apply saves it; nothing else does. The conversation is a
// Builder session, so it is kept, and Open in Agents goes to it.
const definitionAssistJS = `(function(){
  if (window.orchDefinitionAssist) return;
  function el(t, a, kids) {
    var n = document.createElement(t); a = a || {};
    for (var k in a) { if (k === 'class') n.className = a[k]; else if (k === 'text') n.textContent = a[k]; else n.setAttribute(k, a[k]); }
    (kids || []).forEach(function(c) { n.appendChild(c); });
    return n;
  }
  var opener = null;
  // endpoints are a record conversation's: at(path) under its base, and
  // review() reading the latest proposal. q keys a new one's conversation.
  function endpoints(base, q) {
    var at = function(path) { return base + (path || '') + q; };
    return {at: at, review: function() {
      return fetch(at(''), {headers: {'Accept': 'application/json'}})
        .then(function(r) { return r.ok ? r.json() : {}; })
        .catch(function() { return {}; });
    }};
  }
  // conversation puts Builder's conversation about the record in chat and
  // the review of its latest proposal in pane, starting from rv, and hands
  // its buttons (Open in Agents, Create or Apply) to addAction. It returns
  // the listener that keeps the review following each turn, for a window to
  // remove when it closes. The window and the record's page both use it.
  function conversation(cfg, ep, rv, chat, pane, addAction, ask) {
    var applyText = cfg.create ? 'Create this ' + cfg.noun : 'Apply this change';
    var apply = el('button', {type: 'button', class: 'ui-row-btn primary', text: applyText});
    var agents = el('a', {class: 'ui-row-btn', text: 'Open in Agents', title: 'This conversation, kept with Builder: carry on there'});

    function render() {
      pane.innerHTML = '';
      apply.style.display = 'none';
      if (rv.agents_url) { agents.href = rv.agents_url; agents.style.display = ''; } else agents.style.display = 'none';
      if (rv.error) { pane.appendChild(el('div', {class: 'da-error', text: rv.error})); return; }
      if (!rv.has) {
        pane.appendChild(el('div', {class: 'da-warn', text: cfg.create
          ? 'Nothing proposed yet. When Builder proposes the ' + cfg.noun + ', it shows here for you to check before anything is saved.'
          : 'Nothing proposed yet. A change Builder proposes shows here against what is saved, before anything changes.'}));
        return;
      }
      var changes = rv.changes || [];
      pane.appendChild(el('div', {class: 'da-head', text: (cfg.create ? 'Proposed: ' : 'Proposed change to ') + (rv.name || ('the ' + cfg.noun))}));
      if (!changes.length) {
        pane.appendChild(el('div', {class: 'da-warn', text: 'It is the same as what is saved, so there is nothing to apply.'}));
        return;
      }
      var sum = el('ul', {class: 'da-summary'});
      (rv.changed || []).forEach(function(s) { sum.appendChild(el('li', {text: s})); });
      pane.appendChild(sum);
      for (var i = 0; i < changes.length; i++) {
        var c = changes[i], box = el('div', {class: 'da-change'});
        box.appendChild(el('div', {class: 'da-change-label', text: c.label}));
        if (typeof window.editorDiffRender === 'function') {
          var dd = el('div'); dd.innerHTML = window.editorDiffRender(c.current || '', c.value || '');
          box.appendChild(dd);
        } else box.appendChild(el('div', {class: 'da-val', text: c.value || '(removed)'}));
        pane.appendChild(box);
      }
      if (rv.checklist && rv.checklist.length) {
        pane.appendChild(el('div', {class: 'da-warn', text: 'Still to fix after this: ' + rv.checklist.join('; ')}));
      }
      apply.style.display = '';
    }
    // Each turn may have proposed: the review follows it.
    var refresh = function() { ep.review().then(function(d) { rv = d || {}; render(); }); };
    window.addEventListener('ui-agent-turn-done', refresh);

    apply.onclick = function() {
      apply.disabled = true; apply.textContent = cfg.create ? 'Creating...' : 'Applying...';
      fetch(ep.at('/apply'), {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify({from: rv.from || ''})})
        .then(function(r) {
          if (!r.ok) return r.text().then(function(t) { throw new Error(t || ('HTTP ' + r.status)); });
          return r.json().then(function(d) {
            if (cfg.create) location.href = cfg.next + encodeURIComponent(d.id);
            else location.reload();
          });
        })
        .catch(function(e) { apply.disabled = false; apply.textContent = applyText; window.uiAlert((cfg.create ? 'Could not create: ' : 'Could not apply: ') + ((e && e.message) || e)); });
    };

    // The conversation: Builder, filed under this record. It opens the
    // record's conversation when there is one.
    var pcfg = JSON.parse(JSON.stringify(cfg.panel || {}));
    pcfg.send_url = ep.at('/send');
    if (rv.session_id) pcfg.session_id = rv.session_id;
    if (ask) pcfg.auto_send = ask;
    window.uiMountComponent(pcfg, chat);
    render();

    // Making a new one, building it by hand is one click away.
    if (cfg.create && cfg.blank) {
      var blank = el('button', {type: 'button', class: 'ui-row-btn', text: 'Start blank instead',
        title: 'A small ' + cfg.noun + ' that already runs, to edit by hand. This conversation stays in Agents.'});
      blank.onclick = function() { location.href = cfg.blank; };
      addAction(blank);
    }
    addAction(agents);
    addAction(apply);
    return refresh;
  }
  // makeWindow builds one record's window and returns its open(ask).
  function makeWindow(cfg) {
    // A new one's window is keyed for this page: closed and opened again it
    // continues the same conversation. A new page starts a new one; the
    // last is kept with Builder in Agents.
    var ep = endpoints(cfg.base, cfg.create ? '?n=' + Math.random().toString(36).slice(2, 10) + Date.now().toString(36) : '');
    function open(ask) {
      ep.review().then(function(first) {
        var refresh = null;
        window.uiOpenModal({
          title: cfg.create ? '✨ Make a new ' + cfg.noun : '✨ Get assistance with this ' + cfg.noun,
          subtitle: cfg.create
            ? 'Say what it should do. Builder asks what it needs and proposes it; you check it here, and nothing is saved until you choose Create.'
            : 'Ask Builder about it, or for a change to any part of it. A change is proposed and shown here first; nothing is saved until you apply it.',
          width: 'min(1120px, 96vw)',
          onClose: function() { if (refresh) window.removeEventListener('ui-agent-turn-done', refresh); },
          mount: function(body, api) {
            var chat = el('div', {class: 'da-chat'}), pane = el('div', {class: 'da-review'});
            body.appendChild(el('div', {class: 'da-wrap'}, [chat, pane]));
            // In the footer beside the window's own Close.
            refresh = conversation(cfg, ep, first || {}, chat, pane, function(b) { api.addAction(b); }, ask);
          }
        });
      });
    }
    return open;
  }
  // The record's own page (a client region): Builder's conversation in the
  // wide column; beside it the record's name and description, its tools, the
  // review with its buttons, and the picture. A step clicked in the picture
  // becomes the conversation's focus: named above it, sent with every message
  // (the chat panel's host send context), and one click from the editor.
  window.orchRecordPage = function(a, host) {
    var cfg = a.cfg || {};
    function col(title, sub, kids) {
      return el('div', {class: 'ui-section'}, [el('div', {class: 'ui-section-h'}, [el('span', {text: title})]),
        el('div', {class: 'ui-section-sub', text: sub || ''})].concat(kids));
    }
    var chat = el('div', {class: 'rp-chat'}), name = el('div'), tools = el('div'),
      pane = el('div', {class: 'da-review rp-review'}), bar = el('div', {class: 'da-actions'}), picture = el('div');
    var parts = a.parts || {}, focus = '';
    var focusText = el('span', {class: 'rp-focus-text'});
    var byHand = el('a', {class: 'ui-row-btn', text: 'Edit by hand', title: 'Open this part in the full editor'});
    var clear = el('button', {type: 'button', class: 'ui-row-btn', text: 'Clear', title: 'Talk about the whole ' + cfg.noun + ' again'});
    var focusBar = el('div', {class: 'rp-focus', hidden: ''}, [focusText, byHand, clear]);
    function setFocus(href) {
      focus = parts[href] ? href : '';
      if (focus) {
        focusText.textContent = 'Talking about ' + parts[focus];
        byHand.href = cfg.hand + focus;
        focusBar.removeAttribute('hidden');
      } else focusBar.setAttribute('hidden', '');
      var links = picture.querySelectorAll('.machine-map a');
      for (var i = 0; i < links.length; i++) {
        var h = links[i].getAttribute('href') || links[i].getAttribute('xlink:href') || '';
        links[i].classList.toggle('rp-here', !!focus && h === focus);
      }
    }
    clear.onclick = function() { setFocus(''); };
    // Every message carries the focus, read when it is sent.
    chat.setAttribute('data-ui-send-context', '');
    chat.uiSendContext = function() { return focus ? {focus: focus} : {}; };
    var cap = Object.keys(parts).length ? [el('div', {class: 'rp-map-cap', text: a.map_cap || ''})] : [];
    host.appendChild(el('div', {class: 'rp-wrap'}, [
      col('Builder', a.chat_sub, [focusBar, chat]),
      col('This ' + cfg.noun, a.side_sub, [name, tools, pane, bar].concat(cap, [picture]))]));
    if (a.name) window.uiMountComponent(a.name, name);
    if (a.tools) window.uiMountComponent(a.tools, tools);
    if (a.picture) window.uiMountComponent(a.picture, picture);
    var ep = endpoints(cfg.base, '');
    ep.review().then(function(rv) {
      conversation(cfg, ep, rv || {}, chat, pane, function(b) { bar.appendChild(b); }, '');
    });
    document.addEventListener('click', function(ev) {
      var link = ev.target && ev.target.closest && ev.target.closest('.machine-map a');
      var href = link && (link.getAttribute('href') || link.getAttribute('xlink:href'));
      if (!href || href.charAt(0) !== '#') return;
      ev.preventDefault();
      if (!parts[href]) { location.href = cfg.hand + href; return; }
      setFocus(href);
      var box = chat.querySelector('textarea');
      if (box) box.focus();
    });
  };
  // The record page's window: its ✨ button in the first section's head.
  window.orchDefinitionAssist = function(cfg) {
    var open = makeWindow(cfg);
    opener = open;
    var b = el('button', {id: 'definition-assist', type: 'button', class: 'ui-form-assist',
      text: cfg.create ? '✨ Make it with the assistant' : '✨ Get assistance',
      title: cfg.create ? 'Say what it should do and check what Builder proposes before anything is saved' : 'Talk with Builder about this ' + cfg.noun + ' and review what it proposes'});
    b.onclick = function() { open(''); };
    var tries = 0;
    (function mount() {
      if (document.getElementById('definition-assist')) return;
      var slot = document.querySelector('.ui-section .ui-section-h-r');
      if (slot) {
        slot.insertBefore(b, slot.firstChild);
        return;
      }
      if (tries++ < 180) requestAnimationFrame(mount);
    })();
  };
  // Opens the window with a request already sent: a finding that names its
  // own fix.
  window.orchDefinitionAssistOpen = function(ask) { if (opener) opener(ask || ''); };
  // + New on a list: a create window opened where the list is, one per kind
  // for the page, so closing it and pressing + New again carries on the same
  // conversation.
  var creators = {};
  window.orchDefinitionCreate = function(cfg) {
    if (!creators[cfg.noun]) creators[cfg.noun] = makeWindow(cfg);
    creators[cfg.noun]('');
  };
})();`

// ---------------------------------------------------------------------------
// Record conversations (docs/design/record-conversations.md).
//
// The page's assistant is a Builder conversation about one record: Builder,
// with its whole reach and its approvals, filed under the record by the
// session's AppContext ("record:machine:<id>", or "record:machine:new:<key>"
// until Create gives it an id). The record's conversation is the latest one
// filed under it, and it is an ordinary Builder session: listed in Agents,
// and continued there.
//
// A change to the record arrives as a proposal (propose_machine /
// propose_pipeline, tools the window's send adds), never as a save: the draft
// is the latest proposal in the conversation, read back from its own tool
// calls, and the person saves it with Create or Apply (machineRevise,
// newMachineCreate and their pipeline twins). Nothing else is stored.
// ---------------------------------------------------------------------------

// recordContextPrefix opens a record conversation's AppContext.
const recordContextPrefix = "record:"

// builderID is Builder's agent id, the agent every record conversation is
// with.
const builderID = "seed-builder"

// recordRef is the record a conversation is about: its kind, and its id, or
// while it is new, the key its window made.
type recordRef struct {
	Kind string // "machine" or "pipeline"
	ID   string
	New  string
}

// context is what the conversation is filed under.
func (rr recordRef) context() string {
	if rr.ID != "" {
		return recordContextPrefix + rr.Kind + ":" + rr.ID
	}
	return recordContextPrefix + rr.Kind + ":new:" + rr.New
}

// tool is the proposal tool for the record's kind.
func (rr recordRef) tool() string { return "propose_" + rr.Kind }

// parseRecordContext reads a session's AppContext back into the record it is
// about. ok is false for anything that is not a record conversation.
func parseRecordContext(ctx string) (recordRef, bool) {
	rest, found := strings.CutPrefix(ctx, recordContextPrefix)
	if !found {
		return recordRef{}, false
	}
	kind, id, _ := strings.Cut(rest, ":")
	if kind == "" || id == "" {
		return recordRef{}, false
	}
	if key, isNew := strings.CutPrefix(id, "new:"); isNew {
		if key == "" {
			return recordRef{}, false
		}
		return recordRef{Kind: kind, New: key}, true
	}
	return recordRef{Kind: kind, ID: id}, true
}

// recordSession is the record's conversation: the latest Builder session
// filed under it.
func recordSession(udb Database, rr recordRef) (ChatSession, bool) {
	var best ChatSession
	found := false
	for _, s := range sessionsAbout(udb, builderID, rr.context(), true) {
		if !found || s.LastAt.After(best.LastAt) {
			best, found = s, true
		}
	}
	if !found {
		return ChatSession{}, false
	}
	// The list may carry a summary; the draft needs the messages.
	if full, ok := loadChatSession(udb, builderID, best.ID); ok {
		return full, true
	}
	return best, true
}

// latestProposal is the arguments of the conversation's last proposal that
// went through, or nil before there is one. A refused proposal (one that
// returned an error) is not a draft.
func latestProposal(s ChatSession, tool string) map[string]any {
	for i := len(s.Messages) - 1; i >= 0; i-- {
		calls := s.Messages[i].ToolCalls
		for j := len(calls) - 1; j >= 0; j-- {
			if calls[j].Name == tool && calls[j].Err == "" && len(calls[j].Args) > 0 {
				return calls[j].Args
			}
		}
	}
	return nil
}

// recordWindowTurn reports whether this turn was sent from a record's window
// about a record of this kind: those turns carry its proposal tool. Builder
// in Agents, continuing the same conversation, has no such tool and works as
// it does in any chat.
func (t *chatTurn) recordWindowTurn(kind string) bool {
	if t == nil {
		return false
	}
	for _, td := range t.appTools {
		if td.Tool.Name == "propose_"+kind {
			return true
		}
	}
	return false
}

// fileUnderRecord files this conversation under the machine or pipeline it
// just created or changed, so the record's page opens on the conversation
// that made it rather than on an empty one (phase 5 of
// docs/design/record-conversations.md). Only Builder's own chat with a person
// sending: a run another agent sent, a channel or a scheduled fire is not the
// person's conversation about the record. Never re-filed: a conversation
// belongs to where it started, so one already about a record (or anything
// else) stays where it is, and the first record a chat makes or changes is
// the one it is filed under. A record an app owns has the app's page instead.
func (t *chatTurn) fileUnderRecord(kind, id, owningApp string) {
	if t == nil || t.session == nil || t.sse == nil || t.sentBy != "" || t.agent.ID != builderID {
		return
	}
	if id == "" || owningApp != "" || strings.TrimSpace(t.session.AppContext) != "" {
		return
	}
	t.session.AppContext = recordRef{Kind: kind, ID: id}.context()
}

// recordWindowRefusal is what Builder's own machine or pipeline tool says
// when it is asked to write from a record's window, where a change is a
// proposal for the person to review.
func recordWindowRefusal(kind string) string {
	return "NOT DONE: in this window a change to a " + kind + " is a proposal the person reviews beside the conversation. Call propose_" + kind + " with the whole " + kind + " instead; nothing is saved until they apply it."
}

// recordConversationRun reports whether this conversation is about the
// record kind/id or name, so Builder may run it to test it
// (builder_run_scope.go): the record a conversation is filed under counts as
// the one being built.
func (t *chatTurn) recordConversationRun(kind, id, name string) bool {
	if t == nil || t.session == nil {
		return false
	}
	rr, ok := parseRecordContext(t.session.AppContext)
	if !ok || rr.Kind != kind || rr.ID == "" {
		return false
	}
	if rr.ID == id {
		return true
	}
	switch kind {
	case "machine":
		def, found := LoadMachineDef(t.udb, t.user, rr.ID)
		return found && name != "" && strings.EqualFold(def.Name, name)
	case "pipeline":
		def, found := LoadPipelineDef(t.udb, t.user, rr.ID)
		return found && name != "" && strings.EqualFold(def.Name, name)
	}
	return false
}

// editSendBody changes the send body on the way past, as the file-store
// mapping files its conversations (filestore/mapping.go): the first send
// creates the session, and no page could name it yet.
func editSendBody(r *http.Request, edit func(body map[string]any)) error {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	r.Body.Close()
	if err != nil {
		return err
	}
	body := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			return err
		}
	}
	edit(body)
	out, err := json.Marshal(body)
	if err != nil {
		return err
	}
	r.Body = io.NopCloser(bytes.NewReader(out))
	r.ContentLength = int64(len(out))
	return nil
}

// recordSend is a window's message: to Builder, filed under the record, with
// its proposal tool, and the record named on the turn.
func (T *OrchestrateApp) recordSend(w http.ResponseWriter, r *http.Request, user string, udb Database, rt recordTurn) {
	builder, ok := loadAgent(udb, builderID)
	if !ok {
		http.Error(w, "Builder is not available", http.StatusServiceUnavailable)
		return
	}
	focus := ""
	if err := editSendBody(r, func(body map[string]any) {
		body["app_context"] = rt.Ref.context()
		focus, _ = body["focus"].(string)
		delete(body, "focus")
	}); err != nil {
		http.Error(w, "the message could not be read", http.StatusBadRequest)
		return
	}
	r = agenthost.WithTurnContext(r, rt.about(focus))
	T.handleSendWithAppTools(w, r, udb, user, builder, []AgentToolDef{rt.Tool})
}

// recordTurn is what a record's window or page sends Builder with: the record,
// what the turn is told about it, its proposal tool, and the parts of it the
// person can put the conversation's focus on (machineParts, pipelineParts).
type recordTurn struct {
	Ref   recordRef
	About string
	Tool  AgentToolDef
	Parts map[string]string
}

// about is the turn's note about the record, naming the part the person has
// in view when focus is one of the record's own: anything else the page sends
// is not passed on. Builder still sees the whole record, so a change may reach
// past the part (a renamed step rewrites the routes to it).
func (rt recordTurn) about(focus string) string {
	phrase, ok := rt.Parts[focus]
	if !ok || !strings.HasSuffix(rt.About, "]") {
		return rt.About
	}
	return strings.TrimSuffix(rt.About, "]") + " The person has " + phrase + " in view. A request that names no other part is about that part only: change it and leave the rest as it is, unless the person asks for more. When a change to it has to reach another part (a renamed step's routes), say so.]"
}

// recordReview is the window's review of the draft: what it changes against
// the record as stored (or nothing, for a new one), and what is still wrong.
type recordReview struct {
	SessionID string      `json:"session_id,omitempty"`
	AgentsURL string      `json:"agents_url,omitempty"`
	Has       bool        `json:"has"`
	Name      string      `json:"name,omitempty"`
	Changed   []string    `json:"changed,omitempty"`
	Changes   []defChange `json:"changes,omitempty"`
	Checklist []string    `json:"checklist,omitempty"`
	Error     string      `json:"error,omitempty"`
	From      string      `json:"from,omitempty"`
}

// recordReviewBase is the review's conversation part: which session, and
// where it opens in Agents.
func recordReviewBase(udb Database, rr recordRef) (recordReview, ChatSession, bool) {
	s, ok := recordSession(udb, rr)
	if !ok {
		return recordReview{}, ChatSession{}, false
	}
	return recordReview{SessionID: s.ID, AgentsURL: orchPath("?agent=" + builderID + "&session=" + url.QueryEscape(s.ID))}, s, true
}

// newRecordKey is a new record's window key from the request: letters,
// digits and dashes, so it cannot reach into another context.
func newRecordKey(r *http.Request) (string, error) {
	k := strings.TrimSpace(r.URL.Query().Get("n"))
	if k == "" || len(k) > 64 {
		return "", jsonapi.BadRequest("the window has no key")
	}
	for _, c := range k {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
			return "", jsonapi.BadRequest("the window key is not valid")
		}
	}
	return k, nil
}

// refileRecordSession files a new record's conversation under the record
// Create made, so its ✨ finds it.
func refileRecordSession(udb Database, from, to recordRef) {
	s, ok := recordSession(udb, from)
	if !ok {
		return
	}
	s.AppContext = to.context()
	if _, err := saveChatSession(udb, s); err != nil {
		Log("[orchestrate.record] could not file session %s under %s: %v", s.ID, to.context(), err)
	}
}

// --- machines --------------------------------------------------------------

// machineFromProposal is the machine a proposal describes: its name,
// description, start and phases, the parts a revision may change
// (withMachineRevision).
func machineFromProposal(args map[string]any) (MachineDef, error) {
	phases, err := parseMachinePhases(args["phases"])
	if err != nil {
		return MachineDef{}, err
	}
	if len(phases) == 0 {
		return MachineDef{}, errors.New("a proposal is the WHOLE machine: pass its phases")
	}
	return MachineDef{
		Name:        strings.TrimSpace(stringArg(args, "name")),
		Description: strings.TrimSpace(stringArg(args, "description")),
		Start:       strings.TrimSpace(stringArg(args, "start")),
		Phases:      phases,
	}, nil
}

// proposeMachineToolDef is the window's proposal tool, on top of before (the
// machine as stored, or empty for a new one).
func proposeMachineToolDef(before MachineDef, isNew bool) AgentToolDef {
	spec := (&chatTurn{}).machineGroupedToolDef().Tool.Parameters
	saveWith := "Apply"
	if isNew {
		saveWith = "Create"
	}
	return AgentToolDef{
		Tool: Tool{
			Name:        "propose_machine",
			Description: "Propose the WHOLE machine this window is about, for the person to review: its name, description, start and phases, in the same shape as machine(action=\"create\"). Nothing is saved: the person sees what it changes beside this conversation and saves it with " + saveWith + ". For a further change, propose the whole machine again, every step the change does not concern exactly as it is; the latest proposal is the one they see. Who it is shared with, its flags and the agents it is attached to are not part of a proposal. machine(action=\"help\") has the full phase spec and how to design one.",
			Parameters: map[string]ToolParam{
				"name":        {Type: "string", Description: "The machine's name."},
				"description": {Type: "string", Description: "One line on what the machine is for."},
				"start":       {Type: "string", Description: "The phase a fresh session enters. Defaults to the first."},
				"phases":      spec["phases"],
			},
			Required: []string{"name", "phases"},
			Caps:     []Capability{CapRead},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			rev, err := machineFromProposal(args)
			if err != nil {
				return "", fmt.Errorf("NOT PROPOSED: %w", err)
			}
			after := withMachineRevision(before, rev)
			was, is := map[string]string{}, map[string]string{}
			for _, p := range before.Phases {
				was[p.Name] = p.Prompt
			}
			for _, p := range after.Phases {
				is[p.Name] = p.Prompt
			}
			if blank := blankedInstructions(was, is); len(blank) > 0 {
				return "", fmt.Errorf("NOT PROPOSED: it would empty the instructions of %s, which have instructions now. Propose the whole machine again with every step's prompt as it is, changing only what was asked", strings.Join(blank, ", "))
			}
			changed := describeMachineChange(before, after)
			var b strings.Builder
			if len(machineChanges(before, after)) == 0 {
				b.WriteString("PROPOSED, but it is the same as what is saved, so there is nothing for the person to apply.")
			} else {
				fmt.Fprintf(&b, "PROPOSED, NOTHING SAVED. The person sees it beside this conversation and saves it with %s; it is not live until then, so say what you proposed, not that it is done.", saveWith)
				if len(changed) > 0 {
					b.WriteString("\nWhat it changes: " + strings.Join(changed, "; "))
				}
			}
			if probs := after.Problems(); len(probs) > 0 {
				b.WriteString("\nStill wrong with it: " + strings.Join(probs, "; "))
			}
			return b.String(), nil
		},
	}
}

// machineRecordAbout names the record on each window turn.
func machineRecordAbout(def MachineDef, isNew bool) string {
	if isNew {
		return "[This conversation is making a NEW machine, from its page. Find out what it is for, one short question at a time, then call propose_machine with the whole machine. Nothing is saved until the person chooses Create beside this conversation.]"
	}
	return fmt.Sprintf("[This conversation is about the machine %q (id %s), opened from its page. machine(action=\"get\", id=%q, full=true) shows it as it is. To change it, call propose_machine with the whole machine; nothing is saved until the person applies it beside this conversation.]", def.Name, def.ID, def.ID)
}

// machineRecordReview is the window's review for a machine record.
func machineRecordReview(udb Database, rr recordRef, before MachineDef) recordReview {
	rv, s, ok := recordReviewBase(udb, rr)
	if !ok {
		return rv
	}
	args := latestProposal(s, rr.tool())
	if args == nil {
		return rv
	}
	rev, err := machineFromProposal(args)
	if err != nil {
		rv.Error = "The latest proposal can no longer be read: ask for it again. (" + err.Error() + ")"
		return rv
	}
	after := withMachineRevision(before, rev)
	rv.Has = true
	rv.Name = after.Name
	rv.Changes = machineChanges(before, after)
	rv.Changed = describeMachineChange(before, after)
	rv.Checklist = after.Problems()
	rv.From = definitionFingerprint(before)
	return rv
}

// machineDraftOf is the conversation's draft, for Apply.
func machineDraftOf(udb Database, rr recordRef) (MachineDef, error) {
	s, ok := recordSession(udb, rr)
	if !ok {
		return MachineDef{}, jsonapi.BadRequest("there is no conversation about this machine yet")
	}
	args := latestProposal(s, rr.tool())
	if args == nil {
		return MachineDef{}, jsonapi.BadRequest("nothing has been proposed yet")
	}
	rev, err := machineFromProposal(args)
	if err != nil {
		return MachineDef{}, jsonapi.BadRequest("the latest proposal can no longer be read: ask for it again")
	}
	return rev, nil
}

// registerRecordConversationRoutes mounts the record windows' endpoints:
//
//	GET  /api/{machines,pipelines}/{id}/conversation         → recordReview
//	POST /api/{machines,pipelines}/{id}/conversation/send    → the turn (SSE)
//	POST /api/{machines,pipelines}/{id}/conversation/apply {from} → saved
//	...and the same under /new/conversation?n=<key> for one not created yet.
func (T *OrchestrateApp) registerRecordConversationRoutes() {
	T.HandleFunc("/api/machines/{id}/conversation", T.machineRaw(func(w http.ResponseWriter, r *http.Request, mc *machineCall) {
		if err := mc.editable("revise"); err != nil {
			jsonapi.Fail(w, r, err)
			return
		}
		jsonapi.Write(w, machineRecordReview(mc.call.UDB, recordRef{Kind: "machine", ID: mc.def.ID}, mc.def))
	}))
	T.HandleFunc("/api/machines/{id}/conversation/send", T.machineRaw(func(w http.ResponseWriter, r *http.Request, mc *machineCall) {
		if err := mc.editable("revise"); err != nil {
			jsonapi.Fail(w, r, err)
			return
		}
		T.recordSend(w, r, mc.call.User, mc.call.UDB, recordTurn{Ref: recordRef{Kind: "machine", ID: mc.def.ID},
			About: machineRecordAbout(mc.def, false), Tool: proposeMachineToolDef(mc.def, false), Parts: machineParts(mc.def)})
	}))
	T.HandleFunc("/api/machines/{id}/conversation/apply", jsonapi.Post(T.DB, func(c *jsonapi.Call, body struct {
		From string `json:"from"`
	}) (any, error) {
		mc, err := T.machineAt(c)
		if err != nil {
			return nil, err
		}
		if err := mc.editable("revise"); err != nil {
			return nil, err
		}
		rev, err := machineDraftOf(c.UDB, recordRef{Kind: "machine", ID: mc.def.ID})
		if err != nil {
			return nil, err
		}
		return T.machineRevise(c, struct {
			Proposal MachineDef `json:"proposal"`
			From     string     `json:"from"`
		}{rev, body.From})
	}))
	T.HandleFunc("/api/machines/new/conversation", T.signedIn(func(w http.ResponseWriter, r *http.Request, user string, udb Database) {
		key, err := newRecordKey(r)
		if err != nil {
			jsonapi.Fail(w, r, err)
			return
		}
		jsonapi.Write(w, machineRecordReview(udb, recordRef{Kind: "machine", New: key}, MachineDef{}))
	}))
	T.HandleFunc("/api/machines/new/conversation/send", T.signedIn(func(w http.ResponseWriter, r *http.Request, user string, udb Database) {
		key, err := newRecordKey(r)
		if err != nil {
			jsonapi.Fail(w, r, err)
			return
		}
		T.recordSend(w, r, user, udb, recordTurn{Ref: recordRef{Kind: "machine", New: key}, About: machineRecordAbout(MachineDef{}, true), Tool: proposeMachineToolDef(MachineDef{}, true)})
	}))
	T.HandleFunc("/api/machines/new/conversation/apply", jsonapi.Post(T.DB, func(c *jsonapi.Call, _ struct{}) (any, error) {
		key, err := newRecordKey(c.R)
		if err != nil {
			return nil, err
		}
		from := recordRef{Kind: "machine", New: key}
		rev, err := machineDraftOf(c.UDB, from)
		if err != nil {
			return nil, err
		}
		out, err := T.newMachineCreate(c, struct {
			Proposal MachineDef `json:"proposal"`
		}{rev})
		if err != nil {
			return nil, err
		}
		if m, ok := out.(map[string]any); ok {
			if id, _ := m["id"].(string); id != "" {
				refileRecordSession(c.UDB, from, recordRef{Kind: "machine", ID: id})
			}
		}
		return out, nil
	}))
	T.registerPipelineRecordRoutes()
}

// --- pipelines -------------------------------------------------------------

// pipelineFromProposal is the pipeline a proposal describes: its name,
// description and stages, the parts a revision may change
// (withPipelineRevision).
func pipelineFromProposal(args map[string]any) (PipelineDef, error) {
	stages, err := parsePipelineStages(args["stages"])
	if err != nil {
		return PipelineDef{}, err
	}
	if len(stages) == 0 {
		return PipelineDef{}, errors.New("a proposal is the WHOLE pipeline: pass its stages")
	}
	return PipelineDef{
		Name:        strings.TrimSpace(stringArg(args, "name")),
		Description: strings.TrimSpace(stringArg(args, "description")),
		Stages:      stages,
	}, nil
}

// proposePipelineToolDef is the window's proposal tool, on top of before.
// A pipeline that would not run is refused here, as its Create and Apply
// refuse it: proposing one would only show the person something they cannot
// save.
func proposePipelineToolDef(before PipelineDef, isNew bool) AgentToolDef {
	spec := (&chatTurn{}).pipelineGroupedToolDef().Tool.Parameters
	saveWith := "Apply"
	if isNew {
		saveWith = "Create"
	}
	return AgentToolDef{
		Tool: Tool{
			Name:        "propose_pipeline",
			Description: "Propose the WHOLE pipeline this window is about, for the person to review: its name, description and stages, in the same shape as pipeline(action=\"create\"). Nothing is saved: the person sees what it changes beside this conversation and saves it with " + saveWith + ". For a further change, propose the whole pipeline again, every stage the change does not concern exactly as it is; the latest proposal is the one they see. Who it is shared with, its follow-ups and its flags are not part of a proposal. pipeline(action=\"help\") has the full stage spec and how to design one.",
			Parameters: map[string]ToolParam{
				"name":        {Type: "string", Description: "The pipeline's name."},
				"description": {Type: "string", Description: "One line on what the pipeline is for."},
				"stages":      spec["stages"],
			},
			Required: []string{"name", "stages"},
			Caps:     []Capability{CapRead},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			rev, err := pipelineFromProposal(args)
			if err != nil {
				return "", fmt.Errorf("NOT PROPOSED: %w", err)
			}
			after := withPipelineRevision(before, rev)
			was, is := map[string]string{}, map[string]string{}
			for _, st := range before.Stages {
				was[st.Name] = st.Prompt
			}
			for _, st := range after.Stages {
				is[st.Name] = st.Prompt
			}
			if blank := blankedInstructions(was, is); len(blank) > 0 {
				return "", fmt.Errorf("NOT PROPOSED: it would empty the instructions of %s, which have instructions now. Propose the whole pipeline again with every stage's prompt as it is, changing only what was asked", strings.Join(blank, ", "))
			}
			if verr := after.Validate(); verr != nil {
				return "", fmt.Errorf("NOT PROPOSED: this pipeline would not run, so it could not be saved: %w", verr)
			}
			if len(pipelineChanges(before, after)) == 0 {
				return "PROPOSED, but it is the same as what is saved, so there is nothing for the person to apply.", nil
			}
			out := fmt.Sprintf("PROPOSED, NOTHING SAVED. The person sees it beside this conversation and saves it with %s; it is not live until then, so say what you proposed, not that it is done.", saveWith)
			if changed := describePipelineChange(before, after); len(changed) > 0 {
				out += "\nWhat it changes: " + strings.Join(changed, "; ")
			}
			return out, nil
		},
	}
}

// pipelineRecordAbout names the record on each window turn.
func pipelineRecordAbout(def PipelineDef, isNew bool) string {
	if isNew {
		return "[This conversation is making a NEW pipeline, from its page. Find out what it is for, one short question at a time, then call propose_pipeline with the whole pipeline. Nothing is saved until the person chooses Create beside this conversation.]"
	}
	return fmt.Sprintf("[This conversation is about the pipeline %q (id %s), opened from its page. pipeline(action=\"get\", id=%q) shows it as it is. To change it, call propose_pipeline with the whole pipeline; nothing is saved until the person applies it beside this conversation.]", def.Name, def.ID, def.ID)
}

// pipelineRecordReview is the window's review for a pipeline record.
func pipelineRecordReview(udb Database, rr recordRef, before PipelineDef) recordReview {
	rv, s, ok := recordReviewBase(udb, rr)
	if !ok {
		return rv
	}
	args := latestProposal(s, rr.tool())
	if args == nil {
		return rv
	}
	rev, err := pipelineFromProposal(args)
	if err != nil {
		rv.Error = "The latest proposal can no longer be read: ask for it again. (" + err.Error() + ")"
		return rv
	}
	after := withPipelineRevision(before, rev)
	rv.Has = true
	rv.Name = after.Name
	rv.Changes = pipelineChanges(before, after)
	rv.Changed = describePipelineChange(before, after)
	if verr := after.Validate(); verr != nil {
		rv.Checklist = []string{verr.Error()}
	}
	rv.From = definitionFingerprint(before)
	return rv
}

// pipelineDraftOf is the conversation's draft, for Apply.
func pipelineDraftOf(udb Database, rr recordRef) (PipelineDef, error) {
	s, ok := recordSession(udb, rr)
	if !ok {
		return PipelineDef{}, jsonapi.BadRequest("there is no conversation about this pipeline yet")
	}
	args := latestProposal(s, rr.tool())
	if args == nil {
		return PipelineDef{}, jsonapi.BadRequest("nothing has been proposed yet")
	}
	rev, err := pipelineFromProposal(args)
	if err != nil {
		return PipelineDef{}, jsonapi.BadRequest("the latest proposal can no longer be read: ask for it again")
	}
	return rev, nil
}

// registerPipelineRecordRoutes is registerRecordConversationRoutes for
// pipelines.
func (T *OrchestrateApp) registerPipelineRecordRoutes() {
	T.HandleFunc("/api/pipelines/{id}/conversation", T.pipelineRaw(func(w http.ResponseWriter, r *http.Request, p *pipelineCall) {
		if err := p.editable("revise"); err != nil {
			jsonapi.Fail(w, r, err)
			return
		}
		jsonapi.Write(w, pipelineRecordReview(p.call.UDB, recordRef{Kind: "pipeline", ID: p.def.ID}, p.def))
	}))
	T.HandleFunc("/api/pipelines/{id}/conversation/send", T.pipelineRaw(func(w http.ResponseWriter, r *http.Request, p *pipelineCall) {
		if err := p.editable("revise"); err != nil {
			jsonapi.Fail(w, r, err)
			return
		}
		T.recordSend(w, r, p.call.User, p.call.UDB, recordTurn{Ref: recordRef{Kind: "pipeline", ID: p.def.ID},
			About: pipelineRecordAbout(p.def, false), Tool: proposePipelineToolDef(p.def, false), Parts: pipelineParts(p.def)})
	}))
	T.HandleFunc("/api/pipelines/{id}/conversation/apply", jsonapi.Post(T.DB, func(c *jsonapi.Call, body struct {
		From string `json:"from"`
	}) (any, error) {
		p, err := T.pipelineAt(c)
		if err != nil {
			return nil, err
		}
		if err := p.editable("revise"); err != nil {
			return nil, err
		}
		rev, err := pipelineDraftOf(c.UDB, recordRef{Kind: "pipeline", ID: p.def.ID})
		if err != nil {
			return nil, err
		}
		return T.pipelineRevise(c, struct {
			Proposal PipelineDef `json:"proposal"`
			From     string      `json:"from"`
		}{rev, body.From})
	}))
	T.HandleFunc("/api/pipelines/new/conversation", T.signedIn(func(w http.ResponseWriter, r *http.Request, user string, udb Database) {
		key, err := newRecordKey(r)
		if err != nil {
			jsonapi.Fail(w, r, err)
			return
		}
		jsonapi.Write(w, pipelineRecordReview(udb, recordRef{Kind: "pipeline", New: key}, PipelineDef{}))
	}))
	T.HandleFunc("/api/pipelines/new/conversation/send", T.signedIn(func(w http.ResponseWriter, r *http.Request, user string, udb Database) {
		key, err := newRecordKey(r)
		if err != nil {
			jsonapi.Fail(w, r, err)
			return
		}
		T.recordSend(w, r, user, udb, recordTurn{Ref: recordRef{Kind: "pipeline", New: key}, About: pipelineRecordAbout(PipelineDef{}, true), Tool: proposePipelineToolDef(PipelineDef{}, true)})
	}))
	T.HandleFunc("/api/pipelines/new/conversation/apply", jsonapi.Post(T.DB, func(c *jsonapi.Call, _ struct{}) (any, error) {
		key, err := newRecordKey(c.R)
		if err != nil {
			return nil, err
		}
		from := recordRef{Kind: "pipeline", New: key}
		rev, err := pipelineDraftOf(c.UDB, from)
		if err != nil {
			return nil, err
		}
		out, err := T.newPipelineCreate(c, struct {
			Proposal PipelineDef `json:"proposal"`
		}{rev})
		if err != nil {
			return nil, err
		}
		if m, ok := out.(map[string]any); ok {
			if id, _ := m["id"].(string); id != "" {
				refileRecordSession(c.UDB, from, recordRef{Kind: "pipeline", ID: id})
			}
		}
		return out, nil
	}))
}
