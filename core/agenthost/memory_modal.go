// memory_modal.go: the editable Memory surface (Saved facts, Reference
// Memory, Graph Memory) every app that fronts a hosted agent renders: the
// /agents app, the admin per-agent page, and per-appliance surfaces
// (servitor) all call AgentMemoryModalScript; the script is defined exactly
// once and parameterized at the two seams that differ.
//
// core/ui stays domain-agnostic (CLAUDE.md), so this agent-domain JS lives
// here, with the rest of what an app needs to front a hosted agent, and not in
// core/ui. It is a plain function: an app builds its page script from it at
// startup, before any host has registered.
package agenthost

import "strings"

// AgentMemoryModalScript returns an ExtraHeadHTML <script> that registers
// a uiRegisterClientAction opening the Memory modal. Two seams vary per
// surface:
//
//	actionName the client-action name a toolbar button targets (e.g.
//	           "agents_memory_modal").
//	baseExpr   a JS expression, evaluated ONCE when the modal opens, that
//	           yields the prefix for the modal's data endpoints (the modal
//	           builds each URL as base + "facts", base + "graph", etc.). A
//	           fixed-URL surface passes a quoted literal — the public agent
//	           app passes "'api/'" so it hits api/facts, api/graph,
//	           api/inferred, api/agent, .... A surface whose target varies per
//	           open passes a call — servitor passes a helper that reads the
//	           selected appliance and returns "/servitor/api/appliances/<id>/".
//	           If the expression yields null/undefined the modal aborts
//	           opening (so a resolver can alert "pick a target first" and
//	           bail), so it should return a falsy value to suppress the modal.
func AgentMemoryModalScript(actionName, baseExpr string) string {
	return strings.NewReplacer(
		"__UI_ACTION__", actionName,
		"__BASE_EXPR__", baseExpr,
	).Replace(agentMemoryModalTemplate)
}

