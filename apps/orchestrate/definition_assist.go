// ✨ Get assistance on a machine's or a pipeline's editor.
//
// It replaces the "Describe a change" form those pages had, which was one
// shot: a sentence in, the whole definition redrafted and SAVED, and the
// first look at what it did was after it had done it. Here the worker talks
// it through first (what a step does, why a run went the way it did, what a
// change would mean), and a change it agrees to is DRAFTED and shown, step by
// step against what is there, before anything is saved.
//
// Three calls, because drafting a revision takes up to a minute and the
// conversation's reply cannot wait on it:
//
//	POST .../assist  {message, history} → {reply, change?}   the conversation
//	POST .../propose {description}      → {proposal, from, changed, changes, checklist}
//	POST .../revise  {proposal, from}   → saved, the version before kept for Undo
//
// Apply starts from the definition AS STORED and takes only what a revision
// may change (name, description, and the steps or stages). The drafter knows
// nothing else, so taking its whole answer, as the form used to, saved a
// definition without its sharing, its deny list, its flags: every revision
// quietly dropped them. And the proposal comes back from the page, so taking
// only those parts is also what keeps a posted proposal from touching who the
// definition is shared with.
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

// definitionJSON is a part of a definition as indented JSON, for a review
// entry whose diff should read line by line. "" for nothing.
func definitionJSON(v any) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil || string(b) == "null" {
		return ""
	}
	return string(b)
}

// definitionAssistPrompt is the conversation's system prompt: the definition
// as it stands, what is still wrong with it, and how to answer.
func definitionAssistPrompt(noun string, current any, problems []string) string {
	var b strings.Builder
	b.WriteString("You are helping someone with ONE " + noun + " they own: explaining it, and working out changes to it.\n\n")
	b.WriteString("## The " + noun + " as it stands\n\n")
	b.WriteString(definitionJSON(current) + "\n")
	if len(problems) > 0 {
		b.WriteString("\n## What is still wrong with it\n\n")
		for _, p := range problems {
			b.WriteString("- " + p + "\n")
		}
	}
	b.WriteString(`
## How to answer

Reply with a JSON object and nothing else:

{"reply": "what you say to the person", "change": ""}

- "reply" answers them: what a part does, why, what a change would mean. Keep it short.
- "change" is empty unless they asked for a change, or agreed to one you suggested. Then it says
  the change to make, in plain words, specific enough for someone editing the ` + noun + ` to act on:
  which steps, what to add, remove or rewire, and what instructions should say. One change, whole.
- A change is DRAFTED from what you write there and shown to them before anything is saved, so
  never say it has been made. Say what you are proposing.
- Only what a ` + noun + ` describes: its name, its description and its steps. Who it is shared
  with and its other settings are not yours to change.`)
	return b.String()
}

// definitionCreatePrompt is the conversation's system prompt when nothing is
// saved yet: making a new one from what the person says. draft is the
// proposal drafted so far in this conversation (nil before the first), and
// guidance is what this kind of definition needs to be told about doing its
// job well.
func definitionCreatePrompt(noun string, draft any, problems []string, guidance string) string {
	var b strings.Builder
	b.WriteString("You are helping someone make a NEW " + noun + ": working out with them what it should do, then having it drafted for them to review. Nothing is saved until they choose Create.\n\n")
	if strings.TrimSpace(guidance) != "" {
		b.WriteString("## What makes a good " + noun + "\n\n" + strings.TrimSpace(guidance) + "\n\n")
	}
	if draft != nil {
		b.WriteString("## The draft so far\n\n" + definitionJSON(draft) + "\n")
		if len(problems) > 0 {
			b.WriteString("\nStill wrong with it:\n")
			for _, p := range problems {
				b.WriteString("- " + p + "\n")
			}
		}
		b.WriteString("\n")
	} else {
		b.WriteString("Nothing has been drafted yet.\n\n")
	}
	b.WriteString(`## How to answer

Reply with a JSON object and nothing else:

{"reply": "what you say to the person", "change": ""}

- "reply" talks with them. Before anything is drafted, find out what it is for: what arrives, what
  should happen to it, what comes out. Ask one short question at a time, and only what you need;
  when you know enough, say what you will draft. Keep it short.
- "change" is empty until there is something to draft. With nothing drafted yet, it describes the
  WHOLE ` + noun + ` to build, specific enough to build from: its steps, what each does and how they
  connect. Once there is a draft, it says the change to make to that draft. One at a time, whole.
- What you write in "change" is DRAFTED and shown to them before anything is saved, so never say it
  has been made. Say what you are proposing.
- If what they want is not something a ` + noun + ` can do, say so plainly rather than drafting
  something that will not work.`)
	return b.String()
}

