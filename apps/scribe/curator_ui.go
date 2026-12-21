// The Curator digest modal — app-specific, injected via ui.Head.ClientAction so
// none of it leaks into core/ui.
//
// The design constraint is stated in curator_web.go: the curator writes without
// asking, so this panel is the review. That drives two choices a prettier panel
// would get wrong. Every outcome renders, including the discards and holds that
// changed nothing — a list of successful placements looks identical whether the
// curator is working well or throwing away everything hard. And superseded text
// renders inline, because "what did this replace" is the question a reader is
// actually asking and sending them to the revision history to answer it is how
// this stops being read.
package scribe

import "strings"

// guideCuratorCSS styles the digest list. Small enough to inline; uses the
// framework's theme tokens so it follows light/dark without its own palette.
const guideCuratorCSS = `
.gc-head { display:flex; align-items:baseline; gap:0.6rem; flex-wrap:wrap; margin-bottom:0.8rem; }
.gc-pending { color: var(--text-mute); font-size:var(--fs-sm, 0.85rem); }
.gc-auto { flex-basis:100%; color: var(--text-mute); font-size:var(--fs-sm, 0.85rem); }
.gc-run { border:1px solid var(--border); border-radius:8px; padding:0.7rem 0.8rem; margin-bottom:0.7rem; }
.gc-run-top { display:flex; align-items:baseline; gap:0.5rem; flex-wrap:wrap; }
.gc-age { color: var(--text-mute); font-size:var(--fs-sm, 0.8rem); }
.gc-summary { margin:0.5rem 0 0.6rem; font-size:var(--fs-md, 0.9rem); }
.gc-err { color: var(--danger, #d9534f); font-size:var(--fs-sm, 0.85rem); margin:0.3rem 0; }
.gc-warn { color: var(--danger, #d9534f); font-size:var(--fs-sm, 0.8rem); margin:0.3rem 0; }
.gc-entry { border-top:1px solid var(--border); padding:0.5rem 0; display:flex; gap:0.6rem; align-items:flex-start; }
.gc-entry:last-child { padding-bottom:0; }
.gc-body { flex:1 1 auto; min-width:0; }
.gc-topic { font-size:var(--fs-md, 0.9rem); }
.gc-meta { color: var(--text-mute); font-size:var(--fs-xs, 0.78rem); margin-top:0.15rem; }
.gc-note { font-size:var(--fs-sm, 0.83rem); margin-top:0.25rem; }
.gc-replaced { margin-top:0.4rem; }
.gc-replaced summary { cursor:pointer; color: var(--text-mute); font-size:var(--fs-sm, 0.8rem); }
.gc-replaced pre { white-space:pre-wrap; word-break:break-word; background:var(--bg-0);
  border:1px solid var(--border); border-radius:6px; padding:0.5rem; font-size:var(--fs-sm, 0.8rem); margin:0.35rem 0 0; }
.gc-pill { font-size:var(--fs-2xs, 0.7rem); text-transform:uppercase; letter-spacing:0.03em; padding:0.12rem 0.4rem;
  border-radius:4px; border:1px solid var(--border); white-space:nowrap; }
.gc-placed, .gc-created { border-color: var(--accent, #6366f1); }
.gc-superseded, .gc-contradiction { border-color: var(--danger, #d9534f); }
.gc-undone { opacity:0.55; }
.gc-blocked { color: var(--text-mute); font-size:var(--fs-xs, 0.75rem); white-space:nowrap; }
.gc-empty { color: var(--text-mute); font-size:var(--fs-md, 0.9rem); }
.gc-h { font-size:var(--fs-2xs, 0.7rem); text-transform:uppercase; letter-spacing:0.05em; color: var(--text-mute); font-weight:700; margin:0.9rem 0 0.4rem; }
.gc-content { font-size:var(--fs-sm, 0.83rem); margin-top:0.3rem; white-space:pre-wrap; word-break:break-word; color: var(--text); }
`