const agentMemoryModalTemplate = `<script>
(function(){
  function register() {
    if (!window.uiRegisterClientAction) { setTimeout(register, 50); return; }
    window.uiRegisterClientAction('__UI_ACTION__', function() {
      // Resolve the endpoint base ONCE at open. A surface whose target
      // varies (servitor's system picker) passes a resolver call; if it
      // returns falsy (nothing selected, after alerting), abort opening.
      var MEMBASE = (__BASE_EXPR__);
      if (MEMBASE == null) { return; }
      // Shared modal chrome via uiOpenModal (plain overlay, mobile-safe,
      // Escape-to-close, no backdrop-close). It owns the overlay/card and
      // teardown; we fill the body and footer below. dlg.close/.remove are
      // wired to the full teardown so the existing call sites keep working.
      // Cancel and Save in the modal's own footer (added at the end).
      var _m = window.uiOpenModal({ title: 'Memory', width: '640px', closeLabel: 'Cancel' });
      var dlg = _m.dialog, body = _m.body;
      function closeDlg() { _m.close(); }
      dlg.close = closeDlg; dlg.remove = closeDlg;

      // Section visibility: set after the agent record loads.
      // Sections always build in the DOM; we just hide via display:none
      // based on flags. If both disable_explicit AND disable_inferred
      // are set, the Memory toolbar button should be hidden by
      // gateMemoryButton (admin surface has its own equivalent); this
      // is defensive in case the modal opens anyway.
      var disabledNotice = document.createElement('div');
      disabledNotice.style.cssText = 'color:var(--text-mute);font-style:italic;padding:1rem 0;text-align:center;display:none';
      disabledNotice.textContent = 'Both Explicit and Reference Memory are disabled for this agent: nothing to manage.';
      body.appendChild(disabledNotice);

      // --- Search section (base + 'memsearch') ---
      // Two modes: 'grep' sweeps everything stored; 'recall' runs the
      // agent's own recall pipeline and shows what a turn would inject.
      // Deletable hits carry an inline remove. Mirrors the admin modal.
      var searchSection = document.createElement('div');
      searchSection.style.cssText = 'margin-bottom:1rem;padding-bottom:0.8rem;border-bottom:1px solid var(--border)';
      var searchRow = document.createElement('div');
      searchRow.style.cssText = 'display:flex;gap:0.4rem;align-items:center';
      var searchInput = document.createElement('input');
      searchInput.type = 'text';
      searchInput.placeholder = 'Search this agent’s memory...';
      searchInput.style.cssText = 'flex:1;background:var(--bg-0);color:var(--text);border:1px solid var(--border);border-radius:var(--btn-radius, 6px);padding:0.35rem 0.55rem;font:inherit';
      searchRow.appendChild(searchInput);
      var searchMode = 'grep';
      function modeBtn(label, mode, title) {
        var b = document.createElement('button');
        b.type = 'button'; b.textContent = label; b.title = title; b._mode = mode;
        b.className = 'ui-row-btn ui-btn-sm';
        b.onclick = function() { searchMode = mode; styleModeBtns(); if (searchInput.value.trim()) runMemSearch(); };
        return b;
      }
      var grepBtn = modeBtn('Stored text', 'grep', 'Literal search of everything stored: facts, findings, knowledge, cortex observations, working notes.');
      var recallBtn = modeBtn('Recall preview', 'recall', 'Run the agent’s own recall pipeline for this query and show exactly what a turn would inject, ranked.');
      function styleModeBtns() {
        // The chosen mode reads as the toolkit's primary button.
        [grepBtn, recallBtn].forEach(function(b) {
          b.classList.toggle('primary', b._mode === searchMode);
        });
      }
      styleModeBtns();
      searchRow.appendChild(grepBtn); searchRow.appendChild(recallBtn);
      searchSection.appendChild(searchRow);
      var searchHelp = document.createElement('p');
      searchHelp.style.cssText = 'margin:0.35rem 0 0;color:var(--text-mute);font-size:var(--fs-xs, 0.78rem)';
      searchHelp.textContent = 'Find memories steering this agent. “Stored text” greps every layer; “Recall preview” shows what the agent actually sees for a query.';
      searchSection.appendChild(searchHelp);
      var searchResults = document.createElement('div');
      searchResults.style.cssText = 'margin-top:0.5rem;display:none;max-height:16rem;overflow-y:auto';
      searchSection.appendChild(searchResults);
      body.appendChild(searchSection);
      function layerChip(layer) {
        var colors = { pinned: '#6366f1', finding: '#0ea5e9', knowledge: '#10b981', history: '#a855f7', cortex: '#f59e0b', notes: '#64748b' };
        var c = document.createElement('span');
        c.textContent = layer;
        c.style.cssText = 'display:inline-block;font-size:var(--fs-2xs, 0.72rem);text-transform:uppercase;letter-spacing:0.04em;padding:0.05rem 0.4rem;border-radius:3px;color:#fff;flex:0 0 auto;background:' + (colors[layer] || '#64748b');
        return c;
      }
      function renderMemSearch(d) {
        searchResults.innerHTML = '';
        searchResults.style.display = '';
        var items = (d && d.items) || [];
        if (!items.length) {
          var empty = document.createElement('div');
          empty.style.cssText = 'color:var(--text-mute);font-style:italic;font-size:var(--fs-sm, 0.82rem);padding:0.3rem 0;white-space:pre-wrap';
          empty.textContent = (d && d.note) ? d.note : 'No matches.';
          searchResults.appendChild(empty);
          return;
        }
        items.forEach(function(item) {
          var row = document.createElement('div');
          row.style.cssText = 'display:flex;gap:0.5rem;align-items:flex-start;padding:0.4rem 0;border-bottom:1px solid var(--border)';
          row.appendChild(layerChip(item.layer));
          var col = document.createElement('div');
          col.style.cssText = 'flex:1;font-size:var(--fs-sm, 0.82rem);line-height:1.4;min-width:0';
          if (item.title) {
            var tt = document.createElement('div');
            tt.style.fontWeight = '600'; tt.textContent = item.title;
            col.appendChild(tt);
          }
          var tx = document.createElement('div');
          tx.style.cssText = 'white-space:pre-wrap;word-break:break-word';
          tx.textContent = item.text || '';
          col.appendChild(tx);
          if (item.date || item.note) {
            var meta = document.createElement('div');
            meta.style.cssText = 'color:var(--text-mute);font-size:var(--fs-2xs, 0.7rem);margin-top:0.1rem';
            meta.textContent = [item.date, item.note].filter(Boolean).join(' - ');
            col.appendChild(meta);
          }
          row.appendChild(col);
          if (item.deletable && item.id) {
            var del = document.createElement('button');
            del.type = 'button';
            del.textContent = String.fromCharCode(215);
            del.title = 'Delete this memory (' + item.id + ')';
            del.className = 'ui-icon-btn danger';
            del.style.cssText = 'align-self:flex-start';
            del.onclick = function() {
              window.uiConfirm('Delete this ' + item.layer + ' memory?\n\n' + (item.text || item.title || item.id).slice(0, 200)).then(function(ok) {
                if (!ok) return;
                fetch(MEMBASE + 'memsearch?id=' + encodeURIComponent(item.id), {method: 'DELETE'})
                  .then(function(r) { if (!r.ok && r.status !== 204) throw new Error('HTTP ' + r.status); row.remove(); })
                  .catch(function(err) { window.uiAlert('Delete failed: ' + (err && err.message || err)); });
              });
            };
            row.appendChild(del);
          }
          searchResults.appendChild(row);
        });
      }
      var memSearchBusy = false;
      function runMemSearch() {
        var q = searchInput.value.trim();
        if (!q || memSearchBusy) return;
        memSearchBusy = true;
        searchResults.style.display = '';
        searchResults.innerHTML = '<div style="color:var(--text-mute);font-style:italic;font-size:var(--fs-sm, 0.82rem);padding:0.3rem 0">Searching...</div>';
        fetch(MEMBASE + 'memsearch?q=' + encodeURIComponent(q) + '&mode=' + searchMode)
          .then(function(r) { if (!r.ok) throw new Error('HTTP ' + r.status); return r.json(); })
          .then(renderMemSearch)
          .catch(function(err) {
            searchResults.innerHTML = '';
            var e = document.createElement('div');
            e.style.cssText = 'color:var(--danger,#ff7b72);font-size:var(--fs-sm, 0.82rem);padding:0.3rem 0';
            e.textContent = 'Search failed: ' + (err && err.message || err);
            searchResults.appendChild(e);
          })
          .then(function() { memSearchBusy = false; });
      }
      searchInput.addEventListener('keydown', function(ev) {
        if (ev.key === 'Enter') { ev.preventDefault(); runMemSearch(); }
      });

      // labels, when given, runs beside arr: a line under each row saying
      // where it came from ("Saved by the agent"), "" for none. A row deleted
      // takes its label with it, and a row added has none.
      function renderRowList(container, arr, addLabel, emptyText, labels) {
        container.innerHTML = '';
        arr.forEach(function(text, idx) {
          var row = document.createElement('div');
          row.style.cssText = 'display:flex;gap:0.4rem;align-items:flex-start';
          var inp = document.createElement('input');
          inp.type = 'text';
          inp.value = text;
          inp.style.cssText = 'flex:1;min-width:0;background:var(--bg-0);color:var(--text);border:1px solid var(--border);border-radius:var(--btn-radius, 6px);padding:0.3rem 0.5rem;font:inherit';
          inp.addEventListener('input', function(){ arr[idx] = inp.value; });
          var del = document.createElement('button');
          del.textContent = String.fromCharCode(215);
          del.type = 'button';
          del.className = 'ui-icon-btn danger';
          del.addEventListener('click', function(){
            arr.splice(idx, 1);
            if (labels) labels.splice(idx, 1);
            renderRowList(container, arr, addLabel, emptyText, labels);
          });
          var said = labels && labels[idx];
          if (said) {
            var col = document.createElement('div');
            col.style.cssText = 'flex:1;min-width:0;display:flex;flex-direction:column;gap:0.1rem';
            var by = document.createElement('div');
            by.className = 'ui-memory-note-by';
            by.style.cssText = 'font-size:var(--fs-xs, 0.76rem);color:var(--text-mute);padding-left:0.15rem';
            by.textContent = said;
            col.appendChild(inp); col.appendChild(by);
            row.appendChild(col);
          } else {
            row.appendChild(inp);
          }
          row.appendChild(del);
          container.appendChild(row);
        });
        if (arr.length === 0) {
          var emp = document.createElement('div');
          emp.textContent = emptyText;
          emp.style.cssText = 'color:var(--text-mute);font-size:var(--fs-xs, 0.78rem);font-style:italic;padding:0.2rem 0';
          container.appendChild(emp);
        }
        var add = document.createElement('button');
        add.type = 'button';
        add.className = 'ui-row-btn ui-btn-sm';
        add.style.cssText = 'align-self:flex-start;margin-top:0.2rem';
        add.textContent = addLabel;
        add.addEventListener('click', function() {
          arr.push('');
          if (labels) labels.push('');
          renderRowList(container, arr, addLabel, emptyText, labels);
          var inputs = container.querySelectorAll('input[type=text]');
          var last = inputs[inputs.length - 1];
          if (last) last.focus();
        });
        container.appendChild(add);
      }
      // --- Needs attention (the memory audit) ---
      // Placed FIRST and rendered on open rather than behind a button: nobody
      // clicks an audit, and the note that motivated this survived months of
      // not being looked for. Read-only by design: it points at the layer's
      // own editor below and the owner decides, because wrongly evicting
      // someone's memory is worse than a stale entry.
      var auditWrap = document.createElement('div');
      auditWrap.style.cssText = 'margin-bottom:1rem;padding:0.6rem 0.7rem;border:1px solid var(--danger,#ff7b72);border-radius:6px;background:var(--bg-1);display:none';
      var auditTitle = document.createElement('div');
      auditTitle.style.cssText = 'font-weight:600;color:var(--text);margin-bottom:0.3rem';
      auditWrap.appendChild(auditTitle);
      var auditIntro = document.createElement('p');
      auditIntro.style.cssText = 'margin:0 0 0.5rem;color:var(--text-mute);font-size:var(--fs-sm, 0.83rem)';
      auditIntro.textContent = 'Entries that name something no longer there, or that record work instead of state. Remove deletes the entry a finding is about, after you confirm; Ignore sets a finding aside until the text behind it changes.';
      auditWrap.appendChild(auditIntro);
      var auditList = document.createElement('div');
      auditList.style.cssText = 'display:flex;flex-direction:column;gap:0.45rem';
      auditWrap.appendChild(auditList);
      body.appendChild(auditWrap);

      // --- Moved by the memory lifecycle ---
      // The daily pass takes past events out of the saved notes (into reference
      // memory, where search still finds them) and closes open items nobody
      // picked back up. It edits someone's memory without being asked, so every
      // move is listed here with a way back. Silent when there are none.
      var movesWrap = document.createElement('div');
      movesWrap.style.cssText = 'margin-bottom:1rem;padding:0.6rem 0.7rem;border:1px solid var(--border);border-radius:6px;background:var(--bg-1);display:none';
      var movesTitle = document.createElement('div');
      movesTitle.style.cssText = 'font-weight:600;color:var(--text);margin-bottom:0.3rem';
      movesWrap.appendChild(movesTitle);
      var movesIntro = document.createElement('p');
      movesIntro.style.cssText = 'margin:0 0 0.5rem;color:var(--text-mute);font-size:var(--fs-sm, 0.83rem)';
      movesIntro.textContent = 'Past events moved to reference memory, where search still finds them, and open items closed after going unanswered. Undo puts one back in the saved notes.';
      movesWrap.appendChild(movesIntro);
      var movesList = document.createElement('div');
      movesList.style.cssText = 'display:flex;flex-direction:column;gap:0.45rem';
      movesWrap.appendChild(movesList);
      body.appendChild(movesWrap);
      function renderMoves(moves) {
        movesList.innerHTML = '';
        if (!moves || !moves.length) { movesWrap.style.display = 'none'; return; }
        movesWrap.style.display = '';
        movesTitle.textContent = 'Moved out of saved notes (' + moves.length + ')';
        moves.forEach(function(mv) {
          var row = document.createElement('div');
          row.style.cssText = 'display:flex;gap:0.5rem;align-items:flex-start;border-left:2px solid var(--border);padding-left:0.55rem';
          var meta = document.createElement('div');
          meta.style.cssText = 'flex:1;min-width:0';
          var what = document.createElement('div');
          what.style.cssText = 'font-size:var(--fs-xs, 0.78rem);font-weight:600;color:var(--text)';
          var when = mv.at ? new Date(mv.at).toLocaleDateString() : '';
          var kinds = {past_event: 'Past event, moved to reference memory', not_pursued: 'Open item, closed as not pursued', expired: 'Expired, no longer kept'};
          what.textContent = (kinds[mv.kind] || 'Moved') + (when ? ' - ' + when : '');
          meta.appendChild(what);
          var q = document.createElement('div');
          q.style.cssText = 'font-size:var(--fs-xs, 0.78rem);color:var(--text);opacity:0.85;white-space:pre-wrap;word-break:break-word;margin-top:0.15rem';
          q.textContent = '“' + (mv.note || '') + '”';
          meta.appendChild(q);
          row.appendChild(meta);
          var undo = document.createElement('button');
          undo.type = 'button';
          undo.className = 'ui-row-btn ui-btn-sm';
          undo.style.cssText = 'flex:0 0 auto';
          undo.textContent = 'Undo';
          undo.title = 'Put it back in the saved notes';
          undo.addEventListener('click', function() {
            undo.disabled = true;
            undo.textContent = 'Undoing...';
            fetch(MEMBASE + 'memaudit', {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify({undo: mv.id})})
              .then(function(r) { if (!r.ok) return r.text().then(function(t) { throw new Error(t || ('HTTP ' + r.status)); }); })
              .then(function() {
                moves = moves.filter(function(x) { return x.id !== mv.id; });
                renderMoves(moves);
              })
              .catch(function(e) {
                undo.disabled = false;
                undo.textContent = 'Undo';
                window.uiAlert('Could not undo: ' + e.message);
              });
          });
          row.appendChild(undo);
          movesList.appendChild(row);
        });
      }

      function loadAudit() {
        fetch(MEMBASE + 'memaudit').then(function(r){ return r.ok ? r.json() : null; }).then(function(d) {
          renderMoves((d && d.moves) || []);
          renderAudit((d && d.findings) || [], (d && d.ignored) || []);
        }).catch(function(){});
      }
      // actOnAudit runs Remove, Ignore or Restore on one finding. The server finds
      // the finding again by its id and acts on what IT found, so the page never
      // names what to delete.
      function actOnAudit(action, f, btn) {
        (async function() {
          if (action === 'remove' && !(await window.uiConfirm(f.remove + '\n\n“' + (f.quote || '') + '”'))) return;
          btn.disabled = true;
          fetch(MEMBASE + 'memaudit', {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify({action: action, id: f.id})})
            .then(function(r) { if (!r.ok) return r.text().then(function(t) { throw new Error(t || ('HTTP ' + r.status)); }); })
            .then(function() { loadAudit(); })
            .catch(function(e) { btn.disabled = false; window.uiAlert('Could not ' + action + ' it: ' + e.message); });
        })();
      }
      function auditButton(label, title, onClick) {
        var b = document.createElement('button');
        b.type = 'button';
        b.className = 'ui-row-btn ui-btn-sm';
        b.textContent = label;
        b.title = title;
        b.addEventListener('click', function() { onClick(b); });
        return b;
      }
      function renderAudit(found, ignored) {
        auditList.innerHTML = '';
        if (!found.length && !ignored.length) { auditWrap.style.display = 'none'; return; }   // silent when clean
        auditWrap.style.display = '';
        auditTitle.textContent = found.length ? 'Needs attention (' + found.length + ')' : 'Needs attention';
        found.forEach(function(f) {
          var row = document.createElement('div');
          row.style.cssText = 'border-left:2px solid var(--danger,#ff7b72);padding-left:0.55rem';
          var where = document.createElement('div');
          where.style.cssText = 'font-size:var(--fs-xs, 0.78rem);font-weight:600;color:var(--text)';
          where.textContent = f.layer;
          row.appendChild(where);
          var why = document.createElement('div');
          why.style.cssText = 'font-size:var(--fs-sm, 0.82rem);color:var(--text-mute);margin:0.1rem 0';
          why.textContent = f.detail;
          row.appendChild(why);
          if (f.quote) {
            var q = document.createElement('div');
            q.style.cssText = 'font-size:var(--fs-xs, 0.78rem);color:var(--text);opacity:0.85;white-space:pre-wrap;word-break:break-word;margin-top:0.15rem';
            q.textContent = '“' + f.quote + '”';
            row.appendChild(q);
          }
          if (f.id) {
            var acts = document.createElement('div');
            acts.style.cssText = 'display:flex;flex-wrap:wrap;gap:0.35rem;margin-top:0.35rem';
            if (f.remove) {
              acts.appendChild(auditButton('Remove', f.remove, function(b) { actOnAudit('remove', f, b); }));
            }
            acts.appendChild(auditButton('Ignore', 'Stop showing this until the text behind it changes', function(b) { actOnAudit('ignore', f, b); }));
            row.appendChild(acts);
          }
          auditList.appendChild(row);
        });
        // Ignored findings stay in view, quieter, each with its way back.
        if (ignored.length) {
          var ih = document.createElement('div');
          ih.style.cssText = 'font-size:var(--fs-xs, 0.76rem);color:var(--text-mute);margin-top:0.35rem';
          ih.textContent = 'Ignored (' + ignored.length + ')';
          auditList.appendChild(ih);
          ignored.forEach(function(f) {
            var row = document.createElement('div');
            row.style.cssText = 'display:flex;align-items:flex-start;gap:0.5rem;border-left:2px solid var(--border);padding-left:0.55rem;opacity:0.75';
            var txt = document.createElement('div');
            txt.style.cssText = 'flex:1;min-width:0;font-size:var(--fs-xs, 0.78rem);color:var(--text-mute);word-break:break-word';
            txt.textContent = f.layer + ': ' + (f.quote ? '“' + f.quote + '”' : f.detail);
            row.appendChild(txt);
            row.appendChild(auditButton('Restore', 'Show this finding again', function(b) { actOnAudit('restore', f, b); }));
            auditList.appendChild(row);
          });
        }
      }
      loadAudit();

      // --- Facts section (store_fact entries, framing-aware) ---
      var facts = [];
      var factsBy = [];
      var factsWrap = document.createElement('div');
      var factsTitle = document.createElement('div');
      factsTitle.style.cssText = 'font-weight:600;color:var(--text);margin-bottom:0.3rem';
      factsTitle.textContent = 'Saved facts';
      factsWrap.appendChild(factsTitle);
      var factsIntro = document.createElement('p');
      factsIntro.style.cssText = 'margin:0 0 0.5rem;color:var(--text-mute);font-size:var(--fs-sm, 0.85rem)';
      factsIntro.textContent = 'Short notes auto-injected into every system prompt. Remove anything wrong or stale.';
      factsWrap.appendChild(factsIntro);
      var factsList = document.createElement('div');
      factsList.style.cssText = 'display:flex;flex-direction:column;gap:0.35rem';
      factsWrap.appendChild(factsList);
      body.appendChild(factsWrap);
      // Loading, not "(no entries yet)": an empty list while the request is
      // still out reads as an agent that remembers nothing.
      factsList.appendChild(window.uiLoading('Loading notes'));
      fetch(MEMBASE + 'facts').then(function(r){ return r.ok ? r.json() : null; }).then(function(d) {
        if (!d) { renderRowList(factsList, facts, '+ Add', '(no entries yet)'); return; }
        facts = (d.notes || []).slice();
        factsBy = (d.by || []).slice();
        var fr = d.framing || {};
        if (fr.block_header) factsTitle.textContent = String(fr.block_header).replace(/^#+\s*/, '');
        if (fr.block_intro) factsIntro.textContent = fr.block_intro;
        renderRowList(factsList, facts, '+ Add', '(no entries yet)', factsBy);
      }).catch(function() { renderRowList(factsList, facts, '+ Add', '(no entries yet)'); });

      // --- Working notes section (the update_notes block) ---
      // The agent rewrites this itself, unprompted, and it renders nearest the
      // TOP of every prompt. It was also the only memory layer with no panel
      // here, so a wrong note steered every turn with nowhere to go and look
      // at it, which is how a stale parked tool call survived across sessions.
      var notesWrap = document.createElement('div');
      notesWrap.style.cssText = 'margin-top:1rem;padding-top:0.8rem;border-top:1px solid var(--border)';
      var notesHeader = document.createElement('div');
      notesHeader.style.cssText = 'display:flex;align-items:center;justify-content:space-between;margin-bottom:0.3rem';
      var notesTitle = document.createElement('div');
      notesTitle.style.cssText = 'font-weight:600;color:var(--text)';
      notesTitle.textContent = 'Working notes';
      notesHeader.appendChild(notesTitle);
      var notesMeta = document.createElement('div');
      notesMeta.style.cssText = 'color:var(--text-mute);font-size:var(--fs-xs, 0.75rem)';
      notesHeader.appendChild(notesMeta);
      notesWrap.appendChild(notesHeader);
      var notesIntro = document.createElement('p');
      notesIntro.style.cssText = 'margin:0 0 0.5rem;color:var(--text-mute);font-size:var(--fs-sm, 0.85rem)';
      notesIntro.textContent = 'The agent keeps its own running state here and rewrites it as work moves. Trim anything stale, especially a parked tool call ("pending task: some_tool with x=y"), which it cannot make from a note and will try to work around.';
      notesWrap.appendChild(notesIntro);
      var notesArea = document.createElement('textarea');
      notesArea.rows = 5;
      notesArea.spellcheck = false;
      notesArea.style.cssText = 'width:100%;box-sizing:border-box;font:inherit;font-size:var(--fs-sm, 0.82rem);line-height:1.4;padding:0.45rem;border:1px solid var(--border);border-radius:6px;background:var(--bg-1);color:var(--text);resize:vertical';
      notesWrap.appendChild(notesArea);
      var notesBar = document.createElement('div');
      notesBar.style.cssText = 'display:flex;align-items:center;gap:0.4rem;margin-top:0.4rem';
      var notesClear = document.createElement('button');
      notesClear.type = 'button';
      notesClear.className = 'ui-row-btn danger ui-btn-sm';
      notesClear.textContent = 'Clear';
      notesBar.appendChild(notesClear);
      var notesStatus = document.createElement('span');
      notesStatus.style.cssText = 'color:var(--text-mute);font-size:var(--fs-xs, 0.76rem)';
      notesBar.appendChild(notesStatus);
      notesWrap.appendChild(notesBar);
      // What each register costs. The agent names its own sections and one of
      // them eventually eats the block; the total alone says it is full and not
      // which part to trim. Server-measured (see notes.SectionSizes) and
      // refreshed on load and after each save, so this and the refusal the
      // agent gets quote the same number rather than two parsers' opinions.
      var notesSizes = document.createElement('div');
      notesSizes.style.cssText = 'margin-top:0.35rem;color:var(--text-mute);font-size:var(--fs-xs, 0.74rem)';
      notesWrap.appendChild(notesSizes);
      body.appendChild(notesWrap);

      var notesCap = 0;
      function notesCount() {
        // The cap is what update_notes enforces; showing the overage here
        // beats a 400 after the user has typed a paragraph.
        if (!notesCap) { notesMeta.textContent = ''; return; }
        var n = notesArea.value.length;
        notesMeta.textContent = n + ' / ' + notesCap;
        notesMeta.style.color = n > notesCap ? 'var(--danger,#ff7b72)' : 'var(--text-mute)';
      }
      notesArea.addEventListener('input', function() { notesCount(); notesStatus.textContent = ''; });
      function renderNotesSizes(sections) {
        // Only worth showing once there is a choice to make: naming the single
        // section of a one-section block tells the reader what they can already
        // see. Editing goes stale until the next save, which is honest: this
        // is a measurement of what is STORED.
        if (!sections || sections.length < 2) { notesSizes.textContent = ''; return; }
        notesSizes.textContent = 'Sections: ' + sections.slice(0, 4).map(function(x) {
          return x.name + ' (' + x.runes + ')';
        }).join(', ') + (sections.length > 4 ? ', ...' : '');
      }
      function refreshNotesSizes() {
        fetch(MEMBASE + 'notes').then(function(r){ return r.ok ? r.json() : null; }).then(function(d) {
          if (d) renderNotesSizes(d.sections);
        }).catch(function() {});
      }
      // The notes as stored, null while the section is off or not loaded:
      // the footer's Save writes them only when they were changed here, so
      // a configured seed shown unchanged is not saved as the agent's own.
      var notesSaved = null;
      function notesPut(text, okMsg) {
        notesStatus.style.color = 'var(--text-mute)';
        notesStatus.textContent = 'Saving...';
        fetch(MEMBASE + 'notes', {
          method: 'POST',
          headers: {'Content-Type': 'application/json'},
          body: JSON.stringify({text: text})
        }).then(function(r) {
          if (!r.ok) { return r.text().then(function(t) { throw new Error(t || ('HTTP ' + r.status)); }); }
          notesStatus.textContent = okMsg;
          notesSaved = text;
          notesCount();
          refreshNotesSizes();
        }).catch(function(e) {
          notesStatus.style.color = 'var(--danger,#ff7b72)';
          notesStatus.textContent = String(e.message || e);
        });
      }
      notesClear.addEventListener('click', function() {
        window.uiConfirm('Clear this agent\'s working notes? It will start the next turn with none.').then(function(ok) {
          if (!ok) return;
          notesArea.value = '';
          notesPut('', 'Cleared.');
        });
      });
      fetch(MEMBASE + 'notes').then(function(r){ return r.ok ? r.json() : null; }).then(function(d) {
        if (!d) { notesWrap.style.display = 'none'; return; }
        if (!d.enabled) {
          // Off: nothing here reaches the agent's prompt, so the section is
          // not shown at all. It is turned on in the agent editor, which is
          // where somebody looking for it goes; a disabled editor here only
          // added a section to scroll past on every agent that never uses it.
          notesWrap.style.display = 'none';
          return;
        }
        notesCap = d.cap || 0;
        notesArea.value = d.text || '';
        notesSaved = notesArea.value;
        notesCount();
        renderNotesSizes(d.sections);
        if (d.from_seed) {
          notesStatus.textContent = 'Showing the configured seed: the agent has not written notes yet.';
        } else if (d.updated_at && String(d.updated_at).indexOf('0001-01-01') !== 0) {
          notesStatus.textContent = 'Agent last rewrote this ' + new Date(d.updated_at).toLocaleString() + '.';
        }
      });

      // --- Reference Memory section (read-only list w/ delete + wipe) ---
      // Vector-grown derived chunks (memory_save findings, synthesis
      // auto-ingest). Read-only: editing embeddings doesn't make
      // sense; the affordance is "prune drift" not "rewrite."
      var inferredWrap = document.createElement('div');
      inferredWrap.style.cssText = 'margin-top:1rem;padding-top:0.8rem;border-top:1px solid var(--border)';
      var inferredHeader = document.createElement('div');
      inferredHeader.style.cssText = 'display:flex;align-items:center;justify-content:space-between;margin-bottom:0.3rem';
      var inferredTitle = document.createElement('div');
      inferredTitle.style.cssText = 'font-weight:600;color:var(--text)';
      inferredTitle.textContent = 'Reference Memory';
      inferredHeader.appendChild(inferredTitle);
      var wipeBtn = document.createElement('button');
      wipeBtn.type = 'button';
      wipeBtn.className = 'ui-row-btn danger ui-btn-sm';
      wipeBtn.textContent = 'Wipe all';
      wipeBtn.disabled = true;
      inferredHeader.appendChild(wipeBtn);
      inferredWrap.appendChild(inferredHeader);
      var inferredIntro = document.createElement('p');
      inferredIntro.style.cssText = 'margin:0 0 0.5rem;color:var(--text-mute);font-size:var(--fs-sm, 0.85rem)';
      inferredIntro.textContent = 'Vector-grown chunks from memory_save + synthesis auto-ingest. Searchable by similarity, not always in prompt. Delete individual entries that drifted, or wipe all if recall is biasing the agent toward stale patterns.';
      inferredWrap.appendChild(inferredIntro);
      var inferredList = document.createElement('div');
      inferredList.style.cssText = 'display:flex;flex-direction:column;gap:0.35rem';
      inferredWrap.appendChild(inferredList);
      body.appendChild(inferredWrap);

      // --- Graph Memory section (read-only list + per-entity / per-link delete) ---
      // The visitor's OWN entities + relationships the agent linked about them via
      // link_entities, recalled on demand with recall_about. Rides the Explicit
      // Memory gate (hidden when disable_explicit), same as in Agency. Read + delete.
      var graphWrap = document.createElement('div');
      graphWrap.style.cssText = 'margin-top:1rem;padding-top:0.8rem;border-top:1px solid var(--border)';
      var graphTitle = document.createElement('div');
      graphTitle.style.cssText = 'font-weight:600;color:var(--text);margin-bottom:0.3rem';
      graphTitle.textContent = 'Graph Memory';
      graphWrap.appendChild(graphTitle);
      var graphIntro = document.createElement('div');
      graphIntro.style.cssText = 'color:var(--text-mute);font-size:var(--fs-sm, 0.8rem);margin-bottom:0.5rem';
      graphIntro.textContent = 'Entities and relationships this agent has recorded about you. Delete an entity (with its links) or a single relationship to prune what it remembers.';
      graphWrap.appendChild(graphIntro);
      var graphList = document.createElement('div');
      graphWrap.appendChild(graphList);
      body.appendChild(graphWrap);

      function renderGraph(data) {
        graphList.innerHTML = '';
        var ents = (data && data.entities) || [];
        var counts = (data && data.counts) || {};
        if (counts.entities != null) {
          // Beside how big it is, how big it may grow.
          var caps = (data && data.caps) || {};
          var num = function(v) { return Number(v || 0).toLocaleString(); };
          var part = function(have, cap, one, many) {
            if (cap) return num(have) + ' of ' + num(cap) + ' ' + many;
            return num(have) + ' ' + (have === 1 ? one : many);
          };
          graphTitle.textContent = 'Graph Memory (' +
            part(counts.entities, caps.entities, 'entity', 'entities') + ', ' +
            part(counts.edges || 0, caps.edges, 'link', 'links') + ')';
        }
        if (!ents.length) {
          var empty = document.createElement('div');
          empty.style.cssText = 'color:var(--text-mute);font-style:italic;padding:0.4rem 0';
          empty.textContent = 'No graph entries yet. Relationships the agent records about you will appear here.';
          graphList.appendChild(empty);
          return;
        }
        ents.forEach(function(e) {
          var row = document.createElement('div');
          row.style.cssText = 'display:flex;align-items:flex-start;gap:0.5rem;padding:0.4rem 0;border-bottom:1px solid var(--border)';
          var col = document.createElement('div');
          col.style.cssText = 'flex:1;font-size:var(--fs-sm, 0.85rem);line-height:1.4';
          var head = document.createElement('div');
          var nm = document.createElement('span');
          nm.style.fontWeight = '600';
          nm.textContent = e.name;
          head.appendChild(nm);
          if (e.kind) {
            var kd = document.createElement('span');
            kd.style.cssText = 'color:var(--text-mute);font-size:var(--fs-xs, 0.74rem);margin-left:0.35rem';
            kd.textContent = '(' + e.kind + ')';
            head.appendChild(kd);
          }
          col.appendChild(head);
          if (e.aliases && e.aliases.length) {
            var al = document.createElement('div');
            al.style.cssText = 'color:var(--text-mute);font-size:var(--fs-2xs, 0.72rem)';
            al.textContent = 'aka ' + e.aliases.join(', ');
            col.appendChild(al);
          }
          if (e.attrs) {
            Object.keys(e.attrs).sort().forEach(function(k) {
              var at = document.createElement('div');
              at.style.cssText = 'color:var(--text-mute);font-size:var(--fs-xs, 0.74rem)';
              at.textContent = k + ': ' + e.attrs[k];
              col.appendChild(at);
            });
          }
          (e.edges || []).forEach(function(ed) {
            var er = document.createElement('div');
            er.style.cssText = 'display:flex;align-items:center;gap:0.35rem;margin-top:0.15rem';
            var lbl = document.createElement('span');
            lbl.style.fontSize = '0.8rem';
            lbl.textContent = String.fromCharCode(8594) + ' ' + ed.rel + ' ' + (ed.to_name || ed.to) + (ed.note ? ' (' + ed.note + ')' : '');
            er.appendChild(lbl);
            var edel = document.createElement('button');
            edel.type = 'button';
            edel.className = 'ui-icon-btn danger';
            edel.textContent = String.fromCharCode(215);
            edel.title = 'Remove this relationship';
            edel.onclick = function() {
              window.uiConfirm('Remove the relationship: ' + e.name + ' ' + ed.rel + ' ' + (ed.to_name || ed.to) + '?').then(function(ok) {
                if (!ok) return;
                var u = MEMBASE + 'graph/edge?from=' + encodeURIComponent(e.id) + '&rel=' + encodeURIComponent(ed.rel) + '&to=' + encodeURIComponent(ed.to);
                fetch(u, {method: 'DELETE'}).then(function(r){ if (!r.ok && r.status !== 204) throw new Error('HTTP ' + r.status); er.remove(); }).catch(function(err){ window.uiAlert('Delete failed: ' + (err && err.message || err)); });
              });
            };
            er.appendChild(edel);
            col.appendChild(er);
          });
          var del = document.createElement('button');
          del.type = 'button';
          del.className = 'ui-row-btn danger ui-btn-sm';
          del.textContent = String.fromCharCode(215);
          del.title = 'Delete this entity and all its relationships';
          del.onclick = function() {
            window.uiConfirm('Delete ' + e.name + ' and all its relationships?').then(function(ok) {
              if (!ok) return;
              fetch(MEMBASE + 'graph/entity/' + encodeURIComponent(e.id), {method: 'DELETE'}).then(function(r){ if (!r.ok && r.status !== 204) throw new Error('HTTP ' + r.status); row.remove(); }).catch(function(err){ window.uiAlert('Delete failed: ' + (err && err.message || err)); });
            });
          };
          row.appendChild(col);
          row.appendChild(del);
          graphList.appendChild(row);
        });
      }

      // The graph can take a while on a large one; say it is coming.
      graphList.appendChild(window.uiLoading('Loading the graph'));
      fetch(MEMBASE + 'graph').then(function(r){ return r.ok ? r.json() : null; }).then(function(d){ renderGraph(d); }).catch(function(){ renderGraph(null); });

      function renderInferred(items) {
        inferredList.innerHTML = '';
        wipeBtn.disabled = !items || !items.length;
        if (!items || !items.length) {
          var emp = document.createElement('div');
          emp.style.cssText = 'color:var(--text-mute);font-size:var(--fs-xs, 0.78rem);font-style:italic;padding:0.2rem 0';
          emp.textContent = 'No memory entries yet. memory_save findings will appear here once the agent decides something is worth remembering.';
          inferredList.appendChild(emp);
          return;
        }
        items.forEach(function(item) {
          var row = document.createElement('div');
          row.style.cssText = 'display:flex;gap:0.4rem;align-items:flex-start;padding:0.35rem 0;border-bottom:1px solid var(--border)';
          var col = document.createElement('div');
          col.style.cssText = 'flex:1;font-size:var(--fs-sm, 0.85rem);line-height:1.4';
          // Collapsed by default (match Agency): the topic line is the disclosure
          // trigger; the chunk text stays hidden until clicked, so the list reads
          // as a scannable set of topics even with many entries.
          var topic = document.createElement('div');
          topic.style.cssText = 'color:var(--text-mute);font-size:var(--fs-2xs, 0.7rem);text-transform:uppercase;letter-spacing:0.04em;cursor:pointer;user-select:none';
          var topicCaret = document.createElement('span');
          topicCaret.style.cssText = 'display:inline-block;margin-right:0.4rem;transition:transform 0.15s';
          topicCaret.textContent = String.fromCharCode(9656); // ▸
          topic.appendChild(topicCaret);
          topic.appendChild(document.createTextNode((item.topic || 'general') + (item.source_doc ? ' - ' + item.source_doc : '')));
          col.appendChild(topic);
          var content = document.createElement('div');
          content.style.cssText = 'white-space:pre-wrap;margin-top:0.15rem;display:none';
          content.textContent = item.content || '';
          col.appendChild(content);
          topic.addEventListener('click', function() {
            var open = content.style.display === 'none';
            content.style.display = open ? '' : 'none';
            topicCaret.style.transform = open ? 'rotate(90deg)' : '';
          });
          var del = document.createElement('button');
          del.type = 'button';
          del.textContent = String.fromCharCode(215);
          del.title = 'Delete this entry';
          del.className = 'ui-icon-btn danger';
          del.style.cssText = 'align-self:flex-start';
          del.addEventListener('click', function() {
            window.uiConfirm('Delete this Reference Memory entry?').then(function(ok) {
              if (!ok) return;
              fetch(MEMBASE + 'inferred/' + encodeURIComponent(item.id), {method: 'DELETE'})
                .then(function(r){ if (!r.ok && r.status !== 204) throw new Error('HTTP ' + r.status); row.remove(); })
                .catch(function(err){ window.uiAlert('Delete failed: ' + (err && err.message || err)); });
            });
          });
          row.appendChild(col); row.appendChild(del);
          inferredList.appendChild(row);
        });
      }

      wipeBtn.addEventListener('click', function() {
        window.uiConfirm('Wipe every Reference Memory entry for this agent. Uploaded files in Knowledge are NOT affected. Continue?').then(function(ok) {
          if (!ok) return;
          wipeBtn.disabled = true;
          fetch(MEMBASE + 'knowledge/auto-inferred', {method: 'DELETE'})
            .then(function(r){ return r.ok ? r.json() : null; })
            .then(function(d){
              renderInferred([]);
              if (d) inferredIntro.textContent = 'Wiped ' + (d.removed || 0) + ' entr' + (d.removed === 1 ? 'y' : 'ies') + '. ' + inferredIntro.textContent;
            })
            .catch(function(err){ window.uiAlert('Wipe failed: ' + (err && err.message || err)); wipeBtn.disabled = false; });
        });
      });

      inferredList.appendChild(window.uiLoading('Loading findings'));
      fetch(MEMBASE + 'inferred')
        .then(function(r){ return r.ok ? r.json() : null; })
        .then(function(d){ renderInferred(d ? d.items : []); })
        .catch(function(){ renderInferred([]); });

      // --- Gate sections based on agent's disable flags ---
      fetch(MEMBASE + 'agent').then(function(r){ return r.ok ? r.json() : null; }).then(function(a) {
        if (!a) return;
        if (a.disable_explicit) factsWrap.style.display = 'none';
        if (a.disable_explicit) graphWrap.style.display = 'none'; // graph rides the Explicit gate
        if (a.disable_inferred) inferredWrap.style.display = 'none';
        if (a.disable_explicit && a.disable_inferred) {
          disabledNotice.style.display = '';
        }
      }).catch(function(){});

      // --- Footer: Save beside the modal's Cancel. One Save for the
      // dialog: the facts, and the working notes when they were changed
      // here (Reference Memory is per-entry delete, saved as it goes). ---
      var save = document.createElement('button');
      save.textContent = 'Save';
      save.className = 'ui-row-btn primary';
      save.addEventListener('click', function() {
        var cleanFacts = facts.map(function(n){ return String(n||'').trim(); }).filter(Boolean);
        save.disabled = true;
        var notesFirst = Promise.resolve();
        if (notesSaved !== null && notesArea.value !== notesSaved) {
          notesFirst = fetch(MEMBASE + 'notes', {
            method: 'POST',
            headers: {'Content-Type': 'application/json'},
            body: JSON.stringify({text: notesArea.value})
          }).then(function(r) {
            if (!r.ok) return r.text().then(function(t) { throw new Error('working notes: ' + (t || ('HTTP ' + r.status))); });
            notesSaved = notesArea.value;
          });
        }
        notesFirst.then(function() {
          return fetch(MEMBASE + 'facts', {
            method: 'POST',
            headers: {'Content-Type': 'application/json'},
            body: JSON.stringify({notes: cleanFacts}),
          });
        }).then(function(r){
          if (!r.ok && r.status !== 204) return r.text().then(function(t){ throw new Error(t); });
          dlg.close(); dlg.remove();
        }).catch(function(err){ save.disabled = false; window.uiAlert('Save failed: ' + (err && err.message || err)); });
      });
      _m.addAction(save);
    });
  }
  register();
})();
</script>`