// parseDefinitionAssist reads the conversation's answer: the reply, and the
// change it proposes, if any. An answer that is not the JSON asked for is
// the reply as it stands, with no change, rather than an error: the person
// asked something and was answered.
func parseDefinitionAssist(raw string) (reply, change string) {
	text := strings.TrimSpace(raw)
	if fenced := stripJSONFence(text); fenced != "" {
		text = fenced
	}
	var out struct {
		Reply  string `json:"reply"`
		Change string `json:"change"`
	}
	if obj := extractJSONObject(text); obj != "" && json.Unmarshal([]byte(obj), &out) == nil && (out.Reply != "" || out.Change != "") {
		return strings.TrimSpace(out.Reply), strings.TrimSpace(out.Change)
	}
	return strings.TrimSpace(raw), ""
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
  // makeWindow builds one record's window and returns its open(ask).
  function makeWindow(cfg) {
    // A new one's window is keyed for this page: closed and opened again it
    // continues the same conversation. A new page starts a new one; the
    // last is kept with Builder in Agents.
    var q = cfg.create ? '?n=' + Math.random().toString(36).slice(2, 10) + Date.now().toString(36) : '';
    function at(path) { return cfg.base + (path || '') + q; }
    function review() {
      return fetch(at(''), {headers: {'Accept': 'application/json'}})
        .then(function(r) { return r.ok ? r.json() : {}; })
        .catch(function() { return {}; });
    }
    function open(ask) {
      review().then(function(first) {
        var rv = first || {};
        var applyText = cfg.create ? 'Create this ' + cfg.noun : 'Apply this change';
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
            refresh = function() { review().then(function(d) { rv = d || {}; render(); }); };
            window.addEventListener('ui-agent-turn-done', refresh);

            apply.onclick = function() {
              apply.disabled = true; apply.textContent = cfg.create ? 'Creating...' : 'Applying...';
              fetch(at('/apply'), {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify({from: rv.from || ''})})
                .then(function(r) {
                  if (!r.ok) return r.text().then(function(t) { throw new Error(t || ('HTTP ' + r.status)); });
                  return r.json().then(function(d) {
                    if (cfg.create) location.href = cfg.next + encodeURIComponent(d.id);
                    else location.reload();
                  });
                })
                .catch(function(e) { apply.disabled = false; apply.textContent = applyText; window.uiAlert((cfg.create ? 'Could not create: ' : 'Could not apply: ') + ((e && e.message) || e)); });
            };

            // The conversation: Builder, filed under this record. It opens
            // the record's conversation when there is one.
            var pcfg = JSON.parse(JSON.stringify(cfg.panel || {}));
            pcfg.send_url = at('/send');
            if (rv.session_id) pcfg.session_id = rv.session_id;
            if (ask) pcfg.auto_send = ask;
            window.uiMountComponent(pcfg, chat);
            render();

            // In the footer beside the window's own Close. Making a new one,
            // building it by hand is one click away.
            if (cfg.create && cfg.blank) {
              var blank = el('button', {type: 'button', class: 'ui-row-btn', text: 'Start blank instead',
                title: 'A small ' + cfg.noun + ' that already runs, to edit by hand. This conversation stays in Agents.'});
              blank.onclick = function() { location.href = cfg.blank; };
              api.addAction(blank);
            }
            api.addAction(agents);
            api.addAction(apply);
          }
        });
      });
    }
    return open;
  }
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
// calls, and the person saves it with Create or Apply through the same
// handlers the page's revise and create use. Nothing else is stored.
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

// stampSendField writes key into the send body on the way past, as the
// file-store mapping files its conversations (filestore/mapping.go): the
// first send creates the session, and no page could name it yet.
func stampSendField(r *http.Request, key string, val any) error {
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
	body[key] = val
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
func (T *OrchestrateApp) recordSend(w http.ResponseWriter, r *http.Request, user string, udb Database, rr recordRef, about string, tool AgentToolDef) {
	builder, ok := loadAgent(udb, builderID)
	if !ok {
		http.Error(w, "Builder is not available", http.StatusServiceUnavailable)
		return
	}
	if err := stampSendField(r, "app_context", rr.context()); err != nil {
		http.Error(w, "the message could not be read", http.StatusBadRequest)
		return
	}
	r = agenthost.WithTurnContext(r, about)
	T.handleSendWithAppTools(w, r, udb, user, builder, []AgentToolDef{tool})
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
			Description: "Propose the WHOLE machine this window is about, for the person to review: its name, description, start and phases, in the same shape as machine(action=\"create\"). Nothing is saved: the person sees what it changes beside this conversation and saves it with " + saveWith + ". For a further change, propose the whole machine again; the latest proposal is the one they see. Who it is shared with, its flags and the agents it is attached to are not part of a proposal. machine(action=\"help\") has the full phase spec.",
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
		T.recordSend(w, r, mc.call.User, mc.call.UDB, recordRef{Kind: "machine", ID: mc.def.ID},
			machineRecordAbout(mc.def, false), proposeMachineToolDef(mc.def, false))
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
		T.recordSend(w, r, user, udb, recordRef{Kind: "machine", New: key}, machineRecordAbout(MachineDef{}, true), proposeMachineToolDef(MachineDef{}, true))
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
			Description: "Propose the WHOLE pipeline this window is about, for the person to review: its name, description and stages, in the same shape as pipeline(action=\"create\"). Nothing is saved: the person sees what it changes beside this conversation and saves it with " + saveWith + ". For a further change, propose the whole pipeline again; the latest proposal is the one they see. Who it is shared with, its follow-ups and its flags are not part of a proposal.",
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
		T.recordSend(w, r, p.call.User, p.call.UDB, recordRef{Kind: "pipeline", ID: p.def.ID},
			pipelineRecordAbout(p.def, false), proposePipelineToolDef(p.def, false))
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
		T.recordSend(w, r, user, udb, recordRef{Kind: "pipeline", New: key}, pipelineRecordAbout(PipelineDef{}, true), proposePipelineToolDef(PipelineDef{}, true))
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