// guideCuratorAction is the 'guides_curator' client action behind the Curator
// toolbar button.
const guideCuratorJS = `function(ctx){
      if (!window.uiOpenSimpleModal) return;
      var gid = __FOR__;
      var q = gid ? '?guide=' + encodeURIComponent(gid) : '';
      window.uiOpenSimpleModal({title: gid ? 'Findings for this document' : 'Curator', width:'720px', mount: function(body, dlg){
        var host = el('div', {});
        // Curate now, in the footer beside Close while anything is waiting.
        var now = null;
        body.appendChild(host);

        function pill(kind){
          var label = kind;
          if (kind === 'contradiction') label = 'flagged';
          return el('span', {class:'gc-pill gc-' + kind}, [label]);
        }

        // Where a finding came from, said only when something is known: a
        // finding with no source read "from unattributed", like an error.
        function fromLine(o){
          o = String(o || '').replace(/^unattributed(, )?/, '');
          if (!o) return '';
          return /^reported by /.test(o) ? o : 'from ' + o;
        }

        function entryRow(runID, e){
          var row = el('div', {class:'gc-entry' + (e.undone ? ' gc-undone' : '')});
          row.appendChild(pill(e.kind));
          var b = el('div', {class:'gc-body'});
          b.appendChild(el('div', {class:'gc-topic'}, [e.topic || '(no topic given)']));
          var meta = [];
          if (e.guide_name) meta.push(e.guide_name + (e.section ? ' → ' + e.section : ''));
          if (fromLine(e.origin)) meta.push(fromLine(e.origin));
          if (meta.length) b.appendChild(el('div', {class:'gc-meta'}, [meta.join('  -  ')]));
          if (e.note) b.appendChild(el('div', {class:'gc-note'}, [e.note]));
          if (e.replaced) {
            var d = el('details', {class:'gc-replaced'});
            d.appendChild(el('summary', {}, ['What this replaced']));
            var pre = el('pre', {}); pre.textContent = e.replaced;
            d.appendChild(pre);
            b.appendChild(d);
          }
          row.appendChild(b);
          if (e.undone) {
            row.appendChild(el('span', {class:'gc-blocked'}, ['undone']));
          } else if (e.can_undo) {
            var btn = el('button', {class:'ui-row-btn'}, ['Undo']);
            btn.addEventListener('click', function(){
              btn.disabled = true;
              fetch('curator/undo', {method:'POST', headers:{'Content-Type':'application/json'},
                body: JSON.stringify({run_id: runID, finding_id: e.finding_id})})
                .then(function(r){
                  if (!r.ok) return r.text().then(function(t){ window.uiAlert(t); btn.disabled = false; });
                  load();
                  if (window.uiInvalidate) window.uiInvalidate('guides');
                });
            });
            row.appendChild(btn);
          } else if (e.undo_block && e.kind !== 'held') {
            // Why there is no Undo, under the entry: kept on one line at its
            // right, it squeezed the finding to a word a line on a phone. A
            // held finding changed nothing, which needs no saying.
            b.appendChild(el('div', {class:'gc-meta'}, ['No undo: ' + e.undo_block]));
          }
          return row;
        }

        function runCard(run){
          var card = el('div', {class:'gc-run'});
          var top = el('div', {class:'gc-run-top'});
          var parts = [];
          ['placed','superseded','created','contradiction','discarded','held'].forEach(function(k){
            if (run.counts && run.counts[k]) parts.push(run.counts[k] + ' ' + (k === 'contradiction' ? 'flagged' : k));
          });
          top.appendChild(el('strong', {}, [run.findings + ' findings']));
          if (parts.length) top.appendChild(el('span', {class:'gc-age'}, ['- ' + parts.join(', ')]));
          if (run.age) top.appendChild(el('span', {class:'gc-age'}, [run.age]));
          card.appendChild(top);
          if (run.error) card.appendChild(el('div', {class:'gc-err'},
            ['This run stopped early: ' + run.error + '. Anything listed below was still written.']));
          if (run.unaccounted) card.appendChild(el('div', {class:'gc-warn'},
            [run.unaccounted + ' finding(s) in this batch produced no decision: they were returned to the queue.']));
          if (run.summary) card.appendChild(el('div', {class:'gc-summary'}, [run.summary]));
          (run.entries || []).forEach(function(e){ card.appendChild(entryRow(run.id, e)); });
          return card;
        }

        function load(){
          host.innerHTML = '';
          host.appendChild(el('div', {class:'gc-empty'}, [window.uiLoading ? window.uiLoading() : 'Loading...']));
          fetch('curator/runs' + q).then(function(r){ return r.ok ? r.json() : null; }).then(function(d){
            host.innerHTML = '';
            if (now) { now.remove(); now = null; }
            if (!d) { host.appendChild(el('div', {class:'gc-empty'}, ['Could not load the digest.'])); return; }
            var head = el('div', {class:'gc-head'});
            head.appendChild(el('span', {class:'gc-pending'},
              [d.pending ? (d.pending + ' finding(s) waiting to be curated' + (gid ? ' for this document' : '')) : 'Nothing waiting']));
            // When it happens without the button: the window used to offer
            // only Curate now, which read as a queue waiting to be told.
            if (d.auto) {
              head.appendChild(el('div', {class:'gc-auto'}, [d.auto]));
              head.appendChild(el('div', {class:'gc-auto'}, [gid
                ? "To have this document's findings filed within a minute of arriving, turn on Curate findings as they arrive in its Settings."
                : "A document can have its findings filed within a minute of arriving: Curate findings as they arrive, in its Settings."]));
            }
            if (d.pending) {
              // Not the primary action: the curator runs on its own.
              now = el('button', {class:'ui-row-btn'}, ['Curate now']);
              now.addEventListener('click', function(){
                // A run is a model call over every waiting finding and can
                // take a minute: a moving frame and the seconds say it is
                // alive, the count says how much it has to get through.
                now.disabled = true;
                var frames = '⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏', fi = 0, t0 = Date.now();
                var label = 'Curating ' + d.pending + ' finding(s)';
                var tick = function(){
                  var secs = Math.round((Date.now() - t0) / 1000);
                  now.textContent = frames.charAt(fi++ % frames.length) + ' ' + label + (secs >= 3 ? ' - ' + secs + 's' : '');
                };
                tick();
                var spin = setInterval(tick, 120);
                fetch('curator/run', {method:'POST'}).then(function(r){
                  if (!r.ok) return r.text().then(function(t){ window.uiAlert(t); });
                  return r.json().then(function(d){
                    // Refused because a run is already going: say so rather
                    // than re-rendering as if this press had done it.
                    if (d && d.ran === false && d.reason) window.uiAlert(d.reason);
                  }).catch(function(){});
                }).catch(function(e){ window.uiAlert('Curate failed: ' + e.message); }).then(function(){
                  clearInterval(spin);
                  load();
                  if (window.uiInvalidate) window.uiInvalidate('guides');
                });
              });
              dlg.addAction(now);
            }
            host.appendChild(head);
            // What is waiting, itself, not only how many: a count above a
            // list of old runs reads as "nothing new here".
            if (d.pending) {
              var waiting = el('div', {class:'gc-run'});
              host.appendChild(waiting);
              fetch('curator/pending' + q).then(function(r){ return r.ok ? r.json() : []; }).then(function(list){
                waiting.appendChild(el('div', {class:'gc-run-top'}, [el('strong', {}, ['Waiting'])]));
                (list || []).forEach(function(f){
                  var row = el('div', {class:'gc-entry'});
                  row.appendChild(el('span', {class:'gc-pill'}, ['waiting']));
                  var b = el('div', {class:'gc-body'});
                  b.appendChild(el('div', {class:'gc-topic'}, [f.topic || '(no topic given)']));
                  var meta = [];
                  if (f['for']) meta.push('for ' + f['for']);
                  if (fromLine(f.origin)) meta.push(fromLine(f.origin));
                  if (f.confidence) meta.push(f.confidence);
                  if (f.age) meta.push(f.age);
                  if (meta.length) b.appendChild(el('div', {class:'gc-meta'}, [meta.join('  -  ')]));
                  var text = f.content || '';
                  if (text.length > 400) text = text.slice(0, 400) + '...';
                  if (text) b.appendChild(el('div', {class:'gc-content'}, [text]));
                  row.appendChild(b);
                  // One that belongs in no guide: the curator only holds it.
                  var drop = el('button', {class:'ui-row-btn'}, ['Discard']);
                  drop.addEventListener('click', function(){
                    window.uiConfirm('Discard this finding? It leaves the queue and goes in no document.').then(function(ok){
                    if (!ok) return;
                    drop.disabled = true;
                    fetch('curator/discard', {method:'POST', headers:{'Content-Type':'application/json'},
                      body: JSON.stringify({finding_id: f.id})})
                      .then(function(r){
                        if (!r.ok) return r.text().then(function(t){ window.uiAlert(t); drop.disabled = false; });
                        load();
                      });
                    });
                  });
                  row.appendChild(drop);
                  waiting.appendChild(row);
                });
              }).catch(function(){ waiting.appendChild(el('div', {class:'gc-empty'}, ['Could not list what is waiting.'])); });
            }
            if (!d.runs || !d.runs.length) {
              host.appendChild(el('div', {class:'gc-empty'},
                [gid ? 'No curator run has changed this document yet.' : 'No runs yet.']));
              return;
            }
            host.appendChild(el('div', {class:'gc-h'}, ['Past runs']));
            d.runs.forEach(function(run){ host.appendChild(runCard(run)); });
          });
        }
        load();
      }});
}`

// guideCuratorAction is the library's Curator: every finding waiting and
// every run. guideFindingsAction is the same dialog for the open document,
// from Revise: what is waiting for it and what the runs did to it. Curate
// now places everything waiting either way; the curator works the queue
// whole.
var (
	guideCuratorAction  = strings.Replace(guideCuratorJS, "__FOR__", "''", 1)
	guideFindingsAction = strings.Replace(guideCuratorJS, "__FOR__", "(ctx && ctx.recordId) || ''", 1)
)
