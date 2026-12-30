  // uiOpenHistoryList renders a history payload (FormPanel.HistoryURL's
  // contract): the entries, and one entry's "show" view in place when asked.
  // In place rather than as a second modal: a preview is a step INSIDE looking
  // at history, and stacking dialogs to read one costs two layers of Escape
  // handling to answer one question.
  function uiOpenHistoryList(d, historyURL, onRestored) {
    var entries = (d && d.entries) || [];
    window.uiOpenModal({
      title: (d && d.title) || 'History',
      subtitle: d && d.subtitle,
      mount: function(body, api) {
        function renderList() {
          body.textContent = '';
          if (!entries.length) {
            body.appendChild(el('div', {style: 'color:var(--text-mute);font-size:var(--fs-sm, 0.85rem)'},
              [(d && d.empty) || 'Nothing kept yet.']));
            return;
          }
          entries.forEach(function(e) {
            var card = el('div', {style: 'border:1px solid var(--border);border-radius:5px;padding:0.6rem 0.7rem;margin-bottom:0.5rem'});
            card.appendChild(el('div', {style: 'font-weight:600;font-size:var(--fs-md, 0.88rem)'}, [e.title || '']));
            if (e.detail) {
              card.appendChild(el('div', {style: 'color:var(--text-mute);font-size:var(--fs-sm, 0.8rem);margin-top:0.15rem'}, [e.detail]));
            }
            var acts = el('div', {style: 'display:flex;gap:0.4rem;margin-top:0.5rem;flex-wrap:wrap'});
            (e.actions || []).forEach(function(a) {
              var ab = el('button', {class: 'ui-row-btn' + (a.variant === 'danger' ? ' danger' : ''), type: 'button'}, [a.label || 'Go']);
              ab.addEventListener('click', function() { runHistoryAction(a, ab, api, renderList); });
              acts.appendChild(ab);
            });
            if (acts.childNodes.length) card.appendChild(acts);
            body.appendChild(card);
          });
        }
        function showView(view, back) {
          body.textContent = '';
          var head = el('div', {style: 'display:flex;align-items:center;gap:0.5rem;margin-bottom:0.5rem'});
          var backBtn = el('button', {class: 'ui-row-btn', type: 'button'}, ['‹ Back']);
          backBtn.addEventListener('click', back);
          head.appendChild(backBtn);
          if (view.title) {
            head.appendChild(el('div', {style: 'font-weight:600;font-size:var(--fs-md, 0.88rem)'}, [view.title]));
          }
          body.appendChild(head);
          body.appendChild(el('pre', {style: 'white-space:pre-wrap;word-break:break-word;font-size:var(--fs-sm, 0.8rem);line-height:1.5;margin:0;background:var(--bg-0);border:1px solid var(--border);border-radius:5px;padding:0.6rem;max-height:52vh;overflow:auto'},
            [view.text || '']));
        }
        // An entry's url is resolved against the HISTORY url rather than
        // the page. The page decides its own depth and reaches the api
        // through its own relative base; a server building absolute paths
        // would have to guess it, and guessing wrong lands the fetch on
        // some other page's endpoint.
        function historyActionURL(u) {
          try {
            return new URL(u, new URL(historyURL, window.location.href)).toString();
          } catch (e) {
            return u;
          }
        }
        function runHistoryAction(a, ab, api, back) {
          if (!a || !a.url) return;
          var url = historyActionURL(a.url);
          var orig = ab.textContent;
          if (a.kind === 'show') {
            ab.disabled = true;
            ab.textContent = ''; ab.appendChild(uiLoading('Loading', {immediate: true}));
            fetchJSON(url).then(function(view) {
              showView(view || {}, back);
            }).catch(function(err) {
              showToast('Could not open: ' + (err && err.message || err));
            }).then(function() { ab.disabled = false; ab.textContent = orig; });
            return;
          }
          (async function() {
            if (a.confirm && !(await window.uiConfirm(a.confirm))) return;
            ab.disabled = true;
            ab.textContent = 'Working...';
            fetch(url, {method: (a.method || 'post').toUpperCase()})
              .then(function(r) {
                if (!r.ok) return r.text().then(function(t) { throw new Error(t || ('HTTP ' + r.status)); });
                // Reload the form before closing: leaving the fields on the
                // version that was just replaced makes a restore that
                // worked look like one that did nothing.
                if (onRestored) onRestored();
                api.close();
                showToast(a.done || 'Done');
              })
              .catch(function(err) { showToast('Failed: ' + (err && err.message || err)); })
              .then(function() { ab.disabled = false; ab.textContent = orig; });
          })();
        }
        renderList();
      },
    });
  }
  // uiOpenHistory fetches a history payload from url and shows it, for a
  // surface that is not a FormPanel but keeps versions the same way: the
  // FormPanel History button and this read one contract. onRestored runs
  // after a restore, so the caller can reload what it shows.
  window.uiOpenHistory = function(url, opts) {
    opts = opts || {};
    return fetchJSON(url).then(function(d) {
      uiOpenHistoryList(d || {}, url, opts.onRestored);
    }).catch(function(err) {
      showToast('History unavailable: ' + (err && err.message || err));
    });
  };

  // --- tool-call arguments --------------------------------------------
  // A tool call shows a one-line summary with every value clipped, which
  // keeps a row of calls readable and hides the request that was actually
  // sent. These three render the SAME structured args three ways, for every
  // panel that lists tool calls: the clipped line, the full text for a hover,
  // and the full labelled block for the expanded view.

  // toolArgValue is one arg value as text: strings as-is, everything else as
  // indented JSON.
  function toolArgValue(v) {
    if (typeof v === 'string') return v;
    try { return JSON.stringify(v, null, 2); } catch (e) { return String(v); }
  }

  // toolArgsSummary is the clipped one-line form: key="value", values cut at
  // 60 characters, keys sorted. A string with no spaces (a URL, an id) stays
  // whole up to 200, as textutil.ArgClip keeps it. The server builds the same line for a live
  // call; this builds it for a call replayed from history.
  function toolArgsSummary(args) {
    if (!args || typeof args !== 'object') return String(args || '');
    return Object.keys(args).sort().map(function(k) {
      var v = args[k], s;
      if (typeof v === 'string') s = v;
      else if (Array.isArray(v)) s = JSON.stringify(v);
      else if (v && typeof v === 'object') s = '{...}';
      else s = String(v);
      s = s.replace(/\n/g, ' ');
      var max = (typeof v === 'string' && !/\s/.test(s)) ? 200 : 60;
      if (s.length > max) s = s.slice(0, max) + '...';
      return k + '=' + JSON.stringify(s);
    }).join(', ');
  }

  // toolArgsHover is the full args as plain text for a title tooltip, capped
  // so a whole script does not become a screen-sized tooltip; the expanded
  // view has all of it.
  function toolArgsHover(args) {
    if (!args || typeof args !== 'object') return '';
    var text = Object.keys(args).sort().map(function(k) {
      return k + ': ' + toolArgValue(args[k]);
    }).join('\n');
    return text.length > 2000 ? text.slice(0, 2000) + '\n... (expand for the rest)' : text;
  }

  // toolArgsBlock is the full args for the expanded view: one labelled row
  // per key, each value in its own scrollable block. cls prefixes the class
  // names so each panel styles it as its own. null when there are no args.
  function toolArgsBlock(args, cls) {
    if (!args || typeof args !== 'object') return null;
    var keys = Object.keys(args);
    if (!keys.length) return null;
    keys.sort();
    var box = el('div', {class: cls + '-argblock'});
    keys.forEach(function(k) {
      var row = el('div', {class: cls + '-argrow'});
      row.appendChild(el('span', {class: cls + '-argkey'}, [k]));
      var val = el('pre', {class: cls + '-argval'}, [toolArgValue(args[k])]);
      if (toolArgIsCode(k, args[k]) && !toolArgStartsScript(k, args) && window.uiCodeReviewHTML) {
        var view = el('div', {class: 'ui-code-view'});
        view.appendChild(val);
        view.insertAdjacentHTML('beforeend', window.uiCodeReviewHTML('', 'The "' + k + '" a tool was called with'));
        val = view;
      }
      row.appendChild(val);
      box.appendChild(row);
    });
    return box;
  }

  // toolArgIsCode says whether a call's argument reads as code worth a Code
  // Review button: named like code (a command, a script, a query, a body),
  // or several lines long. A short search query or an id is not.
  function toolArgIsCode(key, v) {
    if (typeof v !== 'string' || v.trim().length < 12) return false;
    if (/(^|_)(command|cmd|script|code|source|program|sql|body|template|patch|diff|python|bash|shell|expr|expression|filter|jq)(_|$)/i.test(key)) return true;
    return v.split('\n').length >= 3;
  }

  // toolArgStartsScript says a call's argument is a one-line command that
  // only starts a script the same call carries, so the call offers one
  // Code Review, of the script, as a tool's own page does.
  function toolArgStartsScript(key, args) {
    var v = args[key];
    if (typeof v !== 'string' || v.trim().indexOf('\n') >= 0) return false;
    if (!/(^|_)(command|cmd)(_|$)/i.test(key)) return false;
    return Object.keys(args).some(function(k) {
      return k !== key && /(^|_)(script|program|source|code)(_|$)/i.test(k) && toolArgIsCode(k, args[k]);
    });
  }

  // statsSeconds formats a duration in ms for a stats line: "18.7s" under a
  // minute, then the one format every page uses ("2m05s", uiFmtElapsed).
  function statsSeconds(ms) {
    var s = (Number(ms) || 0) / 1000;
    if (s < 60) return s.toFixed(1) + 's';
    return uiFmtElapsed(Math.round(s));
  }

  // thinkingLabel is the live line beside a reply's thinking dots:
  // "Thinking · 34s · ~1,200 tokens". Whole seconds, since it ticks; the
  // token count is approximate (counted off the streamed reasoning) and says
  // so with the "~".
  function thinkingLabel(ms, tokens) {
    var secs = Math.floor((Number(ms) || 0) / 1000);
    var out = 'Thinking';
    if (secs >= 1) out += ' · ' + uiFmtElapsed(secs);
    if (tokens > 0) out += ' · ~' + Number(tokens).toLocaleString() + ' tokens';
    return out;
  }

  // statsFooterNodes builds a reply's stats line ("41.2 tk/s - 18.7s - ...") as
  // nodes, each figure in a span whose hover title says what it measures. The
  // bare line was terse enough that tk/s was read as covering the whole turn.
  // One builder for every panel that shows these, so they cannot drift.
  // Fields absent from stats are left out; an empty array means no line.
  var STATS_FIELDS = [
    {key: 'tokens_per_sec', fmt: function(v) { return v.toFixed(1) + ' tk/s'; },
     title: 'Writing speed: tokens per second while the model was generating, from its first token to its last. Prompt processing is not included.'},
    {key: 'prompt_per_sec', fmt: function(v) { return Math.round(v).toLocaleString() + ' prefill'; },
     title: 'Prompt-processing speed in tokens per second, as the model server reported it.'},
    {key: 'elapsed_ms', fmt: statsSeconds,
     title: 'Time from sending to the end of the reply, tool calls and every round included.'},
    {key: 'think_ms', fmt: function(v) { return 'thought ' + statsSeconds(v); },
     title: 'Time the model spent thinking before and between its answers.'},
    {key: 'wait_ms', fmt: function(v) { return 'waited ' + statsSeconds(v) + ' for people'; },
     title: 'Time this run spent giving way to someone else using the model: neither the model\'s time nor gohort\'s.'},
    {key: 'input_tokens', fmt: function(v) { return v.toLocaleString() + ' in'; },
     title: 'Prompt size: everything the model was sent for this reply, cached or not.'},
    {key: 'output_tokens', fmt: function(v) { return v.toLocaleString() + ' out'; },
     title: 'Tokens the model wrote for this reply, thinking included.'},
    {key: 'reasoning_tokens', fmt: function(v) { return v.toLocaleString() + ' think'; },
     title: 'The share of those output tokens spent thinking.'},
    {key: 'est_cost', fmt: function(v) { return '$' + v.toFixed(4); },
     title: 'Estimated cost of this reply at the configured rates.'},
  ];
  // --- "card" blocks --------------------------------------------------------
  //
  // A card draws a pipeline stage's typed output as values rather than as the
  // text rendering of them, laid out by the stage's card map (PipelineStage.
  // Card): title, badges, body and accent each name fields; anything not
  // placed is listed below, labelled. It is data only, which is the point: an
  // app built by Builder can have a verdict card or an argument card without
  // shipping any script.

  // cardFieldText is a field value as one line of text.
  function cardFieldText(v) {
    if (v == null) return '';
    if (Array.isArray(v)) return v.map(cardFieldText).filter(Boolean).join(', ');
    if (typeof v === 'object') {
      return Object.keys(v).map(function(k) { return cardLabel(k) + ': ' + cardFieldText(v[k]); }).join('; ');
    }
    return String(v);
  }

  // cardLabel turns a field name into a label: snake_case to "Snake case".
  function cardLabel(name) {
    var s = String(name || '').replace(/_/g, ' ').trim();
    return s ? s.charAt(0).toUpperCase() + s.slice(1) : '';
  }

  // cardAccent maps a value to one of six edge colours, the same value always
  // the same colour, so two sides of an argument are told apart at a glance.
  // -1 for no value.
  function cardAccent(value) {
    var s = String(value == null ? '' : value).toLowerCase().trim();
    if (!s) return -1;
    var h = 0;
    for (var i = 0; i < s.length; i++) h = (h * 31 + s.charCodeAt(i)) >>> 0;
    return h % 6;
  }

  // cardMarkdown is a field value as markdown for the card's body: text as
  // is, a list as bullets.
  function cardMarkdown(v) {
    if (Array.isArray(v)) return v.map(function(x) { return '- ' + cardFieldText(x); }).join('\n');
    return cardFieldText(v);
  }

  // fillCard draws fields into box by layout and returns the accent index.
  function fillCard(box, layout, fields, markdown) {
    layout = layout || {};
    var placed = {};
    var one = function(key) {
      var n = String(layout[key] || '').trim();
      if (n) placed[n] = true;
      return n;
    };
    var titleF = one('title'), bodyF = one('body'), accentF = one('accent');
    var badgeFs = String(layout.badges || '').split(',').map(function(s) { return s.trim(); }).filter(Boolean);
    badgeFs.forEach(function(n) { placed[n] = true; });

    if (titleF && cardFieldText(fields[titleF])) {
      box.appendChild(el('div', {class: 'ui-pl-card-title'}, [cardFieldText(fields[titleF])]));
    }
    var badges = badgeFs.filter(function(n) { return cardFieldText(fields[n]); });
    if (badges.length) {
      var row = el('div', {class: 'ui-pl-card-badges'});
      badges.forEach(function(n) {
        row.appendChild(el('span', {class: 'ui-pl-card-badge'},
          [el('span', {class: 'ui-pl-card-badge-k'}, [cardLabel(n)]), cardFieldText(fields[n])]));
      });
      box.appendChild(row);
    }
    if (bodyF && cardFieldText(fields[bodyF])) {
      var body = el('div', {class: 'ui-pl-card-body'});
      if (markdown && typeof window.uiRenderMarkdown === 'function') window.uiRenderMarkdown(body, cardMarkdown(fields[bodyF]));
      else body.textContent = cardMarkdown(fields[bodyF]);
      box.appendChild(body);
    }
    var rest = Object.keys(fields).filter(function(n) { return !placed[n] && cardFieldText(fields[n]); });
    if (rest.length) {
      var dl = el('dl', {class: 'ui-pl-card-fields'});
      rest.forEach(function(n) {
        dl.appendChild(el('dt', {}, [cardLabel(n)]));
        var v = fields[n];
        if (Array.isArray(v) && v.length > 1) {
          var ul = el('ul', {});
          v.forEach(function(x) { ul.appendChild(el('li', {}, [cardFieldText(x)])); });
          dl.appendChild(el('dd', {}, [ul]));
        } else {
          dl.appendChild(el('dd', {}, [cardFieldText(v)]));
        }
      });
      box.appendChild(dl);
    }
    return accentF ? cardAccent(cardFieldText(fields[accentF])) : -1;
  }

  function statsFooterNodes(stats) {
    var out = [];
    if (!stats) return out;
    STATS_FIELDS.forEach(function(f) {
      var v = Number(stats[f.key]);
      if (!(v > 0)) return;
      if (out.length) out.push(' - ');
      out.push(el('span', {title: f.title}, [f.fmt(v)]));
    });
    return out;
  }

  // comboSeq gives each combo cell's <datalist> a unique id. Ids are
  // document-global, so two rows sharing one would put the first row's
  // suggestions on every later cell.
  var comboSeq = 0;

  components.panic_bar = function(cfg) {
    var status = el('span', {class: 'ui-panic-status'});
    var btn = el('button', {
      class: 'ui-panic-btn',
      onclick: async function() {
        if (cfg.confirm && !(await window.uiConfirm(cfg.confirm))) return;
        status.textContent = 'Engaging...';
        fetchJSON(cfg.on_click, {method: 'POST'}).then(function(d) {
          status.textContent = (d && d.message) ? d.message : 'Done.';
        }).catch(function(err) {
          status.textContent = 'Failed: ' + err.message;
        });
      }
    }, [cfg.label]);
    return el('div', {class: 'ui-panic-bar'}, [btn, status]);
  };

  components.toggle_group = function(cfg) {
    var wrap = el('div', {class: 'ui-toggle-group'});
    var current = {};
    function render() {
      wrap.innerHTML = '';
      cfg.toggles.forEach(function(t) {
        var input = el('input', {type: 'checkbox', class: 'ui-switch'});
        input.checked = !!current[t.field];
        input.addEventListener('change', function() {
          current[t.field] = input.checked;
          // Only the switch that moved. Sending the whole record loaded with
          // the page wrote its stale copy of every other field back, undoing
          // a form beside it that saved the same record since.
          var change = {};
          change[t.field] = input.checked;
          fetchJSON(cfg.source, {
            method: 'POST', headers: {'Content-Type': 'application/json'},
            body: JSON.stringify(change)
          }).catch(function(err){ showToast('Save failed: ' + err.message); input.checked = !input.checked; });
        });
        var labelText = el('span', {class: 'ui-toggle-label'}, [t.label,
          window.uiInfoIcon(t.detail),
          t.help ? el('span', {class: 'ui-toggle-help'}, [t.help]) : null]);
        var row = el('label', {class: 'ui-toggle-row'}, [labelText, input]);
        wrap.appendChild(row);
      });
    }
    fetchJSON(cfg.source).then(function(d) { current = d || {}; render(); })
      .catch(function(err){ wrap.textContent = 'Failed to load: ' + err.message; });
    return wrap;
  };

  // uiRowGrip builds the grip that moves row among its siblings of class
  // rowClass (the rows of one group: a row never leaves its parent). Drag it
  // with a mouse or a finger, through pointer events, so touch works where
  // HTML5 drag and drop does not; or focus it and use the arrow keys.
  //   hooks.can()      whether a move may start now
  //   hooks.moved(how) after a move: 'key' on each arrow press, 'drop' when a
  //                    drag that moved the row ends
  //   hooks.busy(on)   a drag began (true) or ended (false)
  // The row is moved in the page; saving the new order is the caller's.
  function uiRowGrip(row, rowClass, hooks) {
    var grip = el('button', {type: 'button', class: 'ui-row-grip',
      title: 'Drag to reorder, or focus and use the arrow keys',
      'aria-label': 'Reorder: drag, or press the up and down arrow keys'}, ['\u2807\u2807']);
    function isRow(n) { return !!n && n !== row && n.classList.contains(rowClass); }
    grip.addEventListener('keydown', function(ev) {
      if (ev.key !== 'ArrowUp' && ev.key !== 'ArrowDown') return;
      ev.preventDefault();
      if (!hooks.can()) return;
      var up = ev.key === 'ArrowUp';
      var sib = up ? row.previousElementSibling : row.nextElementSibling;
      while (sib && !isRow(sib)) sib = up ? sib.previousElementSibling : sib.nextElementSibling;
      if (!sib) return;
      row.parentNode.insertBefore(row, up ? sib : sib.nextSibling);
      grip.focus();
      hooks.moved('key');
    });
    grip.addEventListener('pointerdown', function(ev) {
      if (ev.button !== 0 || !hooks.can()) return;
      ev.preventDefault();
      var host = row.parentNode;
      var startY = ev.clientY, moved = false, pid = ev.pointerId;
      // Followed on the document, not captured on the grip: moving the row
      // takes the grip out of the page and back, which drops a capture, and
      // the drag then stopped after one place with its release never seen.
      row.classList.add('ui-row-dragging');
      hooks.busy(true);
      function onMove(e) {
        if (e.pointerId !== undefined && e.pointerId !== pid) return;
        if (!moved && Math.abs(e.clientY - startY) < 4) return;
        moved = true;
        // The row goes before the first other row whose middle is below the
        // pointer, else after the last: one rule whichever way it travels.
        var rows = Array.prototype.filter.call(host.children, isRow);
        var before = null;
        for (var i = 0; i < rows.length; i++) {
          var b = rows[i].getBoundingClientRect();
          if (e.clientY < b.top + b.height / 2) { before = rows[i]; break; }
        }
        if (before) {
          if (row.nextElementSibling !== before) host.insertBefore(row, before);
        } else if (rows.length) {
          var last = rows[rows.length - 1];
          if (last.nextSibling !== row) host.insertBefore(row, last.nextSibling);
        }
      }
      function onEnd(e) {
        if (e && e.pointerId !== undefined && e.pointerId !== pid) return;
        document.removeEventListener('pointermove', onMove);
        document.removeEventListener('pointerup', onEnd);
        document.removeEventListener('pointercancel', onEnd);
        row.classList.remove('ui-row-dragging');
        // Moved first: the caller reads the new order from the page, and
        // ending the drag may let a held reload repaint the old one.
        if (moved) hooks.moved('drop');
        hooks.busy(false);
      }
      document.addEventListener('pointermove', onMove);
      document.addEventListener('pointerup', onEnd);
      document.addEventListener('pointercancel', onEnd);
    });
    return grip;
  }

  components.table = function(cfg) {
    // A row's switches come first among its actions, in the order they were
    // given, then everything else in its order. A switch took the place of
    // the buttons it replaced, so it sat first in one table, after Edit in
    // the next and after Confirm and Discard in a third; and where a row's
    // buttons outgrew it, the last ones fold under More, which took the
    // switch with them on some rows and not others. First, it is in the same
    // place on every row and the last thing to fold.
    if (cfg.row_actions && cfg.row_actions.length) {
      var switchesFirst = cfg.row_actions.filter(function(a) { return a.type === 'toggle'; });
      cfg.row_actions = switchesFirst.concat(cfg.row_actions.filter(function(a) { return a.type !== 'toggle'; }));
    }
    var listEl = el('div', {class: 'ui-table-list'}, [uiLoading()]);
    // Table.Cards: the rows are cards (runtime.css .ui-table-cards), side by
    // side ("grid") or one full-width row each ("list"), or the steps of a
    // timeline ("timeline").
    var stepsOpen = {}; // timeline steps the reader opened, by row key
    // A modal action a column opens (Col.Opens) is reached from the value,
    // not drawn as a button as well.
    var openedByColumn = {};
    (cfg.columns || []).forEach(function(c) { if (c.opens) openedByColumn[c.opens] = true; });
    // What a column's value can open: a modal row action, or a client one
    // (an app's own dialog, window.uiRegisterClientAction). Either way the
    // value is the way in, and the action's own button is not drawn.
    function opensFromColumn(act) {
      if (!openedByColumn[act.label]) return false;
      var kind = act.type, client = String(act.method || '').toLowerCase() === 'client';
      return kind === 'modal' || (kind === 'button' && client);
    }
    if (cfg.cards) {
      listEl.classList.add('ui-table-cards');
      if (cfg.cards === 'list') listEl.classList.add('ui-cards-list');
      if (cfg.cards === 'timeline') {
        listEl.classList.add('ui-cards-timeline');
        // A step's text is cut at a few lines; a click on the step shows
        // the rest, and another puts it back. Not on a button or a link in
        // it, nor when the click ends a text selection.
        listEl.addEventListener('click', function(ev) {
          var step = ev.target.closest && ev.target.closest('.ui-table-row');
          if (!step || !listEl.contains(step)) return;
          if (ev.target.closest('a, button, input, select, textarea')) return;
          var sel = window.getSelection && window.getSelection();
          if (sel && String(sel).length) return;
          var open = step.classList.toggle('ui-step-open');
          var k = step.getAttribute('data-step');
          if (k !== null) { if (open) stepsOpen[k] = true; else delete stepsOpen[k]; }
        });
      }
    }
    var refreshIndicator = null;
    var records = [];
    var searchText = '';
    var openExpansions = {}; // rowKey -> {actionIndex: panel}
    // A reload asked for while an expansion was open, run when it closes:
    // what happened inside the expansion is often what changed the row.
    var reloadWhenClosed = false;
    // A row being dragged (Table.ReorderURL): a reload then would pull the
    // row out from under the pointer, so it waits for the drop. And while
    // the new order is being saved, a reload would fetch the old one.
    var dragging = false, savingOrder = false;

    // Refetch when an external action invalidates our source. See
    // window.uiInvalidate for the helper; uiSourceHit matches the same
    // endpoint whatever its query, so a write naming one record
    // (api/x?name=a) reaches the list of them (api/x?slug={slug}).
    window.addEventListener('ui-data-changed', function(ev) {
      if (window.uiSourceHit(ev.detail && ev.detail.sources, cfg.source)) reload(true);
    });

    function reload(quiet) {
      if (!quiet && refreshIndicator) refreshIndicator.textContent = '↻';
      // firstRecordList pulls the rows out of whatever the source
    // returned: an array, the conventional {conversations: [...]}, or a
    // shaped object whose first ARRAY value is the list.
    //
    // The array test on that last case is the load-bearing part. It
    // used to take the first key's value whatever it was, so a payload
    // that was not a list at all — a single record, an error body, or
    // the HTML of a 404 page when a relative source resolved against
    // the wrong base — became `records`, and the next line called
    // .filter on it. The table died with "records.filter is not a
    // function", which names the symptom and nothing else; the actual
    // fault was several layers away, in a URL.
    function firstRecordList(d) {
      if (Array.isArray(d)) return d;
      if (!d || typeof d !== 'object') return [];
      if (Array.isArray(d.conversations)) return d.conversations;
      var keys = Object.keys(d);
      for (var i = 0; i < keys.length; i++) {
        if (Array.isArray(d[keys[i]])) return d[keys[i]];
      }
      return [];
    }

    // Skip while any expansion is open (don't slam them shut), and catch up
      // when it closes.
      if (dragging || savingOrder || orderTimer || anyExpansionOpen()) {
        reloadWhenClosed = true;
        return;
      }
      reloadWhenClosed = false;
      fetchJSON(cfg.source).then(function(d) {
        if (cfg.records_field) {
          // Strict: when records_field is set, use it exactly. A
          // missing/null field means "empty list" — don't fall back
          // to a different key, which would silently render the
          // wrong section (an empty pending list falling through to
          // active because alphabetical key ordering picks it first).
          var v = d ? d[cfg.records_field] : null;
          records = Array.isArray(v) ? v : [];
        } else {
          records = firstRecordList(d);
        }
        if (cfg.sort_by) {
          records.sort(function(a, b) {
            var av = a[cfg.sort_by] || '', bv = b[cfg.sort_by] || '';
            return cfg.sort_desc ? String(bv).localeCompare(String(av)) : String(av).localeCompare(String(bv));
          });
        }
        renderRows();
      }).catch(function(err){ listEl.textContent = 'Failed: ' + err.message; })
        .then(function(){ if (refreshIndicator) setTimeout(function(){ refreshIndicator.textContent = ''; }, 600); });
    }

    function anyExpansionOpen() {
      return Object.keys(openExpansions).some(function(k){ return Object.keys(openExpansions[k]).length > 0; });
    }

    // Reordering (Table.ReorderURL). Each row gets a grip: drag it with a
    // mouse or a finger (pointer events, so touch works where HTML5 drag and
    // drop does not), or focus it and press the arrow keys. A row moves
    // only among the rows of its own group. The new order of EVERY row is
    // POSTed as {order: [row keys]}, once the drag ends or the keys pause.
    //
    // Off while the search box narrows the list, since moving one of the
    // rows left showing says nothing about the ones hidden between them; and
    // while an expansion is open, whose panel would be left behind.
    var orderTimer = null;
    function canReorder() {
      return !!cfg.reorder_url && !searchText && !anyExpansionOpen();
    }
    // orderShown is every row's key, in the order the page now shows them.
    function orderShown() {
      var keys = [];
      listEl.querySelectorAll('.ui-table-row[data-row-key]').forEach(function(r) {
        keys.push(r.getAttribute('data-row-key'));
      });
      return keys;
    }
    // rowMoved takes a move into records at once, so anything that repaints
    // from them before the save lands (the search box) shows the new order.
    function rowMoved(how) {
      var keys = orderShown(), at = {};
      keys.forEach(function(k, i) { at[k] = i; });
      records.sort(function(a, b) {
        var ai = at[String(a[cfg.row_key])], bi = at[String(b[cfg.row_key])];
        return (ai === undefined ? keys.length : ai) - (bi === undefined ? keys.length : bi);
      });
      if (how === 'drop') saveOrder(); else saveOrderSoon();
    }
    function saveOrder() {
      clearTimeout(orderTimer);
      orderTimer = null;
      // From records, which every move updates, not from the page: a search
      // typed since the last move leaves only some rows on it.
      var keys = records.map(function(r) { return String(r[cfg.row_key]); });
      savingOrder = true;
      fetchJSON(cfg.reorder_url, {
        method: 'POST', headers: {'Content-Type': 'application/json'},
        body: JSON.stringify({order: keys})
      }).then(function() {
        savingOrder = false;
        if (reloadWhenClosed) reload(true);
      }, function(err) {
        savingOrder = false;
        showToast('The new order was not saved: ' + err.message);
        reload(true); // put back what the server holds
      });
    }
    function saveOrderSoon() {
      clearTimeout(orderTimer);
      orderTimer = setTimeout(saveOrder, 600);
    }
    // matchesSearch tests a record against the filter text across the values a
    // reader can actually SEE — the declared columns plus the group heading.
    // Matching hidden fields would make rows appear for reasons nothing on
    // screen explains.
    function matchesSearch(rec) {
      if (!searchText) return true;
      var hay = [];
      (cfg.columns || []).forEach(function(col) {
        var v = lookup(rec, col.field);
        if (v !== undefined && v !== null && typeof v !== 'object') hay.push(String(v));
      });
      if (cfg.group_by) {
        var g = lookup(rec, cfg.group_by);
        if (g) hay.push(String(g));
      }
      return hay.join(' \u0000 ').toLowerCase().indexOf(searchText) >= 0;
    }

    // foldState is what a reader opened or closed, by group, kept across
    // re-renders while the page is open (group_fold).
    var foldState = {};
    function renderRows() {
      listEl.innerHTML = '';
      if (!records.length) {
        listEl.appendChild(el('div', {class: 'ui-table-empty'}, [cfg.empty_text || 'Nothing here yet.']));
        return;
      }
      var visible = records.filter(matchesSearch);
      if (!visible.length) {
        listEl.appendChild(el('div', {class: 'ui-table-empty'}, ['No matches for "' + searchText + '".']));
        return;
      }
      // Group headings, when the table declares group_by. Order follows the
      // RECORDS, not a client-side sort — the server already ordered them, and
      // re-sorting here would fight it and reshuffle headings between refreshes.
      // Each group is a BORDERED BAND, not just a heading followed by rows. A
      // heading says where a group starts and nothing says where it ends, so a
      // reader scanning a long list has to carry the last heading they passed
      // in their head — and on a list whose groups mean different things (what
      // a tool reaches, say) that is the one thing they must not have to guess.
      // Rows go into the band's body; ungrouped rows go straight on the list.
      var lastGroup = null;
      var host = listEl;
      // Which bands start open, when they fold: any band one of whose rows
      // asks for it (group_open_field). A reader's own toggle wins after.
      var groupWantsOpen = {};
      if (cfg.group_by && cfg.group_fold) {
        visible.forEach(function(rec) {
          var g = lookup(rec, cfg.group_by);
          g = (g === undefined || g === null) ? '' : String(g);
          if (cfg.group_open_field && lookup(rec, cfg.group_open_field)) groupWantsOpen[g] = true;
        });
      }
      visible.forEach(function(rec) {
        if (cfg.group_by) {
          var g = lookup(rec, cfg.group_by);
          g = (g === undefined || g === null) ? '' : String(g);
          if (g !== lastGroup) {
            lastGroup = g;
            // An empty group value renders ungrouped — no band — so a table
            // can carry a few "loose" rows above its first section.
            if (g === '') {
              host = listEl;
            } else {
              var band = el('div', {class: 'ui-table-band'});
              var heading = el('div', {class: 'ui-table-group'}, [g]);
              var summary = cfg.group_summary_field ? lookup(rec, cfg.group_summary_field) : '';
              if (summary) heading.appendChild(el('span', {class: 'ui-table-group-summary'}, [String(summary)]));
              band.appendChild(heading);
              host = el('div', {class: 'ui-table-band-body'});
              band.appendChild(host);
              if (cfg.group_fold) {
                var key = g;
                var open = searchText ? true : (key in foldState ? foldState[key] : !!groupWantsOpen[key]);
                heading.classList.add('ui-table-group-toggle');
                heading.setAttribute('role', 'button');
                heading.setAttribute('tabindex', '0');
                var setOpen = function(b, h, o) {
                  b.classList.toggle('is-folded', !o);
                  h.setAttribute('aria-expanded', o ? 'true' : 'false');
                };
                setOpen(band, heading, open);
                (function(b, h, k) {
                  var toggle = function() {
                    var o = b.classList.contains('is-folded');
                    foldState[k] = o;
                    setOpen(b, h, o);
                  };
                  h.addEventListener('click', toggle);
                  h.addEventListener('keydown', function(e) {
                    if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); toggle(); }
                  });
                })(band, heading, key);
              }
              // Group actions sit at the foot of the band, under its rows,
              // read against the group's first row (its OnlyIf and
              // placeholders). Appended now, after the body the rows go
              // into, so they stay last.
              if ((cfg.group_actions || []).length) {
                var gact = el('div', {class: 'ui-table-group-foot'});
                cfg.group_actions.forEach(function(act, ai) {
                  appendAction(gact, act, 'g' + ai, rec, rec[cfg.row_key], null);
                });
                if (gact.childNodes.length) band.appendChild(gact);
              }
              listEl.appendChild(band);
            }
          }
        }
        var rowKey = rec[cfg.row_key];
        var row = el('div', {class: 'ui-table-row'});
        // A timeline step the reader opened stays open across a refresh.
        if (cfg.cards === 'timeline' && rowKey !== undefined && rowKey !== null) {
          row.setAttribute('data-step', String(rowKey));
          if (stepsOpen[String(rowKey)]) row.classList.add('ui-step-open');
        }
        // A fixed row (Table.ReorderFixed) keeps its key, so the order sent
        // still names every row, but gets no grip it could not use.
        if (cfg.reorder_url && !searchText && rowKey !== undefined && rowKey !== null) {
          row.setAttribute('data-row-key', String(rowKey));
        }
        if (row.hasAttribute('data-row-key') && !(cfg.reorder_fixed && lookup(rec, cfg.reorder_fixed))) {
          row.classList.add('ui-table-row-movable');
          row.appendChild(uiRowGrip(row, 'ui-table-row', {
            can: canReorder,
            moved: rowMoved,
            busy: function(on) {
              dragging = on;
              if (!on && reloadWhenClosed) reload(true); // held back by savingOrder if a save is in flight
            },
          }));
        }

        // Leading actions go directly on the row (they stay pinned to
        // the left even when cells stack on narrow viewports).
        // On a card they sit in its top line instead, after the name and
        // badges (below, once the cells are built).
        if (!cfg.cards) {
          (cfg.row_actions || []).forEach(function(act, ai) {
            if (!act.leading) return;
            appendAction(row, act, ai, rec, rowKey, row);
          });
        }

        var cellsWrap = el('div', {class: 'ui-row-cells'});
        // A column marked line:2 renders on a SECOND line beneath the first.
        // A row that carries a name, a state, an origin, a description and two
        // controls does not fit one line, and ellipsizing the description to
        // fit is cutting the part that says what the thing IS.
        //
        // Only built when something asks for it, so every existing table keeps
        // the single-line layout it was written for.
        var secondLine = null;
        // On a card, a column with a Card role goes below the top line.
        function onCard(col) { return !!(cfg.cards && col.card); }
        function cellHost(col) {
          if (Number(col.line) !== 2 && !onCard(col)) return cellsWrap;
          if (!secondLine) {
            secondLine = el('div', {class: 'ui-row-cells ui-row-cells-2'});
          }
          return secondLine;
        }
        // The first plain column on the first line is the row's name: what it
        // IS. Marked so the layout keeps it readable when the row is crowded
        // (see .ui-table-cell-key), rather than ellipsizing it first.
        var keyed = false;
        cfg.columns.forEach(function(col) {
          var v = lookup(rec, col.field);
          if (col.type === 'badge') {
            cellHost(col).appendChild(renderBadgeCell(col, v));
            return;
          }
          if (col.type === 'dot') {
            cellHost(col).appendChild(renderDotCell(col, v));
            return;
          }
          if (col.type === 'time') {
            // How long the work has run, as a mark of its own (uiTimeMark),
            // ticking here while it runs.
            var tc = el('div', {class: 'ui-table-cell ui-table-time' + (col.mute ? ' mute' : '')});
            tc.appendChild(uiTimeMark(v, col.end ? lookup(rec, col.end) : null));
            cellHost(col).appendChild(tc);
            return;
          }
          if (col.type === 'image') {
            // A thumbnail cell: the field holds a URL, the cell shows the
            // picture. Generic on purpose — any table whose rows HAVE a visual
            // is easier to scan by looking than by reading a filename, and a
            // library of pictures listed as text is one nobody audits.
            //
            // Relative or absolute http(s) only, the same rule the link cell
            // applies: a cell that will load any string is a cell that will
            // fetch whatever a record happens to contain.
            var ic = el('div', {class: 'ui-table-cell ui-table-thumb'});
            if (col.flex) ic.style.flex = col.flex;
            if (v && /^(\/|https?:\/\/)/.test(String(v))) {
              ic.appendChild(el('img', {src: String(v), alt: col.label || 'image', loading: 'lazy'}));
            }
            cellHost(col).appendChild(ic);
            return;
          }
          if (col.type === 'pills') {
            // An ARRAY field rendered as inert chips — a member list you can
            // scan, not toggles (the scope-pill renderer owns interactive
            // pills). A non-array value falls through as a single chip; an
            // empty list renders an empty muted cell rather than noise.
            var pc = el('div', {class: 'ui-table-cell'});
            if (col.flex) pc.style.flex = col.flex;
            var vals = Array.isArray(v) ? v : (v == null || v === '' ? [] : [v]);
            vals.forEach(function(item) {
              var chip = el('span', {text: String(item)});
              chip.style.cssText = 'display:inline-block;margin:0.1rem 0.22rem 0.1rem 0;padding:0.1rem 0.5rem;' +
                'border:1px solid var(--border,#3a3a4a);border-radius:999px;font-size:var(--fs-xs, 0.74rem);color:var(--text-mute,#999);white-space:nowrap';
              pc.appendChild(chip);
            });
            cellHost(col).appendChild(pc);
            return;
          }
          var cell = el('div', {class: 'ui-table-cell' + (col.mute ? ' mute' : '')});
          if (col.flex) cell.style.flex = col.flex;
          // Its place on a card, and a field's label beside its value.
          if (onCard(col)) {
            cell.classList.add('ui-card-' + col.card);
            if (col.card === 'field' && col.label) cell.setAttribute('data-label', col.label);
          }
          if (!keyed && !col.mute && Number(col.line) !== 2 && !onCard(col)) {
            cell.classList.add('ui-table-cell-key');
            keyed = true;
          }
          // Full value on hover — cells ellipsize when crowded, so a long name
          // (create_apple_calendar_event) stays readable via the native tooltip.
          var cellText = fmt(v, col.format);
          if (cellText) cell.title = String(cellText);
          // Link column: render a safe anchor (text + href set separately so
          // nothing is HTML-injected) instead of embedding raw <a> markup, which
          // a cell would escape and show as literal text. Guard the scheme so a
          // javascript:/data: URL in the data can't become a clickable link.
          var opener = col.opens ? openedAction(col.opens) : null;
          if (opener && ((opener.only_if && !lookup(rec, opener.only_if)) || (opener.hide_if && lookup(rec, opener.hide_if)))) opener = null;
          if (opener) {
            var shown = cellText == null || cellText === '' ? (col.empty || 'None') : String(cellText);
            var ob = el('button', {type: 'button', class: 'ui-table-opens' + (shown !== String(cellText) ? ' empty' : ''),
              title: (col.label || opener.label) + ': change', onclick: function(ev) {
                ev.stopPropagation();
                if (opener.type === 'modal') { openRowModal(opener, rec); return; }
                var fn = window.UIClientActions && window.UIClientActions[opener.post_to];
                if (typeof fn === 'function') fn({record: rec, button: ob, reload: function(){ reload(true); }});
              }}, [shown]);
            cell.appendChild(ob);
            cellHost(col).appendChild(cell);
            return;
          }
          var href = col.link ? lookup(rec, col.link) : null;
          // "#section" too: a fragment can carry no scheme.
          if (href != null && /^(https?:\/\/|\/|#)/.test(String(href))) {
            var a = el('a', {href: String(href), class: 'ui-table-link'});
            // A link INTO this deployment navigates in place; only one that
            // leaves it opens a tab.
            //
            // It used to force _blank on both, which made every in-app cell
            // link a new tab: the tab paints white while it loads, the list
            // you came from is still open behind it, and the header's back
            // chevron has nothing to go back TO — history.length is 1, so it
            // falls through to the declared parent and lands you somewhere
            // you never were. "Back is broken" is the symptom; a second tab
            // nobody asked for is the cause.
            //
            // A bare anchor already does the rest better than window.open
            // could: cmd/ctrl-click opens a tab, middle-click opens it in the
            // background, and both keep working here. This is what RowLink
            // has always done for a whole row — the same component was
            // answering "where does a link go" two different ways depending
            // on whether you clicked the row or the cell.
            if (uiLeavesTheApp(String(href))) {
              a.target = '_blank';
              a.rel = 'noopener';
            }
            a.textContent = fmt(v, col.format);
            cell.appendChild(a);
          } else {
            cell.textContent = fmt(v, col.format);
          }
          cellHost(col).appendChild(cell);
        });
        if (cfg.cards) {
          var headActs = el('div', {class: 'ui-card-head-actions'});
          (cfg.row_actions || []).forEach(function(act, ai) {
            if (!act.leading) return;
            appendAction(headActs, act, ai, rec, rowKey, row);
          });
          if (headActs.childNodes.length) cellsWrap.appendChild(headActs);
        }
        // Controls on the second line (RowAction.Line = 2) open it, under
        // the name, ahead of its text: a row's own setting read with the row
        // rather than among the buttons at its end. Kept outside the line's
        // muted text, so a control is never dimmed. A card ignores it.
        var lineActs = null;
        if (!cfg.cards) {
          var la = el('div', {class: 'ui-row-line-actions'});
          (cfg.row_actions || []).forEach(function(act, ai) {
            if (act.leading || Number(act.line) !== 2) return;
            appendAction(la, act, ai, rec, rowKey, row);
          });
          if (la.childNodes.length) lineActs = la;
        }
        if (secondLine || lineActs) {
          // The two lines stack; the row's own flex then lays them out
          // beside any actions exactly as it did with one.
          var stacked = el('div', {class: 'ui-row-lines'});
          stacked.appendChild(cellsWrap);
          if (lineActs) {
            stacked.appendChild(el('div', {class: 'ui-row-line-2'},
              secondLine ? [lineActs, secondLine] : [lineActs]));
          } else stacked.appendChild(secondLine);
          row.appendChild(stacked);
        } else row.appendChild(cellsWrap);

        var actionsWrap = el('div', {class: 'ui-row-actions'});
        var actionGroups = {}, actionGroupOrder = [];
        // The row's buttons in order: its plain actions, then a menu per
        // group (RowAction.Group). Kept as a list so the row can be laid out
        // again with fewer of them showing (fitActions).
        var actionItems = [];
        (cfg.row_actions || []).forEach(function(act, ai) {
          if (act.leading) return;
          if (!cfg.cards && Number(act.line) === 2) return; // on the second line
          if (opensFromColumn(act)) return; // its column opens it
          if (act.group) {
            if (!actionGroups[act.group]) { actionGroups[act.group] = []; actionGroupOrder.push(act.group); }
            actionGroups[act.group].push({act: act, ai: ai});
            return;
          }
          actionItems.push({act: act, ai: ai});
        });
        actionGroupOrder.forEach(function(g) { actionItems.push({group: g, items: actionGroups[g]}); });
        // layActions draws the first k items as they are and the rest, a
        // group's actions among them, under one "More" menu. parent = where
        // to append the control (actionsWrap so all buttons live in one flex
        // group). rowEl = the actual table row, so expand handlers can insert
        // their panel as a true sibling of the row in the list rather than as
        // a child of actionsWrap (which would render the panel beside or
        // beneath the buttons inside the row).
        function layActions(k) {
          while (actionsWrap.firstChild) actionsWrap.removeChild(actionsWrap.firstChild);
          var rest = [];
          actionItems.forEach(function(it, i) {
            if (i < k) {
              if (it.group) appendActionMenu(actionsWrap, it.group, it.items, rec, rowKey, row);
              else appendAction(actionsWrap, it.act, it.ai, rec, rowKey, row);
            } else if (it.group) rest = rest.concat(it.items);
            else rest.push(it);
          });
          if (rest.length) appendActionMenu(actionsWrap, 'More', rest, rec, rowKey, row);
        }
        layActions(actionItems.length);
        // On a phone a row's buttons are one line (runtime.css). Where they
        // do not fit, the last ones fold into More rather than run past the
        // row's edge, so every button is a tap away and none is cut in half.
        // A wide screen folds them too, against the row's own width: drawn
        // whole, a row of eight buttons ran past the edge of its row, and
        // every row was given that width to line up with it.
        var folded = false; // some are under More now
        actionsWrap._uiFit = function(phone) {
          if (folded) { layActions(actionItems.length); folded = false; }
          if (phone) {
            for (var k = actionItems.length - 1; k >= 0 && actionsWrap.scrollWidth > actionsWrap.clientWidth + 1; k--) {
              layActions(k);
              folded = true;
            }
            return;
          }
          var room = rowRoom(row);
          if (!room) return;
          actionsWrap.style.flexWrap = 'nowrap';
          for (var j = actionItems.length - 1; j >= 0 && actionsWrap.scrollWidth > room + 1; j--) {
            layActions(j);
            folded = true;
          }
          actionsWrap.style.flexWrap = '';
        };
        if (actionsWrap.childNodes.length > 0) {
          row.appendChild(actionsWrap);
          // A row drawn where it cannot be measured (a section not open yet)
          // fits when it first takes a width, and again when the width
          // changes; alignRowActions fits every row after a render.
          if (window.ResizeObserver && window.matchMedia && window.matchMedia('(max-width: 800px)').matches) {
            var fitWidth = -1;
            new ResizeObserver(function() {
              var w = actionsWrap.clientWidth;
              if (!w || w === fitWidth) return;
              fitWidth = w;
              actionsWrap._uiFit(true);
            }).observe(actionsWrap);
          }
          // On a phone a row's buttons are one line that scrolls sideways
          // (runtime.css), so the one cut off at the edge, Delete most often,
          // fades as a tab bar's does and reads as "swipe" rather than as the
          // end of the row. Only where rows scroll: a wide screen wraps them,
          // and a long list need not watch every row for nothing.
          if (window.uiEdgeFade && window.matchMedia && window.matchMedia('(max-width: 800px)').matches) {
            window.uiEdgeFade(actionsWrap);
          }
        }

        // Row link: the named field carries this row's destination. Same
        // scheme guard as the link column, so a javascript:/data: value in
        // the data can't become navigable. An empty or rejected value just
        // leaves the row inert — that's how an endpoint marks a row the
        // viewer has nowhere to go from (or isn't allowed to reach).
        var rowHref = cfg.row_link ? lookup(rec, cfg.row_link) : null;
        if (rowHref != null && /^(https?:\/\/|\/)/.test(String(rowHref))) {
          (function(href) {
            row.classList.add('ui-table-row-link');
            function follow(ev, newTab) {
              // Never steal a click meant for a control in the row.
              if (ev.target.closest('button, a, input, select, textarea, label')) return;
              if (ev.defaultPrevented) return;
              if (newTab) window.open(window.uiSafeURL(href), '_blank', 'noopener');
              else window.location.href = window.uiSafeURL(href);
            }
            row.addEventListener('click', function(ev) {
              follow(ev, ev.metaKey || ev.ctrlKey || ev.shiftKey);
            });
            // Middle click arrives as auxclick, not click — without this the
            // open-in-background gesture people use on lists silently does
            // nothing on a row that otherwise behaves like a link.
            row.addEventListener('auxclick', function(ev) {
              if (ev.button !== 1) return;
              ev.preventDefault();
              follow(ev, true);
            });
            // Keyboard parity: the row is a link, so announce it as one and
            // let Enter follow it. Without this the destination is reachable
            // only by mouse.
            row.setAttribute('role', 'link');
            row.setAttribute('tabindex', '0');
            row.addEventListener('keydown', function(ev) {
              if (ev.key !== 'Enter') return;
              if (ev.target !== row) return; // a focused control handles its own keys
              window.location.href = window.uiSafeURL(href);
            });
          })(String(rowHref));
        }

        host.appendChild(row);
      });
      alignRowActions(listEl);
      capRows();
    }

    // Table.ScrollRows: the list is as tall as that many rows, with a part
    // of the next showing so it reads as more, and the rest scroll inside
    // it, so a long history does not push the sections below it out of
    // reach. Measured after layout, since rows differ in height; a table on
    // a section not shown yet is measured when it first gets a size.
    function capRows() {
      var n = cfg.scroll_rows | 0;
      if (n <= 0) return;
      listEl.style.maxHeight = '';
      listEl.style.overflowY = '';
      requestAnimationFrame(function() {
        var rows = listEl.querySelectorAll('.ui-table-row');
        if (rows.length <= n) return;
        var top = listEl.getBoundingClientRect().top;
        var next = rows[n].getBoundingClientRect();
        if (next.bottom <= top) {
          if (window.ResizeObserver && !listEl.__uiCapWatch) {
            listEl.__uiCapWatch = new ResizeObserver(function() {
              if (listEl.getBoundingClientRect().height > 0) {
                listEl.__uiCapWatch.disconnect();
                listEl.__uiCapWatch = null;
                capRows();
              }
            });
            listEl.__uiCapWatch.observe(listEl);
          }
          return;
        }
        listEl.style.maxHeight = Math.ceil(next.top - top + Math.min(next.height * 0.4, 28)) + 'px';
        listEl.style.overflowY = 'auto';
        listEl.style.overscrollBehavior = 'contain';
      });
    }

    // rowRoom is the width a row's contents may take: the row's own, less
    // its padding. 0 where the row is not laid out yet.
    function rowRoom(row) {
      if (!row || !row.clientWidth) return 0;
      var cs = window.getComputedStyle ? window.getComputedStyle(row) : null;
      var pad = cs ? (parseFloat(cs.paddingLeft) || 0) + (parseFloat(cs.paddingRight) || 0) : 0;
      return Math.max(0, row.clientWidth - pad);
    }

    // alignRowActions gives every row of a table the same room for its
    // buttons: the widest row's. Each row's cells used to get whatever its
    // OWN buttons left, so a row with one button laid its columns out wider
    // than a row with five, and no column lined up with the one above it
    // (My Apps: your own apps carry five buttons, a shared one carries Open).
    // Measured after layout, and again when the window is resized; a narrow
    // screen stacks rows anyway and is left alone.
    function alignRowActions(list) {
      var run = function() {
        var acts = list.querySelectorAll('.ui-table-row > .ui-row-actions');
        var max = 0;
        var phone = !!(window.matchMedia && window.matchMedia('(max-width: 800px)').matches);
        acts.forEach(function(a) { a.style.minWidth = ''; if (a._uiFit) a._uiFit(phone); });
        if (!window.matchMedia || !window.matchMedia('(min-width: 801px)').matches) return;
        // The shared width is never more than a row has: the widest row's
        // buttons fold to fit their row first, and the width that lines
        // them up is held to the narrowest row's room as well.
        var cap = 0;
        acts.forEach(function(a) {
          max = Math.max(max, a.getBoundingClientRect().width);
          var room = rowRoom(a.parentNode);
          if (room && (!cap || room < cap)) cap = room;
        });
        if (cap && max > cap) max = cap;
        if (max > 0) acts.forEach(function(a) { a.style.minWidth = Math.ceil(max) + 'px'; });
      };
      if (window.requestAnimationFrame) window.requestAnimationFrame(run); else run();
      if (!list._uiAlignWatch) {
        list._uiAlignWatch = true;
        var t = null;
        window.addEventListener('resize', function() {
          clearTimeout(t);
          t = setTimeout(run, 150);
        });
      }
    }

    // invalidateElsewhere tells the OTHER views of a row that an in-place
    // control (select, number) saved. Only act.invalidate, never this table's
    // own source: these controls already show the new value, and reloading
    // the table under them would re-render the row the operator is still
    // working in and drop their focus on the next field.
    function invalidateElsewhere(act) {
      if (act.invalidate && act.invalidate.length) window.uiInvalidate(act.invalidate);
    }

    // appendActionMenu puts a row's grouped actions (RowAction.Group) under one
    // "<group> ▾" button: a uiDropdown whose box holds the actions' own
    // buttons. It is built when it opens and removed when it closes, so the
    // rows rebuilt on every refresh leave nothing behind; choosing an action
    // closes it once the action's own handler has run.
    function appendActionMenu(parent, group, items, rec, rowKey, rowEl) {
      var shown = items.filter(function(it) {
        return !(it.act.only_if && !lookup(rec, it.act.only_if)) && !(it.act.hide_if && lookup(rec, it.act.hide_if));
      });
      if (!shown.length) return;
      var toggle = el('button', {type: 'button', class: 'ui-row-btn ui-row-menu-btn'}, [group + ' \u25be']);
      // The row's own click (open the record) is not this button's.
      toggle.addEventListener('click', function(ev) { ev.stopPropagation(); });
      window.uiDropdown(toggle, {align: 'right', label: group, className: 'ui-row-menu', fill: function(box) {
        shown.forEach(function(it) { appendAction(box, it.act, it.ai, rec, rowKey, rowEl); });
      }});
      parent.appendChild(toggle);
    }

    // openRowModal opens a "modal" row action's component for one record.
    function openRowModal(act, rec) {
      var renderCfg = JSON.parse(JSON.stringify(act.render));
      substituteRefs(renderCfg, rec);
      // Text, not a URL: filled as it is, where substitute would encode it.
      var title = act.title ? act.title.replace(/\{([A-Za-z0-9_.]+)\}/g, function(m, k) {
        var v = lookup(rec, k);
        return v == null ? '' : String(v);
      }) : '';
      openComponentDialog({title: title || act.label || 'Edit', width: act.width, component: renderCfg, ctx: rec});
    }
    function openedAction(label) {
      var found = null;
      (cfg.row_actions || []).forEach(function(a) { if (!found && a.label === label && opensFromColumn(a)) found = a; });
      return found;
    }
    function appendAction(parent, act, ai, rec, rowKey, rowEl) {
      if (opensFromColumn(act)) return;
      // Conditional rendering: skip when only_if field is falsy or
      // when hide_if field is truthy. Either gate alone is enough.
      if (act.only_if && !lookup(rec, act.only_if)) return;
      if (act.hide_if && lookup(rec, act.hide_if)) return;
      if (act.type === 'toggle') {
        var input = el('input', {type: 'checkbox', class: 'ui-switch'});
        // invert: the field says OFF (a "disabled" flag), so the switch shows
        // its opposite and the record stores the opposite of the switch.
        var stored = function(on) { return act.invert ? !on : on; };
        input.checked = stored(!!rec[act.field]);
        input.addEventListener('change', function() {
          var was = rec[act.field];
          // off_to: an endpoint that takes the change as two URLs (an
          // ?action=enable and an ?action=disable) rather than as the field
          // in a body. The switch posts to post_to when turned on and to
          // off_to when turned off, with no body.
          var req;
          if (act.off_to) {
            req = fetchJSON(substitute(input.checked ? act.post_to : act.off_to, rec), {method: act.method || 'POST'});
          } else {
            var body = {}; body[act.field] = stored(input.checked);
            req = fetchJSON(substitute(act.post_to, rec), {
              method: act.method || 'POST', headers: {'Content-Type': 'application/json'},
              body: JSON.stringify(body)
            });
          }
          // Show the new state AT ONCE. Every other cell bound to this field —
          // a status badge, a muted class, an only_if action — is rendered
          // from the record, so updating the record without re-rendering left
          // the switch in its new position beside a row still saying the old
          // thing, until something else happened to reload the table.
          rec[act.field] = stored(input.checked);
          renderRows();
          req.then(function(d){
            // The server can answer with what the field became, which is not
            // always what was asked: a switch that files a request for
            // someone else to approve stays off until they do. Its message
            // says so.
            if (d && typeof d[act.field] === 'boolean' && d[act.field] !== rec[act.field]) {
              rec[act.field] = d[act.field];
              renderRows();
            }
            if (d && typeof d.message === 'string' && d.message) showToast(d.message);
            // What the server derives from it (a state pill) comes in too.
            reload(true);
            // And the tables that show the same records, or that this
            // change reaches, as a row button's action refreshes them.
            if (window.uiInvalidate && cfg.source) window.uiInvalidate(cfg.source);
            if (window.uiInvalidate && act.invalidate && act.invalidate.length) window.uiInvalidate(act.invalidate);
          }).catch(function(err){
            // The server refused (it may have its own rules about what can be
            // switched), so the row must stop claiming otherwise.
            showToast('Save failed: ' + err.message);
            rec[act.field] = was;
            renderRows();
          });
        });
        // Optional label rendered to the LEFT of the switch so the
        // operator knows what the toggle controls. Used in tables
        // without column headers (e.g. Users → "Admin").
        if (act.label) {
          var pair = el('span', {class: 'ui-row-toggle-pair'}, [
            el('span', {class: 'ui-row-toggle-label'}, [act.label]),
            input,
          ]);
          parent.appendChild(pair);
        } else {
          parent.appendChild(input);
        }
      } else if (act.type === 'select') {
        var sel = el('select', {class: 'ui-row-select'});
        if (act.width) sel.style.width = act.width;
        var disabled = act.disable_if && rec[act.disable_if];
        var filtered = act.filter_options_if && rec[act.filter_options_if]
          ? (act.filter_options || '').split(',').map(function(s){ return s.trim(); }).filter(Boolean)
          : [];
        // act.default_field (when set) names a per-row field that
        // carries the out-of-the-box default for this row's select.
        // Append "*" to the matching option's label so a user who
        // has overridden the value can still see what the default
        // was without consulting the docs.
        var defaultValue = act.default_field ? String(rec[act.default_field] || '') : '';
        (act.options || []).forEach(function(o) {
          if (filtered.indexOf(o.value) >= 0) return;
          var label = o.label || o.value;
          if (defaultValue && String(o.value) === defaultValue) label = label + ' *';
          var opt = el('option', {value: o.value}, [label]);
          if (String(rec[act.field]) === String(o.value)) opt.selected = true;
          sel.appendChild(opt);
        });
        if (disabled) sel.disabled = true;
        sel.addEventListener('change', function() {
          var url = substitute(act.post_to, rec);
          var body = {}; body[act.field] = sel.value;
          // Routing endpoint also wants the row_key (e.g. {key: "...", value: "...", think_budget: N})
          // — when row_key is set on the table, include it so a single
          // POST endpoint can identify which stage to update. Other
          // fields the endpoint cares about ride along when present.
          if (cfg.row_key) body[cfg.row_key] = rec[cfg.row_key];
          fetchJSON(url, {
            method: act.method || 'POST', headers: {'Content-Type': 'application/json'},
            body: JSON.stringify(body)
          }).then(function(){ invalidateElsewhere(act); })
            .catch(function(err){ showToast('Save failed: ' + err.message); });
          rec[act.field] = sel.value;
        });
        // An optional caption to the left, as a toggle and a segmented
        // track get: a bare dropdown says its choices, never the question.
        if (act.label) {
          parent.appendChild(el('span', {class: 'ui-row-toggle-pair'}, [
            el('span', {class: 'ui-row-toggle-label'}, [act.label]),
            sel,
          ]));
        } else {
          parent.appendChild(sel);
        }
      } else if (act.type === 'segmented') {
        // Single-select pill track: each option is a segment, the one
        // matching rec[field] is highlighted. Picking a segment POSTs
        // {field: value} to post_to — same contract as 'select', just a
        // more visible control for a short mutually-exclusive ladder.
        var track = el('div', {class: 'ui-row-segmented'});
        // Optional caption to the LEFT, the same pairing a toggle gets and
        // for the same reason: in a table without a column header for it, a
        // bare control says what its options are but never what QUESTION it
        // answers. Two ladders on one row are indistinguishable without it.
        var segHost = track;
        if (act.label) {
          segHost = el('span', {class: 'ui-row-toggle-pair'}, [
            el('span', {class: 'ui-row-toggle-label'}, [act.label]),
            track,
          ]);
        }
        var segDisabled = act.disable_if && rec[act.disable_if];
        (act.options || []).forEach(function(o) {
          var active = String(rec[act.field]) === String(o.value);
          var seg = el('button', {class: 'ui-seg' + (active ? ' active' : '')},
            [o.label || o.value]);
          if (segDisabled) seg.disabled = true;
          seg.addEventListener('click', async function() {
            if (active) return; // already the selected level — no-op
            if (o.confirm && !(await window.uiConfirm(o.confirm))) return;
            var url = substitute(act.post_to, rec);
            var body = {}; body[act.field] = o.value;
            if (cfg.row_key) body[cfg.row_key] = rec[cfg.row_key];
            fetchJSON(url, {
              method: act.method || 'POST', headers: {'Content-Type': 'application/json'},
              body: JSON.stringify(body)
            }).then(function(){ reload(true); })
              .catch(function(err){ showToast('Save failed: ' + err.message); });
          });
          track.appendChild(seg);
        });
        parent.appendChild(segHost);
      } else if (act.type === 'number') {
        var ninput = el('input', {type: 'number', class: 'ui-row-number'});
        if (act.width) ninput.style.width = act.width;
        if (act.min) ninput.min = String(act.min);
        if (act.max) ninput.max = String(act.max);
        if (act.decimals) ninput.step = String(Math.pow(10, -act.decimals));
        var v = rec[act.field];
        ninput.value = (v == null || (v === 0 && !act.placeholder_field)) ? '' : String(v);
        if (act.label) ninput.placeholder = act.label;
        // A row's own fallback, greyed in the empty box; emptying the box
        // then posts null, going back to it, instead of 0.
        if (act.placeholder_field && rec[act.placeholder_field] != null && rec[act.placeholder_field] !== '') {
          ninput.placeholder = String(rec[act.placeholder_field]);
        }
        ninput.addEventListener('change', function() {
          var n = act.decimals ? parseFloat(ninput.value) : parseInt(ninput.value, 10);
          if (isNaN(n)) n = act.placeholder_field ? null : 0;
          var url = substitute(act.post_to, rec);
          var body = {}; body[act.field] = n;
          if (cfg.row_key) body[cfg.row_key] = rec[cfg.row_key];
          fetchJSON(url, {
            method: act.method || 'POST', headers: {'Content-Type': 'application/json'},
            body: JSON.stringify(body)
          }).then(function(){ invalidateElsewhere(act); })
            .catch(function(err){ showToast('Save failed: ' + err.message); });
          rec[act.field] = n;
        });
        parent.appendChild(ninput);
      } else if (act.type === 'button') {
        var classes = 'ui-row-btn';
        if (act.compact) classes += ' compact';
        if (act.variant) classes += ' ' + act.variant;
        var btn = el('button', {class: classes, onclick: async function() {
          // A row may carry its own prompt (confirm_field), for a question
          // whose honest answer differs from row to row.
          var ask = (act.confirm_field && rec[act.confirm_field]) || act.confirm;
          if (ask && !(await window.uiConfirm(ask))) return;
          // Method="client" — hand off to an app-registered browser handler
          // (window.uiRegisterClientAction), passing the row record + a reload
          // callback. Lets a row button run custom UI (e.g. a modal that shows a
          // server-returned link) instead of the fixed POST-then-reload flow.
          // post_to carries the handler NAME (no URL substitution).
          if ((act.method || '').toLowerCase() === 'client') {
            var fn = window.UIClientActions && window.UIClientActions[act.post_to];
            if (typeof fn === 'function') {
              fn({ record: rec, button: btn, reload: function(){ reload(true); } });
            }
            return;
          }
          var url = substitute(act.post_to, rec);
          // Method=GET means "pure navigation button" — skip the
          // fetch+JSON-parse dance and just navigate. Used by "Open",
          // "Edit", "New instance" — buttons whose target is a page,
          // not a JSON endpoint. RedirectURL takes precedence over
          // PostTo when both are set (lets PostTo be the nominal API
          // and RedirectURL the visual destination).
          if ((act.method || 'POST').toUpperCase() === 'GET') {
            var dest = url;
            if (act.redirect_url) dest = substitute(act.redirect_url, rec);
            var target = act.redirect_target || '_self';
            if (target === '_self') window.location.href = window.uiSafeURL(dest);
            else window.open(window.uiSafeURL(dest), target);
            return;
          }
          // Optimistic mode — hide the row immediately so the user
          // gets "thing is gone" feedback without waiting on the
          // round-trip. Restore the row on failure so the table
          // doesn't lose state when the server says no.
          var optimisticHidden = false;
          if (act.optimistic && rowEl) {
            rowEl.style.display = 'none';
            optimisticHidden = true;
          }
          // Alive while it runs: a row action can wait on real work (a test
          // that calls a service), and a dead button reads as a hung one.
          var busy = busyButton(btn, false);
          fetchJSON(url, {method: act.method || 'POST'})
            .then(function(resp) {
              busy.stop();
              // Close any open expansion on this row before the
              // refresh — reload() silently skips when ANY expansion
              // is open in the table (the guard exists to keep
              // poll-driven refreshes from yanking content the user
              // is reading), but for a user-initiated row mutation
              // the data MUST refresh. The user clicked an action
              // on this row; the expansion's stale content is no
              // longer worth preserving. Without this close, the
              // "View → Approve" workflow leaves the approved row
              // still visible in the source table until manual
              // page refresh.
              if (rowEl && openExpansions[rowKey]) {
                Object.keys(openExpansions[rowKey]).forEach(function(k){
                  var panel = openExpansions[rowKey][k];
                  if (panel && panel.parentNode) closeExpansion(panel);
                });
                delete openExpansions[rowKey];
              }
              // RedirectURL — substitute response-JSON fields into
              // the destination URL and navigate. {id}, {session},
              // etc. resolve from the response body so a "Run"
              // button can hop straight to a watch page using the
              // freshly-allocated session ID. Falls back to a row
              // reload when no redirect is configured.
              if (act.redirect_url) {
                var dest = substitute(act.redirect_url, resp || {});
                var target = act.redirect_target || '_blank';
                if (target === '_self') window.uiGoTo(dest);
                else window.open(window.uiSafeURL(dest), target);
                reload(true);
                return;
              }
              reload(true);
              // Broadcast to sibling tables sharing our source.
              // Example: "Persistent Tools (Pending)" and
              // "Persistent Tools (Active)" both source from
              // /api/persistent-tools — approving a tool moves it
              // from pending → active, and both views should
              // reflect the move. Without this broadcast the
              // active table stays stale until manual reload.
              if (window.uiInvalidate && cfg.source) {
                window.uiInvalidate(cfg.source);
              }
              // And what this action changed ELSEWHERE. A row button
              // could only ever refresh its own table, so an action
              // whose effect lands in another section — a catalog
              // install writing connectors, tools and credentials —
              // left every one of those sections stale.
              if (window.uiInvalidate && act.invalidate && act.invalidate.length) {
                window.uiInvalidate(act.invalidate);
              }
              // Surface a server-provided outcome message. A non-empty
              // `warnings` array escalates to a modal alert so an unmet
              // reference (e.g. a catalog install that leaves a tool
              // wired to a missing credential) can't be missed; a plain
              // message is a transient toast confirmation. Generic — any
              // POST row action that returns `message` benefits.
              if (resp && typeof resp.message === 'string' && resp.message) {
                if (resp.warnings && resp.warnings.length && window.uiAlert) window.uiAlert(resp.message);
                else showToast(resp.message);
              }
            })
            .catch(function(err){
              busy.stop();
              // Restore the optimistically-hidden row so the user
              // sees the state didn't actually change.
              if (optimisticHidden && rowEl) rowEl.style.display = '';
              showToast('Failed: ' + err.message);
            });
        }}, [act.label || '...']);
        parent.appendChild(btn);
      } else if (act.type === 'modal') {
        // Modal row action — same nested-component + {row_key} substitution
        // as 'expand', but the component opens in a dialog instead of inline
        // below the row. The mounted component receives the row record as ctx
        // plus a __closeModal hook, so a submit-mode FormPanel whose Source is
        // a per-record GET becomes a prefilled "edit this row" dialog that
        // dismisses itself on a successful save (its Invalidate list refreshes
        // the table behind it — no explicit reload needed here).
        var mclasses = 'ui-row-btn';
        if (act.compact) mclasses += ' compact';
        if (act.variant) mclasses += ' ' + act.variant;
        var mbtn = el('button', {class: mclasses, onclick: function() { openRowModal(act, rec); }}, [act.label || 'Edit']);
        parent.appendChild(mbtn);
      } else if (act.type === 'expand') {
        var btn2 = el('button', {class: 'ui-row-btn' + (act.compact ? ' compact' : ''), onclick: function() {
          // Pass the actual table row (rowEl), not parent — the expand
          // panel must insert as a sibling of the row in the list,
          // not as a child of the actions container.
          toggleExpand(rec, rowKey, ai, act, rowEl);
        }}, [act.label || 'More']);
        parent.appendChild(btn2);
      }
    }

    function toggleExpand(rec, rowKey, ai, act, row) {
      openExpansions[rowKey] = openExpansions[rowKey] || {};
      if (openExpansions[rowKey][ai]) {
        closeExpansion(openExpansions[rowKey][ai]);
        delete openExpansions[rowKey][ai];
        if (reloadWhenClosed) reload(true);
        return;
      }
      // Close any other open expansions on the same row OR other rows
      // (one-at-a-time keeps the page tidy).
      Object.keys(openExpansions).forEach(function(rk) {
        Object.keys(openExpansions[rk]).forEach(function(idx) {
          closeExpansion(openExpansions[rk][idx]);
        });
        openExpansions[rk] = {};
      });
      var panel = el('div', {class: 'ui-expand'});
      // Substitute {row_key}-style placeholders into the nested
      // component's URLs before mounting. Then pass rec as ctx so
      // components like JSONView / RecordView can render row data
      // without re-fetching what the table already loaded.
      var renderCfg = JSON.parse(JSON.stringify(act.render));
      substituteRefs(renderCfg, rec);
      mountComponent(renderCfg, panel, rec);
      if (cfg.cards) {
        // Inside its card, which takes the grid's full width while open: a
        // panel placed between cards landed in a grid cell of its own,
        // apart from the card it belongs to.
        row.appendChild(panel);
        row.classList.add('ui-card-open');
      } else {
        row.parentNode.insertBefore(panel, row.nextSibling);
      }
      openExpansions[rowKey][ai] = panel;
    }

    function closeExpansion(panel) {
      var host = panel.parentNode;
      panel.remove();
      if (host && host.classList) host.classList.remove('ui-card-open');
    }

    function substituteRefs(obj, rec) {
      if (!obj || typeof obj !== 'object') return;
      for (var k in obj) {
        if (typeof obj[k] === 'string' && obj[k].indexOf('{') >= 0) {
          // keepUnknown=true — leave placeholders the outer rec
          // can't fill (e.g. inner Table's {id}) intact so the
          // inner component's later per-row substitute can resolve
          // them. Without this, every nested {id} got eagerly wiped
          // to "" at expand time and downstream URLs ended up
          // truncated (e.g. /api/memory/<chat>/  with no id).
          obj[k] = substitute(obj[k], rec, true);
        } else if (typeof obj[k] === 'object') {
          substituteRefs(obj[k], rec);
        }
      }
    }

    // A table that has left the page stops asking. One opened in a dialog
    // otherwise went on polling its source after the dialog closed, every
    // few seconds, for as long as the page stayed open.
    var stopRefresh = uiAutoRefresh(cfg.auto_refresh_ms, function(){
      if (listEl.isConnected) listEl._uiShown = true;
      else if (listEl._uiShown) { stopRefresh(); return; }
      return reload(true);
    });
    if (cfg.pull_to_refresh) setupPTR(function(){ reload(false); });
    reload(true);

    // Surface refresh indicator into the parent section header (set
    // later by the section renderer, which finds .ui-section-h-r).
    setTimeout(function(){
      var section = listEl.closest('.ui-section');
      if (section) {
        var h = section.querySelector('.ui-section-h-r');
        if (h) refreshIndicator = h;
      }
    }, 0);
    if (!cfg.search) return listEl;
    var box = el('input', {
      type: 'search', class: 'ui-table-search',
      placeholder: cfg.search_placeholder || 'Filter...',
      'aria-label': cfg.search_placeholder || 'Filter list',
    });
    box.addEventListener('input', function() {
      searchText = box.value.trim().toLowerCase();
      renderRows();
    });
    // Rows that are links: Enter opens the first one the text matches, so
    // a few letters and Enter is the way to one, as a resume picker is.
    box.addEventListener('keydown', function(ev) {
      if (ev.key !== 'Enter' || !cfg.row_link) return;
      var hits = records.filter(matchesSearch).map(function(rec) { return lookup(rec, cfg.row_link); })
        .filter(function(h) { return h != null && /^(https?:\/\/|\/)/.test(String(h)); });
      if (!hits.length) return;
      ev.preventDefault();
      window.location.href = window.uiSafeURL(hits[0]);
    });
    // A list that is a picker takes typing as it loads. Not on a touch
    // screen, where focusing raises the keyboard over the list.
    if (cfg.search_focus && window.matchMedia && window.matchMedia('(pointer: fine)').matches) {
      setTimeout(function() { if (box.isConnected) box.focus(); }, 0);
    }
    return el('div', {class: 'ui-table-wrap'}, [box, listEl]);
  };

  components.history_panel = function(cfg) {
    var panel = el('div', {class: 'ui-history'}, [uiLoading()]);
    var roleField = cfg.role_field || 'role';
    var textField = cfg.text_field || 'text';
    var whoField = cfg.who_field || 'display_name';
    var timeField = cfg.time_field || 'timestamp';
    var aiTag = cfg.assistant_tag || 'assistant';
    fetchJSON(cfg.source).then(function(msgs) {
      panel.innerHTML = '';
      panel.appendChild(el('div', {class: 'ui-history-h'}, [cfg.header || 'Recent messages']));
      if (!msgs || !msgs.length) {
        panel.appendChild(el('div', {class: 'ui-history-empty'}, [cfg.empty_text || 'No messages yet.']));
        return;
      }
      var slice = cfg.max_messages > 0 ? msgs.slice(-cfg.max_messages) : msgs;
      slice.forEach(function(m) {
        var isAI = m[roleField] === aiTag;
        var label = isAI ? 'AI' : (m[whoField] || m.handle || 'them');
        var ts = m[timeField] ? ' - ' + relTime(m[timeField]) : '';
        panel.appendChild(el('div', {class: 'ui-history-msg' + (isAI ? ' ai' : '')}, [
          el('div', {class: 'ui-history-who'}, [label + ts]),
          el('div', {class: 'ui-history-body'}, [m[textField] || '(no text)']),
        ]));
      });
    }).catch(function(err){ panel.textContent = 'Failed: ' + err.message; });
    return panel;
  };

  components.member_editor = function(cfg) {
    var field    = cfg.field         || 'members';
    var handleF  = cfg.handle_field  || 'handle';
    var nameF    = cfg.name_field    || 'name';
    var aliasF   = cfg.aliases_field || 'aliases';
    var ahField  = cfg.alias_handles_field || '';
    var method   = cfg.method        || 'POST';

    var wrap = el('div', {class: 'ui-mem'});
    var rowsHost = el('div', {class: 'ui-mem'});
    var addBtn = el('button', {class: 'ui-mem-add'}, ['+ Add member']);
    var aliasHandlesRow = null;
    var aliasHandlesInput = null;
    if (ahField) {
      aliasHandlesRow = el('div', {class: 'ui-mem-aliasrow'});
      aliasHandlesRow.appendChild(el('label', {}, ['Conversation alias handles (comma-separated phone/emails that map to this same chat):']));
      aliasHandlesInput = el('input', {type: 'text', placeholder: '+15551234567, alice@example.com'});
      aliasHandlesRow.appendChild(aliasHandlesInput);
    }

    wrap.appendChild(rowsHost);
    wrap.appendChild(addBtn);
    if (aliasHandlesRow) wrap.appendChild(aliasHandlesRow);

    // Local working copy of the members array. Saved (PATCHed) back to
    // the server on every blur — debouncing felt fragile here because
    // a row removal also has to round-trip immediately.
    var members = [];

    function save() {
      var body = {};
      body[field] = members;
      if (aliasHandlesInput) {
        body[ahField] = (aliasHandlesInput.value || '')
          .split(',')
          .map(function(s){ return s.trim(); })
          .filter(function(s){ return s; });
      }
      fetch(cfg.post_to, {
        method: method,
        headers: {'Content-Type': 'application/json'},
        body: JSON.stringify(body),
      }).catch(function(err){ showToast('Save failed: ' + err.message); });
    }
    function render() {
      rowsHost.innerHTML = '';
      if (!members.length) {
        rowsHost.appendChild(el('div', {class: 'ui-mem-empty'}, [cfg.empty_text || 'No members yet. Add one below.']));
        return;
      }
      members.forEach(function(m, idx) {
        var row = el('div', {class: 'ui-mem-row'});
        var hInput = el('input', {type: 'text', placeholder: '+15551234567 or alice@example.com', value: m[handleF] || ''});
        var nInput = el('input', {type: 'text', placeholder: 'Display name', value: m[nameF] || ''});
        var aInput = el('input', {class: 'ui-mem-aliases', type: 'text',
          placeholder: 'aliases (comma-sep)',
          value: (m[aliasF] || []).join(', ')});
        var del = el('button', {class: 'ui-mem-del', title: 'Remove'}, ['×']);
        hInput.addEventListener('blur', function() {
          members[idx][handleF] = hInput.value.trim();
          save();
        });
        nInput.addEventListener('blur', function() {
          members[idx][nameF] = nInput.value.trim();
          save();
        });
        aInput.addEventListener('blur', function() {
          members[idx][aliasF] = aInput.value
            .split(',').map(function(s){ return s.trim(); })
            .filter(function(s){ return s; });
          save();
        });
        del.addEventListener('click', function() {
          members.splice(idx, 1);
          render();
          save();
        });
        row.appendChild(hInput);
        row.appendChild(nInput);
        row.appendChild(aInput);
        row.appendChild(del);
        rowsHost.appendChild(row);
      });
    }
    function load() {
      fetchJSON(cfg.source).then(function(rec) {
        members = (rec && rec[field]) ? rec[field].slice() : [];
        // Normalize: ensure each member has a handle/name/aliases shape.
        members = members.map(function(m) {
          var x = {};
          x[handleF] = m[handleF] || '';
          x[nameF]   = m[nameF]   || '';
          x[aliasF]  = Array.isArray(m[aliasF]) ? m[aliasF].slice() : [];
          return x;
        });
        if (aliasHandlesInput) {
          var ah = (rec && rec[ahField]) || [];
          aliasHandlesInput.value = Array.isArray(ah) ? ah.join(', ') : '';
          aliasHandlesInput.addEventListener('blur', save);
        }
        render();
      }).catch(function(err) {
        rowsHost.innerHTML = '';
        rowsHost.appendChild(el('div', {class: 'ui-mem-empty'}, ['Failed to load: ' + err.message]));
      });
    }
    addBtn.addEventListener('click', function() {
      var x = {};
      x[handleF] = ''; x[nameF] = ''; x[aliasF] = [];
      members.push(x);
      render();
    });

    load();
    return wrap;
  };

  components.key_manager = function(cfg) {
    var nameF    = cfg.name_field      || 'name';
    var idF      = cfg.id_field        || 'id';
    var secretF  = cfg.secret_field    || 'key';
    var createdF = cfg.created_field   || 'created';
    var lastSeenF = cfg.last_seen_field || 'last_seen';
    var newLbl   = cfg.new_label       || '+ New API key';

    var wrap     = el('div', {class: 'ui-keys'});
    var actions  = el('div', {class: 'ui-keys-actions'});
    var newBtn   = el('button', {class: 'ui-keys-new'}, [newLbl]);
    actions.appendChild(newBtn);

    var formWrap     = el('div', {class: 'ui-keys-form', style: 'display:none'});
    var formInput    = el('input', {type: 'text', placeholder: 'Friendly name, e.g. MacBook bridge'});
    var formCreate   = el('button', {}, ['Create']);
    var formCancel   = el('button', {class: 'secondary'}, ['Cancel']);
    formWrap.appendChild(formInput);
    formWrap.appendChild(formCreate);
    formWrap.appendChild(formCancel);

    var revealed = el('div', {class: 'ui-keys-revealed', style: 'display:none'});

    var listEl = el('div', {class: 'ui-keys-list'}, [uiLoading()]);

    wrap.appendChild(actions);
    wrap.appendChild(formWrap);
    wrap.appendChild(revealed);
    wrap.appendChild(listEl);

    function showForm() {
      newBtn.style.display = 'none';
      revealed.style.display = 'none';
      formWrap.style.display = '';
      formInput.value = '';
      formInput.focus();
    }
    function hideForm() {
      formWrap.style.display = 'none';
      newBtn.style.display = '';
    }
    function showRevealed(rec) {
      revealed.innerHTML = '';
      revealed.appendChild(el('div', {class: 'ui-keys-revealed-h'}, ['Key created: copy now, it will not be shown again']));
      if (cfg.secret_hint) revealed.appendChild(el('div', {class: 'ui-keys-revealed-hint'}, [cfg.secret_hint]));
      var secret = rec[secretF] || '';
      revealed.appendChild(el('div', {class: 'ui-keys-revealed-secret'}, [secret]));
      var copyBtn = el('button', {}, ['Copy']);
      copyBtn.addEventListener('click', function() {
        navigator.clipboard.writeText(secret).then(function() {
          var orig = copyBtn.textContent;
          copyBtn.textContent = 'Copied!';
          copyBtn.classList.add('copied');
          setTimeout(function() {
            copyBtn.textContent = orig;
            copyBtn.classList.remove('copied');
          }, 1500);
        });
      });
      var dismissBtn = el('button', {}, ['Dismiss']);
      dismissBtn.addEventListener('click', function() {
        revealed.style.display = 'none';
        revealed.innerHTML = '';
        loadList();
      });
      revealed.appendChild(el('div', {class: 'ui-keys-revealed-row'}, [copyBtn, dismissBtn]));
      revealed.style.display = '';
    }
    function loadList() {
      listEl.innerHTML = ''; listEl.appendChild(uiLoading());
      fetchJSON(cfg.list_url).then(function(items) {
        listEl.innerHTML = '';
        items = items || [];
        if (!items.length) {
          listEl.appendChild(el('div', {class: 'ui-keys-empty'}, [cfg.empty_text || 'No keys yet.']));
          return;
        }
        items.forEach(function(rec) {
          var row     = el('div', {class: 'ui-keys-row'});
          var name    = el('div', {class: 'ui-keys-row-name'}, [rec[nameF] || '(unnamed)']);
          var metaBits = [];
          if (rec[createdF])  metaBits.push('created ' + relTime(rec[createdF]));
          if (rec[lastSeenF]) metaBits.push('last seen ' + relTime(rec[lastSeenF]));
          var meta    = el('div', {class: 'ui-keys-row-meta'}, [metaBits.join(' - ') || '-']);
          var del     = el('button', {class: 'ui-keys-row-del', title: 'Delete this key'}, ['×']);
          del.addEventListener('click', async function() {
            if (!(await window.uiConfirm('Delete this API key? Any client using it will stop working.'))) return;
            del.disabled = true;
            var url = cfg.delete_url.replace(/\/+$/, '') + '/' + encodeURIComponent(rec[idF]);
            fetch(url, {method: 'DELETE'}).then(function(r) {
              if (!r.ok && r.status !== 204) {
                return r.text().then(function(t) { throw new Error(t || ('HTTP ' + r.status)); });
              }
              loadList();
            }).catch(function(err) {
              window.uiAlert('Delete failed: ' + err.message);
              del.disabled = false;
            });
          });
          row.appendChild(name);
          row.appendChild(meta);
          row.appendChild(del);
          listEl.appendChild(row);
        });
      }).catch(function(err) {
        listEl.innerHTML = '';
        listEl.appendChild(el('div', {class: 'ui-keys-empty'}, ['Failed to load: ' + err.message]));
      });
    }
    function doCreate() {
      var name = (formInput.value || '').trim();
      if (!name) { formInput.focus(); return; }
      formCreate.disabled = true; formCancel.disabled = true;
      fetch(cfg.create_url, {
        method: 'POST',
        headers: {'Content-Type': 'application/json'},
        body: JSON.stringify({name: name}),
      }).then(function(r) {
        if (!r.ok) return r.text().then(function(t) { throw new Error(t || ('HTTP ' + r.status)); });
        return r.json();
      }).then(function(rec) {
        hideForm();
        showRevealed(rec || {});
      }).catch(function(err) {
        window.uiAlert('Create failed: ' + err.message);
      }).then(function() {
        formCreate.disabled = false; formCancel.disabled = false;
      });
    }

    newBtn.addEventListener('click', showForm);
    formCancel.addEventListener('click', hideForm);
    formCreate.addEventListener('click', doCreate);
    formInput.addEventListener('keydown', function(ev) {
      if (ev.key === 'Enter') { ev.preventDefault(); doCreate(); }
      else if (ev.key === 'Escape') { ev.preventDefault(); hideForm(); }
    });

    loadList();
    return wrap;
  };

  // chip_picker — the framework's one multi-select-over-a-record-field
  // picker. cfg.mode "chips" (default) toggles every option inline;
  // "attach" shows the selection as removable pills with a "+ Add"
  // reveal-list. Options come from cfg.options_source (a flat array or a
  // shaped object — see extractOptions). Selection comes from either a
  // fetched record (cfg.record_source + cfg.field) or the options
  // response itself (cfg.attached_field). Saves either replace the whole
  // record or POST {cfg.save_key: [values]} to a dedicated endpoint.
  //
  // LOCAL mode: when no cfg.post_to is given, the picker persists NOTHING —
  // it seeds its selection from cfg.value (an array) and reports every change
  // via cfg.on_change(values). Use this to embed the picker as one field of a
  // larger form the caller saves itself (e.g. a create-record modal where the
  // record doesn't exist yet), instead of a dedicated attach endpoint.
  components.chip_picker = function(cfg) {
    var mode       = cfg.mode || 'chips';
    var nameField  = cfg.name_field  || 'name';
    var valueField = cfg.value_field || nameField; // key whose value is STORED
    var labelField = cfg.label_field || nameField; // display key
    var descField  = cfg.desc_field  || 'desc';
    var wrap = el('div', {class: mode === 'attach' ? 'ui-chip-picker' : 'ui-chips'}, [uiLoading()]);

    // extractOptions unwraps a shaped list response to its array. Endpoints
    // use a mix of top-level keys; a flat array passes straight through.
    function extractOptions(raw) {
      if (Array.isArray(raw)) return raw;
      if (!raw) return [];
      if (cfg.records_field && Array.isArray(raw[cfg.records_field])) return raw[cfg.records_field];
      var keys = ['items', 'records', 'sources', 'collections', 'skills', 'pipelines', 'available'];
      for (var i = 0; i < keys.length; i++) { if (Array.isArray(raw[keys[i]])) return raw[keys[i]]; }
      return [];
    }
    function valueOf(opt) { return opt[valueField]; }
    function labelOf(opt) { return opt[labelField] || opt[nameField] || valueOf(opt); }

    // LOCAL mode: no endpoint to save to — the caller owns persistence and
    // just wants the live selection via cfg.on_change.
    var local = !cfg.post_to;

    // Only attach mode with a dedicated endpoint (attached_field) skips
    // the record fetch — chips and full-record attach both need it. Local
    // mode never fetches a record (its selection seeds from cfg.value).
    var needRecord = !local && !cfg.attached_field && !!cfg.record_source;
    var record = {};
    // Who holds the optional extra permission, keyed by member. One list with
    // a setting per person reads as one decision; two parallel pickers over
    // overlapping sets read as two, and leave the reader working out which
    // names are in both.
    var flagged = {};
    // levelOf is each member's place on a picker with levels (cfg.levels):
    // 0 the base, i+1 the i-th level, read from and saved to each level's
    // own field.
    var levelOf = {};
    Promise.all([
      fetchJSON(cfg.options_source),
      needRecord ? fetchJSON(cfg.record_source) : Promise.resolve(null)
    ]).then(function(r) {
      var options = extractOptions(r[0]);
      record = r[1] || {};
      // Current selection: caller-seeded (local), the options response
      // (attached_field), or the fetched record's array field.
      var selected = (local ? cfg.value
                      : (cfg.attached_field ? (r[0] && r[0][cfg.attached_field]) : record[cfg.field])) || [];
      selected = selected.slice();
      // Seed the flag from its own field on the same record, so a reload shows
      // what is stored rather than everybody back at the default. In the
      // dedicated-endpoint mode there is no record: the options response
      // carries the flag beside the selection.
      if (cfg.flag_field) {
        var flagSrc = cfg.attached_field ? r[0] : record;
        ((flagSrc && flagSrc[cfg.flag_field]) || []).forEach(function(v){ flagged[v] = true; });
      }
      // A member found in more than one level's field (stored before the
      // levels were one control) shows at the highest; the next save puts
      // them in that one alone.
      (cfg.levels || []).forEach(function(lv, i) {
        var src = cfg.attached_field ? r[0] : record;
        ((src && src[lv.field]) || []).forEach(function(v){ levelOf[v] = Math.max(levelOf[v] || 0, i + 1); });
      });

      // persist writes the current selection back. In local mode nothing is
      // POSTed — the caller is handed the selection via cfg.on_change and saves
      // it itself. Otherwise: {save_key: sel} to a dedicated endpoint, or the
      // patched record (PATCH = field only, POST = whole record).
      function persist() {
        if (local) {
          if (cfg.on_change) cfg.on_change(selected.slice());
          return Promise.resolve();
        }
        var body;
        if (cfg.save_key) { body = {}; body[cfg.save_key] = selected; }
        else if (cfg.method && cfg.method.toUpperCase() === 'PATCH') { body = {}; body[cfg.field] = selected; }
        else { record[cfg.field] = selected; body = record; }
        // The per-member flag rides along in its own field: one list on
        // screen, two arrays on the wire. Sent on every save so removing
        // somebody takes their flag with them rather than leaving a name in a
        // list that outlives the membership it narrowed.
        if (cfg.flag_field) {
          var held = [];
          selected.forEach(function(v){ if (flagged[v]) held.push(v); });
          body[cfg.flag_field] = held;
          if (!cfg.save_key && !(cfg.method && cfg.method.toUpperCase() === 'PATCH')) {
            record[cfg.flag_field] = held;
          }
        }
        // Each level's field holds the members at that level, every save, so
        // a member removed or moved leaves no name behind in another.
        (cfg.levels || []).forEach(function(lv, i) {
          var at = selected.filter(function(v){ return (levelOf[v] || 0) === i + 1; });
          body[lv.field] = at;
          if (!cfg.save_key && !(cfg.method && cfg.method.toUpperCase() === 'PATCH')) record[lv.field] = at;
        });
        return fetchJSON(cfg.post_to, {
          method: cfg.method || 'POST', headers: {'Content-Type': 'application/json'},
          body: JSON.stringify(body)
        }).then(function(res) {
          // A picker often writes a field some other list on the page renders.
          // Refetch those sources so the change lands everywhere at once
          // instead of only after a manual reload.
          if (cfg.invalidate && cfg.invalidate.length && window.uiInvalidate) {
            window.uiInvalidate(cfg.invalidate);
          }
          return res;
        });
      }

      wrap.innerHTML = '';
      if (mode === 'attach') renderAttach(options, selected, persist);
      else renderChips(options, selected, persist);
    }).catch(function(err){ wrap.textContent = 'Failed: ' + err.message; });

    // --- chips mode: inline toggle chips (unchanged behavior) ---
    function renderChips(options, selected, persist) {
      // The intro and the empty text are the picker's, whichever mode: in
      // chips mode they were dropped, so a dialog of bare chips never said
      // what choosing one meant.
      if (cfg.intro) wrap.appendChild(el('div', {class: 'ui-cp-intro', text: cfg.intro}));
      if (!options.length && cfg.empty_text) {
        wrap.appendChild(el('div', {class: 'ui-cp-empty', text: cfg.empty_text}));
      }
      options.forEach(function(opt) {
        var chip = el('span', {
          class: 'ui-chip' + (selected.indexOf(valueOf(opt)) >= 0 ? ' on' : ''),
          title: opt[descField] || ''
        }, [labelOf(opt)]);
        chip.addEventListener('click', function() {
          var i = selected.indexOf(valueOf(opt));
          if (i >= 0) { selected.splice(i, 1); chip.classList.remove('on'); }
          else { selected.push(valueOf(opt)); chip.classList.add('on'); }
          persist().catch(function(err){ showToast('Save failed: ' + err.message); });
        });
        wrap.appendChild(chip);
      });
    }

    // cpGroups is an attach list's rows as groups: those matching the search
    // (every word, anywhere in the row's text), each group's rows in the order
    // they came, and the smaller groups first, so a kind with two entries is
    // not left below one with twenty. groupOf null is one unnamed group.
    function cpGroups(rows, groupOf, textOf, query) {
      var words = String(query || '').toLowerCase().split(/\s+/).filter(Boolean);
      var order = [], byLabel = {};
      rows.forEach(function(o){
        var g = groupOf ? groupOf(o) : '';
        if (words.length) {
          var hay = (g + ' ' + textOf(o)).toLowerCase();
          if (!words.every(function(w){ return hay.indexOf(w) >= 0; })) return;
        }
        if (!byLabel[g]) { byLabel[g] = {label: g, rows: [], at: order.length}; order.push(byLabel[g]); }
        byLabel[g].rows.push(o);
      });
      return order.sort(function(a, b){ return (a.rows.length - b.rows.length) || (a.at - b.at); });
    }

    // --- attach mode: selected-as-pills + "+ Add" reveal-list ---
    function renderAttach(options, selected, persist) {
      if (cfg.intro) wrap.appendChild(el('div', {class: 'ui-cp-intro', text: cfg.intro}));
      // Nothing to offer AND nothing selected is the only empty state. A
      // selection whose options have all gone still has to be shown, or the
      // record keeps values nobody can see or remove.
      if (!options.length && !selected.length) {
        wrap.appendChild(el('div', {class: 'ui-cp-empty', text: cfg.empty_text || '(nothing to show)'}));
        return;
      }
      var byVal = {};
      options.forEach(function(o){ byVal[valueOf(o)] = o; });
      var pool = options.filter(function(o){ return !o.disabled; });
      var noun = cfg.noun || 'item';
      var isSel = {};
      selected.forEach(function(v){ isSel[v] = true; });

      var pills = el('div', {class: 'ui-cp-pills'});
      wrap.appendChild(pills);
      var addBtn = el('button', {type: 'button', class: 'ui-row-btn ui-cp-add'});
      wrap.appendChild(addBtn);
      var listWrap = el('div', {class: 'ui-cp-list', style: 'display:none'});
      wrap.appendChild(listWrap);
      var open = false;

      // toggle mutates selection, re-renders, and rolls back on save failure.
      function toggle(val, on) {
        // A new member starts at the level their option says, when the
        // picker names a key for it (flag_default_field).
        if (on && cfg.flag_field && cfg.flag_default_field) {
          flagged[val] = !!(byVal[val] && byVal[val][cfg.flag_default_field]);
        }
        if (on) { isSel[val] = true; selected.push(val); }
        else { delete isSel[val]; var i = selected.indexOf(val); if (i >= 0) selected.splice(i, 1); }
        renderPills(); renderList();
        persist().catch(function(err){
          showToast('Save failed: ' + err.message);
          if (on) { delete isSel[val]; var j = selected.indexOf(val); if (j >= 0) selected.splice(j, 1); }
          else { isSel[val] = true; selected.push(val); }
          renderPills(); renderList();
        });
      }

      // renderPills draws what is selected. A picker whose options carry a
      // group (group_by_field) puts its pills under the same headings its list
      // uses: a row of bare names (node-7, Ops, Intake) said nothing about
      // which was a system, a guide or a store, though the list they were
      // picked from did. Headings label what is there and fold nothing away.
      function renderPills() {
        renderPillRows();
        // An opened pill's list, a line each, under the pills.
        selected.forEach(function(v){
          var opt = byVal[v], list = expandList(opt);
          if (!pillOpen[v] || !list.length) return;
          pills.appendChild(el('div', {class: 'ui-cp-expand-line'}, [
            el('span', {class: 'ui-cp-expand-of', text: labelOf(opt) + ': '}), list.join(', ')]));
        });
      }
      // ExpandField: an option's list (a team's members) behind a toggle.
      function expandList(opt) {
        var l = cfg.expand_field && opt ? opt[cfg.expand_field] : null;
        return Array.isArray(l) ? l : [];
      }
      var expandNoun = cfg.expand_label || 'items';
      var pillOpen = {};
      function renderPillRows() {
        pills.innerHTML = '';
        var vals = selected.slice();
        if (!vals.length) { pills.appendChild(el('span', {class: 'ui-cp-none', text: 'None selected yet.'})); return; }
        if (!cfg.group_by_field) {
          pills.classList.remove('ui-cp-pills-grouped');
          vals.forEach(function(v){ pills.appendChild(pillFor(v)); });
          return;
        }
        pills.classList.add('ui-cp-pills-grouped');
        var order = [], byGroup = {};
        vals.forEach(function(v){
          var opt = byVal[v];
          // One no longer available has no group to go under: it goes last,
          // in a row of its own.
          var g = opt ? (opt[cfg.group_by_field] || '') : '\u0000';
          if (!byGroup[g]) { byGroup[g] = []; order.push(g); }
          byGroup[g].push(v);
        });
        order.sort(function(a, b){
          if (a === '\u0000' || b === '\u0000') return a === '\u0000' ? 1 : -1;
          return a.localeCompare(b);
        });
        order.forEach(function(g){
          var row = el('div', {class: 'ui-cp-pill-group'});
          if (g && g !== '\u0000') row.appendChild(el('span', {class: 'ui-cp-pill-group-label', text: g}));
          var line = el('div', {class: 'ui-cp-pill-group-pills'});
          byGroup[g].forEach(function(v){ line.appendChild(pillFor(v)); });
          row.appendChild(line);
          pills.appendChild(row);
        });
      }

      // pillFor is one selected value's pill, with its switch and its ×.
      function pillFor(v) {
        var opt = byVal[v];
        if (!opt) {
          // Selected, but no longer among the options: deleted, or no
          // longer reachable by this viewer. Said as such, by its last known
          // name when the caller supplied one (cfg.missing_labels), rather
          // than as a bare stored value that reads like a glitch.
          var gone = el('span', {
            class: 'ui-cp-pill ui-cp-pill-missing',
            title: cfg.missing_help || 'Still selected, but no longer available to choose. Remove it to clear it.'
          }, [(cfg.missing_labels && cfg.missing_labels[v]) || v,
              el('span', {class: 'ui-cp-pill-note', text: cfg.missing_text || 'no longer available'})]);
          var gx = el('span', {class: 'ui-cp-pill-x', title: 'Remove', text: '×'});
          gx.addEventListener('click', function(){ toggle(v, false); });
          gone.appendChild(gx);
          return gone;
        }
        var pill = el('span', {class: 'ui-cp-pill'}, [labelOf(opt)]);
        var plist = expandList(opt);
        if (plist.length) {
          var pbtn = el('button', {type: 'button', class: 'ui-cp-expand-btn' + (pillOpen[v] ? ' on' : ''),
            title: (pillOpen[v] ? 'Hide ' : 'Show ') + expandNoun, 'aria-expanded': pillOpen[v] ? 'true' : 'false'},
            [plist.length + ' ' + expandNoun]);
          pbtn.addEventListener('click', function(){ pillOpen[v] = !pillOpen[v]; renderPills(); });
          pill.appendChild(pbtn);
        }
        if (cfg.flag_field && (!cfg.flag_when_field || opt[cfg.flag_when_field])) {
          // Default OFF, and it says which state it is in rather than only
          // which state it can be put into: a control that reads "make
          // contributor" tells you nothing about the person in front of it.
          var on = !!flagged[v];
          var mark = el('button', {
            type: 'button',
            class: 'ui-cp-pill-flag' + (on ? ' on' : ''),
            title: cfg.flag_help || ''
          }, [on ? (cfg.flag_label || 'Flagged') : (cfg.flag_off_label || 'Reader')]);
          mark.addEventListener('click', function(){
            flagged[v] = !flagged[v];
            renderPills();
            persist().catch(function(err){
              showToast('Save failed: ' + err.message);
              flagged[v] = !flagged[v];
              renderPills();
            });
          });
          pill.appendChild(mark);
        }
        if (cfg.levels && cfg.levels.length && (!cfg.flag_when_field || opt[cfg.flag_when_field])) {
          // A menu of the member's level, saying which one they are at. The
          // base is the default and the safe direction, as the flag's off is.
          var lvl = levelOf[v] || 0;
          var help = lvl ? (cfg.levels[lvl - 1].help || '') : '';
          var menu = el('select', {class: 'ui-cp-pill-flag ui-cp-pill-level' + (lvl ? ' on' : ''),
            title: help, 'aria-label': 'Access for ' + labelOf(opt)});
          menu.appendChild(el('option', {value: '0', text: cfg.flag_off_label || 'Read'}));
          cfg.levels.forEach(function(lv, i) {
            menu.appendChild(el('option', {value: String(i + 1), text: lv.label, title: lv.help || ''}));
          });
          menu.value = String(lvl);
          menu.addEventListener('change', function(){
            var was = levelOf[v] || 0;
            levelOf[v] = parseInt(menu.value, 10) || 0;
            renderPills();
            persist().catch(function(err){
              showToast('Save failed: ' + err.message);
              levelOf[v] = was;
              renderPills();
            });
          });
          pill.appendChild(menu);
        }
        var x = el('span', {class: 'ui-cp-pill-x', title: 'Remove', text: '×'});
        x.addEventListener('click', function(){ toggle(v, false); });
        pill.appendChild(x);
        return pill;
      }

      function addRow(opt, host) {
        var row = el('div', {class: 'ui-cp-row'});
        var meta = el('div', {class: 'ui-cp-row-meta'});
        meta.appendChild(el('div', {class: 'ui-cp-name', text: labelOf(opt)}));
        var desc = (opt[descField] || '').trim();
        // Two lines at most (the stylesheet clamps it), the whole of it on
        // hover: a long description made every row of a big group tall.
        if (desc) { var full = desc; if (desc.length > 200) desc = desc.slice(0, 200) + '...'; meta.appendChild(el('div', {class: 'ui-cp-desc', text: desc, title: full})); }
        var rlist = expandList(opt);
        if (rlist.length) {
          var shown = el('div', {class: 'ui-cp-expand-list', text: rlist.join(', ')});
          shown.style.display = 'none';
          // The label is edited in place, not replaced: WebKit drops a
          // click on a button whose text node is swapped under it.
          var rbtn = el('button', {type: 'button', class: 'ui-cp-expand-btn', 'aria-expanded': 'false'},
            ['Show ' + expandNoun]);
          rbtn.addEventListener('click', function(){
            var open = shown.style.display === 'none';
            shown.style.display = open ? '' : 'none';
            rbtn.firstChild.nodeValue = (open ? 'Hide ' : 'Show ') + expandNoun;
            rbtn.setAttribute('aria-expanded', open ? 'true' : 'false');
          });
          meta.appendChild(rbtn);
          meta.appendChild(shown);
        }
        var bits = [];
        (cfg.meta_fields || []).forEach(function(k){ if (opt[k] != null) bits.push(opt[k] + ' ' + k); });
        if (bits.length) meta.appendChild(el('div', {class: 'ui-cp-metaline', text: bits.join(' - ')}));
        var add = el('button', {type: 'button', class: 'ui-cp-add-btn', title: 'Add', text: '+'});
        add.addEventListener('click', function(){ toggle(valueOf(opt), true); });
        row.appendChild(meta); row.appendChild(add);
        host.appendChild(row);
      }

      // The list keeps its search box across redraws (a redraw on every add
      // would otherwise take the box, and its focus, with it); only the rows
      // under it are redrawn.
      var query = '', listBody = el('div', {class: 'ui-cp-list-body'});
      if (pool.length > 10) {
        var search = el('input', {type: 'search', class: 'ui-cp-search', placeholder: 'Search by name or description'});
        search.addEventListener('input', function(){ query = search.value; renderRows(); });
        listWrap.appendChild(search);
      }
      listWrap.appendChild(listBody);

      function renderList() {
        listWrap.style.display = open ? 'block' : 'none';
        if (open) renderRows();
      }

      // One big group (twenty agents) pushed every other kind off the bottom
      // of the list. Nothing is folded away for it: a row of the groups with
      // their counts opens the list, so every kind is in sight at once and a
      // click goes to it; the headings stay in view while their rows scroll;
      // and the smaller groups come first.
      function renderRows() {
        listBody.innerHTML = '';
        var avail = pool.filter(function(o){ return !isSel[valueOf(o)]; });
        if (!avail.length) {
          listBody.appendChild(el('div', {class: 'ui-cp-empty',
            text: options.length ? 'Everything is added.' : (cfg.empty_text || '(nothing to show)')}));
          return;
        }
        var groups = cpGroups(avail,
          cfg.group_by_field ? function(o){ return o[cfg.group_by_field] || ''; } : null,
          function(o){ return labelOf(o) + ' ' + (o[descField] || '') + ' ' + expandList(o).join(' '); }, query);
        if (!groups.length) {
          listBody.appendChild(el('div', {class: 'ui-cp-empty', text: 'Nothing matches "' + query.trim() + '".'}));
          return;
        }
        var toc = null;
        if (groups.filter(function(g){ return g.label; }).length > 1) {
          toc = el('div', {class: 'ui-cp-toc'});
          listBody.appendChild(toc);
        }
        groups.forEach(function(g){
          if (g.label) {
            var head = el('div', {class: 'ui-cp-group'}, [g.label, el('span', {class: 'ui-cp-group-n', text: String(g.rows.length)})]);
            listBody.appendChild(head);
            if (toc) {
              var jump = el('button', {type: 'button', class: 'ui-cp-toc-chip'}, [g.label, el('span', {class: 'ui-cp-group-n', text: String(g.rows.length)})]);
              jump.addEventListener('click', function(){ head.scrollIntoView({block: 'start', behavior: 'smooth'}); });
              toc.appendChild(jump);
            }
          }
          g.rows.forEach(function(o){ addRow(o, listBody); });
        });
      }

      addBtn.addEventListener('click', function(){ open = !open; addBtn.textContent = open ? 'Hide list' : ('+ Add ' + noun); renderList(); });
      addBtn.textContent = '+ Add ' + noun;
      renderPills(); renderList();
    }

    return wrap;
  };

  // --- conditions ----------------------------------------------------
  // hasValue and matchesWhen are the ShowWhen grammar, shared: a form
  // field, a rows column, a Test button, and any app surface that gates
  // its own fields (window.uiMatchesWhen) all read the same rules, so a
  // condition an author learned in one place means the same everywhere.
  function hasValue(v) {
    if (v == null || v === false || v === '') return false;
    if (Array.isArray(v)) return v.length > 0;
    return !!v;
  }

  // matchesWhen is matchesShowWhen against ANY record — the form's own
  // values, or one row of a "rows" field. Same grammar either way, so
  // a row-scoped condition is something an author already knows how to
  // write.
  // "||" joins alternatives: the expression holds when ANY group does,
  // and a group holds when ALL its ";" clauses do. Without it a field
  // used under two unrelated conditions (Basic auth, or the OAuth
  // password grant) could only be shown for one of them.
  function matchesWhen(expr, current) {
    if (!expr) return true;
    if (expr.indexOf('||') >= 0) {
      return expr.split('||').some(function(g) { return g.trim() !== '' && matchesWhen(g, current); });
    }
    var clauses = expr.split(';');
    for (var i = 0; i < clauses.length; i++) {
      var c = clauses[i].trim();
      if (!c) continue;
      if (c.charAt(0) === '!') {
        if (hasValue(current[c.substring(1).trim()])) return false;
        continue;
      }
      var colon = c.indexOf(':');
      if (colon < 0) {
        if (!hasValue(current[c])) return false;
        continue;
      }
      var fld = c.substring(0, colon);
      var rhs = c.substring(colon + 1);
      // Leading "!" negates the membership test. Needed because an
      // UNSET field cannot be matched positively: a select whose
      // default is the empty string reads as undefined until somebody
      // touches it, so "show unless it says none" is the only way to
      // write the condition that survives the untouched state.
      var negate = rhs.charAt(0) === '!';
      if (negate) rhs = rhs.substring(1);
      var actual = current[fld];
      var opts = rhs.split('|');
      var hit = false;
      if (Array.isArray(actual)) {
        // A checklist matches when it CONTAINS any of the values: its
        // String() is the joined list, which only ever equalled a value
        // when exactly that one box was ticked.
        hit = actual.some(function(a) { return opts.indexOf(String(a)) >= 0; });
      } else {
        // null/undefined is the empty value, not the string "undefined".
        var actualStr = (actual == null) ? '' : String(actual);
        for (var j = 0; j < opts.length; j++) {
          if (actualStr === opts[j]) { hit = true; break; }
        }
      }
      if (hit === negate) return false;
    }
    return true;
  }
  window.uiMatchesWhen = function(expr, record) { return matchesWhen(expr, record || {}); };

  // uiGuardUnsaved marks node as holding unsaved changes (on) or not. While
  // any marked node is still on the page, leaving it (a link, a reload,
  // closing the tab) asks first. A node taken off the page no longer counts,
  // so a form that is gone cannot hold the page hostage.
  var unsavedNodes = [];
  window.uiGuardUnsaved = function(node, on) {
    var i = unsavedNodes.indexOf(node);
    if (on && i < 0) unsavedNodes.push(node);
    if (!on && i >= 0) unsavedNodes.splice(i, 1);
  };
  window.uiHasUnsaved = function() {
    unsavedNodes = unsavedNodes.filter(function(n) { return n.isConnected; });
    return unsavedNodes.length > 0;
  };
  // uiUnsavedWithin reports whether a node inside root holds unsaved
  // changes: a dialog asks before closing over one.
  window.uiUnsavedWithin = function(root) {
    return window.uiHasUnsaved() && unsavedNodes.some(function(n) { return root.contains(n); });
  };
  window.addEventListener('beforeunload', function(ev) {
    if (!window.uiHasUnsaved()) return;
    ev.preventDefault();
    ev.returnValue = '';
  });

  components.form_panel = function(cfg, ctx) {
    var wrap = el('div', {class: 'ui-form'});
    var current = {};
    // What the assistant reads and fills (the ✨: ui.AssistPanel, or the
    // form's own Get assistance): the values as they stand, and a fill that
    // redraws the fields with new ones, marking what it changed until the
    // person touches it. A fill saves nothing: in a form with Save it waits
    // for Save, and in one that saves as you type it waits for saveFilled,
    // which the assistant's "Save what it filled in" calls.
    var filled = {}; // field -> true while it holds what the assistant put there
    var wizardAt = -1; // the wizard's step, kept across a redraw
    // wizardStepsHidden: something stands in for the wizard's steps (the
    // assistant, opened in the form's place), so Back and Next, which move
    // through steps nobody can see, go, and the submit is offered at once.
    var wizardStepsHidden = false;
    wrap.uiForm = {
      cfg: cfg,
      autosave: !cfg.submit_label,
      values: function() { return JSON.parse(JSON.stringify(current)); },
      fill: function(vals, changed) {
        current = JSON.parse(JSON.stringify(vals || {}));
        (changed || []).forEach(function(k) { filled[k] = true; });
        render();
        if (typeof Event === 'function') wrap.dispatchEvent(new Event('change'));
      },
      filled: function() { return Object.keys(filled); },
      unmark: function() { filled = {}; markFilled(); },
      saveFilled: function(keys) {
        var isPatch = cfg.method && cfg.method.toUpperCase() === 'PATCH';
        (keys || []).filter(function(k, i) { return isPatch || i === 0; }).forEach(function(k) { save(k, current[k]); });
        filled = {};
        markFilled();
      },
      onSaved: null, // set by the assistant: a submit that went through
      // hideSteps(on): a wizard's steps are out of sight (on) or back; its
      // footer then offers only the submit. onNeedsForm is called when a
      // submit with its steps hidden finds a required field empty, so
      // whatever hid them can step aside for the step that needs it.
      hideSteps: function(on) {
        wizardStepsHidden = !!on;
        if (stepVisibilityHook) stepVisibilityHook();
      },
      onNeedsForm: null,
      loaded: false, // its record is in: what the assistant is told is real
    };
    function markFilled() {
      Object.keys(fieldEls).forEach(function(k) {
        var n = fieldEls[k];
        if (n && n.classList) n.classList.toggle('ui-form-filled', !!filled[k]);
      });
    }
    var debounceTimers = {}; // field -> setTimeout id
    var savingIndicator = el('span', {class: 'ui-form-saving'}, ['Saving...']);
    var fieldEls = {}; // field name -> rendered field wrap (for show_when)
    // Submit-button mode flips the panel from auto-save-on-change to
    // explicit-submit. Used by create-style forms ("fill in a name,
    // click Create, navigate to the new record"). The auto-save
    // pattern stays the default — every existing edit-in-place form
    // works unchanged.
    var submitMode = !!cfg.submit_label;
    // Steps mode — the multi-step wizard presentation. The step
    // fields are flattened into cfg.fields up front so every existing
    // wire (save, show_when visibility, suggest setters, hidden
    // defaults) sees the usual single field list; the stepper is a
    // presentation layer over the same one-record state.
    var stepsMode = Array.isArray(cfg.steps) && cfg.steps.length > 0;
    if (!cfg.fields) cfg.fields = []; // FieldsSource fills them as it opens
    if (stepsMode) {
      cfg.fields = cfg.steps.reduce(function(acc, st) {
        return acc.concat(st.fields || []);
      }, []);
    }
    // Hooks the stepper installs: submitGuard vetoes the final submit
    // until every visible step passes its required-field gate;
    // stepVisibilityHook re-resolves which steps exist after each
    // visibility pass (a gating answer can hide a later step).
    var submitGuard = null;
    var stepVisibilityHook = null;

    // fieldSetters maps a field name to a type-aware function that
    // applies a new value AND persists. The "✨ Suggest" button reads
    // from this so the framework doesn't need a giant type-switch in
    // its handler — each field-type branch registers the right way to
    // accept a suggestion (parsing for number, list rebuild for rules,
    // straight assignment for text/textarea).
    var fieldSetters = {};
    // Where a field's suggestion candidates render: the row under its suggest
    // button. Kept beside the setters because the two are looked up together
    // (apply the pick, and put the picks somewhere the user can see them).
    var suggestHosts = {};
    // Every candidate this form has shown for a field, oldest first. Sent with
    // each request as "offered", so a backend can offer new ones on a re-roll
    // instead of drifting back to the same few. A backend that ignores it
    // answers as before.
    var suggestOffered = {};
    // Fields that want their suggestion fetched when their step opens, paired
    // with the runner that does it. Filled during field render, fired by the
    // stepper.
    var suggestOnOpen = [];

    // attachSuggestionsSource gives a text field a button that asks
    // f.suggestions_source for choices built from the form's current values
    // (see FormField.SuggestionsSource) and opens them in a filterable list.
    // The button spins while it waits, and a second click stops the wait.
    function attachSuggestionsSource(f, input, dl, host) {
      var row = el('div', {class: 'ui-form-presets'});
      var btn = el('button', {class: 'ui-form-preset-chip', type: 'button'}, [f.suggestions_label || 'Choose...']);
      row.appendChild(btn);
      host.appendChild(row);
      var inflight = null;
      function normalize(raw) {
        var list = Array.isArray(raw) ? raw : ((raw && (raw.suggestions || raw.items || raw.options)) || []);
        return list.map(function(x) {
          if (x == null) return null;
          if (typeof x !== 'object') return {value: String(x), label: String(x)};
          var v = String(x.value != null ? x.value : (x.id != null ? x.id : ''));
          return {value: v, label: String(x.label || x.name || v), help: x.help || ''};
        }).filter(function(x) { return x && x.value !== ''; });
      }
      function pick(v, modal) {
        input.value = v;
        save(f.field, v);
        modal.close();
      }
      function show(items, note, errText) {
        window.uiOpenModal({
          title: f.label || 'Choose',
          subtitle: note || '',
          width: '34rem',
          mount: function(body, modal) {
            if (errText) {
              body.appendChild(el('div', {class: 'ui-suggest-empty', style: 'color:var(--danger, #e06c75);white-space:pre-line'}, [errText]));
              return;
            }
            if (!items.length) {
              body.appendChild(el('div', {class: 'ui-suggest-empty'}, ['Nothing to choose from.']));
              return;
            }
            var filter = el('input', {type: 'text', class: 'ui-form-input', placeholder: 'Filter ' + items.length + '...'});
            var list = el('div', {class: 'ui-suggest-list'});
            var count = el('div', {class: 'ui-suggest-empty'});
            body.appendChild(filter);
            body.appendChild(count);
            body.appendChild(list);
            var visible = [];
            function paint() {
              var q = filter.value.trim().toLowerCase();
              list.innerHTML = '';
              visible = items.filter(function(it) {
                return !q || it.value.toLowerCase().indexOf(q) >= 0 || it.label.toLowerCase().indexOf(q) >= 0;
              });
              visible.forEach(function(it) {
                var b = el('button', {type: 'button', class: 'ui-suggest-item', style: 'text-align:left;cursor:pointer;font:inherit'});
                var bodyEl = el('div', {class: 'ui-suggest-item-body'}, [el('div', {class: 'ui-suggest-item-q'}, [it.label])]);
                if (it.help) bodyEl.appendChild(el('div', {class: 'ui-suggest-item-hook'}, [it.help]));
                if (it.value === input.value) b.style.borderColor = 'var(--accent)';
                b.appendChild(bodyEl);
                b.addEventListener('click', function() { pick(it.value, modal); });
                list.appendChild(b);
              });
              count.textContent = q ? (visible.length + ' of ' + items.length) : (items.length + ' to choose from');
            }
            filter.addEventListener('input', paint);
            filter.addEventListener('keydown', function(ev) {
              if (ev.key === 'Enter' && visible.length) { ev.preventDefault(); pick(visible[0].value, modal); }
            });
            paint();
          },
        });
      }
      btn.addEventListener('click', function() {
        if (inflight) { inflight.ctl && inflight.ctl.abort(); return; }
        var ctl = (typeof AbortController !== 'undefined') ? new AbortController() : null;
        inflight = {ctl: ctl, busy: busyButton(btn, true)};
        // The field's own value is what is being chosen, so it rides along
        // only as it is; everything else is the form as it stands now.
        var body = {};
        Object.keys(current).forEach(function(k) { body[k] = current[k]; });
        body[f.field] = input.value;
        fetch(f.suggestions_source, {
          method: 'POST', cache: 'no-store',
          headers: {'Content-Type': 'application/json'},
          body: JSON.stringify(body),
          signal: ctl ? ctl.signal : undefined,
        }).then(function(r) {
          if (!r.ok) return r.text().then(function(t) { throw new Error(t || ('HTTP ' + r.status)); });
          return r.json();
        }).then(function(raw) {
          var items = normalize(raw);
          if (dl) {
            dl.innerHTML = '';
            items.forEach(function(it) { var o = el('option'); o.value = it.value; dl.appendChild(o); });
          }
          show(items, raw && !Array.isArray(raw) ? raw.note : '', raw && !Array.isArray(raw) ? raw.error : '');
        }).catch(function(err) {
          if (err && err.name === 'AbortError') return;
          show([], '', String((err && err.message) || err));
        }).then(function() {
          if (inflight) inflight.busy.stop();
          inflight = null;
        });
      });
    }

    // openPathBrowser is a text field's Browse... (FormField.Browse): a
    // picker over f.browse_url for a folder or a file on the server, which
    // calls pick with the path chosen. The endpoint says what it can do
    // (can_find, can_preview); the picker only offers that.
    function openPathBrowser(f, start, pick) {
      var mode = f.browse === 'file' ? 'file' : 'folder';
      var base = f.browse_url + (f.browse_url.indexOf('?') >= 0 ? '&' : '?');
      function getJSON(query, ctl) {
        return fetch(base + query, {cache: 'no-store', signal: ctl ? ctl.signal : undefined}).then(function(r) {
          return r.text().then(function(t) {
            var d = null;
            try { d = JSON.parse(t); } catch (_) {}
            if (!r.ok) throw new Error((d && (d.error || d.message)) || String(t || '').trim() || ('HTTP ' + r.status));
            return d || {};
          });
        });
      }
      // spin shows that a wait is alive: braille frames, and the seconds
      // once it passes three.
      function spin(node, label) {
        var frames = '⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏', fi = 0, started = Date.now();
        function paint() {
          var secs = Math.round((Date.now() - started) / 1000);
          node.textContent = frames.charAt(fi++ % frames.length) + ' ' + label + (secs >= 3 ? ' - ' + secs + 's' : '');
        }
        paint();
        var timer = setInterval(paint, 120);
        return function() { clearInterval(timer); };
      }
      window.uiOpenModal({
        title: mode === 'file' ? 'Choose a file' : 'Choose a folder',
        width: '42rem',
        actions: [{label: 'Cancel'}],
        mount: function(body, modal) {
          var crumbs = el('div', {class: 'ui-browse-crumbs'});
          var status = el('div', {class: 'ui-browse-status'});
          var filter = el('input', {type: 'text', class: 'ui-form-input', placeholder: 'Filter this folder'});
          filter.setAttribute('autocomplete', 'off');
          var list = el('div', {class: 'ui-browse-list'});
          var preview = el('div', {class: 'ui-browse-preview'});
          preview.style.display = 'none';
          [crumbs, status, filter, list, preview].forEach(function(n) { body.appendChild(n); });
          var mk = null;
          if (f.browse_mkdir) {
            mk = modal.addAction(el('button', {type: 'button', class: 'ui-row-btn'}, ['New folder']));
          }
          var use = modal.addAction(el('button', {type: 'button', class: 'ui-row-btn primary'},
            [mode === 'file' ? 'Use this file' : 'Use this folder']));
          var data = null, found = null, picked = null, ctl = null, previewCtl = null, stopSpin = null;
          function abortAll() {
            if (ctl) ctl.abort();
            if (previewCtl) previewCtl.abort();
            if (stopSpin) stopSpin();
          }
          function setUse() {
            use.disabled = mode === 'file' ? !picked : !data;
          }
          function fail(msg) {
            list.innerHTML = '';
            list.appendChild(el('div', {class: 'ui-suggest-empty', style: 'color:var(--danger, #e06c75);white-space:pre-line'}, [msg]));
          }
          function request(query, label, then) {
            abortAll();
            ctl = (typeof AbortController !== 'undefined') ? new AbortController() : null;
            list.innerHTML = '';
            var wait = el('div', {class: 'ui-suggest-empty'});
            list.appendChild(wait);
            stopSpin = spin(wait, label);
            getJSON(query, ctl).then(function(d) {
              if (stopSpin) stopSpin();
              then(d);
            }).catch(function(err) {
              if (stopSpin) stopSpin();
              if (err && err.name === 'AbortError') return;
              fail(String((err && err.message) || err));
            });
          }
          function load(path) {
            request('path=' + encodeURIComponent(path || '') + (mode === 'folder' ? '&mode=folder' : ''), 'Opening', function(d) {
              data = d; found = null; picked = null;
              filter.value = '';
              filter.placeholder = (mode === 'file' && d.can_find)
                ? 'Filter this folder, or press Enter to search for a program by name'
                : 'Filter this folder';
              hidePreview();
              paintCrumbs();
              paint();
              // A file already in the box is picked again, so Use keeps it.
              if (mode === 'file' && start) {
                (d.entries || []).forEach(function(e) { if (e.path === start && !e.dir) choose(e); });
              }
            });
          }
          function paintCrumbs() {
            crumbs.innerHTML = '';
            if (found) {
              var back = el('button', {type: 'button', class: 'ui-browse-crumb'}, ['Back to ' + data.path]);
              back.addEventListener('click', function() { found = null; picked = null; hidePreview(); paintCrumbs(); paint(); });
              crumbs.appendChild(back);
              status.textContent = found.entries.length
                ? 'Programs whose names hold "' + found.query + '"' + (found.more ? ', the first ' + found.entries.length : '')
                : '';
              setUse();
              return;
            }
            var p = data.path || '';
            var sep = (p.indexOf('\\') >= 0 && p.indexOf('/') < 0) ? '\\' : '/';
            var parts = p.split(sep).filter(function(x) { return x !== ''; });
            var acc = '';
            if (data.parent) {
              var up = el('button', {type: 'button', class: 'ui-row-btn compact', title: 'Up to ' + data.parent}, ['Up']);
              up.addEventListener('click', function() { load(data.parent); });
              crumbs.appendChild(up);
            }
            var root = el('button', {type: 'button', class: 'ui-browse-crumb'}, [sep === '/' ? '/' : (parts[0] || p) + sep]);
            var rootPath = sep === '/' ? '/' : (parts[0] || '') + sep;
            root.addEventListener('click', function() { load(rootPath); });
            crumbs.appendChild(root);
            acc = sep === '/' ? '' : (parts.shift() || '');
            parts.forEach(function(part, i) {
              acc = acc + sep + part;
              var target = acc;
              if (i > 0 || sep !== '/') crumbs.appendChild(el('span', {class: 'ui-browse-sep'}, [sep]));
              var b = el('button', {type: 'button', class: 'ui-browse-crumb'}, [part]);
              b.addEventListener('click', function() { load(target); });
              crumbs.appendChild(b);
            });
            var bits = [];
            if (mode === 'folder' || data.writable) {
              bits.push(data.writable ? 'This server can write here' : 'This server cannot write here');
            }
            if (data.free) bits.push(fmtBytes(data.free) + ' free');
            status.textContent = bits.join(', ');
            if (mk) mk.disabled = !data.writable;
            setUse();
          }
          function paint() {
            var src = found ? found : data;
            var entries = (src && src.entries) || [];
            var q = filter.value.trim().toLowerCase();
            list.innerHTML = '';
            var shown = entries.filter(function(e) {
              if (found) return true;
              if (q) return e.name.toLowerCase().indexOf(q) >= 0;
              return e.name.charAt(0) !== '.';
            });
            if (!shown.length) {
              list.appendChild(el('div', {class: 'ui-suggest-empty'}, [
                found ? 'No program here has "' + found.query + '" in its name.'
                  : q ? 'Nothing here matches.' : (mode === 'folder' ? 'No folders in here.' : 'Nothing in here.')]));
            }
            shown.forEach(function(e) {
              var b = el('button', {type: 'button', class: 'ui-browse-item' + (picked && picked.path === e.path ? ' picked' : '')});
              b.appendChild(el('span', {class: 'ui-browse-icon'}, [e.dir ? '📁' : (e.exec ? '⚙' : '📄')]));
              var txt = el('span', {class: 'ui-browse-item-name'}, [found ? e.path : e.name]);
              if (e.link) txt.appendChild(el('span', {class: 'ui-browse-item-hook'}, [' → ' + e.link]));
              b.appendChild(txt);
              if (!e.dir && mode === 'folder') b.disabled = true;
              b.addEventListener('click', function() {
                if (e.dir) { load(e.path); return; }
                if (mode === 'file') choose(e);
              });
              list.appendChild(b);
            });
            var more = src && src.more;
            if (more) list.appendChild(el('div', {class: 'ui-suggest-empty'}, ['and ' + more + ' more not listed']));
          }
          function hidePreview() {
            if (previewCtl) previewCtl.abort();
            preview.style.display = 'none';
            preview.innerHTML = '';
          }
          function choose(e) {
            picked = e;
            setUse();
            Array.prototype.forEach.call(list.querySelectorAll('.ui-browse-item'), function(n) { n.classList.remove('picked'); });
            paint();
            hidePreview();
            var src = found || data;
            if (!e.exec || !src || !src.can_preview) return;
            preview.style.display = '';
            preview.appendChild(el('div', {class: 'ui-browse-preview-head'}, ['What ' + e.name + ' prints for --help']));
            var out = el('pre', {class: 'ui-browse-preview-text'});
            preview.appendChild(out);
            previewCtl = (typeof AbortController !== 'undefined') ? new AbortController() : null;
            var stop = spin(out, 'Running it with --help, in a sandbox');
            getJSON('preview=' + encodeURIComponent(e.path), previewCtl).then(function(d) {
              stop();
              out.textContent = d.text || 'It printed nothing.';
            }).catch(function(err) {
              stop();
              if (err && err.name === 'AbortError') return;
              out.textContent = 'Could not read its help: ' + String((err && err.message) || err);
            });
          }
          filter.addEventListener('input', function() { if (!found) paint(); });
          filter.addEventListener('keydown', function(ev) {
            if (ev.key !== 'Enter') return;
            ev.preventDefault();
            var q = filter.value.trim();
            if (mode !== 'file' || !q || !data || !data.can_find) return;
            request('find=' + encodeURIComponent(q), 'Searching for "' + q + '"', function(d) {
              found = {entries: d.entries || [], more: d.more || 0, query: q, can_preview: d.can_preview};
              picked = null;
              hidePreview();
              paintCrumbs();
              paint();
            });
          });
          use.addEventListener('click', function() {
            var v = mode === 'file' ? (picked && picked.path) : (data && data.path);
            if (!v) return;
            abortAll();
            pick(v);
            modal.close();
          });
          if (mk) {
            mk.addEventListener('click', function() {
              if (!data) return;
              window.uiPrompt('Name of the new folder, inside ' + data.path + ':', '').then(function(name) {
                name = String(name || '').trim();
                if (!name) return;
                fetch(f.browse_url, {
                  method: 'POST', cache: 'no-store',
                  headers: {'Content-Type': 'application/json'},
                  body: JSON.stringify({path: data.path, name: name}),
                }).then(function(r) {
                  return r.text().then(function(t) {
                    var d = null;
                    try { d = JSON.parse(t); } catch (_) {}
                    if (!r.ok) throw new Error((d && (d.error || d.message)) || String(t || '').trim() || ('HTTP ' + r.status));
                    return d || {};
                  });
                }).then(function(d) {
                  load(d.path || data.path);
                }).catch(function(err) {
                  showToast('Could not make the folder: ' + String((err && err.message) || err));
                });
              });
            });
          }
          setUse();
          load(start);
        },
      });
    }

    function save(field, value) {
      if (filled[field] && fieldEls[field] && fieldEls[field].classList) {
        delete filled[field];
        fieldEls[field].classList.remove('ui-form-filled');
      }
      if (submitMode) {
        // In submit-button mode field changes just update local
        // state — the POST fires once when the user clicks submit.
        current[field] = value;
        applyVisibility();
        return;
      }
      current[field] = value;
      // PATCH endpoints take just the changed field; POST gets full record.
      var isPatch = cfg.method && cfg.method.toUpperCase() === 'PATCH';
      var body = isPatch ? (function(){ var o = {}; o[field] = value; return o; })() : current;
      savingIndicator.classList.add('show');
      // Optional separate write target — used when the GET endpoint
      // that returned the current record shape isn't the right place
      // to POST updates (e.g. edit form GETs /api/record/{id} but
      // posts to /api/records list-endpoint that handles both create
      // and update by ID).
      var postURL = cfg.post_url || cfg.source;
      fetchJSON(postURL, {
        method: cfg.method || 'POST', headers: {'Content-Type': 'application/json'},
        body: JSON.stringify(body)
      }).then(function(){
        setTimeout(function(){ savingIndicator.classList.remove('show'); }, 300);
        window.uiInvalidateSaved(cfg);
        // A field marked reload_on_change is part of the record's
        // address (a rename): every control on the page is stale the
        // moment it saves, this form's own post URL included.
        var fdef = (cfg.fields || []).find(function(x) { return x.field === field; });
        if (fdef && fdef.reload_on_change) window.location.reload();
      }).catch(function(err){
        savingIndicator.classList.remove('show');
        showToast('Save failed: ' + err.message);
      });
      applyVisibility();
    }

    // matchesShowWhen evaluates a show_when expression against the
    // form's current values. Four accepted shapes:
    //   "field"                — show when current[field] is truthy
    //   "!field"               — show when current[field] is falsy/empty
    //   "field:value"          — show when current[field] === value
    //   "field:v1|v2"          — show when current[field] ∈ {v1, v2}
    //   "field:!v1|v2"         — show when current[field] ∉ {v1, v2}
    // Multiple conditions can be chained with ";" and ALL must match.
    // Backward compatible: a plain "field" still works.
    function matchesShowWhen(expr) { return matchesWhen(expr, current); }

    // hasValue is what "the field is filled in" means to a show_when.
    // Plain truthiness gets one case badly wrong: an EMPTY ARRAY is
    // truthy in JavaScript, so a checklist with nothing checked read as
    // present and "!field" never fired for one — which is the whole
    // mechanism for "hide this while the other way of doing it is in
    // use". An empty string, an empty list and an absent key all mean
    // the same thing to somebody filling in a form.
    // testRowEl is the form's Test button row, when it has one; applyVisibility
    // shows it only while cfg.test_show_when holds.
    var testRowEl = null;
    // actionEls are the form's Actions that carry a show_when, each with it.
    var actionEls = [];

    // selectActionKey is the value an action option is drawn with: one no
    // real option has, so it can never be saved as the field's value.
    function selectActionKey(o) { return '\u0001' + o.action + '\u0001' + o.value; }

    // selectAction runs an action option's client action, with the option's
    // value and the field it sits in. An action not registered says so.
    function selectAction(o, f) {
      var fn = window.UIClientActions && window.UIClientActions[o.action];
      if (typeof fn !== 'function') { showToast('Nothing handles "' + o.action + '" on this page'); return; }
      fn({value: o.value, field: f.field, label: o.label});
    }

    // hideIfEmpty marks an output field (readonly, link) with nothing in it,
    // and hides it: shown, it would be an empty box nobody can fill in.
    // applyVisibility keeps it hidden whatever its show_when says.
    function hideIfEmpty(node, empty) {
      node.uiEmpty = !!empty;
      if (empty) node.style.display = 'none';
    }

    function applyVisibility() {
      cfg.fields.forEach(function(f) {
        var node = fieldEls[f.field];
        if (!node) return;
        if (f.show_when) {
          node.style.display = (!node.uiEmpty && matchesShowWhen(f.show_when)) ? '' : 'none';
        }
      });
      if (testRowEl && cfg.test_show_when) {
        testRowEl.style.display = matchesShowWhen(cfg.test_show_when) ? 'flex' : 'none';
      }
      actionEls.forEach(function(a) {
        a.el.style.display = matchesShowWhen(a.when) ? 'inline-flex' : 'none';
      });
      if (stepVisibilityHook) stepVisibilityHook();
    }

    function debounced(field, value) {
      clearTimeout(debounceTimers[field]);
      debounceTimers[field] = setTimeout(function(){ save(field, value); }, 600);
    }

    // fieldLinkButtons is a field's Links as buttons styled like Suggest and
    // Edit: a value with another place it is edited, or set, says so where it
    // is read. Only a link to a path or an http(s) address is kept.
    function fieldLinkButtons(f) {
      return (f.links || []).filter(function(l) {
        var href = l && l.field ? current[l.field] : (l && l.url);
        return href && (String(href).charAt(0) === '/' || /^https?:/.test(String(href)));
      }).map(function(l) {
        var href = String(l.field ? current[l.field] : l.url);
        var a = el('a', {class: 'ui-form-suggest-btn', href: href}, [l.label || 'Open']);
        a.style.textDecoration = 'none';
        if (l.target) a.setAttribute('target', l.target);
        return a;
      });
    }

    function renderField(f) {
      var fieldWrap = el('div', {class: 'ui-form-field'});
      // Tag the wrap with the field name so app-side JS can find a
      // specific field for show/hide / grouping logic without
      // relying on label-text matching.
      if (f.field) fieldWrap.dataset.field = f.field;
      var t = f.type || 'text';

      // Header field: section divider, no input, no value binding.
      // Splits a long FormPanel into visually grouped chunks without
      // breaking the single-save pattern (one FormPanel = one record).
      // Uses Label for the section title and Help for an optional
      // subtitle under it.
      if (t === 'header' || t === 'subheading') {
        fieldWrap.classList.add('ui-form-section');
        // A subheading sits inside a header's group (renderFieldsInto only
        // starts a group on a header), so under a closed one it folds too.
        if (t === 'subheading') fieldWrap.classList.add('ui-form-subsection');
        if (f.label) {
          fieldWrap.appendChild(window.uiAttachInfo(
            el('div', {class: 'ui-form-section-title'}, [f.label]), f.detail));
        }
        if (f.help) {
          fieldWrap.appendChild(el('div', {class: 'ui-form-section-help'}, [f.help]));
        }
        // A heading that stands for something set elsewhere links there, so
        // the help line under it is not the only way to find the place.
        var headLinks = fieldLinkButtons(f);
        if (headLinks.length) {
          var headLinkRow = el('div', {class: 'ui-form-suggest-row'});
          headLinks.forEach(function(a) { headLinkRow.appendChild(a); });
          fieldWrap.appendChild(headLinkRow);
        }
        // A named heading is registered, so its show_when applies: a form
        // that shows one group of fields at a time hides that group's
        // headings with it. An unnamed one always shows.
        if (f.field) fieldEls[f.field] = fieldWrap;
        return fieldWrap;
      }

      // Readonly field: displays a server-supplied value and contributes
      // nothing to the save payload. For a form that has to SHOW something
      // computed alongside the inputs — a derived status, a summary of what
      // the settings currently amount to — without pretending it is editable
      // and without a second component fetching the same document twice.
      // Multi-line values keep their line breaks.
      if (t === 'readonly') {
        if (f.label) fieldWrap.appendChild(window.uiAttachInfo(el('label', {class: 'ui-form-label'}, [f.label]), f.detail));
        var roVal = (f.field && current[f.field] !== undefined && current[f.field] !== null)
          ? String(current[f.field]) : '';
        var ro = el('div', {class: 'ui-form-readonly'}, [roVal]);
        ro.style.cssText = 'white-space:pre-wrap;font-size:var(--fs-sm, 0.8rem);line-height:1.5;'
          + 'color:var(--text-mute);background:var(--bg-sunk,rgba(127,127,127,0.06));'
          + 'border:1px solid var(--border);border-radius:0.4rem;padding:0.5rem 0.6rem';
        if (f.copy && roVal !== '') {
          var copyRo = el('button', {type: 'button', class: 'ui-row-btn compact'}, ['Copy']);
          copyRo.addEventListener('click', function() {
            navigator.clipboard.writeText(roVal).then(function() {
              copyRo.textContent = 'Copied';
              setTimeout(function() { copyRo.textContent = 'Copy'; }, 1500);
            });
          });
          ro.style.flex = '1';
          ro.style.minWidth = '0';
          ro.style.wordBreak = 'break-all';
          fieldWrap.appendChild(el('div', {style: 'display:flex;gap:0.5rem;align-items:flex-start'}, [ro, copyRo]));
        } else {
          fieldWrap.appendChild(ro);
        }
        if (f.help) fieldWrap.appendChild(el('div', {class: 'ui-form-help'}, [f.help]));
        // Not written back: a readonly field is output, and echoing it into
        // the payload would let a stale render overwrite a computed value.
        // An empty one says nothing and cannot be filled in, so it is not
        // shown; and it is registered, so its show_when applies.
        hideIfEmpty(fieldWrap, roVal === '');
        fieldEls[f.field] = fieldWrap;
        return fieldWrap;
      }

      // Link field: a button that goes somewhere, rendered inside the form
      // and contributing nothing to the payload. For the case a readonly
      // field handles badly — a related page the person may want to open
      // from here — where printing the URL as text and letting them copy it
      // is not an affordance. The destination is the field's value on the
      // loaded record, so the server decides where it goes.
      if (t === 'link') {
        if (f.label) fieldWrap.appendChild(window.uiAttachInfo(el('label', {class: 'ui-form-label'}, [f.label]), f.detail));
        var href = (f.field && current[f.field]) ? String(current[f.field]) : String(f.default || '');
        if (href && /^(https?:)?\/\//.test(href) === false && href.charAt(0) !== '/') href = '';
        if (href) {
          // text_field lets the record supply what the link SAYS, so a link
          // can be the content itself — a list of rules that is also the way
          // to edit them — rather than a button parked beside it.
          var linkText = (f.text_field && current[f.text_field] != null && String(current[f.text_field]) !== '')
            ? String(current[f.text_field]) : (f.placeholder || f.label || 'Open');
          var a = el('a', {class: 'ui-row-btn', href: href}, [linkText]);
          a.style.cssText = 'display:inline-block;text-decoration:none';
          if (f.target) a.setAttribute('target', f.target);
          fieldWrap.appendChild(a);
        }
        if (f.help) fieldWrap.appendChild(el('div', {class: 'ui-form-help'}, [f.help]));
        // A link with nowhere to go is not shown, as an empty readonly is not.
        hideIfEmpty(fieldWrap, !href);
        fieldEls[f.field] = fieldWrap;
        return fieldWrap;
      }

      // Hidden field: contributes its default to the save payload but
      // renders no visible input. Use for context-derived values the
      // page knows up front (e.g. "this new record is owned by X")
      // that must ride on the POST without offering an edit affordance.
      // The default seeds the form state immediately so the first save
      // POST includes it.
      if (t === 'hidden') {
        if (f.field && (f.default !== undefined && f.default !== null && f.default !== '')) {
          current[f.field] = f.default;
        }
        fieldWrap.style.display = 'none';
        return fieldWrap;
      }

      if (f.label) {
        // A required field says so before Save does: finding out from a
        // failed save, after filling in everything else, is the slow way.
        var labelKids = [f.label];
        if (f.required) labelKids.push(el('span', {class: 'ui-form-required'}, ['required']));
        fieldWrap.appendChild(window.uiAttachInfo(el('label', {class: 'ui-form-label'}, labelKids), f.detail));
      }

      var input;
      // toggleHandled — set by the 'toggle' branch when it has already
      // placed the input into a header row alongside the label. Causes
      // the generic fieldWrap.appendChild(input) below to be skipped
      // so the switch isn't double-inserted.
      var toggleHandled = false;
      // expandEditBtn — set by the textarea branch in expand mode. Held here
      // so the suggest-row block below can place it right after the Suggest
      // button (sharing its theme) whether or not Suggest is present.
      var expandEditBtn = null;
      // xlineRow — set by the textarea branch for an inline box: the box and
      // its open arrow side by side, appended in the box's place below.
      var xlineRow = null;
      // browseRow — set by the text branch for a field with Browse: the box
      // and its Browse... button side by side, appended in the box's place.
      var browseRow = null;
      var initial = current[f.field];
      if (initial == null) initial = '';

      if (t === 'textarea') {
        input = el('textarea', {class: 'ui-form-textarea', rows: String(f.rows || 3), placeholder: f.placeholder || ''});
        // JSON-stringify when the field's value is an object or
        // array — without this, String([{...}]) produces
        // "[object Object]" in the textarea (a common gotcha for
        // fields holding structured data like agent intake_form).
        // Plain strings still go through String() as before. Save
        // path is unchanged: the textarea's string value posts back
        // as-is; the server parses JSON when it expects structured
        // input (intake_form's intakeFormFromArgs already accepts
        // both shapes).
        if (initial != null && typeof initial === 'object') {
          try { input.value = JSON.stringify(initial, null, 2); }
          catch (_) { input.value = String(initial); }
        } else {
          input.value = String(initial);
        }
        input.addEventListener('input', function(){ debounced(f.field, input.value); });
        input.addEventListener('blur', function(){
          clearTimeout(debounceTimers[f.field]);
          if (current[f.field] !== input.value) save(f.field, input.value);
        });
        // Expand mode — a large prompt/JSON blob is unreadable peeked through
        // a short inline box, so present it as a read-only PREVIEW the user
        // can still SCROLL and read exactly as before (just can't type into),
        // plus an "Edit" button that opens the whole value in a wide, tall
        // modal (the shared uiOpenModal). The real <textarea> stays in the DOM
        // as the single value carrier (just hidden) so every existing wire —
        // save, blur, Suggest, presets, chips — keeps reading input.value
        // untouched. Trigger: explicit f.expand, or auto for Rows >= 6;
        // f.inline forces the plain box regardless. Generic: any app's
        // textarea field opts in without app-specific code.
        var useExpand = !f.inline && (f.expand || (f.rows || 3) >= 6);
        if (useExpand) {
          input.style.display = 'none';
          // Scrollable read-only viewer, sized to the same Rows the inline box
          // would have used so it reads identically — just not editable here.
          var rows = f.rows || 8;
          var previewEl = el('div', {class: 'ui-form-preview'});
          previewEl.style.cssText = 'max-height:' + (rows * 1.5) + 'rem;overflow-y:auto;padding:0.5rem 0.6rem;border:1px solid var(--border);border-radius:6px;background:var(--bg-1);color:var(--text);font-size:var(--fs-sm, 0.82rem);line-height:1.5;white-space:pre-wrap;word-break:break-word;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;-webkit-overflow-scrolling:touch';
          function refreshPreview() {
            var v = input.value || '';
            if (v.trim() === '') {
              previewEl.textContent = f.placeholder || 'Empty: use Edit to add.';
              previewEl.style.color = 'var(--text-mute)';
            } else {
              previewEl.textContent = v;
              previewEl.style.color = 'var(--text)';
            }
          }
          function openEditor() {
            var ta;
            window.uiOpenModal({
              title: f.label || 'Edit',
              subtitle: f.help || undefined,
              width: 'min(920px, 94vw)',
              actions: [
                {label: 'Cancel'},
                {label: 'Save', primary: true, onClick: function(api) {
                  input.value = ta.value;
                  save(f.field, input.value);
                  refreshPreview();
                  api.close();
                }},
              ],
              mount: function(body) {
                ta = el('textarea', {class: 'ui-form-textarea'});
                ta.value = input.value;
                ta.style.cssText = 'width:100%;min-height:60vh;flex:1 1 auto;resize:vertical;box-sizing:border-box';
                body.appendChild(ta);
                setTimeout(function() { ta.focus(); }, 0);
              },
            });
          }
          fieldWrap.appendChild(previewEl);
          refreshPreview();
          // The Edit button is themed like the Suggest button and placed right
          // after it below; stash it here and let the suggest-row block append
          // it so the two sit together regardless of whether Suggest exists.
          expandEditBtn = el('button', {type: 'button', class: 'ui-form-suggest-btn'}, ['✎ Edit']);
          expandEditBtn.addEventListener('click', openEditor);
          // Route programmatic setters (the ✨ Suggest path) through here so
          // the preview reflects the new value; registering it now pre-empts
          // the generic setter block below. Presets, if any, set input.value
          // directly and won't refresh the preview — an accepted edge (expand
          // fields don't use presets today).
          fieldSetters[f.field] = function(v) {
            input.value = String(v == null ? '' : v);
            save(f.field, input.value);
            refreshPreview();
          };
        } else {
          // An inline box reads on one line and opens to its whole text while
          // it is edited, or from its arrow, at no less than its usual rows
          // (uiExpandingLine). A long document uses the preview above instead,
          // read in place rather than one line at a time.
          var xlineMore = window.uiExpandingLine(input, {openRows: f.rows || 3});
          xlineRow = el('div', {class: 'ui-form-xline-row'});
          xlineRow.appendChild(input);
          xlineRow.appendChild(xlineMore);
        }
      } else if (t === 'select') {
        // Multi-select: the same control with `multiple` set, saving an ARRAY.
        // Plain HTML the component simply never exposed, and the alternative
        // for a field that legitimately takes several values was a second
        // component with its own endpoint contract.
        var multi = !!f.multiple;
        input = el('select', {class: 'ui-form-select' + (multi ? ' ui-form-multi' : '')});
        if (multi) input.multiple = true;
        // The stored value is a list in multi mode. Compared as strings so a
        // numeric id from JSON matches an option value that came through as
        // text, which is the same rule the single case already used.
        var selectedSet = {};
        if (multi && Array.isArray(initial)) {
          initial.forEach(function(v){ selectedSet[String(v)] = true; });
        }
        // An option with an action (o.action) is a command, not a choice:
        // it carries a value no real option has, and picking it runs the
        // action and puts the select back (selectAction below).
        var actionOpts = {};
        var mkOpt = function(o) {
          // An indented option (o.indent) sits under the one before it: a
          // native option takes no styling, so the nesting is drawn in its
          // text, in spaces that are not collapsed and a mark.
          var lead = o.indent > 0 ? new Array(o.indent * 3 + 1).join('\u00a0') + '\u21b3 ' : '';
          if (o.action && !multi) {
            var key = selectActionKey(o);
            actionOpts[key] = o;
            return el('option', {value: key}, [lead + (o.label || o.value)]);
          }
          var opt = el('option', {value: o.value}, [lead + (o.label || o.value)]);
          if (multi ? selectedSet[String(o.value)] : String(initial) === String(o.value)) opt.selected = true;
          return opt;
        };
        // A stored value with no option left. Options come from a LIVE
        // set — the steps a machine has, the appliances a workspace can
        // include — and things leave those sets. Without this the
        // control silently shows its first option while the record
        // still says something else: a form that lies about its own
        // value, and no way to clear what it will not show.
        (function() {
          var cur = initial;
          // Multi mode keeps its own vanished-value handling below; this
          // branch is about the single stored scalar.
          if (multi) return;
          if (cur == null || cur === '') return;
          if ((f.options || []).some(function(o) { return String(o.value) === String(cur); })) return;
          var gone = el('option', {value: String(cur)}, [String(cur) + ', no longer available']);
          gone.selected = true;
          input.appendChild(gone);
        })();
        // When any option carries a non-empty `group`, nest options under
        // optgroup labels so long lists (e.g. timezones by region) read as
        // sections. Bare (no-group) options render first, in source order.
        var opts = f.options || [];
        var hasGroups = opts.some(function(o){ return o.group; });
        if (hasGroups) {
          var groupMap = {}, groupOrder = [];
          opts.forEach(function(o) {
            var g = o.group || '';
            if (!g) { input.appendChild(mkOpt(o)); return; }
            if (!groupMap[g]) { groupMap[g] = []; groupOrder.push(g); }
            groupMap[g].push(o);
          });
          groupOrder.forEach(function(g) {
            var og = document.createElement('optgroup');
            og.label = g;
            groupMap[g].forEach(function(o){ og.appendChild(mkOpt(o)); });
            input.appendChild(og);
          });
        } else {
          opts.forEach(function(o){ input.appendChild(mkOpt(o)); });
        }
        // Submit-mode + no initial value: the browser auto-selects
        // the first option visually but current[field] stays
        // undefined until the user changes the dropdown. Seed
        // current with the first option's value so a form that
        // accepts the default still ships a value on submit.
        if (!multi && (initial === undefined || initial === null || initial === '') &&
            f.options && f.options.length > 0 && !f.options[0].action) {
          current[f.field] = f.options[0].value;
        }
        var heldValue = input.value;
        // A multi-select saves the list of chosen values. NOT input.value,
        // which on a multiple select is just the first selection — the shape
        // that silently drops everything the user picked after the first.
        input.addEventListener('change', function() {
          if (!multi && actionOpts[input.value]) {
            var o = actionOpts[input.value];
            input.value = heldValue;
            selectAction(o, f);
            return;
          }
          if (!multi) { heldValue = input.value; save(f.field, input.value); return; }
          var vals = [];
          for (var mi = 0; mi < input.options.length; mi++) {
            if (input.options[mi].selected) vals.push(input.options[mi].value);
          }
          save(f.field, vals);
        });
      } else if (t === 'scale') {
        // An ordered choice drawn as a track: each option a stop, left to
        // right in the order given, the chosen one filled, its help line
        // under the track. For settings whose options are steps along one
        // line (how much a stronger model does, how loud an alert is),
        // where a dropdown hides the order the options stand in. Saves the
        // value like a select; on a phone the stops stack.
        input = el('div', {class: 'ui-form-scale-wrap'});
        var track = el('div', {class: 'ui-form-scale', role: 'radiogroup'});
        var about = el('div', {class: 'ui-form-help ui-form-scale-about'});
        var stops = [];
        var showScale = function(v) {
          var hit = null;
          stops.forEach(function(s) {
            var on = String(s.o.value) === String(v);
            s.b.classList.toggle('active', on);
            s.b.setAttribute('aria-checked', on ? 'true' : 'false');
            if (on) hit = s.o;
          });
          about.textContent = hit ? (hit.help || '') : '';
        };
        (f.options || []).forEach(function(o) {
          var b = el('button', {type: 'button', class: 'ui-seg', role: 'radio'}, [o.label || o.value]);
          b.addEventListener('click', function() {
            if (b.classList.contains('active')) return;
            showScale(o.value);
            save(f.field, o.value);
          });
          stops.push({o: o, b: b});
          track.appendChild(b);
        });
        input.appendChild(track);
        input.appendChild(about);
        showScale(initial == null || initial === '' ? ((f.options || [])[0] || {}).value : initial);
        fieldSetters[f.field] = function(v) { showScale(v); save(f.field, v); };
      } else if (t === 'toggle') {
        // iOS-style switch as a form field. Saves immediately on
        // change (no debounce) since toggles are discrete decisions.
        input = el('input', {type: 'checkbox', class: 'ui-switch'});
        // invert shows and writes the OPPOSITE of the stored value, for a
        // field whose storage is negative (no_network, hold_x, disabled).
        //
        // A page where some switches mean "on = allowed" and others mean "on =
        // forbidden" is where somebody flips the wrong one. The record keeps
        // the name it has, since renaming a stored bool inverts every existing
        // record; only what the reader sees and sets is turned round.
        var inv = !!f.invert;
        input.checked = inv ? !initial : !!initial;
        input.addEventListener('change', function(){
          save(f.field, inv ? !input.checked : input.checked);
        });
        // Layout: switch on the FAR LEFT (fixed), label flows to the
        // right of it (flex-grow), help (if any) on its own line
        // BELOW. Reads naturally as [decision-control] [what it
        // controls] — checkbox-style scan order. Switch stays
        // anchored at the left edge regardless of label / help
        // length, so a column of toggles aligns cleanly.
        // .ui-form-toggle-field adds extra top-padding for the
        // BR-above-style separation that other forms use.
        fieldWrap.classList.add('ui-form-toggle-field');
        var existingLabel = fieldWrap.firstChild;
        if (existingLabel && existingLabel.classList && existingLabel.classList.contains('ui-form-label')) {
          fieldWrap.removeChild(existingLabel);
          existingLabel.style.marginBottom = '0';
          existingLabel.style.flex = '1';
          existingLabel.style.cursor = 'pointer';
          // Clicking the label toggles the switch — preserves the
          // natural <label> behavior even when we restructure the DOM.
          existingLabel.addEventListener('click', function() { input.click(); });
          var headerRow = el('div', {style: 'display:flex;align-items:center;gap:0.7rem'},
                             [input, existingLabel]);
          fieldWrap.insertBefore(headerRow, fieldWrap.firstChild);
        } else {
          // No label — render just the switch left-aligned on its own row.
          var hdr = el('div', {style: 'display:flex;justify-content:flex-start'}, [input]);
          fieldWrap.appendChild(hdr);
        }
        toggleHandled = true;
      } else if (t === 'rows') {
        // Repeating rows — the shape every structured editor needs and
        // nothing here had: a list of small records, each with the same
        // declared sub-fields. Phase outputs, pipeline stage outputs,
        // action parameters, intake form fields: all of them were a JSON
        // textarea because this did not exist.
        //
        // Deliberately NOT a table component. A table renders records the
        // server owns; this edits an array that lives inside ONE field of
        // one record, and saves with it. The value is a plain array of
        // objects, so an endpoint keeps its natural shape.
        //
        // No drag-to-reorder. Order matters here (it is the order the
        // fields are declared in) but ↑↓ is keyboard-reachable, works on
        // a phone, and cannot drop a row somewhere nobody meant.
        var cols = Array.isArray(f.columns) ? f.columns : [];
        // Set once the add button exists; every redraw and save re-reads it.
        var syncAddBlocked = function() {};
        var rowsVal = Array.isArray(initial) ? initial.map(function(r) {
          return (r && typeof r === 'object') ? JSON.parse(JSON.stringify(r)) : {};
        }) : [];
        input = el('div', {class: 'ui-rows'});
        // Column headers. A repeating row of bare controls is a puzzle
        // without them — a select, a text box and a checkbox side by
        // side say nothing about which is which, and the title
        // attribute each cell carries is a tooltip, not a label.
        // Rendered only when the caller named its columns, so an
        // unlabelled rows field is untouched, and only over the cells
        // that share the top line (an own_line cell labels itself).
        // Hidden while the list is empty: headers over "None yet" are a
        // table of nothing (drawRows shows them with the first row).
        var headRow = null;
        if (cols.some(function(c) { return c.label && !c.own_line; })) {
          headRow = el('div', {class: 'ui-rows-head'});
          cols.forEach(function(c) {
            if (c.own_line) return;
            headRow.appendChild(el('div', {
              style: 'flex:' + (c.width || 1) + ';min-width:0',
              text: c.label || '',
            }));
          });
          // The row's own controls sit in a fixed-width cell at the end;
          // the header reserves the same, or every column under it is
          // narrower than its label by a share of that width.
          headRow.appendChild(el('div', {class: 'ui-rows-head-spacer'}));
          input.appendChild(headRow);
        }
        var body = el('div', {});
        input.appendChild(body);

        // rowMissing lists the required cells a row has not filled in yet,
        // among the ones it shows. A row still missing one is not saved: on
        // a form that saves as you go, sending it would have the server
        // refuse the row while the person is still filling it in, the
        // moment they tab from its first box to its second.
        function cellFilled(v) {
          return v !== undefined && v !== null && String(v).trim() !== '' && v !== false;
        }
        function rowMissing(r) {
          return cols.filter(function(c) {
            return c.required && !cellHidden(c, r) && !cellFilled(r[c.field]);
          }).map(function(c) { return c.label || c.field; });
        }
        function persistRows() {
          // Drop rows where every declared column is blank. A row someone
          // added and walked away from is not data, and saving it makes
          // the next validation complain about a field nobody filled in.
          // And rows still missing a required cell, which wait (rowMissing).
          var clean = rowsVal.filter(function(r) {
            return cols.some(function(c) { return cellFilled(r[c.field]); }) && rowMissing(r).length === 0;
          });
          save(f.field, clean);
          syncAddBlocked();
        }

        // rowConditions: whether any column's visibility or lockedness
        // depends on the row's own values, in which case editing a cell
        // has to redraw the row rather than leave a stale one on screen.
        var rowConditions = cols.some(function(c) { return c.hide_when || c.show_when || c.lock_when; });
        // A column's ShowWhen is honoured per row, as HideWhen's inverse:
        // it used to be ignored on columns, so a condition an author wrote
        // did nothing and every cell showed on every row.
        function cellHidden(c, row) {
          return (c.hide_when && matchesWhen(c.hide_when, row)) ||
                 (c.show_when && !matchesWhen(c.show_when, row));
        }
        // rowShape is what those conditions currently SAY about one row:
        // which cells are hidden, which are locked. Comparing it before
        // and after a change separates a redraw from a no-op — a row
        // whose shape did not move must not be rebuilt, or committing a
        // cell would yank the control the person just tabbed into.
        function rowShape(row) {
          if (!rowConditions) return '';
          return cols.map(function(c) {
            return (cellHidden(c, row) ? 'h' : '-') +
                   (c.lock_when && matchesWhen(c.lock_when, row) ? 'l' : '-');
          }).join('');
        }

        function drawRows() {
          body.innerHTML = '';
          syncAddBlocked();
          if (headRow) headRow.style.display = rowsVal.length ? '' : 'none';
          if (rowsVal.length === 0) {
            body.appendChild(el('div', {
              style: 'color:var(--text-mute);font-style:italic;font-size:var(--fs-xs, 0.78rem);padding:0.3rem 0',
              text: f.placeholder || '(none yet)',
            }));
          }
          rowsVal.forEach(function(row, idx) {
            var cells = [], wide = [];
            // What this row looked like when it was drawn. Every cell
            // commits through the closure below, so a change that flips
            // a condition redraws and one that does not costs nothing.
            var shapeAtDraw = rowShape(row);
            // The row says it is not saved yet while a required cell is
            // empty, and stops saying so the moment it is filled.
            var waitNote = el('div', {class: 'ui-rows-waiting'});
            var syncWait = function() {
              var gone = rowMissing(row);
              var started = cols.some(function(c) { return cellFilled(row[c.field]); });
              waitNote.textContent = gone.length && started ? 'Not saved until ' + gone.join(' and ') + (gone.length > 1 ? ' are' : ' is') + ' filled in.' : '';
              waitNote.style.display = waitNote.textContent ? '' : 'none';
            };
            syncWait();
            function commit() {
              persistRows();
              syncWait();
              if (rowShape(row) !== shapeAtDraw) drawRows();
            }
            cols.forEach(function(c) {
              var ctl, extra = null;
              // Row-scoped conditions. A cell that cannot apply to THIS
              // row should not be a control somebody can change and be
              // ignored for — the setting that silently does nothing is
              // worse than the setting that is not offered.
              if (cellHidden(c, row)) {
                // A hidden top-line cell still holds its column open, so
                // rows stay aligned under the headers; a hidden own_line
                // cell simply has no line.
                if (!c.own_line) {
                  cells.push(el('div', {style: 'flex:' + (c.width || 1) + ';min-width:0'}));
                }
                return;
              }
              if (c.lock_when && matchesWhen(c.lock_when, row)) {
                // Settled: shown as what it is, with the caller's own
                // label for it when there is one, and no way to edit it
                // into something else.
                var shown = String(row[c.field] === undefined || row[c.field] === null ? '' : row[c.field]);
                (c.options || []).forEach(function(o) {
                  if (o && typeof o === 'object' && String(o.value) === shown && o.label) {
                    shown += ' - ' + o.label;
                  }
                });
                ctl = el('div', {
                  style: 'padding:0.35rem 0.1rem;font-size:var(--fs-sm, 0.85rem);color:var(--text-mute)',
                  text: shown,
                });
                ctl.title = c.help || c.label || c.field;
                cells.push(el('div', {style: 'flex:' + (c.width || 1) + ';min-width:0'}, [ctl]));
                return;
              }
              if (c.type === 'combo') {
                // A text box with a wheel on it: type your own value, or
                // pick one the caller already knows about. Native
                // <datalist>, so it behaves like the browser's own
                // autofill and needs no popup, no outside-click handling
                // and no keyboard nav of ours.
                var listId = 'ui-combo-' + (++comboSeq);
                ctl = el('input', {
                  type: 'text', class: 'ui-input', list: listId,
                  placeholder: c.placeholder || c.label || c.field,
                });
                extra = el('datalist', {id: listId});
                (c.options || []).forEach(function(o) {
                  var val = (o && typeof o === 'object') ? o.value : o;
                  var lab = (o && typeof o === 'object') ? (o.label || o.value) : o;
                  var opt = el('option', {value: String(val)});
                  // The label is the hint beside the value, which is the
                  // whole reason to offer a wheel rather than a bare list.
                  if (String(lab) !== String(val)) opt.setAttribute('label', String(lab));
                  extra.appendChild(opt);
                });
                ctl.value = row[c.field] === undefined || row[c.field] === null ? '' : String(row[c.field]);
                ctl.addEventListener('input', function() { row[c.field] = ctl.value; });
                ctl.addEventListener('change', function() { row[c.field] = ctl.value; commit(); });
                ctl.addEventListener('blur', commit);
              } else if (c.type === 'select') {
                ctl = el('select', {class: 'ui-input'});
                (c.options || []).forEach(function(o) {
                  var val = (o && typeof o === 'object') ? o.value : o;
                  var lab = (o && typeof o === 'object') ? (o.label || o.value) : o;
                  var opt = el('option', {value: String(val), text: String(lab)});
                  if (String(row[c.field] || '') === String(val)) opt.selected = true;
                  ctl.appendChild(opt);
                });
                ctl.addEventListener('change', function() {
                  row[c.field] = ctl.value;
                  commit();
                });
              } else if (c.type === 'toggle' || c.type === 'checkbox') {
                ctl = el('input', {type: 'checkbox'});
                ctl.checked = !!row[c.field];
                ctl.addEventListener('change', function() {
                  row[c.field] = ctl.checked;
                  commit();
                });
              } else if (c.type === 'sections') {
                // A DOCUMENT in a cell: its first lines, and an Edit that
                // opens the same Outline / Raw editor a sections field has,
                // in a modal. A row can then hold a whole set of
                // instructions without the row turning into the document.
                var docVal = row[c.field] === undefined || row[c.field] === null ? '' : String(row[c.field]);
                var docPrev = el('div', {class: 'ui-rows-doc-preview'});
                var showDocPrev = function() {
                  var empty = docVal.trim() === '';
                  docPrev.textContent = empty ? (c.placeholder || 'Empty: use Edit to add.') : docVal;
                  docPrev.classList.toggle('empty', empty);
                };
                showDocPrev();
                var docEdit = el('button', {type: 'button', class: 'ui-form-suggest-btn'}, ['✎ Edit']);
                docEdit.addEventListener('click', function() {
                  window.uiOpenDocEditor({
                    title: c.label || 'Edit', subtitle: c.help || undefined, value: docVal,
                    specs: c.sections, allowFree: c.sections_allow_free !== false, level: c.sections_level,
                    onSave: function(text) { docVal = text; row[c.field] = text; showDocPrev(); commit(); },
                  });
                });
                ctl = el('div', {class: 'ui-rows-doc'}, [docPrev, docEdit]);
              } else if (c.type === 'textarea') {
                // A cell that holds an INSTRUCTION rather than a label.
                // A single-line input teaches people to write three words;
                // when the value is meant to be a directive, the box has
                // to look like somewhere a directive goes. Grows with its
                // content so a long one is readable without a scrollbar
                // inside a table row.
                ctl = el('textarea', {
                  class: 'ui-input',
                  rows: String(c.rows || 2),
                  placeholder: c.placeholder || c.label || c.field,
                  style: 'resize:vertical;min-height:2.6rem;line-height:1.45',
                });
                ctl.value = row[c.field] === undefined || row[c.field] === null ? '' : String(row[c.field]);
                ctl.addEventListener('input', function() {
                  row[c.field] = ctl.value;
                  ctl.style.height = 'auto';
                  ctl.style.height = Math.min(ctl.scrollHeight, 260) + 'px';
                });
                ctl.addEventListener('blur', commit);
              } else {
                ctl = el('input', {
                  type: c.type === 'number' ? 'number' : (c.type === 'password' ? 'password' : 'text'),
                  class: 'ui-input',
                  placeholder: c.placeholder || c.label || c.field,
                });
                // A password cell is masked, and kept out of the browser's
                // saved logins (it is a value for something else).
                if (c.type === 'password') ctl.setAttribute('autocomplete', 'new-password');
                // A list held in a text cell (a field's choices) reads as one
                // comma-separated line; the server splits it back.
                var cellVal = row[c.field];
                ctl.value = cellVal === undefined || cellVal === null ? '' : (Array.isArray(cellVal) ? cellVal.join(', ') : String(cellVal));
                ctl.addEventListener('input', function() {
                  // An emptied number box is empty, not 0: a required
                  // number left blank must read as missing, not as zero.
                  row[c.field] = c.type === 'number' ? (ctl.value === '' ? '' : Number(ctl.value)) : ctl.value;
                });
                // Commit on blur rather than per keystroke: a row edit is
                // a whole-array save, and one POST per character would be
                // both noisy and a race with the next keystroke.
                ctl.addEventListener('blur', commit);
              }
              ctl.title = c.help || c.label || c.field;
              if (c.own_line) {
                // Full width, on a line of its own, with its label above
                // it: a cell holding an instruction cannot share a line
                // with the short cells that identify the row without
                // squeezing every one of them.
                var block = el('div', {class: 'ui-rows-wide'});
                if (c.label) block.appendChild(el('div', {class: 'ui-rows-wide-label', text: c.label}));
                block.appendChild(ctl);
                if (extra) block.appendChild(extra);
                wide.push(block);
                return;
              }
              cells.push(el('div', {style: 'flex:' + (c.width || 1) + ';min-width:0'},
                           extra ? [ctl, extra] : [ctl]));
            });
            var move = function(to) {
              return function() {
                if (to < 0 || to >= rowsVal.length) return;
                var moved = rowsVal.splice(idx, 1)[0];
                rowsVal.splice(to, 0, moved);
                drawRows();
                persistRows();
              };
            };
            cells.push(el('div', {class: 'ui-rows-actions'}, [
              el('button', {type: 'button', class: 'ui-row-btn', title: 'Move up', onclick: move(idx - 1)}, ['↑']),
              el('button', {type: 'button', class: 'ui-row-btn', title: 'Move down', onclick: move(idx + 1)}, ['↓']),
              el('button', {
                type: 'button', class: 'ui-row-btn', title: 'Remove this row',
                onclick: function() { rowsVal.splice(idx, 1); drawRows(); persistRows(); },
              }, ['✕']),
            ]));
            var top = el('div', {style: 'display:flex;gap:0.35rem;align-items:center'}, cells);
            if (wide.length === 0) {
              top.style.marginBottom = '0.3rem';
              body.appendChild(top);
              body.appendChild(waitNote);
            } else {
              wide.push(waitNote);
              // A row that spans lines needs to read as ONE row, so it
              // gets a block of its own with a rule under it. Without
              // that, a three-line row and the next row's first line are
              // the same distance apart and nothing says where one ends.
              body.appendChild(el('div', {class: 'ui-rows-row'}, [top].concat(wide)));
            }
          });
        }
        // "+ Add", greyed while a row matches add_blocked_when: a list closed
        // by its last row says what to change rather than adding a row
        // nothing can reach.
        var addBtn = el('button', {
          type: 'button', class: 'ui-row-btn',
          style: 'margin-top:0.2rem',
          onclick: function() {
            if (addBtn.disabled) return;
            var blank = {};
            var first = rowsVal.length === 0;
            cols.forEach(function(c) {
              if (first && c.first_default) blank[c.field] = c.first_default;
              else if (c.default) blank[c.field] = c.default;
              else blank[c.field] = c.type === 'toggle' || c.type === 'checkbox' ? false : '';
            });
            rowsVal.push(blank);
            drawRows();
            // No save here: an empty row is not data yet, and persisting
            // it would make validation complain about a field the person
            // has not reached.
          },
        }, [f.add_label || '+ Add']);
        var addNote = el('div', {class: 'ui-rows-add-note'});
        addNote.style.display = 'none';
        syncAddBlocked = function() {
          var blocked = !!f.add_blocked_when && rowsVal.some(function(r) { return matchesWhen(f.add_blocked_when, r); });
          addBtn.disabled = blocked;
          addBtn.title = blocked ? (f.add_blocked_note || '') : '';
          addNote.textContent = blocked ? (f.add_blocked_note || '') : '';
          addNote.style.display = blocked && f.add_blocked_note ? '' : 'none';
        };
        drawRows();
        input.appendChild(addBtn);
        input.appendChild(addNote);
        // A value set from outside (✨ Suggest): an array of rows, or a JSON
        // string of one. Without a setter a rows field offered no Suggest,
        // which quietly dropped it from any field that became a list.
        fieldSetters[f.field] = function(v) {
          var next = v;
          if (typeof next === 'string') {
            try { next = JSON.parse(next); } catch (_) { return; }
          }
          if (!Array.isArray(next)) return;
          rowsVal = next.map(function(r) {
            return (r && typeof r === 'object') ? JSON.parse(JSON.stringify(r)) : {};
          });
          drawRows();
          persistRows();
        };
      } else if (t === 'tags') {
        // Tag-style array editor — values render as compact chips
        // with × removers, plus an inline input that accepts new
        // entries (Enter or blur commits). Saves the field as a
        // pure JSON array, so endpoints can keep their natural
        // shape ({keywords:[...]}) instead of round-tripping
        // through a newline-joined string. Compact horizontal flow
        // matches the legacy autoblog keyword UI.
        input = el('div', {class: 'ui-tags'});
        var values = Array.isArray(initial) ? initial.slice() : [];
        function persistTags() {
          // Drop empties + dedup (case-insensitive). Avoid noisy
          // duplicate saves — only POST when the array actually
          // changed from the loaded record.
          var clean = [];
          var seen = {};
          values.forEach(function(v) {
            var t = String(v || '').trim();
            if (!t) return;
            var k = t.toLowerCase();
            if (seen[k]) return;
            seen[k] = true;
            clean.push(t);
          });
          var prev = Array.isArray(current[f.field]) ? current[f.field] : [];
          var changed = prev.length !== clean.length;
          for (var i = 0; !changed && i < clean.length; i++) {
            if (prev[i] !== clean[i]) changed = true;
          }
          if (changed) save(f.field, clean);
        }
        function renderTags() {
          input.innerHTML = '';
          if (!values.length) {
            input.appendChild(el('div', {class: 'ui-tags-empty'}, [f.placeholder || 'No tags yet: add one below.']));
          }
          values.forEach(function(v, idx) {
            var chip = el('span', {class: 'ui-tag'});
            chip.appendChild(document.createTextNode(v));
            var del = el('button', {class: 'ui-tag-del', type: 'button', title: 'Remove'}, ['×']);
            del.addEventListener('click', function() {
              values.splice(idx, 1);
              renderTags();
              persistTags();
            });
            chip.appendChild(del);
            input.appendChild(chip);
          });
          var addInput = el('input', {type: 'text', class: 'ui-tag-input',
            placeholder: f.add_placeholder || 'Add tag...'});
          function commit() {
            var v = addInput.value.trim();
            if (!v) return;
            // Clear the value BEFORE renderTags rebuilds the DOM.
            // Without this, the now-orphan addInput's blur listener
            // (triggered as renderTags rips the input out of the
            // DOM) re-fires commit() on the still-populated value
            // and the tag gets added twice. Clearing first means
            // the orphan blur sees an empty value and early-returns.
            addInput.value = '';
            values.push(v);
            renderTags();
            persistTags();
            // Re-find the input — renderTags rebuilt the DOM.
            var fresh = input.querySelector('.ui-tag-input');
            if (fresh) fresh.focus();
          }
          addInput.addEventListener('keydown', function(ev) {
            if (ev.key === 'Enter') {
              ev.preventDefault();
              commit();
            }
          });
          addInput.addEventListener('blur', commit);
          input.appendChild(addInput);
        }
        renderTags();
        // Suggest/template setter: accept an array (preferred) or a
        // comma/newline-separated string, rebuild the chips, and persist.
        fieldSetters[f.field] = function(v) {
          if (Array.isArray(v)) {
            values = v.map(function(x) { return String(x); });
          } else {
            values = String(v == null ? '' : v).split(/[,\n]/).map(function(x) { return x.trim(); }).filter(Boolean);
          }
          renderTags();
          persistTags();
        };
      } else if (t === 'rules') {
        // Rules-list editor — each line of the underlying string field
        // becomes a removable list item, with "+ Add rule" appending a
        // new empty input. Saves on blur as the joined text. Strips
        // common bullet/number prefixes ("1. ", "2.", "- ", "* ") on
        // load so existing free-form rules don't double-prefix.
        input = el('div', {class: 'ui-rules'});
        var rules = parseRules(String(initial));
        // Per-row modes (FormField.RowModes): each line carries its mode as a
        // leading marker. The input shows the rule without it; the picker
        // owns it. Without modes these are identities.
        var rowModes = (f.row_modes && f.row_modes.length) ? f.row_modes : null;
        // Per-row tags (FormField.RowTags) are kept at the front of the line
        // beside the mode marker, and shown as chips rather than in the input.
        var rowTags = (f.row_tags && f.row_tags.prefix) ? f.row_tags : null;
        function ruleParts(line) {
          if (rowTags) { return uiRuleParts(line, rowModes, rowTags.prefix); }
          var m = rowModes ? uiRuleModeOf(line, rowModes) : {mode: 0, body: line};
          return {mode: m.mode, tags: [], body: m.body};
        }
        function ruleLine(mode, tags, body) {
          if (rowTags) { return uiRuleLine(mode, tags, body, rowModes, rowTags.prefix); }
          return rowModes ? uiRuleModeLine(mode, body, rowModes) : body;
        }
        function ruleBody(line) { return ruleParts(line).body; }
        function ruleMode(line) { return ruleParts(line).mode; }
        function withBody(line, body) { var p = ruleParts(line); return ruleLine(p.mode, p.tags, body); }
        function persist() {
          var joined = rules.filter(function(r){ return ruleBody(r).trim() !== ''; }).join('\n');
          if (current[f.field] !== joined) save(f.field, joined);
        }
        // One rule, full size, with a composer that asks for a rewrite. Replaces
        // the list in place and puts it back on Done, so nothing nests.
        function renderRuleEditor(idx) {
          input.innerHTML = '';
          var box = el('div', {class: 'ui-rules-edit'});
          // While this editor is up, the hosting modal's Close and Escape come
          // back to the list rather than dismissing everything.
          box.setAttribute('data-ui-modal-back', '1');
          box.__uiModalBack = function() { renderRules(); };
          var ta = el('textarea', {class: 'ui-rules-edit-ta', placeholder: 'The rule...'});
          ta.value = ruleBody(rules[idx] || '');
          box.appendChild(ta);

          if (f.suggest_url) {
            var ask = el('div', {class: 'ui-rules-edit-ask'});
            var askIn = el('input', {type: 'text', class: 'ui-rules-edit-askin',
              placeholder: 'Describe the change, e.g. also allow it in quoted text'});
            var askBtn = el('button', {class: 'ui-rules-edit-suggest', type: 'button'}, ['✨ Suggest changes']);
            function askFor() {
              var msg = (askIn.value || '').trim();
              if (!msg) { return; }
              askBtn.disabled = true; askBtn.textContent = 'Thinking...';
              fetch(f.suggest_url, {
                method: 'POST', headers: {'Content-Type': 'application/json'},
                body: JSON.stringify({
                  name: f.field, section: f.label || '', message: msg,
                  draft: ta.value, assist_prompt: f.assist_prompt || '',
                }),
              }).then(function(r){ return r.json(); }).then(function(d) {
                askBtn.disabled = false; askBtn.textContent = '✨ Suggest changes';
                var next = (d && (d.value || d.reply) || '').trim();
                if (!next) { showToast('No suggestion came back'); return; }
                // Into the box, not straight onto the rule: a suggestion is a
                // draft and Done is still what commits it.
                ta.value = next; askIn.value = ''; ta.focus();
              }).catch(function(err) {
                askBtn.disabled = false; askBtn.textContent = '✨ Suggest changes';
                showToast('Suggest failed: ' + (err && err.message || err));
              });
            }
            askIn.addEventListener('keydown', function(ev) {
              if (ev.key === 'Enter') { ev.preventDefault(); askFor(); }
            });
            askBtn.addEventListener('click', askFor);
            ask.appendChild(askIn); ask.appendChild(askBtn);
            box.appendChild(ask);
          }

          var bar = el('div', {class: 'ui-rules-edit-bar'});
          var done = el('button', {class: 'ui-rules-edit-done', type: 'button'}, ['Done']);
          done.addEventListener('click', function() {
            rules[idx] = withBody(rules[idx], ta.value.replace(/\s+/g, ' ').trim());
            persist();
            renderRules();
          });
          var cancel = el('button', {class: 'ui-rules-edit-cancel', type: 'button'}, ['Cancel']);
          cancel.addEventListener('click', function(){ renderRules(); });
          bar.appendChild(cancel); bar.appendChild(done);
          box.appendChild(bar);

          input.appendChild(box);
          ta.focus();
        }
        // setRuleMode puts row idx in mode mi with the text typed, its tags kept.
        function setRuleMode(idx, mi, body) {
          rules[idx] = ruleLine(mi, ruleParts(rules[idx]).tags, body);
        }
        // ruleTagsBox is a row's tags: a chip each, which removes it, and a
        // picker that adds one of the choices not on the row yet. A tag that
        // is not among the choices is kept and flagged as not available.
        function ruleTagsBox(idx, ti) {
          var p = ruleParts(rules[idx]);
          var labels = {};
          (rowTags.choices || []).forEach(function(c) { labels[c.value] = c.label || c.value; });
          var box = el('span', {class: 'ui-rules-tags'});
          function setTags(next) {
            rules[idx] = ruleLine(ruleParts(rules[idx]).mode, next, ti.value);
            persist();
            renderRules();
          }
          p.tags.forEach(function(t) {
            var gone = !(t in labels);
            var chip = el('button', {type: 'button', class: 'ui-rules-tag' + (gone ? ' ui-rules-tag-gone' : '')},
              [rowTags.prefix + t + (gone ? ' (not available)' : '') + ' \u00d7']);
            chip.title = (gone ? t + ' is not one that can be picked here. ' : (labels[t] !== t ? labels[t] + '. ' : '')) + 'Click to remove it from this row.';
            chip.addEventListener('click', function() { setTags(p.tags.filter(function(x) { return x !== t; })); });
            box.appendChild(chip);
          });
          var sel = el('select', {class: 'ui-rules-mode ui-rules-tag-add'});
          sel.appendChild(el('option', {value: ''}, [p.tags.length ? (rowTags.add || '+ add') : (rowTags.none || 'none')]));
          (rowTags.choices || []).forEach(function(c) {
            if (p.tags.indexOf(c.value) < 0) { sel.appendChild(el('option', {value: c.value}, [c.label || c.value])); }
          });
          sel.value = '';
          if (!p.tags.length && rowTags.help) { sel.title = rowTags.help; }
          sel.addEventListener('change', function() {
            if (sel.value) { setTags(p.tags.concat([sel.value])); }
          });
          box.appendChild(sel);
          return box;
        }
        function renderRules() {
          input.innerHTML = '';
          if (!rules.length) {
            input.appendChild(el('div', {class: 'ui-rules-empty'}, [f.placeholder || 'No rules yet: add one below.']));
          }
          rules.forEach(function(r, idx) {
            var row = el('div', {class: 'ui-rules-row'});
            var num = el('span', {class: 'ui-rules-num'}, [String(idx + 1) + '.']);
            var ti = el('input', {type: 'text', class: 'ui-rules-input', value: ruleBody(r), placeholder: 'rule...'});
            ti.addEventListener('blur', function() {
              rules[idx] = withBody(rules[idx], ti.value);
              persist();
            });
            ti.addEventListener('keydown', function(ev) {
              if (ev.key === 'Enter') {
                ev.preventDefault();
                rules[idx] = withBody(rules[idx], ti.value);
                rules.splice(idx + 1, 0, '');
                renderRules();
                persist();
                var inputs = input.querySelectorAll('.ui-rules-input');
                if (inputs[idx + 1]) inputs[idx + 1].focus();
              }
            });
            var edit = null;
            if (f.row_editor) {
              // ✎ is the pencil this codebase already uses for "edited" badges.
              edit = el('button', {class: 'ui-rules-edit-btn', title: 'Edit this rule', type: 'button'}, ['✎']);
              edit.addEventListener('click', function() {
                rules[idx] = withBody(rules[idx], ti.value); // keep an in-progress edit
                renderRuleEditor(idx);
              });
            }
            var del = el('button', {class: 'ui-rules-del', title: 'Remove this rule', type: 'button'}, ['×']);
            del.addEventListener('click', function() {
              rules.splice(idx, 1);
              renderRules();
              persist();
            });
            row.appendChild(num);
            row.appendChild(ti);
            if (rowTags) { row.appendChild(ruleTagsBox(idx, ti)); }
            if (rowModes) {
              var modeSel = el('select', {class: 'ui-rules-mode'});
              rowModes.forEach(function(m, mi) {
                modeSel.appendChild(el('option', {value: String(mi)}, [m.label || m.marker || 'default']));
              });
              modeSel.value = String(ruleMode(r));
              modeSel.title = rowModes[ruleMode(r)].help || '';
              modeSel.addEventListener('change', function() {
                var mi = parseInt(modeSel.value, 10) || 0;
                setRuleMode(idx, mi, ti.value);
                modeSel.title = rowModes[mi].help || '';
                persist();
              });
              row.appendChild(modeSel);
            }
            // Edit immediately before remove: the destructive control stays
            // last, where a mis-aimed click is least likely to land on it.
            if (edit) { row.appendChild(edit); }
            row.appendChild(del);
            input.appendChild(row);
          });
          // AddLabel names what the list holds, when it is not rules.
          var addBtn = el('button', {class: 'ui-rules-add', type: 'button'}, [f.add_label || '+ Add rule']);
          addBtn.addEventListener('click', function() {
            rules.push('');
            renderRules();
            var inputs = input.querySelectorAll('.ui-rules-input');
            var last = inputs[inputs.length - 1];
            if (last) last.focus();
          });
          input.appendChild(addBtn);
        }
        renderRules();
        // Suggest setter: accept a string (newline-separated) and
        // rebuild the rules list from scratch. parseRules strips
        // bullet/number prefixes, which is what we want for an
        // AI-generated reply that might lead each line with "- ".
        fieldSetters[f.field] = function(v) {
          rules = parseRules(String(v));
          renderRules();
          persist();
        };
      } else if (t === 'sections') {
        // Structured markdown editor — the field's ONE markdown string
        // presented as an outline of headed blocks, each edited as prose
        // or as a +/- list. Parsing and serialization live in
        // 05_form_sections.js; this branch only wires the editor to the
        // form's save path and offers the raw escape hatch.
        input = el('div', {class: 'ui-sections'});
        var secInitial = String(initial == null ? '' : initial);
        var secEditor = buildSectionsEditor({
          specs: f.sections || [],
          allowFree: !!f.sections_allow_free,
          level: f.sections_level || 2,
          initial: secInitial,
          onChange: function(text, immediate) {
            if (immediate) {
              clearTimeout(debounceTimers[f.field]);
              if (current[f.field] !== text) save(f.field, text);
            } else {
              debounced(f.field, text);
            }
          },
          // Per-section suggestion reuses the field's own suggest
          // endpoint, adding the section name to the payload. Asking for
          // one section beats regenerating the whole document: the parts
          // already working survive untouched.
          onSuggest: f.suggest_url ? function(title, body, apply) {
            openAssist(f, title, body, apply);
          } : null,
        });
        // Raw view — the outline can only model shapes it knows, so
        // there is always a way to see and edit the exact stored text.
        // Switching views hands the current value across, so neither
        // side can go stale.
        var secRaw = el('textarea', {
          class: 'ui-form-textarea ui-sections-raw',
          rows: String(f.rows || 12), placeholder: f.placeholder || '',
        });
        secRaw.value = secInitial;
        secRaw.style.display = 'none';
        secRaw.addEventListener('input', function() { debounced(f.field, secRaw.value); });
        secRaw.addEventListener('blur', function() {
          clearTimeout(debounceTimers[f.field]);
          if (current[f.field] !== secRaw.value) save(f.field, secRaw.value);
        });

        var secViewRow = el('div', {class: 'ui-sections-viewrow'});
        var secOutlineBtn = el('button', {type: 'button', class: 'ui-sections-view on'}, ['Markdown']);
        var secRawBtn = el('button', {type: 'button', class: 'ui-sections-view'}, ['Raw']);
        // Whole-document assist, RAW MODE ONLY. In the outline the ✨
        // lives per section, because that is where a targeted revision
        // is possible; raw mode has no sections to hang one on, and the
        // user is deliberately working on the document as a whole there,
        // so the whole-document draft is the affordance that matches.
        var secAssistBtn = null;
        if (f.suggest_url) {
          secAssistBtn = el('button', {
            type: 'button', class: 'ui-sections-view',
            title: 'Draft the whole document with assistance',
          }, ['✨ Draft']);
          secAssistBtn.style.display = 'none';
          secAssistBtn.addEventListener('click', function() {
            openAssist(f, '', secRaw.value, function(text) {
              var setter = fieldSetters[f.field];
              if (setter) setter(text);
            });
          });
        }
        secOutlineBtn.addEventListener('click', function() {
          if (secOutlineBtn.classList.contains('on')) return;
          secEditor.setValue(secRaw.value);
          secEditor.node.style.display = '';
          secRaw.style.display = 'none';
          secOutlineBtn.classList.add('on');
          secRawBtn.classList.remove('on');
          if (secAssistBtn) secAssistBtn.style.display = 'none';
        });
        secRawBtn.addEventListener('click', function() {
          if (secRawBtn.classList.contains('on')) return;
          secRaw.value = secEditor.getValue();
          secRaw.style.display = '';
          secEditor.node.style.display = 'none';
          secRawBtn.classList.add('on');
          secOutlineBtn.classList.remove('on');
          if (secAssistBtn) secAssistBtn.style.display = '';
        });
        if (secAssistBtn) secViewRow.appendChild(secAssistBtn);
        secViewRow.appendChild(secOutlineBtn);
        secViewRow.appendChild(secRawBtn);

        var secBodyHost = el('div', {class: 'ui-sections-editing'});
        secBodyHost.appendChild(secViewRow);
        secBodyHost.appendChild(secEditor.node);
        secBodyHost.appendChild(secRaw);

        // Reading posture: the field shows the finished document, rendered,
        // and only becomes an editor on Edit. A prompt is read far more
        // often than it is restructured, and the outline's controls are
        // noise while you are just checking what the thing says.
        var secPreview = el('div', {class: 'ui-sections-preview'});
        secPreview.style.maxHeight = ((f.rows || 12) * 1.5) + 'rem';
        function secText() {
          return secRawBtn.classList.contains('on') ? secRaw.value : secEditor.getValue();
        }
        function refreshSecPreview() {
          var v = secText();
          if (v.trim() === '') {
            secPreview.classList.remove('ui-md');
            secPreview.classList.add('empty');
            secPreview.textContent = f.placeholder || 'Empty: use Edit to add.';
            return;
          }
          secPreview.classList.remove('empty');
          secPreview.classList.add('ui-md');
          // mdToHTML, NOT uiRenderMarkdown: that wrapper runs the display
          // boundary passes (em-dash swap, meta-tag strip) which exist for
          // model output shown to a reader. This preview stands in for a
          // value the user is editing, so it has to show what is actually
          // stored — a preview that quietly differs from the saved text
          // is worse than no preview.
          secPreview.innerHTML = mdToHTML(v);
        }

        // f.inline forces the editor permanently open, matching the same
        // flag on a textarea field.
        if (f.inline) {
          input.appendChild(secBodyHost);
        } else {
          input.appendChild(secPreview);
          input.appendChild(secBodyHost);
          secBodyHost.style.display = 'none';
          refreshSecPreview();
          // Rides in the suggest row so Suggest and Edit sit together,
          // exactly as they do for an expanded textarea.
          expandEditBtn = el('button', {type: 'button', class: 'ui-form-suggest-btn'}, ['✎ Edit']);
          expandEditBtn.addEventListener('click', function() {
            var editing = secBodyHost.style.display !== 'none';
            if (editing) {
              refreshSecPreview();
              secBodyHost.style.display = 'none';
              secPreview.style.display = '';
              expandEditBtn.textContent = '✎ Edit';
            } else {
              secPreview.style.display = 'none';
              secBodyHost.style.display = '';
              expandEditBtn.textContent = '✓ Done';
            }
          });
        }

        // Suggest setter: a server-generated document replaces the whole
        // outline. Re-parsing means generated markdown lands as real
        // sections rather than one prose blob.
        fieldSetters[f.field] = function(v) {
          var text = String(v == null ? '' : v);
          secEditor.setValue(text);
          secRaw.value = text;
          refreshSecPreview();
          save(f.field, text);
        };
      } else if (t === 'cards') {
        // A single choice shown as cards: each option's label as its title and
        // its help under it, for a few choices worth reading side by side.
        // f.fills[value] sets other fields of this form when that option is
        // picked, through their own setters (the path a suggestion's extra
        // takes), so one pick stands for several answers that stay editable
        // one by one. f.shuffle labels a button that picks one at random.
        input = el('div', {class: 'ui-form-cards'});
        var cardOpts = (f.options || []).filter(function(o) { return o && String(o.value) !== ''; });
        var cardEls = [];
        var markCard = function(v) {
          cardEls.forEach(function(c) {
            var on = String(c.o.value) === String(v == null ? '' : v);
            c.el.classList.toggle('chosen', on);
            c.el.setAttribute('aria-pressed', on ? 'true' : 'false');
          });
        };
        var chooseCard = function(o) {
          markCard(o.value);
          save(f.field, o.value);
          var fills = f.fills && f.fills[o.value];
          if (fills && typeof fills === 'object') {
            Object.keys(fills).forEach(function(k) {
              var setter = fieldSetters[k];
              if (setter) setter(fills[k]);
            });
          }
        };
        var cardGrid = el('div', {class: 'ui-form-cards-grid'});
        cardOpts.forEach(function(o) {
          var card = el('button', {type: 'button', class: 'ui-form-card', 'aria-pressed': 'false'},
            [el('span', {class: 'ui-form-card-title'}, [o.label || o.value])]);
          if (o.help) card.appendChild(el('span', {class: 'ui-form-card-help'}, [o.help]));
          card.addEventListener('click', function() { chooseCard(o); });
          cardEls.push({el: card, o: o});
          cardGrid.appendChild(card);
        });
        input.appendChild(cardGrid);
        if (f.shuffle && cardOpts.length > 1) {
          var shuffleBtn = el('button', {type: 'button', class: 'ui-form-preset-chip ui-form-cards-shuffle'}, [f.shuffle]);
          shuffleBtn.addEventListener('click', function() {
            var cur = String(current[f.field] == null ? '' : current[f.field]);
            var pool = cardOpts.filter(function(o) { return String(o.value) !== cur; });
            chooseCard(pool[Math.floor(Math.random() * pool.length)]);
          });
          input.appendChild(shuffleBtn);
        }
        markCard(initial);
        fieldSetters[f.field] = function(v) {
          var o = cardOpts.filter(function(x) { return String(x.value) === String(v); })[0];
          if (o) { chooseCard(o); return; }
          markCard('');
          save(f.field, '');
        };
      } else if (t === 'checklist') {
        // Multi-select checkbox list. Persists as []string of checked
        // values. Options may carry "help" (subtitle below the label)
        // and "group" (rows under the same group sit beneath a header
        // — relies on options being pre-sorted by group; the renderer
        // does not re-bucket).
        input = el('div', {class: 'ui-checklist'});
        var initialArr = Array.isArray(initial) ? initial.slice() : [];
        // Same as the select above, and worse here: this control builds
        // what it saves by walking its OPTIONS, so a checked value that
        // has left the live set was invisible AND dropped by the next
        // save of any other box — a silent edit nobody asked for. Kept,
        // shown, and removable by unticking, which is the only one of
        // the three that is somebody's decision.
        var checkOpts = (f.options || []).slice();
        (function() {
          var known = {};
          checkOpts.forEach(function(o) { known[String(o.value)] = true; });
          initialArr.forEach(function(v) {
            if (known[String(v)]) return;
            known[String(v)] = true;
            checkOpts.push({value: v, label: String(v),
              help: 'no longer available: untick to remove it', group: 'No longer available'});
          });
        })();
        var selected = {};
        initialArr.forEach(function(v) { selected[String(v)] = true; });
        var countEl = el('span', {class: 'ui-checklist-count'});
        function refreshCount() {
          var n = 0, total = checkOpts.length;
          checkOpts.forEach(function(o) {
            if (selected[String(o.value)]) n++;
          });
          countEl.textContent = n + ' / ' + total + ' selected';
        }
        function persist() {
          var out = [];
          checkOpts.forEach(function(o) {
            if (selected[String(o.value)]) out.push(o.value);
          });
          refreshCount();
          refreshGroups();
          save(f.field, out);
        }
        var toolbar = el('div', {class: 'ui-checklist-toolbar'});
        // A filter, once the list is too long to scan. Matching is
        // against the value, the label and the help line, so "search"
        // finds search_web by either its name or what it says it does.
        // Checked state is untouched by filtering — hiding a row must
        // never uncheck it, or narrowing the view would edit the data.
        var rowIndex = []; // {row, header, text}
        var filterBox = null;
        if (checkOpts.length > 15) {
          filterBox = el('input', {type: 'text', class: 'ui-input ui-checklist-filter',
            placeholder: 'Filter...', 'aria-label': 'Filter the list'});
          filterBox.style.cssText = 'flex:1;min-width:8rem;font-size:var(--fs-sm, 0.8rem);padding:0.2rem 0.5rem';
          filterBox.addEventListener('input', function() {
            var q = filterBox.value.trim().toLowerCase();
            rowIndex.forEach(function(e) {
              e.row.style.display = (!q || e.text.indexOf(q) >= 0) ? '' : 'none';
            });
            // A group with nothing under it is noise, not orientation — the
            // whole section goes, header and body together. And while a
            // query is live every surviving group opens: filtering to find
            // something and then having to open the group it is in is the
            // search done twice.
            groups.forEach(function(g) {
              var any = g.entries.some(function(en) { return en.row.style.display !== 'none'; });
              g.header.parentNode.style.display = any ? '' : 'none';
              if (any && q) setGroupOpen(g, true);
              if (!q) setGroupOpen(g, g.entries.some(function(en) { return selected[en.value]; }));
            });
          });
        }
        var allBtn = el('button', {type: 'button', class: 'ui-checklist-toolbtn'}, ['Select all']);
        var noneBtn = el('button', {type: 'button', class: 'ui-checklist-toolbtn'}, ['Clear']);
        // Both act on the rows the FILTER left standing. With no filter that
        // is all of them, the old behaviour; with one, "Select all" must not
        // check a hundred hidden rows the person never looked at.
        //
        // Collapsing deliberately does NOT count as hidden. A closed group is
        // a reading choice, and "collapse everything, press Select all,
        // nothing happens" would be a control quietly doing nothing.
        function eachVisible(fn) {
          rowIndex.forEach(function(e) {
            if (e.row.style.display !== 'none') fn(e);
          });
        }
        allBtn.addEventListener('click', function() {
          eachVisible(function(e) { selected[e.value] = true; e.cb.checked = true; });
          persist();
        });
        noneBtn.addEventListener('click', function() {
          eachVisible(function(e) { selected[e.value] = false; e.cb.checked = false; });
          persist();
        });
        toolbar.appendChild(allBtn);
        toolbar.appendChild(noneBtn);
        if (filterBox) toolbar.appendChild(filterBox);
        toolbar.appendChild(countEl);
        input.appendChild(toolbar);

        // A group is a TREE NODE: caret, tri-state master, name, count, and
        // a body holding its rows. One connected MCP server publishes dozens
        // of tools under its own name, so a flat list is a scroll where this
        // is a glance — and the same shape the agent Tools modal built by
        // hand in its own package, which is the sign it belonged here.
        //
        // Groups with something selected start OPEN, the rest closed. A
        // restriction you cannot see without opening something is the whole
        // failure this control came out of; a group you have not touched is
        // just noise until you go looking for it.
        var groups = []; // {header, body, caret, master, entries[], open}
        function refreshGroup(g) {
          var on = 0;
          g.entries.forEach(function(en) { if (selected[en.value]) on++; });
          if (g.master) {
            g.master.checked = on === g.entries.length && on > 0;
            g.master.indeterminate = on > 0 && on < g.entries.length;
          }
          if (g.count) g.count.textContent = on ? on + ' / ' + g.entries.length : '';
        }
        function refreshGroups() { groups.forEach(refreshGroup); }
        function setGroupOpen(g, open) {
          g.open = open;
          g.body.style.display = open ? '' : 'none';
          g.caret.textContent = open ? '▾' : '▸';
        }
        function makeGroup(name) {
          var caret = el('span', {class: 'ui-checklist-caret'}, ['▸']);
          var master = el('input', {type: 'checkbox', class: 'ui-checklist-cb ui-checklist-master'});
          var count = el('span', {class: 'ui-checklist-group-count'});
          var header = el('div', {class: 'ui-checklist-group ui-checklist-group-collapsible'}, [
            caret, master, el('span', {class: 'ui-checklist-group-name'}, [name]), count]);
          var body = el('div', {class: 'ui-checklist-section-body'});
          var section = el('div', {class: 'ui-checklist-section'}, [header, body]);
          var g = {header: header, body: body, caret: caret, master: master,
            count: count, entries: [], open: true};
          // The master takes the whole group, VISIBLE rows only — same rule
          // the toolbar follows, so filtering never checks a row nobody saw.
          master.addEventListener('click', function(ev) {
            ev.stopPropagation();
            var want = master.checked;
            g.entries.forEach(function(en) {
              if (en.row.style.display === 'none') return;
              selected[en.value] = want;
              en.cb.checked = want;
            });
            persist();
          });
          header.addEventListener('click', function(ev) {
            if (ev.target === master) return;
            setGroupOpen(g, !g.open);
          });
          groups.push(g);
          input.appendChild(section);
          return g;
        }
        var lastGroup = '__init__';
        var lastHeader = null;
        var currentGroup = null;
        checkOpts.forEach(function(o) {
          var grp = o.group || '';
          if (grp !== lastGroup) {
            lastHeader = null;
            currentGroup = null;
            if (grp) {
              currentGroup = makeGroup(grp);
              lastHeader = currentGroup.header;
            }
            lastGroup = grp;
          }
          var row = el('label', {class: 'ui-checklist-row'});
          var entry = {row: row, header: lastHeader, value: String(o.value), cb: null,
            text: String((o.value || '') + ' ' + (o.label || '') + ' ' + (o.help || '')).toLowerCase()};
          rowIndex.push(entry);
          var cb = el('input', {type: 'checkbox', class: 'ui-checklist-cb'});
          entry.cb = cb;
          cb.checked = !!selected[String(o.value)];
          cb.addEventListener('change', function() {
            selected[String(o.value)] = cb.checked;
            persist();
          });
          row.appendChild(cb);
          var lbl = el('div', {class: 'ui-checklist-lbl'});
          lbl.appendChild(el('span', {class: 'ui-checklist-name'}, [o.label || o.value]));
          if (o.help) {
            lbl.appendChild(el('span', {class: 'ui-checklist-help'}, [o.help]));
          }
          if (o.detail) {
            var oInfo = window.uiInfoIcon(o.detail);
            if (oInfo) lbl.insertBefore(oInfo, lbl.querySelector('.ui-checklist-help'));
          }
          row.appendChild(lbl);
          if (currentGroup) {
            currentGroup.entries.push(entry);
            currentGroup.body.appendChild(row);
          } else {
            // Ungrouped rows keep the flat shape: a checklist whose options
            // carry no group is a list, and wrapping it in one anonymous
            // node would indent it for nothing.
            input.appendChild(row);
          }
        });
        // Open only what is already in use. Done after the rows exist so the
        // decision is made on the real state rather than on the option list.
        groups.forEach(function(g) {
          setGroupOpen(g, g.entries.some(function(en) { return selected[en.value]; }));
        });
        refreshGroups();
        refreshCount();
        // A list of values replaces what is ticked, as a suggestion or another
        // field's fills sets it. A value the list does not offer is dropped:
        // it would be a tick on nothing.
        fieldSetters[f.field] = function(v) {
          var want = {};
          (Array.isArray(v) ? v : []).forEach(function(x) { want[String(x)] = true; });
          rowIndex.forEach(function(e) {
            selected[e.value] = !!want[e.value];
            e.cb.checked = selected[e.value];
          });
          persist();
        };
      } else if (t === 'number') {
        input = el('input', {type: 'number', class: 'ui-form-input', placeholder: f.placeholder || ''});
        if (f.min) input.min = String(f.min);
        if (f.max) input.max = String(f.max);
        if (f.decimals > 0) input.step = String(Math.pow(10, -f.decimals));
        input.value = (initial === '' || initial == null) ? '' : String(initial);
        input.addEventListener('change', function(){
          var n = (f.decimals > 0) ? parseFloat(input.value) : parseInt(input.value, 10);
          save(f.field, isNaN(n) ? 0 : n);
        });
      } else if (t === 'file') {
        // Client-side file field: the picked file is read as TEXT in the
        // browser (no upload, no endpoint) and its contents become this
        // field's value in the submit body. Shows the filename as
        // confirmation rather than dumping the raw text — use for
        // "import this .json" flows where the file content IS the value.
        // f.accept sets the picker filter. Registers its own setter so
        // template/suggest paths (which write a string) still work.
        input = el('div', {class: 'ui-form-file'});
        var fileField = el('input', {type: 'file', class: 'ui-form-file-input'});
        if (f.accept) fileField.accept = f.accept;
        var fileName = el('span', {class: 'ui-form-file-name',
          style: 'margin-left:0.5rem;font-size:var(--fs-sm, 0.8rem);color:var(--text-mute)'});
        fileField.addEventListener('change', function(){
          var file = fileField.files && fileField.files[0];
          if (!file) { fileName.textContent = ''; save(f.field, ''); return; }
          var reader = new FileReader();
          reader.onload = function(){
            save(f.field, reader.result == null ? '' : String(reader.result));
            fileName.textContent = file.name;
          };
          reader.onerror = function(){
            showToast('Could not read file: ' + (reader.error && reader.error.message || 'error'));
          };
          reader.readAsText(file);
        });
        input.appendChild(fileField);
        input.appendChild(fileName);
        fieldSetters[f.field] = function(v){ save(f.field, String(v == null ? '' : v)); };
      } else {
        // text, tel, anything else
        input = el('input', {type: t, class: 'ui-form-input', placeholder: f.placeholder || ''});
        // A form here is settings, never a sign-in. A browser that sees a
        // text box just above a password box takes the pair for a login and
        // fills the saved sign-in into the text box: a setting quietly
        // became an email address. new-password on the secret keeps it from
        // offering a saved one, which is also what stops it guessing a
        // username for the box above.
        input.setAttribute('autocomplete', t === 'password' ? 'new-password' : 'off');
        input.value = String(initial);
        // Suggestions: an existing-values list the field offers while still
        // accepting anything typed. A <select> would force the value to be
        // one of the known set, which is wrong wherever the point is to reuse
        // an existing name OR coin a new one (claiming a category, tagging).
        // Native datalist — no popup to manage, no keyboard handling to
        // reimplement, and it degrades to a plain text box everywhere.
        var dl = null;
        if ((Array.isArray(f.suggestions) && f.suggestions.length) || f.suggestions_source) {
          dl = el('datalist');
          dl.id = 'ui-sugg-' + Math.random().toString(36).slice(2, 10);
          (f.suggestions || []).forEach(function(s) {
            if (s == null || s === '') return;
            var o = el('option');
            o.value = String(s);
            dl.appendChild(o);
          });
          input.setAttribute('list', dl.id);
          fieldWrap.appendChild(dl);
        }
        if (f.suggestions_source) attachSuggestionsSource(f, input, dl, fieldWrap);
        if (f.browse && f.browse_url) {
          browseRow = el('div', {class: 'ui-form-browse-row'});
          browseRow.appendChild(input);
          var browseBtn = el('button', {type: 'button', class: 'ui-row-btn compact ui-form-browse-btn'}, ['Browse...']);
          browseBtn.addEventListener('click', function() {
            openPathBrowser(f, input.value.trim(), function(v) {
              input.value = v;
              save(f.field, v);
            });
          });
          browseRow.appendChild(browseBtn);
        }
        // A reload_on_change field is COMMIT-ON-BLUR, never debounced:
        // it renames the thing the page is addressing, and a mid-typing
        // save would rename it to whatever half-word was on screen 600ms
        // ago and then reload the page underneath the person typing.
        // save_on_blur is the same commit for a field whose every save acts
        // at once, so a pause mid-word must not act on half a value. Enter
        // commits it too, since there is no other button to press.
        if (!f.reload_on_change && !f.save_on_blur) {
          input.addEventListener('input', function(){ debounced(f.field, input.value); });
        }
        if (f.save_on_blur) {
          input.addEventListener('keydown', function(ev){
            if (ev.key !== 'Enter') return;
            ev.preventDefault();
            if (current[f.field] !== input.value) save(f.field, input.value);
          });
        }
        input.addEventListener('blur', function(){
          clearTimeout(debounceTimers[f.field]);
          if (current[f.field] !== input.value) save(f.field, input.value);
        });
        // Multi-line paste upgrade. A single-line <input> CANNOT hold
        // newlines — the HTML value-sanitization algorithm strips CR/LF on
        // the way in — so pasting a block of text silently joins every line
        // and the user loses structure they can't get back. On the first
        // paste containing a newline, swap the field to a <textarea> in
        // place: same field name, same value, same save wiring, newlines
        // intact. The upgrade is per-field and sticky for the life of the
        // panel — once a field has held multi-line content, typing in it
        // should keep working the same way.
        //
        // Only plain text/tel fields upgrade. Declare Type "textarea" when a
        // field is ALWAYS multi-line (that path has expand/Edit affordances
        // this one deliberately doesn't); set SingleLine on a value that must
        // stay one line — a handle, a URL, a slug — to opt out entirely.
        if (!f.single_line && !browseRow && (t === 'text' || t === 'tel')) {
          input.addEventListener('paste', function(ev) {
            var clip = ev.clipboardData || window.clipboardData;
            if (!clip) return;
            var pasted = clip.getData('text/plain') || '';
            if (pasted.indexOf('\n') === -1 && pasted.indexOf('\r') === -1) return;
            ev.preventDefault();
            upgradeFieldToTextarea(pasted);
          });
        }
      }

      // upgradeFieldToTextarea replaces this field's <input> with a growing
      // <textarea> carrying the pasted block, merged at the caret exactly as
      // a native paste would (selection replaced, surrounding text kept).
      //
      // Reassigning `input` is what keeps the rest of the field wiring
      // correct: every later consumer — fieldSetters (Suggest), the preset
      // chips, show_when — reads `input.value` at CALL time, so it follows
      // the binding to the new node. The one consumer that captured the NODE
      // is renderFormChips (it takes it as an argument), so re-render the
      // chips row against the replacement.
      function upgradeFieldToTextarea(pasted) {
        var old = input;
        if (!old || old.tagName === 'TEXTAREA') return;
        var start = old.selectionStart == null ? old.value.length : old.selectionStart;
        var end = old.selectionEnd == null ? old.value.length : old.selectionEnd;
        var merged = old.value.substring(0, start) + pasted + old.value.substring(end);

        var ta = el('textarea', {
          class: 'ui-form-input ui-form-input-multiline',
          rows: '2', placeholder: f.placeholder || '',
        });
        ta.value = merged;
        function autosize() {
          ta.style.height = 'auto';
          // scrollHeight reads 0 while the field is in a hidden container (a
          // collapsed section, an inactive wizard step) — leaving the rows=2
          // fallback height alone is right until it's actually visible, and
          // the next input event resizes it properly.
          if (ta.scrollHeight > 0) ta.style.height = (ta.scrollHeight + 2) + 'px';
        }
        ta.addEventListener('input', function(){ debounced(f.field, ta.value); autosize(); });
        ta.addEventListener('blur', function(){
          clearTimeout(debounceTimers[f.field]);
          if (current[f.field] !== ta.value) save(f.field, ta.value);
        });
        if (old.parentNode) old.parentNode.replaceChild(ta, old);
        input = ta;
        if (typeof chipsHost !== 'undefined' && chipsHost) renderFormChips(chipsHost, f, input);
        autosize();
        // Park the caret after the pasted block, mirroring a native paste.
        var caret = start + pasted.length;
        try { ta.focus(); ta.selectionStart = ta.selectionEnd = caret; } catch (_) {}
        // A paste is a real edit — persist it now rather than waiting for a
        // blur the user may never give this field.
        save(f.field, ta.value);
      }
      // Chips row above the input — declared via f.chips_source.
      // Each chip applies a preset value to the input and saves.
      // "+ New" optionally opens a create dialog with AI Assist.
      // Append chipsHost FIRST then input — DOM order matches visual
      // order ("chips on top of input"). Earlier code did
      // insertBefore(chipsHost, input) before input was attached,
      // which threw "node is not a child of this node" when the
      // chip-source field rendered (settings + persona).
      if (f.chips_source) {
        var chipsHost = el('div', {class: 'ui-form-chips'});
        fieldWrap.appendChild(chipsHost);
        renderFormChips(chipsHost, f, input);
      }
      // Static inline presets — small one-click fills above the input.
      // Renders as a row of mini-chips; click writes the preset value
      // into the field and saves via the same path as a typed change.
      if (Array.isArray(f.presets) && f.presets.length > 0) {
        var presetsHost = el('div', {class: 'ui-form-presets'});
        f.presets.forEach(function(p) {
          var chip = el('button', {
            class: 'ui-form-preset-chip',
            type: 'button',
            title: p.hint || ('Fill with: ' + (p.value || '')),
          }, [p.label || p.value || '?']);
          chip.addEventListener('click', function() {
            input.value = p.value || '';
            save(f.field, input.value);
          });
          presetsHost.appendChild(chip);
        });
        fieldWrap.appendChild(presetsHost);
      }
      // A Test for this field alone (f.test_url): the form's Test, beside the
      // one value it is about, for a form with steps whose own Test waits
      // on the last one.
      if (f.test_url) fieldWrap.appendChild(buildTestRow(f.test_url, f.test_label));
      // Skip generic input append when the toggle branch already
      // placed the switch into a [label, input] header row above.
      if (!toggleHandled) fieldWrap.appendChild(xlineRow || browseRow || input);
      if (f.help) fieldWrap.appendChild(el('span', {class: 'ui-form-help'}, [f.help]));
      if (f.detail && !f.label) {
        fieldWrap.appendChild(window.uiAttachInfo(
          el('span', {class: 'ui-form-help'}, ['']), f.detail));
      }

      // Default suggestion setter — covers text, textarea, number, and
      // anything else with a writable input.value. Branches that need
      // custom apply logic (rules, future tags/checklist) register
      // their own setter inside their branch BEFORE we get here.
      if (!fieldSetters[f.field]) {
        fieldSetters[f.field] = function(v) {
          if (t === 'number') {
            var n = (f.decimals > 0) ? parseFloat(v) : parseInt(v, 10);
            if (isNaN(n)) return;
            input.value = String(n);
            save(f.field, n);
            return;
          }
          input.value = String(v == null ? '' : v);
          save(f.field, input.value);
        };
      }

      // "✨ Suggest" button — POSTs the current record + the target
      // field name + an optional hint to f.suggest_url. The server
      // returns {value}, which the field-typed setter applies. The expand
      // "✎ Edit" button (if any) rides in the same row, right after Suggest,
      // sharing its theme; when there's no Suggest, Edit gets its own row.
      //
      // A "sections" field gets NO field-level Suggest even when it
      // declares suggest_url. Its assist is per-section, reached by
      // opening the editor: one click that regenerates a whole document
      // is precisely the destructive move per-section drafting exists to
      // avoid, and offering both invites the wrong one.
      var fieldSuggestable = f.suggest_url && fieldSetters[f.field] && t !== 'sections';
      var fieldLinks = fieldLinkButtons(f);
      // A field holding code (FormField.Code) offers Code Review beside its
      // Edit: the plain-words reading of what is in it now.
      var codeReviewBtn = null;
      if (f.code && t === 'textarea' && window.uiCodeReviewButton && input) {
        codeReviewBtn = window.uiCodeReviewButton(function() { return input.value || ''; }, {lang: f.code, about: f.label || ''});
        codeReviewBtn.className = 'ui-form-suggest-btn';
      }
      if (fieldSuggestable || expandEditBtn || codeReviewBtn || fieldLinks.length) {
        var suggestRow = el('div', {class: 'ui-form-suggest-row'});
        if (fieldSuggestable) {
          // A field that suggests on arrival has already made its offer, so
          // its button is a re-roll rather than an invitation: "another set"
          // reads as what it does, and it skips the guidance prompt the cold
          // path asks for, because the user is answering the suggestions in
          // front of them rather than starting from nothing.
          var autoSuggest = !!f.suggest_on_open;
          // A long field's ✨ opens the workbench rather than re-rolling, so
          // it is not "again".
          var sBtn = el('button', {type: 'button', class: 'ui-form-suggest-btn'},
            [autoSuggest && !assistFieldTypes[t] ? '✨ Suggest again' : '✨ Suggest']);
          sBtn.addEventListener('click', function() {
            runFieldSuggest(f, sBtn, autoSuggest);
          });
          suggestRow.appendChild(sBtn);
          var picks = el('div', {class: 'ui-suggest-host'});
          suggestHosts[f.field] = picks;
          fieldWrap.appendChild(picks);
          // suggest_on_open: the field asks the moment its step arrives, so
          // the user meets choices instead of a blank box and a button. Only
          // when it is still empty: re-suggesting over an answer somebody
          // already gave would be the form arguing with them.
          if (f.suggest_on_open) {
            suggestOnOpen.push({f: f, run: function() {
              var cur = current[f.field];
              if (cur == null || String(cur).trim() === '') runFieldSuggest(f, null, true);
            }});
          }
        }
        if (expandEditBtn) suggestRow.appendChild(expandEditBtn);
        if (codeReviewBtn) suggestRow.appendChild(codeReviewBtn);
        // Links sit in the same row as Edit, styled as its siblings: a value
        // with another place it can be edited says so next to the button that
        // edits it here, rather than in a sentence underneath.
        fieldLinks.forEach(function(a) { suggestRow.appendChild(a); });
        fieldWrap.appendChild(suggestRow);
      }

      fieldEls[f.field] = fieldWrap;
      return fieldWrap;
    }

    // runFieldSuggest powers the "✨ Suggest" button. Prompts the user
    // for optional guidance, ships the current record + field name to
    // f.suggest_url, and feeds the server's {value} back through the
    // field's registered setter so the right apply logic fires per
    // field type (parseInt for number, rules-rebuild for rules, etc.).
    // assistFieldTypes — field types whose value is long enough that
    // revising beats regenerating, so ✨ opens the assist workbench
    // (draft + conversation + version walk) instead of the one-shot
    // hint prompt. A name or a step count is not worth a modal.
    // "sections" is absent on purpose: it has no field-level ✨ at all,
    // only the per-section ones inside its editor.
    var assistFieldTypes = {textarea: true, rules: true};

    // postSuggest is the one transport both suggest flows share. Extra
    // keys ride on top of the base {field, hint, record} contract; a
    // server that ignores them still answers with {value}, so the assist
    // workbench degrades to one-shot rather than breaking.
    function postSuggest(f, extra) {
      var body = {field: f.field, record: current};
      for (var k in extra) { if (extra.hasOwnProperty(k)) body[k] = extra[k]; }
      return fetch(f.suggest_url, {
        method: 'POST',
        headers: {'Content-Type': 'application/json'},
        body: JSON.stringify(body),
      }).then(function(r) {
        if (!r.ok) return r.text().then(function(t) {
          throw new Error(t || ('HTTP ' + r.status));
        });
        return r.json();
      });
    }

    // openAssist launches the workbench for one value. section is "" for
    // a whole field, or a section title when scoped to one block of a
    // sections field.
    function openAssist(f, section, initial, apply) {
      // A section may scope the assistant more tightly than the field
      // does; fall back to the field's own framing when it doesn't.
      var spec = null;
      if (section && Array.isArray(f.sections)) {
        f.sections.forEach(function(sp) {
          if (sp && String(sp.title || '').toLowerCase() === String(section).toLowerCase()) spec = sp;
        });
      }
      var assistPrompt = (spec && spec.assist_prompt) || f.assist_prompt || '';
      var help = (spec && spec.help) || f.help || '';
      window.uiOpenAssist({
        title: (f.label || 'Draft') + (section ? ' - ' + section : ''),
        subtitle: help || undefined,
        initial: initial,
        switchable: true,
        send: function(req, done) {
          postSuggest(f, {
            section: section || '',
            assist_prompt: assistPrompt,
            mode: req.mode,
            message: req.message,
            draft: req.draft,
            history: req.history,
          }).then(function(d) {
            done({reply: d && d.reply, value: d && d.value});
          }).catch(function(err) {
            done(null, (err && err.message) || String(err));
          });
        },
        onAccept: apply,
      });
    }

    async function runFieldSuggest(f, btn, auto) {
      // Not on arrival (auto, and no button pressed): a long field that
      // drafts itself as its step opens takes the one-shot draft into the
      // box, as a short field does. Opening the workbench there covered the
      // step the person had just reached; its ✨ opens the workbench when
      // they press it.
      if (assistFieldTypes[f.type || 'text'] && (btn || !auto)) {
        var setter = fieldSetters[f.field];
        if (!setter) { showToast('No setter registered for ' + f.field); return; }
        var cur = current[f.field];
        openAssist(f, '', cur == null ? '' : String(cur), function(text) { setter(text); });
        return;
      }
      // auto: the field asked for this the moment its step opened, so there is
      // nobody to answer a prompt yet — and interrupting an arrival with a
      // dialog is the opposite of what suggest_on_open is for.
      var hint = auto ? '' : await uiPrompt('Optional guidance: what should the AI consider? Leave blank to let it decide:', '');
      if (hint === null) return; // user cancelled
      if (btn) { btn.classList.add('busy'); btn.disabled = true; }
      if (suggestHosts[f.field]) {
        suggestHosts[f.field].innerHTML = '';
        suggestHosts[f.field].appendChild(
          el('div', {class: 'ui-suggest-pick-label'}, ['Finding suggestions...']));
      }
      postSuggest(f, {hint: hint || '', offered: (suggestOffered[f.field] || []).slice(-60)}).then(function(d) {
        var setter = fieldSetters[f.field];
        if (!setter) { showToast('No setter registered for ' + f.field); return; }
        // A backend may answer with SEVERAL candidates instead of one.
        // Naming is the case it exists for: a single generated name is a
        // guess the user then has to argue with, where three are a choice
        // they can make in a second — and typing their own stays the
        // default, because the field is right there either way.
        var opts = (d && Array.isArray(d.values)) ? d.values.filter(function(v) {
          return typeof v === 'string' && v.trim() !== '';
        }) : [];
        if (opts.length > 1 && suggestHosts[f.field]) {
          var shown = suggestOffered[f.field] || (suggestOffered[f.field] = []);
          opts.forEach(function(v) { if (shown.indexOf(v) < 0) shown.push(v); });
          var host = suggestHosts[f.field];
          host.innerHTML = ''; // a re-roll replaces the set; stale picks would read as still on offer
          host.appendChild(el('div', {class: 'ui-suggest-pick-label'}, ['Pick one, or write your own:']));
          var row = el('div', {class: 'ui-suggest-picks'});
          opts.forEach(function(v) {
            var b = el('button', {type: 'button', class: 'ui-suggest-pick'}, [v]);
            b.addEventListener('click', function() {
              setter(v);
              Array.prototype.forEach.call(row.children, function(c) { c.classList.remove('chosen'); });
              b.classList.add('chosen');
            });
            row.appendChild(b);
          });
          host.appendChild(row);
          return;
        }
        if (suggestHosts[f.field] && opts.length <= 1) suggestHosts[f.field].innerHTML = '';
        if (d && d.value !== undefined && d.value !== null) {
          setter(d.value);
        }
        // Opt-in side-fill: backends that judge multiple fields are
        // best decided together (e.g. tool-group name + description
        // both derive from the member list) can return an "extra"
        // map. Each key's setter fires the same way the primary
        // field's does — so the response can land a complete record
        // from one click. Unknown keys silently skipped.
        if (d && d.extra && typeof d.extra === 'object') {
          Object.keys(d.extra).forEach(function(k) {
            var s = fieldSetters[k];
            if (s) s(d.extra[k]);
          });
        }
      }).catch(function(err) {
        // A suggestion the user asked for and did not get is worth a dialog.
        // One that failed on arrival is not: they never asked, the field is
        // right there, and an error box in front of an empty form is a worse
        // first impression than no suggestion at all.
        if (suggestHosts[f.field]) suggestHosts[f.field].innerHTML = '';
        if (auto) { showToast('No suggestions came back'); return; }
        window.uiAlert('Suggest failed: ' + (err && err.message || err));
      }).then(function() {
        if (btn) { btn.classList.remove('busy'); btn.disabled = false; }
      });
    }

    function renderFormChips(host, f, input) {
      function applyChip(chipObj) {
        var v = chipObj ? (chipObj.value || '') : '';
        input.value = v;
        save(f.field, v);
      }
      function clearChip() {
        input.value = '';
        save(f.field, '');
      }
      function refresh() {
        host.innerHTML = '';
        host.appendChild(el('span', {class: 'ui-form-chips-loading'}, [uiLoading()]));
        fetchJSON(f.chips_source).then(function(items) {
          host.innerHTML = '';
          (items || []).forEach(function(p) {
            var chip = el('span', {class: 'ui-form-chip', title: p.builtin ? 'Built-in' : 'Click to apply'},
              [p.name || '?']);
            chip.addEventListener('click', function() { applyChip(p); });
            host.appendChild(chip);
          });
          // Clear chip.
          var clr = el('span', {class: 'ui-form-chip'}, ['Clear']);
          clr.addEventListener('click', clearChip);
          host.appendChild(clr);
        }).catch(function() {
          host.innerHTML = '';
          host.appendChild(el('span', {class: 'ui-form-chips-loading'}, ['(failed to load)']));
        });
      }
      refresh();
    }

    // ✨ Get assistance, in the form's corner: on every wizard, and on any
    // other form that asks for it (FormPanel.Assist). It shows once the
    // deployment says there is a worker to help, and it swaps a helper in
    // where the form is (uiFormAssist).
    // buildTestRow is a Test button and its result: it POSTs the form's
    // current values (unsaved ones included) to url and shows what came back,
    // a line, several, or something to hear ({"audio": src}). The form's own
    // Test (FormPanel.TestURL) and a field's (FormField.TestURL) are both this.
    function buildTestRow(url, label, link) {
      var testRow = el('div', {class: 'ui-form-test-row',
        style: 'display:flex;align-items:center;gap:0.6rem;margin-top:0.5rem;flex-wrap:wrap'});
      var testBtn = el('button', {class: 'ui-row-btn', type: 'button'},
        [label || 'Test connectivity']);
      var testResult = el('span', {class: 'ui-form-test-result',
        style: 'font-size:var(--fs-xs, 0.78rem);color:var(--text-mute);white-space:pre-line'});
      // A test that checks several things answers with a line each. One
      // line sits beside the button; more take the row below it, each in the
      // colour of its own mark, so a check that passed reads as passed inside
      // a result that failed: \u2713 passed, \u2717 failed, \u2013 skipped.
      function showResult(color, text) {
        testResult.style.color = color;
        testResult.style.flexBasis = text.indexOf('\n') >= 0 ? '100%' : '';
        var lines = text.split('\n');
        if (lines.length < 2) { testResult.textContent = text; return; }
        testResult.textContent = '';
        lines.forEach(function(line, i) {
          var mark = line.charAt(0), c = color;
          if (mark === '\u2713') c = 'var(--accent)';
          else if (mark === '\u2717') c = 'var(--danger,#ff7b72)';
          else if (mark === '\u2013' && i > 0) c = 'var(--text-mute)';
          testResult.appendChild(el('span', {style: 'display:block;color:' + c}, [line]));
        });
      }
      // A test may answer with something to hear ({"audio": url}): a player
      // takes the row below the result and starts at once, since the click
      // was the person asking to hear it. Hidden again by the next test.
      var testAudio = null;
      function showAudio(src) {
        if (!src) {
          if (testAudio) testAudio.style.display = 'none';
          return;
        }
        if (!testAudio) {
          testAudio = el('audio', {class: 'ui-form-test-audio', controls: true,
            style: 'flex-basis:100%;max-width:100%'});
          testRow.appendChild(testAudio);
        }
        testAudio.style.display = '';
        testAudio.src = src;
        if (testAudio.play) {
          var playing = testAudio.play();
          if (playing && playing.catch) playing.catch(function() {});
        }
      }
      // While a test is in flight the button IS the cancel: a wrong host or
      // a dead port used to mean staring at "Testing..." until the server's
      // timeout gave up, with nothing to click. Aborting the request also
      // cancels the server side wherever the handler derives its context
      // from the request, so an upstream call is dropped, not orphaned.
      var inflight = null;   // AbortController for the running test
      var ticker = null;     // elapsed-seconds readout
      var originalLabel = label || 'Test connectivity';
      function settle() {
        if (ticker) { clearInterval(ticker); ticker = null; }
        inflight = null;
        testBtn.textContent = originalLabel;
        testBtn.classList.remove('danger');
      }
      testBtn.addEventListener('click', function() {
        if (inflight) {
          inflight.abort();
          return;
        }
        var ctl = (typeof AbortController !== 'undefined') ? new AbortController() : null;
        inflight = ctl || {abort: function() {}};
        testBtn.textContent = 'Cancel';
        testBtn.classList.add('danger');
        showResult('var(--text-mute)', 'Testing...');
        showAudio('');
        var startedAt = Date.now();
        var step = '';   // the step a streaming test last said it started
        function tick() {
          var secs = Math.round((Date.now() - startedAt) / 1000);
          var text = 'Testing...' + (secs >= 2 ? ' ' + secs + 's' : '');
          testResult.textContent = step ? text + ' - ' + step : text;
        }
        ticker = setInterval(tick, 1000);
        fetch(url, {
          method: 'POST',
          cache: 'no-store',
          headers: {'Content-Type': 'application/json'},
          body: JSON.stringify(current),
          signal: ctl ? ctl.signal : undefined,
        }).then(function(r) {
          if (!r.ok) return r.text().then(function(t) { throw new Error(t || ('HTTP ' + r.status)); });
          var ct = r.headers.get('Content-Type') || '';
          if (ct.indexOf('application/x-ndjson') < 0 || !r.body || !r.body.getReader) {
            return ct.indexOf('application/json') >= 0 ? r.json() : r.text();
          }
          // A test that runs several checks in turn streams a line as each
          // starts ({"progress": "..."}), then its result as the last line.
          var reader = r.body.getReader();
          var dec = new TextDecoder();
          var buf = '';
          var result = null;
          function line(text) {
            text = text.trim();
            if (!text) return;
            var m;
            try { m = JSON.parse(text); } catch (e) { return; }
            if (m && m.progress != null && m.ok === undefined) {
              step = String(m.progress);
              tick();
            } else {
              result = m;
            }
          }
          function pump() {
            return reader.read().then(function(chunk) {
              if (chunk.done) { line(buf); return result; }
              buf += dec.decode(chunk.value, {stream: true});
              var i;
              while ((i = buf.indexOf('\n')) >= 0) {
                line(buf.slice(0, i));
                buf = buf.slice(i + 1);
              }
              return pump();
            });
          }
          return pump();
        }).then(function(resp) {
          if (resp && resp.ok) {
            showResult('var(--accent)', '✓ ' + (resp.message || 'OK'));
            showAudio(resp.audio);
          } else {
            showResult('var(--danger,#ff7b72)', '✗ ' + ((resp && resp.error) || 'Failed'));
          }
        }).catch(function(err) {
          if (err && err.name === 'AbortError') {
            testResult.style.color = 'var(--text-mute)';
            testResult.textContent = 'Cancelled after ' + Math.round((Date.now() - startedAt) / 1000) + 's: nothing was saved.';
            return;
          }
          testResult.style.color = 'var(--danger,#ff7b72)';
          testResult.textContent = '✗ ' + (err && err.message || 'Test failed');
        }).then(settle);
      });
      testRow.appendChild(testBtn);
      // A link to a fuller test elsewhere (link): "#id" scrolls to
      // that part of the page, anything else is followed.
      if (link && link.href) {
        var tl = el('a', {class: 'ui-row-btn', href: link.href}, [link.label || 'More tests']);
        if (link.href.charAt(0) === '#') {
          tl.addEventListener('click', function(ev) {
            var target = document.getElementById(link.href.slice(1));
            if (!target) return;
            ev.preventDefault();
            target.scrollIntoView({behavior: 'smooth', block: 'start'});
          });
        }
        testRow.appendChild(tl);
      }
      testRow.appendChild(testResult);
      return testRow;
    }

    function appendAssistButton() {
      if (!(cfg.assist || stepsMode) || cfg.no_assist || !window.uiFormAssistAvailable) return;
      var b = el('button', {type: 'button', class: 'ui-form-assist',
        title: 'Ask about this form, or have it help you fill it in'}, ['✨ ' + (cfg.assist_label || 'Get assistance')]);
      var row = el('div', {class: 'ui-form-assist-row'}, [b]);
      row.style.display = 'none';
      b.addEventListener('click', function() { window.uiFormAssist(wrap, ctx); });
      wrap.appendChild(row);
      window.uiFormAssistAvailable(cfg.assist_url).then(function(ok) {
        if (!ok) return;
        row.style.display = '';
        // A create form starts with the helper open (FormPanel.AssistOpen),
        // once: a later redraw does not reopen one the person closed.
        if (cfg.assist_open && !wrap.__assistOpened) { wrap.__assistOpened = true; window.uiFormAssist(wrap, ctx); }
      });
    }
    function render() {
      wrap.innerHTML = '';
      fieldEls = {};
      appendAssistButton();
      // "Start from template" — optional prefill dropdown. Picking a
      // template applies its values through the same per-field setters
      // the Suggest button uses, so every field type fills correctly.
      // The user then edits (e.g. adds an API key) and saves normally.
      // Reset to the blank option after applying so re-picking the same
      // template re-applies it.
      if (Array.isArray(cfg.templates) && cfg.templates.length) {
        var tplRow = el('div', {class: 'ui-form-field'});
        tplRow.appendChild(el('label', {class: 'ui-form-label'}, [cfg.templates_label || 'Start from template']));
        var tplSel = el('select', {class: 'ui-form-input'});
        tplSel.appendChild(el('option', {value: ''}, [cfg.templates_label ? ('(choose ' + cfg.templates_label.toLowerCase() + ')') : '(choose a template)']));
        cfg.templates.forEach(function(t, i) {
          tplSel.appendChild(el('option', {value: String(i)}, [t.label || ('Template ' + (i + 1))]));
        });
        tplSel.addEventListener('change', function() {
          var idx = parseInt(tplSel.value, 10);
          tplSel.value = '';
          if (isNaN(idx) || idx < 0 || idx >= cfg.templates.length) return;
          var vals = (cfg.templates[idx] && cfg.templates[idx].values) || {};
          Object.keys(vals).forEach(function(k) {
            var s = fieldSetters[k];
            if (s) s(vals[k]);
          });
        });
        tplRow.appendChild(tplSel);
        wrap.appendChild(tplRow);
      }
      // Render fields in order into a host. A Type==="header" with
      // collapsed:true starts a collapsible group — the fields that follow
      // (until the next header) go into a hidden body the header toggles.
      // Parameterized on host so the flat form and each wizard step share
      // one implementation. Backward-safe: with no collapsed headers,
      // collapseBody stays null and every field lands in the host as before.
      //
      // A subheading opens a card inside the group it is in: its title on
      // top, the fields after it inside, up to the next heading. Several
      // kinds of setting under one closed header then read as separate
      // boxes rather than one long run with small titles between. A named
      // subheading's show_when shows and hides the whole card.
      function renderFieldsInto(host, fields) {
        var collapseBody = null;
        var subcard = null;
        fields.forEach(function(f){
          var fieldEl = renderField(f);
          if ((f.type || '') === 'subheading') {
            subcard = el('div', {class: 'ui-form-subcard'});
            subcard.appendChild(fieldEl);
            (collapseBody || host).appendChild(subcard);
            if (f.field && fieldEls[f.field] === fieldEl) fieldEls[f.field] = subcard;
            return;
          }
          if ((f.type || '') === 'header') {
            subcard = null;
            collapseBody = null; // a header ends any prior group
            if (f.collapsed) {
              var body = el('div', {class: 'ui-form-collapse-body', style: 'display:none'});
              fieldEl.classList.add('ui-form-collapsible');
              fieldEl.setAttribute('role', 'button');
              fieldEl.addEventListener('click', function(){
                var open = body.style.display === 'none';
                body.style.display = open ? '' : 'none';
                fieldEl.classList.toggle('open', open);
              });
              host.appendChild(fieldEl);
              host.appendChild(body);
              collapseBody = body;
              return;
            }
          }
          (subcard || collapseBody || host).appendChild(fieldEl);
        });
      }
      // renderSideNav — headers become a left rail instead of accordions.
      //
      // A long form with collapsed groups hides how much there IS: every
      // section reads as shut, nothing says which one holds the setting you
      // want, and finding anything means opening each in turn. A rail shows
      // every group at once and keeps the current one open, so the shape of
      // the form is visible before you touch it.
      //
      // Same grouping rule as the accordions (a header owns the fields until
      // the next header), so a form opts in without rewriting its field list.
      // Fields BEFORE the first header stay pinned above the rail — they are
      // the form's identity (name, description), wanted on every group.
      function renderSideNav(host, fields) {
        var groups = [];
        var lead = [];
        fields.forEach(function(f) {
          if ((f.type || '') === 'header') {
            groups.push({header: f, fields: []});
            return;
          }
          if (groups.length === 0) lead.push(f);
          else groups[groups.length - 1].fields.push(f);
        });
        // No headers at all — nothing to navigate; fall back to the flat form.
        if (groups.length === 0) { renderFieldsInto(host, fields); return; }

        if (lead.length) {
          var leadHost = el('div', {class: 'ui-form-nav-lead'});
          renderFieldsInto(leadHost, lead);
          host.appendChild(leadHost);
        }
        var shell = el('div', {class: 'ui-form-nav'});
        var rail = el('div', {class: 'ui-form-nav-rail'});
        var pane = el('div', {class: 'ui-form-nav-pane'});
        shell.appendChild(rail);
        shell.appendChild(pane);
        host.appendChild(shell);
        // A phone lays the rail out as one row that scrolls sideways.
        if (window.uiEdgeFade) window.uiEdgeFade(rail);

        var bodies = [];
        var buttons = [];
        groups.forEach(function(g, i) {
          var btn = el('button', {type: 'button', class: 'ui-form-nav-item'}, [g.header.label || 'Section']);
          btn.addEventListener('click', function(){ show(i); });
          rail.appendChild(btn);
          buttons.push(btn);

          var body = el('div', {class: 'ui-form-nav-body', style: 'display:none'});
          if (g.header.help || g.header.detail) {
            body.appendChild(window.uiAttachInfo(
              el('div', {class: 'ui-form-section-help'}, [g.header.help || '']),
              g.header.detail));
          }
          renderFieldsInto(body, g.fields);
          pane.appendChild(body);
          bodies.push(body);
        });
        function show(idx) {
          bodies.forEach(function(b, i) { b.style.display = i === idx ? '' : 'none'; });
          buttons.forEach(function(b, i) { b.classList.toggle('on', i === idx); });
        }
        show(0);
      }
      if (stepsMode) renderStepper(wrap);
      else if (cfg.side_nav) renderSideNav(wrap, cfg.fields);
      else renderFieldsInto(wrap, cfg.fields);
      applyVisibility();
      markFilled();
      // Saving indicator gets attached to the parent section header.
      var section = wrap.closest('.ui-section');
      if (section) {
        var h = section.querySelector('.ui-section-h-r');
        if (h && !h.contains(savingIndicator)) h.appendChild(savingIndicator);
      }
      // TestURL — connectivity check button. POSTs the form's current
      // working state to the test endpoint and renders a small inline
      // result next to the button. Works in both auto-save and
      // submit-button modes; in submit-button mode it sits before the
      // submit so the natural flow is [Test] then [Save].
      // Actions sit in the same row, right after the Test button, so
      // checking a thing and working on it are side by side; with no Test,
      // they get a row of their own.
      function appendTestRow(host) {
        var actions = cfg.actions || [];
        if (!cfg.test_url && !actions.length) return;
        var testRow;
        if (cfg.test_url) {
          testRow = buildTestRow(cfg.test_url, cfg.test_label, cfg.test_link);
        } else {
          testRow = el('div', {class: 'ui-form-test-row',
            style: 'display:flex;align-items:center;gap:0.6rem;margin-top:0.5rem;flex-wrap:wrap'});
        }
        var after = cfg.test_url ? testRow.firstChild : null;
        actions.forEach(function(a) {
          var rb = window.uiRunButton({label: a.label, postTo: a.post_to, method: a.method,
            confirm: a.confirm, progressURL: a.progress_source || '', cancelTo: a.cancel_to || '',
            invalidate: a.invalidate});
          var span = el('span', {class: 'ui-form-action',
            style: 'display:inline-flex;align-items:center;gap:0.4rem'}, [rb.btn, rb.status, rb.stop]);
          if (a.show_when) {
            actionEls.push({el: span, when: a.show_when});
            if (!matchesShowWhen(a.show_when)) span.style.display = 'none';
          }
          testRow.insertBefore(span, after ? after.nextSibling : null);
          after = span;
        });
        testRowEl = testRow;
        if (cfg.test_show_when && !matchesShowWhen(cfg.test_show_when)) testRow.style.display = 'none';
        // Above the form's first closed group: Test checks the settings
        // shown, and the folded ones are set once and left, so the buttons
        // stay with the fields they are about rather than after everything.
        var fold = null;
        for (var c = host.firstChild; c; c = c.nextSibling) {
          if (c.classList && c.classList.contains('ui-form-collapsible')) { fold = c; break; }
        }
        if (fold) host.insertBefore(testRow, fold);
        else host.appendChild(testRow);
      }
      // HistoryURL — the kept versions of this record. Click GETs the list and
      // shows it in the shared modal; every button on a row comes from the
      // server, so this knows nothing about what a version is or what
      // restoring one does. See FormPanel.HistoryURL for the payload.
      function appendHistoryRow(host) {
        if (!cfg.history_url) return;
        var row = el('div', {style: 'margin-top:0.5rem'});
        var btn = el('button', {class: 'ui-row-btn', type: 'button'},
          [cfg.history_label || 'History']);
        btn.addEventListener('click', function() {
          var orig = btn.textContent;
          btn.disabled = true;
          btn.textContent = ''; btn.appendChild(uiLoading('Loading', {immediate: true}));
          fetchJSON(cfg.history_url).then(function(d) {
            openHistoryModal(d || {});
          }).catch(function(err) {
            showToast('History unavailable: ' + (err && err.message || err));
          }).then(function() {
            btn.disabled = false;
            btn.textContent = orig;
          });
        });
        row.appendChild(btn);
        host.appendChild(row);
      }
      function openHistoryModal(d) {
        uiOpenHistoryList(d, cfg.history_url, load);
      }
      // ResetURL — "Revert to defaults" button. Confirms, POSTs to the reset
      // endpoint (server clears the stored overrides), then reloads the form
      // from Source so the fields show the reverted default values.
      function appendResetRow(host) {
        if (!cfg.reset_url) return;
        var resetRow = el('div', {style: 'margin-top:0.5rem'});
        var resetBtn = el('button', {class: 'ui-row-btn', type: 'button'},
          [cfg.reset_label || 'Revert to defaults']);
        resetBtn.addEventListener('click', async function() {
          var msg = cfg.reset_confirm || 'Revert these settings to their defaults? Any custom values here will be cleared.';
          if (!(await window.uiConfirm(msg))) return;
          resetBtn.disabled = true;
          var orig = resetBtn.textContent;
          resetBtn.textContent = 'Reverting...';
          fetch(cfg.reset_url, {method: 'POST'})
            .then(function(r){
              if (!r.ok) return r.text().then(function(t){ throw new Error(t || ('HTTP ' + r.status)); });
              load();
              // A revert changes the record as much as a save does, so it
              // tells the other views of it the same way.
              window.uiInvalidateSaved(cfg);
            })
            .catch(function(err){ showToast('Revert failed: ' + (err && err.message || err)); })
            .then(function(){ resetBtn.disabled = false; resetBtn.textContent = orig; });
        });
        resetRow.appendChild(resetBtn);
        host.appendChild(resetRow);
      }
      // Submit-button mode — append an explicit submit button after
      // the last field. Click POSTs the full record and (if
      // RedirectURL is set) navigates on success.
      function appendSubmit(host) {
        if (!submitMode) return;
        // A form that is only text (its fields all headings, as one read
        // from FieldsSource is while there is nothing to choose) has nothing
        // to send, so it offers no submit to press for an error. A hidden
        // field is a value sent, so a form with one keeps its button.
        var shownFields = cfg.fields || [];
        if (!stepsMode && shownFields.length && shownFields.every(function(f) { return f && (f.type || 'text') === 'header'; })) return;
        var submitBtn = el('button', {class: 'ui-form-submit', type: 'button'}, [cfg.submit_label]);
        // Post-submit note: when the endpoint returns a `message` string, show
        // it inline (persisting until the next submit). Generic — any create /
        // import form can report an outcome without app-specific wiring. The
        // `warnings` array, when present and non-empty, tints the note so an
        // import that leaves an unmet reference reads as a caution, not a clean
        // success.
        var msgEl = el('div', {class: 'ui-form-msg', style: 'display:none;white-space:pre-wrap;margin-top:0.5rem;padding:0.5rem 0.7rem;border-left:3px solid var(--border);border-radius:4px;font-size:var(--fs-sm, 0.85rem);line-height:1.45;background:var(--bg-1)'});
        // A form editing something already saved (it loaded a record) says
        // when it holds changes that are not: a Save at the end of a long
        // form is easy to leave unpressed, and the page looked the same
        // either way. A create form has nothing saved to differ from.
        //
        // Leaving the page while one does asks first (uiGuardUnsaved): the
        // marker alone says the changes exist, not that a click elsewhere
        // throws them away.
        var unsavedEl = el('span', {class: 'ui-form-unsaved'}, ['Unsaved changes: leaving this page discards them']);
        unsavedEl.style.display = 'none';
        var setUnsaved = function(on) {
          unsavedEl.style.display = on ? '' : 'none';
          window.uiGuardUnsaved(wrap, on);
        };
        if (cfg.source) {
          var markUnsaved = function() { setUnsaved(true); };
          wrap.addEventListener('input', markUnsaved);
          wrap.addEventListener('change', markUnsaved);
        }
        submitBtn.addEventListener('click', function() {
          // The wizard's guard validates required fields across every
          // visible step (and jumps to the first offender) before the
          // POST fires. Flat forms have no guard installed.
          if (submitGuard && !submitGuard()) return;
          submitBtn.disabled = true;
          submitBtn.textContent = cfg.busy_label || 'Saving...';
          msgEl.style.display = 'none';
          msgEl.textContent = '';
          // Some submits are a save and some are a JOB — an endpoint that
          // asks a model to draft something can run for a minute. A
          // button that has said "Saving..." for that long is
          // indistinguishable from one that hung, so say so IN the form
          // rather than leaving somebody to guess.
          var started = Date.now(), slowTick = null;
          // A submit that is a job with steps names a progress source: its
          // line ("2 of 4: Tests - 41s") says how far along, not only that
          // it is still working.
          var progressNote = '', progressPoll = null, stopEl = null;
          var slowLine = function() {
            msgEl.textContent = progressNote ||
              ((cfg.slow_text || 'Still working. This one runs a model, so it can take a minute.') +
              ' ' + Math.round((Date.now() - started) / 1000) + 's');
          };
          var showSlow = function() {
            if (slowTick) return;
            slowLine();
            msgEl.style.borderLeftColor = 'var(--border)';
            msgEl.style.color = 'var(--text-mute, var(--text))';
            msgEl.style.display = '';
            slowTick = setInterval(slowLine, 1000);
          };
          var slow = setTimeout(showSlow, 4000);
          if (cfg.progress_source) {
            progressPoll = setInterval(function() {
              fetchJSON(cfg.progress_source).then(function(p) {
                if (p && typeof p.progress === 'string' && p.progress) { progressNote = p.progress; showSlow(); }
              }).catch(function() {});
            }, 1500);
          }
          // Stop beside the submit while it runs. It only asks: the
          // submit's own answer is what ends it.
          if (cfg.cancel_to && submitBtn.parentNode) {
            stopEl = el('button', {class: 'ui-row-btn', type: 'button', onclick: function() {
              stopEl.disabled = true;
              stopEl.textContent = 'Stopping';
              fetchJSON(cfg.cancel_to, {method: 'POST'}).catch(function(err) {
                stopEl.disabled = false;
                stopEl.textContent = 'Stop';
                showToast('Failed: ' + err.message);
              });
            }}, ['Stop']);
            submitBtn.parentNode.insertBefore(stopEl, submitBtn.nextSibling);
          }
          var done = function() {
            clearTimeout(slow); clearInterval(slowTick); clearInterval(progressPoll);
            if (stopEl && stopEl.parentNode) stopEl.parentNode.removeChild(stopEl);
          };
          var postURL = cfg.post_url || cfg.source;
          fetchJSON(postURL, {
            method: cfg.method || 'POST',
            headers: {'Content-Type': 'application/json'},
            body: JSON.stringify(current),
          }).then(function(resp) {
            done();
            window.uiInvalidateSaved(cfg);
            filled = {};
            if (typeof wrap.uiForm.onSaved === 'function') {
              try { wrap.uiForm.onSaved(resp); } catch (e) {}
            }
            // A server response the FORM could not have produced — a one-time
            // secret, a generated link — goes to an app handler rather than a
            // toast, which holds one line and then takes it away. Runs before
            // the redirect/close branches so a handler that opens a modal is
            // not racing a navigation.
            if (cfg.on_success) {
              var okFn = window.UIClientActions && window.UIClientActions[cfg.on_success];
              if (typeof okFn === 'function') {
                try { okFn({ response: resp || {}, form: host, ctx: ctx }); }
                catch (e) { if (window.console) console.error('on_success handler failed', e); }
              }
            }
            // Always give a visible "it saved" signal. A submit that closes a
            // modal or just restores the button (204, no message) otherwise
            // looks like it did nothing — the exact "the save button should do
            // something" gap. A redirect navigates away, so skip the toast there.
            setUnsaved(false);
            msgEl.style.display = 'none';
            if (!cfg.redirect_url) {
              // The server's own message when it sends one (what to do next,
              // what the save could not do): a dialog closes on submit, so a
              // message left for the form's own line would never be seen.
              showToast((resp && typeof resp.message === 'string' && resp.message) || cfg.saved_toast || 'Saved ✓');
            }
            if (cfg.redirect_url) {
              var dest = substitute(cfg.redirect_url, resp || {});
              var target = cfg.redirect_target || '_self';
              if (target === '_self') window.uiGoTo(dest);
              else window.open(window.uiSafeURL(dest), target);
            } else if (ctx && typeof ctx.__closeModal === 'function') {
              // A submit-mode form inside a ModalButton: the submit button IS the
              // commit, so dismiss the dialog on success (the invalidate above has
              // already refreshed the panels behind it). Without this the modal
              // stays open and the save looks like it did nothing.
              ctx.__closeModal();
            } else {
              submitBtn.textContent = cfg.submit_label;
              submitBtn.disabled = false;
              if (resp && typeof resp.message === 'string' && resp.message) {
                msgEl.textContent = resp.message;
                var warned = resp.warnings && resp.warnings.length;
                msgEl.style.borderLeftColor = warned ? 'var(--warn, #d97706)' : 'var(--border)';
                msgEl.style.color = warned ? 'var(--warn, #d97706)' : 'var(--text)';
                msgEl.style.display = '';
              }
            }
          }).catch(function(err) {
            done();
            submitBtn.textContent = cfg.submit_label;
            submitBtn.disabled = false;
            // In the FORM as well as the toast. A toast lasts three
            // seconds and a server's reason for refusing is often a
            // paragraph; this one stays until the next submit, next to
            // the fields somebody would change.
            msgEl.textContent = String((err && err.message) || err);
            msgEl.style.borderLeftColor = 'var(--danger, #d9534f)';
            msgEl.style.color = 'var(--danger, #d9534f)';
            msgEl.style.display = '';
            showToast('Save failed: ' + err.message);
          });
        });
        // In a dialog's footer when the dialog gives it one (modal_button),
        // beside Close and sized like it; its outcome note stays by the fields.
        var footer = !stepsMode && ctx && ctx.__modalFooter;
        if (footer) {
          // Each draw takes back what the one before it put there, or a
          // redraw (the assistant filling the form) leaves two submits.
          Array.prototype.slice.call(footer.children || []).forEach(function(n) {
            if (n.dataset && n.dataset.formFoot) n.remove();
          });
          submitBtn.dataset.formFoot = '1';
          unsavedEl.dataset.formFoot = '1';
          submitBtn.className = 'ui-row-btn primary';
          footer.insertBefore(unsavedEl, footer.firstChild);
          footer.appendChild(submitBtn);
        } else {
          host.appendChild(submitBtn);
          host.appendChild(unsavedEl);
        }
        host.appendChild(msgEl);
      }

      // renderStepper — Steps mode presentation: a numbered progress
      // rail, one step body visible at a time, Back/Next navigation
      // with required-field gating, and the submit/test/reset
      // affordances on the final step. Every step renders up front
      // into a hidden body so input state survives navigation;
      // `current` remains the single record all fields bind to, and
      // the final submit POSTs exactly what a flat form would. A
      // step's show_when (same expression grammar as field show_when)
      // can hide the whole step — e.g. skip a "Channel" step unless
      // kind === "channel".
      function renderStepper(host) {
        var steps = cfg.steps;
        var rail = el('div', {class: 'ui-wizard-rail'});
        var bodyHost = el('div', {class: 'ui-wizard-body'});
        var note = el('div', {class: 'ui-wizard-note', style: 'display:none'});
        var navRow = el('div', {class: 'ui-wizard-nav'});
        var finishWrap = el('div', {class: 'ui-wizard-finish', style: 'display:none'});
        var bodies = [], railItems = [], dots = [];
        var idx = 0;

        function stepShown(i) { return matchesShowWhen(steps[i].show_when); }
        function nextVisible(from, dir) {
          for (var j = from + dir; j >= 0 && j < steps.length; j += dir) {
            if (stepShown(j)) return j;
          }
          return -1;
        }

        steps.forEach(function(st, i) {
          var body = el('div', {class: 'ui-wizard-step', style: 'display:none'});
          if (st.intro) body.appendChild(el('div', {class: 'ui-wizard-intro'}, [st.intro]));
          renderFieldsInto(body, st.fields || []);
          bodies.push(body);
          bodyHost.appendChild(body);
          var dot = el('span', {class: 'ui-wizard-dot'}, [String(i + 1)]);
          var item = el('div', {class: 'ui-wizard-rail-item'}, [dot,
            el('span', {class: 'ui-wizard-rail-title'}, [st.title || ('Step ' + (i + 1))])]);
          // Completed steps are click-to-revisit; forward jumps must go
          // through Next so required gating can't be skipped.
          item.addEventListener('click', function(){ if (i < idx) show(i); });
          dots.push(dot); railItems.push(item);
          rail.appendChild(item);
        });

        function refreshRail() {
          // Dots renumber over VISIBLE steps only, so hiding a middle
          // step doesn't leave a gap in the count.
          var num = 0;
          steps.forEach(function(_, j) {
            var it = railItems[j];
            if (!stepShown(j)) { it.style.display = 'none'; return; }
            it.style.display = '';
            num++;
            dots[j].textContent = String(num);
            it.classList.toggle('active', j === idx);
            it.classList.toggle('done', j < idx);
          });
        }

        // missingIn — the required-field gate for one step. Highlights
        // offenders and returns their labels. A field hidden by its own
        // show_when is exempt; 0 and false count as filled — only
        // null / '' / empty array block.
        function missingIn(i) {
          var out = [];
          (steps[i].fields || []).forEach(function(f) {
            if (!f.required || !f.field) return;
            var shown = !f.show_when || matchesShowWhen(f.show_when);
            var v = current[f.field];
            var empty = v == null || v === '' || (Array.isArray(v) && v.length === 0);
            var bad = shown && empty;
            var node = fieldEls[f.field];
            if (node) node.classList.toggle('ui-form-field-invalid', bad);
            if (bad) out.push(f.label || f.field);
          });
          return out;
        }

        var openFired = {};
        function show(i) {
          idx = i;
          wizardAt = i;
          bodies.forEach(function(b, j) { b.style.display = j === i ? '' : 'none'; });
          refreshRail();
          // Fields on this step that asked to suggest on arrival. Once each:
          // stepping back and forward should not re-roll an answer the user
          // has already seen, or spend a model call to do it.
          (steps[i].fields || []).forEach(function(sf) {
            if (!sf || !sf.suggest_on_open || openFired[sf.field]) return;
            openFired[sf.field] = true;
            suggestOnOpen.forEach(function(entry) {
              if (entry.f.field === sf.field) entry.run();
            });
          });
          var isFirst = nextVisible(i, -1) < 0;
          var isLast = nextVisible(i, +1) < 0;
          // With the steps out of sight there is nothing to step through:
          // the submit is the one way on.
          var finish = isLast || wizardStepsHidden;
          if (foot) backBtn.style.display = (isFirst || wizardStepsHidden) ? 'none' : '';
          else backBtn.style.visibility = isFirst ? 'hidden' : 'visible';
          nextBtn.style.display = finish ? 'none' : '';
          if (footSubmit) footSubmit.style.display = finish ? '' : 'none';
          finishWrap.style.display = finish ? '' : 'none';
          note.style.display = 'none';
        }

        var backBtn = el('button', {type: 'button', class: 'ui-row-btn ui-wizard-back'}, ['‹ Back']);
        backBtn.addEventListener('click', function() {
          var p = nextVisible(idx, -1);
          if (p >= 0) show(p);
        });
        var nextBtn = el('button', {type: 'button', class: 'ui-form-submit ui-wizard-next'}, ['Next ›']);
        nextBtn.addEventListener('click', function() {
          var miss = missingIn(idx);
          if (miss.length) {
            note.textContent = 'Required: ' + miss.join(', ');
            note.style.display = '';
            return;
          }
          var n = nextVisible(idx, +1);
          if (n >= 0) show(n);
        });
        navRow.appendChild(backBtn);
        navRow.appendChild(nextBtn);

        appendTestRow(finishWrap);
        appendHistoryRow(finishWrap);
        appendResetRow(finishWrap);
        appendSubmit(finishWrap);

        // In a dialog that lends its footer: Back first, then Close, then
        // Next or the submit, the main button. Each draw takes back what the
        // one before it put there, or a redraw (the assistant filling the
        // form) would leave two of each.
        var foot = ctx && ctx.__modalFooter;
        var footSubmit = null;
        if (foot) {
          Array.prototype.slice.call(foot.children || []).forEach(function(n) {
            if (n.dataset && n.dataset.wizardFoot) n.remove();
          });
          footSubmit = finishWrap.querySelector('.ui-form-submit');
          backBtn.className = 'ui-row-btn ui-wizard-back';
          nextBtn.className = 'ui-row-btn primary ui-wizard-next';
          [backBtn, nextBtn, footSubmit].forEach(function(b) { if (b) b.dataset.wizardFoot = '1'; });
          foot.insertBefore(backBtn, foot.firstChild);
          foot.appendChild(nextBtn);
          if (footSubmit) {
            footSubmit.className = 'ui-row-btn primary';
            foot.appendChild(footSubmit);
          }
        }

        // Final-submit guard: every visible step must pass its
        // required gate; jump to the first failing step so the
        // offenders are on screen, highlighted.
        submitGuard = function() {
          for (var j = 0; j < steps.length; j++) {
            if (!stepShown(j)) continue;
            var miss = missingIn(j);
            if (miss.length) {
              // The steps are hidden: bring them back, or the jump to the
              // step that needs the field happens out of sight.
              if (wizardStepsHidden && typeof wrap.uiForm.onNeedsForm === 'function') wrap.uiForm.onNeedsForm();
              show(j);
              note.textContent = 'Required: ' + miss.join(', ');
              note.style.display = '';
              return false;
            }
          }
          return true;
        };
        // A gating answer can hide the active step, or change which
        // step is last — re-resolve after every visibility pass.
        stepVisibilityHook = function() {
          if (!stepShown(idx)) {
            var n = nextVisible(idx, +1);
            if (n < 0) n = nextVisible(idx, -1);
            if (n >= 0) { show(n); return; }
          }
          show(idx);
        };

        host.appendChild(rail);
        host.appendChild(bodyHost);
        host.appendChild(note);
        host.appendChild(navRow);
        host.appendChild(finishWrap);
        // A redraw (the assistant filling it) stays on the step it was on.
        var first = (wizardAt >= 0 && wizardAt < steps.length && stepShown(wizardAt)) ? wizardAt
          : (stepShown(0) ? 0 : nextVisible(0, +1));
        show(first < 0 ? 0 : first);
      }

      if (!stepsMode) {
        appendTestRow(wrap);
        appendHistoryRow(wrap);
        appendResetRow(wrap);
        appendSubmit(wrap);
      }
    }

    // A field with options_source fetches its choices as the form renders,
    // so a long list (every artifact in the store, say) is read when
    // somebody opens the form and not when the page holding it is built.
    // The answer is a flat array of {value, label, group?, help?} or a
    // shaped object with one under records, items or options. A fetch
    // that fails leaves the field with the options it declared, if any.
    function loadOptionSources() {
      var pending = (cfg.fields || []).filter(function(f){ return f.options_source; });
      if (!pending.length) return Promise.resolve();
      return Promise.all(pending.map(function(f) {
        return fetchJSON(f.options_source).then(function(raw) {
          var list = Array.isArray(raw) ? raw : ((raw && (raw.records || raw.items || raw.options)) || []);
          f.options = list;
        }).catch(function() { f.options = f.options || []; });
      }));
    }
    // FieldsSource: the fields are read as the form opens, in place of the
    // ones the page was built with, so a form over data added since (a
    // record the page never knew) has that data's fields. The answer is a
    // list of fields or {fields: [...]}; a read that fails says so, as a
    // failed Source does, unless the form declared fields to fall back on.
    function loadFields() {
      if (!cfg.fields_source || stepsMode) return Promise.resolve();
      return fetchJSON(cfg.fields_source).then(function(raw) {
        var list = Array.isArray(raw) ? raw : ((raw && raw.fields) || []);
        cfg.fields = list;
      }, function(err) {
        if (cfg.fields && cfg.fields.length) return;
        throw err;
      });
    }
    // Source empty / unset → render with an empty record. Lets a
    // FormPanel act as a create-form when there's nothing to load,
    // posting the typed fields to PostURL on save.
    function load() {
      loadFields().then(loadOptionSources).then(function() {
        if (cfg.source) {
          fetchJSON(cfg.source).then(function(d){ current = d || {}; render(); wrap.uiForm.loaded = true; })
            .catch(function(err){ wrap.textContent = 'Failed to load: ' + err.message; });
        } else {
          render();
          wrap.uiForm.loaded = true;
        }
      }).catch(function(err){ wrap.textContent = 'Failed to load: ' + err.message; });
    }
    // RefreshOn — reload when ANOTHER view of these values saves. Exact
    // match, so this form's own saves never reload it. Deferred while focus
    // is inside the form: a reload re-renders every field, and doing that
    // under somebody mid-edit replaces what they are typing.
    if (Array.isArray(cfg.refresh_on) && cfg.refresh_on.length) {
      var reloadPending = false;
      window.addEventListener('ui-data-changed', function(ev) {
        var sources = (ev.detail && ev.detail.sources) || [];
        var hit = cfg.refresh_on.some(function(s) { return sources.indexOf(s) >= 0; });
        if (!hit) return;
        if (wrap.contains(document.activeElement)) { reloadPending = true; return; }
        load();
      });
      wrap.addEventListener('focusout', function() {
        if (!reloadPending) return;
        // focusout fires before the next field takes focus; wait a tick so
        // moving between this form's own fields is not mistaken for leaving.
        setTimeout(function() {
          if (!reloadPending || wrap.contains(document.activeElement)) return;
          reloadPending = false;
          load();
        }, 0);
      });
    }
    load();
    return wrap;
  };

  components.display_panel = function(cfg) {
    var wrap = el('div', {class: 'ui-display'}, [uiLoading()]);
    // shown: a load has painted the panel. A refresh that fails after that
    // (the server restarting, a dropped connection) keeps what is shown and
    // the next refresh repaints it; only a first load that fails says so.
    var shown = false;
    function reload() {
      fetchJSON(cfg.source).then(function(d) {
        shown = true;
        var restoreScroll = uiKeepBlockScroll(wrap);
        wrap.innerHTML = '';
        var data = d || {};
        (cfg.pairs || []).forEach(function(p) { uiDisplayPair(wrap, data, p); });
        restoreScroll();
        // Action row — panel-level buttons rendered below the pairs.
        // Same URL templating + method + confirm semantics as toolbar
        // actions elsewhere; substituteRefs already resolved any row
        // placeholders before this component mounted. Useful for
        // "wipe", "rotate", "regenerate" operator actions on read-only
        // panels where a full Form would be overkill.
        if (cfg.actions && cfg.actions.length) {
          var actionsRow = el('div', {class: 'ui-display-actions',
            style: 'display:flex;gap:0.5rem;margin-top:0.7rem;flex-wrap:wrap'});
          cfg.actions.forEach(function(act) {
            var classes = 'ui-row-btn';
            if (act.variant) classes += ' ' + act.variant;
            var btn = el('button', {class: classes, title: act.title || '',
              onclick: async function() {
                if (act.confirm && !(await window.uiConfirm(act.confirm))) return;
                // Method "client" hands off to an app-registered handler, the
                // same as a toolbar action: URL is the handler's NAME. For an
                // action that has to ask something first, which a fixed confirm
                // sentence cannot.
                if ((act.method || '').toLowerCase() === 'client') {
                  var cfn = window.UIClientActions && window.UIClientActions[act.url];
                  if (typeof cfn === 'function') cfn({button: btn, action: act, record: data, reload: reload});
                  else console.error('display_panel: no handler for client action ' + act.url);
                  return;
                }
                // GET NAVIGATES, matching a toolbar action. A GET that fetches
                // and throws the response away is never what anybody meant: it
                // fires, nothing on screen changes, and the control reads as
                // broken. The sibling path has always navigated; this one
                // fetched whatever method it was given.
                if ((act.method || 'POST').toUpperCase() === 'GET') {
                  window.location.href = window.uiSafeURL(act.url);
                  return;
                }
                // OPEN reads the URL in a new tab, as a toolbar's "open"
                // does. It is not an HTTP method: sent as one, the server
                // refuses it (405) and the button reads as broken.
                if ((act.method || '').toLowerCase() === 'open') {
                  window.open(window.uiSafeURL(act.url), '_blank', 'noopener');
                  return;
                }
                btn.disabled = true;
                fetch(act.url, {method: act.method || 'POST'})
                  .then(function(r) {
                    if (!r.ok) return r.text().then(function(t) { throw new Error(t || ('HTTP ' + r.status)); });
                    if (act.redirect_url) { window.uiGoTo(act.redirect_url); return; }
                    reload();
                    btn.disabled = false;
                  })
                  .catch(function(err) {
                    btn.disabled = false;
                    showToast(act.label + ' failed: ' + (err && err.message || err));
                  });
              }}, [act.label || 'Action']);
            actionsRow.appendChild(btn);
          });
          wrap.appendChild(actionsRow);
        }
      }).catch(function(err){ if (!shown) wrap.textContent = 'Failed: ' + err.message; });
    }
    // Refetch when an external action invalidates our source — same as Table.
    // Without this, a display backed by source_script (e.g. a computed weather
    // panel) never updated after a form save, only on a manual page reload.
    window.addEventListener('ui-data-changed', function(ev) {
      if (window.uiSourceHit(ev.detail && ev.detail.sources, cfg.source)) reload();
    });
    reload();
    uiAutoRefresh(cfg.auto_refresh_ms, reload);
    return wrap;
  };

  components.pipeline_watch_panel = function(cfg) {
    // Live pipeline-follow view. Header + stage bar + status feed +
    // article body + completion actions. SSE-driven; reconnects on
    // dropped connections; shows a completion view when DoneStage
    // fires (or on graceful disconnect after that).
    var topicField = cfg.topic_field || 'topic';
    var doneField  = cfg.done_field  || 'done';
    var articleStage = cfg.article_stage || 'article';
    var draftStage   = cfg.draft_stage   || 'rough_draft';
    var doneStage    = cfg.done_stage    || 'done';
    var errorStage   = cfg.error_stage   || 'error';
    var stageList = (cfg.stages || []);
    var stageOrder = stageList.map(function(s) { return s.key; });
    var stageMeta = {};
    stageList.forEach(function(s) { stageMeta[s.key] = s; });

    var wrap = el('div', {class: 'ui-watch'});
    var header = el('div', {class: 'ui-watch-header'});
    if (cfg.app_name) header.appendChild(el('div', {class: 'ui-watch-app'}, [cfg.app_name]));
    var titleRow = el('div', {class: 'ui-watch-title-row'});
    var titleText = el('span', {class: 'ui-watch-title'},
      [el('span', {class: 'ui-watch-spinner'}), ' Pipeline']);
    titleRow.appendChild(titleText);
    var cancelBtn = null;
    if (cfg.cancel_url) {
      cancelBtn = el('button', {class: 'ui-watch-cancel'}, ['Cancel']);
      titleRow.appendChild(cancelBtn);
    }
    header.appendChild(titleRow);
    var topicEl = el('div', {class: 'ui-watch-topic'}, ['Connecting...']);
    header.appendChild(topicEl);
    wrap.appendChild(header);

    var stageBar = el('div', {class: 'ui-watch-stages'});
    wrap.appendChild(stageBar);
    var pills = {};
    var currentSubPillKey = null;

    function setStageState(key, state) {
      var pill = pills[key];
      if (!pill) {
        pill = el('span', {class: 'ui-watch-pill'});
        pill.dataset.key = key;
        var meta = stageMeta[key] || {};
        var label = meta.label || (key.charAt(0).toUpperCase() + key.slice(1));
        if (meta.icon) label = meta.icon + ' ' + label;
        pill._label = label;
        pill.textContent = label;
        stageBar.appendChild(pill);
        pills[key] = pill;
      }
      pill.classList.remove('active', 'done', 'error');
      if (state) pill.classList.add(state);
      if (state === 'active') {
        pill.innerHTML = '';
        pill.appendChild(el('span', {class: 'ui-watch-spinner'}));
        pill.appendChild(document.createTextNode(' ' + pill._label));
      } else {
        pill.textContent = pill._label;
      }
    }

    function ensureSubPill(parentKey, subKey, subLabel, state) {
      var key = parentKey + '::' + subKey;
      if (!pills[key]) {
        var meta = stageMeta[parentKey] || {};
        var icon = meta.icon ? (meta.icon + ' ') : '';
        var pill = el('span', {class: 'ui-watch-pill'});
        pill._label = icon + subLabel;
        pill.textContent = pill._label;
        stageBar.appendChild(pill);
        pills[key] = pill;
      }
      // Mark previous sub-pill of the same parent as done when a new
      // one becomes active — matches legacy "Gap 1 → Gap 2 → Main".
      if (currentSubPillKey && currentSubPillKey !== key) {
        var prev = pills[currentSubPillKey];
        if (prev && prev.classList.contains('active')) {
          prev.classList.remove('active');
          prev.classList.add('done');
          prev.textContent = prev._label;
        }
      }
      setStageState(key, state || 'active');
      currentSubPillKey = key;
    }

    function advancePriorStages(currentKey) {
      var idx = stageOrder.indexOf(currentKey);
      if (idx < 0) return;
      stageOrder.forEach(function(k, i) {
        var p = pills[k];
        if (p && i < idx && p.classList.contains('active')) {
          p.classList.remove('active');
          p.classList.add('done');
          p.textContent = p._label;
        }
      });
      // When leaving a stage that had sub-pills, mark them done too.
      Object.keys(pills).forEach(function(key) {
        var sep = key.indexOf('::');
        if (sep < 0) return;
        var parent = key.slice(0, sep);
        if (parent !== currentKey) {
          var p = pills[key];
          if (p && p.classList.contains('active')) {
            p.classList.remove('active');
            p.classList.add('done');
            p.textContent = p._label;
          }
        }
      });
    }

    var statusView = el('div', {class: 'ui-watch-status'});
    wrap.appendChild(statusView);
    var draftView = el('div', {class: 'ui-watch-draft', style: 'display:none'});
    wrap.appendChild(draftView);
    var articleView = el('div', {class: 'ui-watch-article', style: 'display:none'});
    var articleTitle = el('h1', {class: 'ui-watch-article-title'});
    var articleBody  = el('div', {class: 'ui-watch-article-body'});
    articleView.appendChild(articleTitle);
    articleView.appendChild(articleBody);
    wrap.appendChild(articleView);
    var doneActions = el('div', {class: 'ui-watch-done-actions', style: 'display:none'});
    wrap.appendChild(doneActions);

    function addStatus(message) {
      var line = el('div', {class: 'ui-watch-status-msg'}, [String(message || '')]);
      statusView.appendChild(line);
      statusView.scrollTop = statusView.scrollHeight;
    }

    var lastArticle = {title: '', content: ''};
    function showArticle(title, content) {
      lastArticle = {title: title || '', content: content || ''};
      statusView.style.display = 'none';
      articleView.style.display = '';
      articleTitle.textContent = title || '';
      uiRenderMarkdown(articleBody, content || '');
    }

    function renderDoneActions(lastEvent) {
      if (!cfg.on_done_actions || !cfg.on_done_actions.length) return;
      doneActions.innerHTML = '';
      doneActions.style.display = '';
      cfg.on_done_actions.forEach(function(act) {
        if (act.show_if_field && !(lastEvent || {})[act.show_if_field]) return;
        var url = substitute(act.url, lastEvent || {});
        var classes = 'ui-watch-action';
        if (act.variant) classes += ' ' + act.variant;
        var method = (act.method || 'GET').toUpperCase();
        if (method === 'CLIENT') {
          var cbtn = el('button', {class: classes}, [act.label || 'Action']);
          cbtn.addEventListener('click', function() {
            var fn = window.UIClientActions && window.UIClientActions[act.url];
            if (typeof fn !== 'function') { showToast('No handler for ' + act.url); return; }
            fn({event: lastEvent || {}, article: lastArticle, button: cbtn});
          });
          doneActions.appendChild(cbtn);
        } else if (method === 'POST') {
          var btn = el('button', {class: classes}, [act.label || 'Action']);
          btn.addEventListener('click', function() {
            fetch(url, {method: 'POST'}).then(function(r) {
              if (!r.ok) throw new Error('HTTP ' + r.status);
            }).catch(function(err) {
              showToast('Failed: ' + err.message);
            });
          });
          doneActions.appendChild(btn);
        } else {
          var attrs = {class: classes, href: url};
          if (act.new_tab) { attrs.target = '_blank'; attrs.rel = 'noopener'; }
          doneActions.appendChild(el('a', attrs, [act.label || 'Open']));
        }
      });
    }

    var pipelineDone = false;
    function markComplete(message, lastEvent) {
      pipelineDone = true;
      titleText.innerHTML = '';
      titleText.appendChild(document.createTextNode('✅ Complete'));
      if (cancelBtn) cancelBtn.style.display = 'none';
      Object.keys(pills).forEach(function(k) {
        var p = pills[k];
        if (p.classList.contains('active')) {
          p.classList.remove('active');
          p.classList.add('done');
          p.textContent = p._label;
        }
      });
      if (message) topicEl.textContent = message;
      renderDoneActions(lastEvent || {});
    }
    function markError(message) {
      pipelineDone = true;
      titleText.innerHTML = '';
      titleText.appendChild(document.createTextNode('❌ Error'));
      if (cancelBtn) cancelBtn.style.display = 'none';
      Object.keys(pills).forEach(function(k) {
        var p = pills[k];
        if (p.classList.contains('active')) {
          p.classList.remove('active');
          p.classList.add('error');
          p.textContent = p._label;
        }
      });
      if (message) addStatus('ERROR: ' + message);
    }

    if (cancelBtn) {
      cancelBtn.addEventListener('click', async function() {
        if (!(await window.uiConfirm('Cancel the pipeline?'))) return;
        fetch(cfg.cancel_url, {method: 'POST'}).then(function() {
          titleText.innerHTML = '';
          titleText.appendChild(document.createTextNode('⛔ Cancelled'));
          topicEl.textContent = 'Pipeline cancelled by user.';
          cancelBtn.style.display = 'none';
          if (evtSource) evtSource.close();
        }).catch(function() {});
      });
    }

    // Seed the header from /api/info before SSE arrives.
    fetchJSON(cfg.info_url).then(function(info) {
      info = info || {};
      if (info[topicField]) topicEl.textContent = info[topicField];
      if (info[doneField]) markComplete(info[topicField] || 'Pipeline finished', info);
    }).catch(function() {
      topicEl.textContent = 'Session not found or expired.';
    });

    var evtSource = null;
    function connectEvents() {
      evtSource = new EventSource(cfg.events_url);
      evtSource.onmessage = function(ev) {
        var data;
        try { data = JSON.parse(ev.data); } catch (_) { return; }
        var stage = data.stage;
        if (!stage) return;

        if (stage === draftStage) {
          var details = el('details', {class: 'ui-watch-draft-details', open: true});
          var summary = el('summary', {}, ['Rough draft (pre-voice pass)']);
          details.appendChild(summary);
          details.appendChild(el('div', {class: 'ui-watch-draft-body ui-md', html: mdToHTML(String(data.message || ''))}));
          draftView.innerHTML = '';
          draftView.appendChild(details);
          draftView.style.display = '';
          return;
        }
        if (stage === articleStage) {
          showArticle(data.title || data.message || '', data.content || data.message || '');
          return;
        }
        if (stage === doneStage || stage === 'stream_end') {
          markComplete(data.title || data.message || data[topicField] || 'Pipeline finished', data);
          if (evtSource) evtSource.close();
          return;
        }
        if (stage === errorStage) {
          markError(data.message);
          if (evtSource) evtSource.close();
          return;
        }
        // Generic stage pill update.
        if (stageMeta[stage]) {
          var meta = stageMeta[stage];
          if (meta.sub_pattern) {
            try {
              var re = new RegExp(meta.sub_pattern);
              var m = String(data.message || '').match(re);
              if (m) {
                var subKey = m[0];
                var label = meta.sub_label_template || '$1';
                label = label.replace(/\$(\d)/g, function(_, n) { return m[Number(n)] || ''; });
                ensureSubPill(stage, subKey, label, 'active');
                if (data.message) addStatus(data.message);
                advancePriorStages(stage);
                if (data.message) topicEl.textContent = data.message;
                return;
              }
            } catch (_) {}
          }
          setStageState(stage, 'active');
          advancePriorStages(stage);
        }
        if (data.message) {
          addStatus(data.message);
          topicEl.textContent = data.message;
        }
      };
      evtSource.onerror = function() {
        if (!evtSource) return;
        evtSource.close();
        evtSource = null;
        if (pipelineDone) return;
        // Reconnect after a delay; if the server reports done, switch
        // to completion view instead of reconnecting.
        setTimeout(function() {
          fetchJSON(cfg.info_url).then(function(info) {
            info = info || {};
            if (info[doneField]) {
              markComplete(info[topicField] || 'Pipeline finished', info);
              return;
            }
            connectEvents();
          }).catch(function() {
            topicEl.textContent = 'Connection lost. Retrying...';
            setTimeout(connectEvents, 5000);
          });
        }, 3000);
      };
    }
    connectEvents();
    return wrap;
  };

  components.api_key_panel = function(cfg) {
    var keyField = cfg.key_field || 'key';
    var wrap = el('div', {class: 'ui-apikey'});
    var input = el('input', {type: 'text', class: 'ui-apikey-input', readonly: 'readonly',
      placeholder: cfg.placeholder || 'No key generated'});
    wrap.appendChild(input);
    function setKey(v) { input.value = String(v || ''); }
    function load() {
      fetchJSON(cfg.source).then(function(d) {
        setKey((d || {})[keyField]);
      }).catch(function(err) { showToast('Failed to load: ' + err.message); });
    }
    if (cfg.generate_url) {
      var gen = el('button', {class: 'ui-apikey-btn'}, ['Generate']);
      gen.addEventListener('click', async function() {
        if (cfg.confirm_generate && !(await window.uiConfirm(cfg.confirm_generate))) return;
        gen.disabled = true;
        fetchJSON(cfg.generate_url, {method: 'POST'}).then(function(d) {
          setKey((d || {})[keyField]);
          showToast('Key rotated.');
        }).catch(function(err) {
          showToast('Failed: ' + err.message);
        }).then(function() {
          gen.disabled = false;
        });
      });
      wrap.appendChild(gen);
    }
    if (cfg.allow_copy) {
      var cp = el('button', {class: 'ui-apikey-btn'}, ['Copy']);
      cp.addEventListener('click', function() {
        if (!input.value) return;
        // Async clipboard API where available; fall back to
        // selectAll+execCommand on older / non-secure contexts.
        var done = function() { showToast('Copied.'); };
        var fail = function() { showToast('Copy failed: select manually.'); };
        if (navigator.clipboard && navigator.clipboard.writeText) {
          navigator.clipboard.writeText(input.value).then(done).catch(function() {
            input.select();
            try {
              if (document.execCommand('copy')) { done(); return; }
            } catch (_) {}
            fail();
          });
        } else {
          input.select();
          try {
            if (document.execCommand('copy')) { done(); return; }
          } catch (_) {}
          fail();
        }
      });
      wrap.appendChild(cp);
    }
    load();
    return wrap;
  };

  components.suggest_panel = function(cfg) {
    // Suggestion list with optional direction input + per-row
    // primary (click-the-row) and secondary (per-row button)
    // actions. Mirrors the legacy autoblog "Topic Ideas" UX.
    var wrap = el('div', {class: 'ui-suggest'});
    var controls = el('div', {class: 'ui-suggest-controls'});
    var direction = el('input', {type: 'text', class: 'ui-form-input ui-suggest-direction',
      placeholder: cfg.placeholder || 'Focus area (optional)...'});
    var btn = el('button', {class: 'ui-pl-btn ui-suggest-btn'},
      [el('span', {class: 'ui-pl-prefill-icon'}, ['✨']), ' ', cfg.suggest_label || 'Suggest']);
    controls.appendChild(direction);
    controls.appendChild(btn);
    wrap.appendChild(controls);
    var list = el('div', {class: 'ui-suggest-list'});
    wrap.appendChild(list);

    var qField = cfg.question_field || 'question';
    var hField = cfg.hook_field || 'hook';
    function pickField(item, primary, fallbacks) {
      if (item[primary]) return item[primary];
      for (var i = 0; i < fallbacks.length; i++) {
        if (item[fallbacks[i]]) return item[fallbacks[i]];
      }
      return '';
    }

    async function fireAction(action, item) {
      if (!action || !action.url) return Promise.resolve();
      if (action.confirm && !(await window.uiConfirm(action.confirm))) return Promise.resolve();
      var body = null;
      if (action.body_map) {
        body = {};
        Object.keys(action.body_map).forEach(function(k) {
          var src = action.body_map[k];
          body[k] = src === '__direction__' ? direction.value : item[src];
        });
      }
      var fetchOpts = {method: action.method || 'POST'};
      if (body) {
        fetchOpts.headers = {'Content-Type': 'application/json'};
        fetchOpts.body = JSON.stringify(body);
      }
      return fetch(action.url, fetchOpts).then(function(r) {
        if (!r.ok) throw new Error('HTTP ' + r.status);
        if (action.toast) {
          var msg = String(action.toast).replace(/\{question\}/g, pickField(item, qField, ['topic', 'text']))
            .replace(/\{hook\}/g, pickField(item, hField, ['description', 'summary']));
          showToast(msg);
        }
        // Refresh sibling lists declared in action.invalidate (e.g.
        // the Blog Queue table re-fetches after this row is queued).
        if (action.invalidate && action.invalidate.length) {
          window.uiInvalidate(action.invalidate);
        }
      }).catch(function(err) {
        showToast('Failed: ' + err.message);
      });
    }

    function loadSuggestions() {
      var orig = btn.textContent;
      btn.disabled = true;
      list.innerHTML = '<div class="ui-suggest-loading">Generating suggestions...</div>';
      var body = {};
      body[cfg.direction_field || 'direction'] = direction.value || '';
      fetch(cfg.url, {
        method: cfg.method || 'POST',
        headers: {'Content-Type': 'application/json'},
        body: JSON.stringify(body),
      }).then(function(r) {
        if (!r.ok) throw new Error('HTTP ' + r.status);
        return r.json();
      }).then(function(items) {
        list.innerHTML = '';
        if (!Array.isArray(items) || !items.length) {
          list.appendChild(el('div', {class: 'ui-suggest-empty'},
            [cfg.empty_text || 'No suggestions returned.']));
          return;
        }
        items.forEach(function(item) {
          var row = el('div', {class: 'ui-suggest-item'});
          var bodyEl = el('div', {class: 'ui-suggest-item-body'});
          var topic = pickField(item, qField, ['topic', 'text']);
          var hook = pickField(item, hField, ['description', 'summary']);
          if (topic) bodyEl.appendChild(el('div', {class: 'ui-suggest-item-q'}, [topic]));
          if (hook) bodyEl.appendChild(el('div', {class: 'ui-suggest-item-hook'}, [hook]));
          row.appendChild(bodyEl);
          if (cfg.primary_action) {
            bodyEl.style.cursor = 'pointer';
            bodyEl.addEventListener('click', function() {
              fireAction(cfg.primary_action, item);
            });
          }
          if (cfg.secondary_action) {
            var secBtn = el('button', {class: 'ui-pl-btn ui-suggest-secondary'},
              [cfg.secondary_action.label || 'Action']);
            secBtn.addEventListener('click', function(ev) {
              ev.stopPropagation();
              fireAction(cfg.secondary_action, item).then(function() {
                row.style.opacity = '0.4';
                row.style.pointerEvents = 'none';
              });
            });
            row.appendChild(secBtn);
          }
          list.appendChild(row);
        });
      }).catch(function(err) {
        list.innerHTML = '';
        list.appendChild(el('div', {class: 'ui-suggest-empty'}, ['Failed: ' + err.message]));
      }).then(function() {
        btn.disabled = false;
        btn.textContent = orig;
      });
    }

    btn.addEventListener('click', loadSuggestions);
    direction.addEventListener('keydown', function(ev) {
      if (ev.key === 'Enter') {
        ev.preventDefault();
        loadSuggestions();
      }
    });
    return wrap;
  };

  components.bar_chart = function(cfg) {
    var wrap = el('div', {class: 'ui-chart'}, [uiLoading()]);
    var height = cfg.height_px || 200;
    var decimals = cfg.y_decimals != null ? cfg.y_decimals : 2;
    var prefix = cfg.y_prefix || '';
    // Cap the plot width. In a full-width section on a wide screen the
    // chart would otherwise run the whole screen: bars turn into slabs
    // and the axis text scales with them. Capped and left-aligned, it
    // stays a chart. Redrawn on resize so the geometry matches the
    // pixels it actually occupies (see drawnW below).
    var maxW = cfg.max_width_px || 900;
    wrap.style.maxWidth = maxW + 'px';
    var drawnW = 0;

    function fmtX(v) {
      if (cfg.x_format === 'date' && v) {
        // Accept "YYYY-MM-DD" → "MMM DD".
        var m = String(v).match(/^(\d{4})-(\d{2})-(\d{2})$/);
        if (m) {
          var d = new Date(Number(m[1]), Number(m[2])-1, Number(m[3]));
          return d.toLocaleDateString(undefined, {month: 'short', day: 'numeric'});
        }
      }
      return String(v);
    }
    function fmtY(n) { return prefix + Number(n).toFixed(decimals); }

    function draw(data) {
      wrap.innerHTML = '';
      // Position the wrap relatively so the tooltip can absolute-pos against it.
      wrap.style.position = 'relative';
      if (!data.length) {
        wrap.appendChild(el('div', {class: 'ui-chart-empty'}, [cfg.empty_text || 'No data yet.']));
        return;
      }
      var max = 0;
      data.forEach(function(p){ if (Number(p[cfg.y_field]) > max) max = Number(p[cfg.y_field]); });
      if (max === 0) max = 1; // avoid divide-by-zero, all-zero series renders flat

      // Instant-feedback tooltip element. Updated on bar mousemove.
      var tip = el('div', {class: 'ui-chart-tip'});
      tip.style.display = 'none';
      wrap.appendChild(tip);

      // Build SVG. The viewBox tracks the box the chart actually
      // occupies (capped at maxW) so user units are ~1 CSS pixel: the
      // bars fill the width without the non-uniform scale that would
      // otherwise smear the axis labels sideways.
      var svgNS = 'http://www.w3.org/2000/svg';
      // A floor of 200, not 320: a phone's card is narrower than 320, and a
      // viewBox wider than the box squeezed the drawing sideways, labels too.
      var W = Math.max(200, Math.min(maxW, wrap.clientWidth || maxW));
      var H = height, P = 20; // padding
      drawnW = W;
      var bw = (W - P*2) / data.length;
      var svg = document.createElementNS(svgNS, 'svg');
      svg.setAttribute('viewBox', '0 0 ' + W + ' ' + H);
      svg.setAttribute('preserveAspectRatio', 'none');
      svg.setAttribute('width', '100%');
      svg.setAttribute('height', String(H));
      svg.classList.add('ui-chart-svg');

      // Y axis baseline.
      var axis = document.createElementNS(svgNS, 'line');
      axis.setAttribute('x1', String(P)); axis.setAttribute('y1', String(H - P));
      axis.setAttribute('x2', String(W - P)); axis.setAttribute('y2', String(H - P));
      axis.setAttribute('class', 'ui-chart-axis');
      svg.appendChild(axis);

      // Max-value gridline + label.
      var gridY = P;
      var grid = document.createElementNS(svgNS, 'line');
      grid.setAttribute('x1', String(P)); grid.setAttribute('y1', String(gridY));
      grid.setAttribute('x2', String(W - P)); grid.setAttribute('y2', String(gridY));
      grid.setAttribute('class', 'ui-chart-grid');
      svg.appendChild(grid);
      var maxLabel = document.createElementNS(svgNS, 'text');
      maxLabel.setAttribute('x', String(P - 4));
      maxLabel.setAttribute('y', String(gridY + 4));
      maxLabel.setAttribute('class', 'ui-chart-axis-label');
      maxLabel.setAttribute('text-anchor', 'end');
      maxLabel.textContent = fmtY(max);
      svg.appendChild(maxLabel);

      data.forEach(function(p, i) {
        var v = Number(p[cfg.y_field]) || 0;
        var x = P + i * bw + bw * 0.15;
        var w = bw * 0.7;
        var h = (v / max) * (H - P*2);
        var y = H - P - h;
        var bar = document.createElementNS(svgNS, 'rect');
        bar.setAttribute('x', String(x));
        bar.setAttribute('y', String(y));
        bar.setAttribute('width', String(w));
        bar.setAttribute('height', String(h));
        bar.setAttribute('class', 'ui-chart-bar');
        // Instant tooltip — show on enter, position on move, hide on leave.
        // Hover area extends slightly beyond the bar so thin bars are
        // still easy to grab without pixel-precise aim.
        var hover = document.createElementNS(svgNS, 'rect');
        hover.setAttribute('x', String(P + i * bw));
        hover.setAttribute('y', String(P));
        hover.setAttribute('width', String(bw));
        hover.setAttribute('height', String(H - P*2));
        hover.setAttribute('fill', 'transparent');
        hover.style.cursor = 'crosshair';
        // Build the tooltip body — headline (date + cost), then the
        // optional breakdown rows in a compact two-column layout.
        // Every piece is escaped: the values are the data's, and the tip is
        // written as HTML, so a record carrying markup would otherwise run
        // on the page as whoever is looking at the chart.
        var tipEsc = function(x) { return String(x == null ? '' : x).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;'); };
        var buildTip = function() {
          var parts = [];
          parts.push('<div class="ui-chart-tip-h">' + tipEsc(fmtX(p[cfg.x_field])) + '</div>');
          parts.push('<div class="ui-chart-tip-y">' + tipEsc(fmtY(v)) + '</div>');
          if (cfg.breakdown && cfg.breakdown.length) {
            parts.push('<div class="ui-chart-tip-rows">');
            cfg.breakdown.forEach(function(pair) {
              var rawV = p[pair.field];
              if (rawV == null) return;
              var fv = fmt(rawV, pair.format);
              parts.push(
                '<div class="ui-chart-tip-row">' +
                  '<span class="ui-chart-tip-label">' + tipEsc(pair.label) + '</span>' +
                  '<span class="ui-chart-tip-val' + (pair.mono ? ' mono' : '') + '">' + tipEsc(fv) + '</span>' +
                '</div>'
              );
            });
            parts.push('</div>');
          }
          return parts.join('');
        };
        var tipHTML = buildTip();
        var showTip = function(ev) {
          tip.innerHTML = tipHTML;
          tip.style.display = 'block';
          var rect = wrap.getBoundingClientRect();
          var x = ev.clientX - rect.left;
          var y = ev.clientY - rect.top;
          // Flip horizontally if the tooltip would clip the right edge.
          var tw = tip.offsetWidth, th = tip.offsetHeight;
          var tx = x + 12; if (tx + tw + 8 > rect.width) tx = x - tw - 12;
          var ty = y - th - 8; if (ty < 4) ty = y + 16;
          tip.style.left = Math.max(4, tx) + 'px';
          tip.style.top  = ty + 'px';
        };
        hover.addEventListener('mouseenter', showTip);
        hover.addEventListener('mousemove', showTip);
        hover.addEventListener('mouseleave', function(){ tip.style.display = 'none'; });
        // A touch screen has no hover to follow: a tap on a bar shows its
        // values, and a tap anywhere else on the chart puts them away.
        hover.addEventListener('click', function(ev) { ev.stopPropagation(); showTip(ev); });
        svg.appendChild(bar);
        svg.appendChild(hover);

        // X-axis label every Nth bar so they don't overlap.
        var step = Math.ceil(data.length / 10);
        if (i % step === 0 || i === data.length - 1) {
          var tx = document.createElementNS(svgNS, 'text');
          tx.setAttribute('x', String(x + w/2));
          tx.setAttribute('y', String(H - 4));
          tx.setAttribute('text-anchor', 'middle');
          tx.setAttribute('class', 'ui-chart-axis-label');
          tx.textContent = fmtX(p[cfg.x_field]);
          svg.appendChild(tx);
        }
      });
      wrap.appendChild(svg);
      wrap.onclick = function() { tip.style.display = 'none'; };

      // Total summary below chart.
      var total = data.reduce(function(s, p){ return s + (Number(p[cfg.y_field]) || 0); }, 0);
      wrap.appendChild(el('div', {class: 'ui-chart-summary'}, [
        'Total over ' + data.length + ' periods: ' + fmtY(total),
      ]));
    }

    fetchJSON(cfg.source).then(function(d) {
      var data = Array.isArray(d) ? d : (d && d.data) || [];
      draw(data);
      // Redraw when the available width changes — a window resize, or the
      // first time a chart that loaded inside a hidden tab is shown (it
      // measures 0 there and falls back to the cap).
      if (window.ResizeObserver) {
        new ResizeObserver(function() {
          var w = Math.max(320, Math.min(maxW, wrap.clientWidth || maxW));
          if (Math.abs(w - drawnW) < 8) return;
          draw(data);
        }).observe(wrap);
      }
    }).catch(function(err){ wrap.textContent = 'Failed: ' + err.message; });
    return wrap;
  };

  // Generic multi-series chart renderer (bar / line / area / pie): a
  // pure spec -> SVG-string function. Wrapped in its own IIFE so helper
  // names (fmt/num/esc/...) don't collide with the runtime's globals.
  // Axis / text / grid colors reference theme tokens so the chart
  // follows light/dark; series use a fixed categorical palette led by
  // the platform accent. Lifted from the app-local prototype once its
  // rendering was proven. Exposed as window.uiChartSVG so app block
  // renderers can reuse it too.
  var uiChartSVG = (function() {
    var PALETTE = ['#6366f1','#14b8a6','#f59e0b','#ef4444','#22c55e','#a855f7','#06b6d4','#f97316'];
    function esc(s){ return String(s==null?'':s).replace(/&/g,'&amp;').replace(/</g,'&lt;').replace(/>/g,'&gt;').replace(/"/g,'&quot;'); }
    function num(v){ var n = typeof v==='number'?v:parseFloat(v); return isFinite(n)?n:0; }
    function fmt(v){
      if (Math.abs(v)>=1000000) return (v/1000000).toFixed(1).replace(/\.0$/,'')+'M';
      if (Math.abs(v)>=1000) return (v/1000).toFixed(1).replace(/\.0$/,'')+'k';
      return (Math.round(v*100)/100).toString();
    }
    function niceMax(max){
      if (max<=0) return {max:1,step:0.25};
      var pow = Math.pow(10, Math.floor(Math.log(max)/Math.LN10));
      var norm = max/pow, nn = norm<=1?1:norm<=2?2:norm<=5?5:10;
      var step = (nn/4)*pow;
      return {max: Math.ceil(max/step)*step, step: step};
    }
    function barBandCenter(mL, pw, n, i){ var band = pw/Math.max(1,n); return mL + band*i + band/2; }
    // val is the DATA value (shown in the hover <title>); h is the pixel
    // height (drives geometry). They differ — passing h to the title
    // would show pixels, not the number the bar represents.
    function rect(x,y,w,h,ci,val){
      var c = PALETTE[ci % PALETTE.length];
      return '<rect x="'+x.toFixed(1)+'" y="'+y.toFixed(1)+'" width="'+w.toFixed(1)+'" height="'+Math.max(0,h).toFixed(1)+'" rx="2" fill="'+c+'"><title>'+fmt(val)+'</title></rect>';
    }
    function bars(series,n,mL,pw,ph,mT,yMax,stacked,svg){
      var band = pw/Math.max(1,n), groupW = band*0.7, nS = Math.max(1,series.length);
      for (var i=0;i<n;i++){
        var x0 = mL + band*i + (band-groupW)/2;
        if (stacked){
          var accH=0;
          for (var s=0;s<series.length;s++){ var v=num((series[s].points||[])[i]), h=(ph*v)/yMax, y=mT+ph-accH-h; svg.push(rect(x0,y,groupW,h,s,v)); accH+=h; }
        } else {
          var bw = groupW/nS;
          for (var s2=0;s2<series.length;s2++){ var v2=num((series[s2].points||[])[i]), h2=(ph*v2)/yMax, y2=mT+ph-h2; svg.push(rect(x0+bw*s2, y2, Math.max(1,bw-1), h2, s2, v2)); }
        }
      }
    }
    function lines(series,n,xFor,yFor,mT,ph,fill,svg){
      for (var s=0;s<series.length;s++){
        var c = PALETTE[s % PALETTE.length], pts = series[s].points||[], d='';
        for (var i=0;i<n;i++){ d += (i===0?'M':'L') + xFor(i).toFixed(1) + ',' + yFor(num(pts[i])).toFixed(1) + ' '; }
        if (fill && n>0){
          var area = d + 'L'+xFor(n-1).toFixed(1)+','+(mT+ph).toFixed(1)+' L'+xFor(0).toFixed(1)+','+(mT+ph).toFixed(1)+' Z';
          svg.push('<path d="'+area+'" fill="'+c+'" opacity="0.15"/>');
        }
        svg.push('<path d="'+d.trim()+'" fill="none" stroke="'+c+'" stroke-width="2" stroke-linejoin="round" stroke-linecap="round"/>');
        for (var j=0;j<n;j++){ svg.push('<circle cx="'+xFor(j).toFixed(1)+'" cy="'+yFor(num(pts[j])).toFixed(1)+'" r="2.5" fill="'+c+'"/>'); }
      }
    }
    function legend(series,x,y,svg){
      var cx=x;
      for (var s=0;s<series.length;s++){
        var c = PALETTE[s % PALETTE.length], name = series[s].name || ('Series '+(s+1));
        svg.push('<rect x="'+cx+'" y="'+(y-8)+'" width="10" height="10" rx="2" fill="'+c+'"/>');
        svg.push('<text x="'+(cx+14)+'" y="'+y+'" fill="var(--text-mute)" font-size="11">'+esc(name)+'</text>');
        cx += 24 + name.length*6.2;
      }
    }
    function pie(spec,W,H,svg){
      var labels = spec.labels||[], series = spec.series||[], slices=[];
      if (series.length && series[0] && series[0].value!=null){
        slices = series.map(function(s,i){ return {name:s.name||labels[i]||('#'+(i+1)), value:num(s.value)}; });
      } else {
        var pts=(series[0]&&series[0].points)||[];
        slices = labels.map(function(l,i){ return {name:l, value:num(pts[i])}; });
      }
      var total = slices.reduce(function(a,s){ return a+Math.max(0,s.value); },0)||1;
      var cx=H/2, cy=H/2+(spec.title?8:0), r=Math.min(H, W*0.5)/2-16;
      if (spec.title) svg.push('<text x="10" y="18" fill="var(--text-hi)" font-size="14" font-weight="600">'+esc(spec.title)+'</text>');
      var ang=-Math.PI/2;
      for (var i=0;i<slices.length;i++){
        var frac = Math.max(0,slices[i].value)/total, end = ang+frac*Math.PI*2, large = frac>0.5?1:0;
        var x1=cx+r*Math.cos(ang), y1=cy+r*Math.sin(ang), x2=cx+r*Math.cos(end), y2=cy+r*Math.sin(end);
        var c = PALETTE[i % PALETTE.length];
        if (frac>=0.9999){ svg.push('<circle cx="'+cx+'" cy="'+cy.toFixed(1)+'" r="'+r.toFixed(1)+'" fill="'+c+'"/>'); }
        else {
          svg.push('<path d="M'+cx+','+cy.toFixed(1)+' L'+x1.toFixed(1)+','+y1.toFixed(1)+' A'+r.toFixed(1)+','+r.toFixed(1)+' 0 '+large+' 1 '+x2.toFixed(1)+','+y2.toFixed(1)+' Z" fill="'+c+'"><title>'+esc(slices[i].name)+': '+fmt(slices[i].value)+'</title></path>');
        }
        ang=end;
      }
      var lx=W*0.62, ly=24;
      for (var j=0;j<slices.length;j++){
        var cc = PALETTE[j % PALETTE.length], pct = Math.round((Math.max(0,slices[j].value)/total)*100);
        svg.push('<rect x="'+lx+'" y="'+(ly-9)+'" width="10" height="10" rx="2" fill="'+cc+'"/>');
        svg.push('<text x="'+(lx+15)+'" y="'+ly+'" fill="var(--text)" font-size="11">'+esc(slices[j].name)+' ('+pct+'%)</text>');
        ly+=20;
      }
      svg.push('</svg>');
      return svg.join('');
    }
    function draw(spec){
      spec = spec||{};
      var opt = spec.options||{}, W = num(opt.width)||640, H = num(opt.height)||360;
      var type = (spec.type||'bar').toLowerCase(), title = spec.title||'', labels = spec.labels||[], series = spec.series||[];
      var legendOn = opt.legend !== false;
      var svg = [];
      svg.push('<svg viewBox="0 0 '+W+' '+H+'" width="100%" font-family="-apple-system,BlinkMacSystemFont,Segoe UI,sans-serif" style="max-width:100%;height:auto">');
      if (type==='pie') return pie(spec,W,H,svg);
      var mL=46, mR=14, mT=title?30:14, mB=legendOn?46:30, pw=W-mL-mR, ph=H-mT-mB;
      if (title) svg.push('<text x="'+mL+'" y="18" fill="var(--text-hi)" font-size="14" font-weight="600">'+esc(title)+'</text>');
      var stacked = !!opt.stacked && type==='bar';
      var n = labels.length || (series[0] && series[0].points ? series[0].points.length : 0), maxV=0;
      for (var i=0;i<n;i++){
        var sum=0;
        for (var s=0;s<series.length;s++){ var v=num((series[s].points||[])[i]); if (stacked) sum+=v; else if (v>maxV) maxV=v; }
        if (stacked && sum>maxV) maxV=sum;
      }
      var nice = niceMax(maxV), yMax = nice.max, yStep = nice.step;
      var xFor = function(i){ return mL + (n<=1 ? pw/2 : (pw*i)/(n-1)); };
      var yFor = function(v){ return mT + ph - (ph*v)/yMax; };
      for (var g=0; g<=yMax+1e-9; g+=yStep){
        var gy = yFor(g);
        svg.push('<line x1="'+mL+'" y1="'+gy.toFixed(1)+'" x2="'+(W-mR)+'" y2="'+gy.toFixed(1)+'" stroke="var(--border)" stroke-width="1" '+(g===0?'':'stroke-dasharray="2,3" ')+'opacity="0.7"/>');
        svg.push('<text x="'+(mL-6)+'" y="'+(gy+3).toFixed(1)+'" fill="var(--text-mute)" font-size="10" text-anchor="end">'+fmt(g)+'</text>');
      }
      for (var xi=0; xi<n; xi++){
        var lx = (type==='bar') ? barBandCenter(mL,pw,n,xi) : xFor(xi);
        svg.push('<text x="'+lx.toFixed(1)+'" y="'+(mT+ph+14)+'" fill="var(--text-mute)" font-size="10" text-anchor="middle">'+esc(labels[xi]!=null?labels[xi]:xi)+'</text>');
      }
      if (type==='bar') bars(series,n,mL,pw,ph,mT,yMax,stacked,svg);
      else lines(series,n,xFor,yFor,mT,ph,type==='area',svg);
      if (legendOn) legend(series,mL,H-16,svg);
      svg.push('</svg>');
      return svg.join('');
    }
    return draw;
  })();
  window.uiChartSVG = uiChartSVG;

  components.chart_panel = function(cfg) {
    var wrap = el('div', {class: 'ui-chart-panel'});
    function specFromCfg() {
      return {type: cfg.chart_type, title: cfg.title, labels: cfg.labels, series: cfg.series, options: cfg.options};
    }
    function render(spec) { wrap.innerHTML = uiChartSVG(spec); }
    function reload() {
      return fetchJSON(cfg.source).then(function(d) {
        var spec = specFromCfg();
        if (d) {
          // Endpoint fields override the declared defaults, so a
          // source_script can drive type/title/data entirely.
          if (d.chart_type) spec.type = d.chart_type;
          if (d.title != null) spec.title = d.title;
          if (d.labels) spec.labels = d.labels;
          if (d.series) spec.series = d.series;
          if (d.options) spec.options = d.options;
        }
        render(spec);
      }).catch(function(err) {
        wrap.textContent = 'Failed to load chart: ' + (err && err.message ? err.message : err);
      });
    }
    if (cfg.source) {
      wrap.textContent = ''; wrap.appendChild(uiLoading());
      reload();
      // A chart of live data is the case auto-refresh exists for, and this was
      // the one source-backed component that could not do it.
      uiAutoRefresh(cfg.auto_refresh_ms, reload);
      // Same event-driven refresh the table and display panels honor, so a
      // record write updates a chart computed FROM those records. On WINDOW,
      // where uiInvalidate dispatches: an event sent to window never reaches
      // document, so a chart listening there kept its old drawing after every
      // form save until the page was reloaded.
      window.addEventListener('ui-data-changed', function(ev) {
        if (window.uiSourceHit(ev.detail && ev.detail.sources, cfg.source)) reload();
      });
    } else {
      render(specFromCfg());
    }
    return wrap;
  };

  // uiRunButton is a button for work on the server that can outlive the page
  // that started it: a maintenance pass, a re-check, an import. One for every
  // surface that offers one (an ActionList row, a FormPanel's Actions), so
  // each shows the same spinner, live count, Stop and ending.
  //
  // o: label, confirm, postTo, method (default POST), progressURL,
  // cancelTo, invalidate, afterDone(reply). URLs are used as given.
  // Returns {btn, status, stop}: the button, the status line beside it, and
  // Stop (null without cancelTo), for the caller to lay out.
  //
  // The running display is a thing that can be STARTED rather than a
  // consequence of clicking. A run outlives the page that started it, so the
  // page can arrive to find one already going: after a reload, in a second
  // tab, or on coming back from somewhere else. Both entrances need the same
  // spinner, the same live count and the same ending, so one function begins
  // it from either the click or the arrival probe. An earlier version painted
  // the spinner inline in the click handler, which is why a returning page
  // showed an idle row while the pass was still running.
  //
  // A spinner, not an ellipsis: a run that takes minutes has to look alive,
  // and a static "..." is indistinguishable from a hung one.
  window.uiRunButton = function(o) {
    var status = el('span', {class: 'ui-actionlist-status'});
    var purl = o.progressURL || '';
    var btn;
    var running = null; // {stop} while a run is being shown here
    // Stop, beside the spinner while a run is shown, when there is somewhere
    // to send it. Anything long enough to watch is long enough to stop. It
    // only asks: the run's own ending (its POST returning, or an outcome on
    // the progress source) clears the row.
    var stopBtn = null;
    if (o.cancelTo) {
      stopBtn = el('button', {class: 'ui-row-btn', type: 'button', onclick: function() {
        stopBtn.disabled = true;
        stopBtn.textContent = 'Stopping';
        fetchJSON(o.cancelTo, {method: 'POST'}).then(function(r) {
          if (r && r.message) showToast(r.message);
        }).catch(function(err) {
          stopBtn.disabled = false;
          stopBtn.textContent = 'Stop';
          showToast('Failed: ' + err.message);
        });
      }}, ['Stop']);
      stopBtn.style.display = 'none';
    }
    function showRunning(sinceMs, onDone, firstNote) {
      if (running) return running;
      if (stopBtn) {
        stopBtn.disabled = false;
        stopBtn.textContent = 'Stop';
        stopBtn.style.display = '';
      }
      // firstNote: what the arrival probe already read, so a rejoined row
      // says where the run is at once rather than "working" until the first
      // poll lands.
      var frames = '⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏', fi = 0, note = firstNote || '';
      var started = sinceMs || Date.now();
      btn.disabled = true;
      function paint() {
        var secs = Math.round((Date.now() - started) / 1000);
        status.textContent = frames[fi % frames.length] + ' ' +
          (note || (secs >= 3 ? secs + 's' : 'working'));
        fi++;
      }
      paint();
      var spin = setInterval(paint, 120);
      var poll = null;
      if (purl) {
        poll = setInterval(function() {
          fetchJSON(purl).then(function(p) {
            if (!p) return;
            if (typeof p.progress === 'string' && p.progress) { note = p.progress; return; }
            // Progress gone and an outcome in its place: the pass ended, and
            // this page is watching rather than waiting on a POST, so nothing
            // else will tell it.
            if (p.outcome && onDone) onDone(p.outcome);
          }).catch(function(){});
        }, 1500);
      }
      running = {stop: function() {
        clearInterval(spin);
        if (poll) clearInterval(poll);
        running = null;
        btn.disabled = false;
        if (stopBtn) stopBtn.style.display = 'none';
      }};
      return running;
    }
    // ended is a run this page watched to its end without a POST to wait on:
    // what it changed is refreshed (invalidate), or a list beside it would
    // show the state from before the run.
    function ended(outcome) {
      if (running) running.stop();
      status.textContent = outcome;
      if (o.invalidate) window.uiInvalidate(o.invalidate);
    }

    btn = el('button', {class: 'ui-row-btn', type: 'button', onclick: async function() {
      if (o.confirm && !(await window.uiConfirm(o.confirm))) return;
      var run = showRunning(Date.now(), null);
      fetchJSON(o.postTo, {method: o.method || 'POST'}).then(function(r) {
        run.stop();
        // {running: true}: the action STARTED work that outlives this request
        // (a job of minutes or hours). Its return is not its end, so keep the
        // spinner and poll the progress source until an outcome arrives,
        // exactly as a page arriving mid-run would.
        if (r && typeof r === 'object' && r.running && purl) {
          if (r.message) showToast(r.message);
          showRunning(Date.now(), ended);
          return;
        }
        // Prefer an explicit {message}; else surface a {fixed}/{removed}
        // digit; else a bare "done".
        if (r && typeof r === 'object' && r.message) {
          status.textContent = 'done';
          showToast(r.message);
        } else if (r && typeof r === 'object') {
          var n = r.fixed != null ? r.fixed : (r.removed != null ? r.removed : null);
          status.textContent = n != null ? ('done - ' + n) : 'done';
        } else {
          status.textContent = 'done';
        }
        setTimeout(function(){ status.textContent = ''; }, 4000);
        if (o.invalidate) window.uiInvalidate(o.invalidate);
        if (o.afterDone) o.afterDone(r);
      }).catch(function(err) {
        run.stop();
        status.textContent = '';
        showToast('Failed: ' + err.message);
      });
    }}, [o.label]);

    // On arrival: is one already running, and how did the last one end? A
    // page that did not start the run has no POST to wait on, so this is the
    // only way it learns either.
    if (purl) {
      fetchJSON(purl).then(function(p) {
        if (!p || running) return;
        if (p.progress) {
          showRunning(Date.now(), ended, p.progress);
        } else if (p.outcome) {
          status.textContent = p.outcome;
        }
      }).catch(function(){});
    }
    return {btn: btn, status: status, stop: stopBtn};
  };
  // end uiRunButton

  components.action_list = function(cfg) {
    var wrap = el('div', {class: 'ui-actionlist'}, [uiLoading()]);
    var labelField = cfg.label_field || 'Label';
    var descField  = cfg.desc_field  || 'Desc';
    var histField  = cfg.history_field || '';
    var btnText    = cfg.button_text || 'Run';
    function load() {
      fetchJSON(cfg.source).then(function(items) {
        wrap.innerHTML = '';
        if (!items || !items.length) {
          wrap.appendChild(el('div', {class: 'ui-actionlist-empty'}, [cfg.empty_text || 'Nothing here.']));
          return;
        }
        items.forEach(function(item) {
          // Per-item overrides (additive, backward-compatible): an item may
          // carry its own button label + confirm prompt, so a list can render
          // distinctly-labeled buttons (e.g. app action buttons) rather than
          // one shared verb.
          var itemBtnText = item.button || btnText;
          var itemConfirm = item.confirm || cfg.confirm;
          var purl = cfg.progress_source ? substitute(cfg.progress_source, item) : '';
          var rb = window.uiRunButton({label: itemBtnText, confirm: itemConfirm,
            postTo: substitute(cfg.post_to, item), method: cfg.method, progressURL: purl,
            cancelTo: cfg.cancel_to ? substitute(cfg.cancel_to, item) : '',
            invalidate: cfg.invalidate, afterDone: cfg.reload_self ? load : null});
          var status = rb.status, stopBtn = rb.stop, btn = rb.btn;

          var row = el('div', {class: 'ui-actionlist-row'}, [
            el('div', {class: 'ui-actionlist-text'}, [
              // Render the label only when present — items that label their
              // OWN button (item.button) often have no separate row label, and
              // a literal '?' placeholder reads as broken.
              item[labelField] ? el('div', {class: 'ui-actionlist-label'}, [item[labelField]]) : null,
              item[descField] ? el('div', {class: 'ui-actionlist-desc'}, [item[descField]]) : null,
              // What happened last time, under what this action is. Muted and
              // separate: the description never changes and this changes every
              // press, so running them together makes the fixed part look
              // volatile and hides the part that is news.
              (histField && item[histField]) ? el('div', {class: 'ui-actionlist-history'}, [item[histField]]) : null,
            ]),
            status, stopBtn, btn,
          ]);
          // Beside: more for the same item, drawn after its button.
          if (cfg.beside && cfg.beside.length) {
            var beside = el('span', {class: 'ui-actionlist-beside'});
            cfg.beside.forEach(function(c) { mountComponent(c, beside, item); });
            row.appendChild(beside);
          }
          wrap.appendChild(row);
        });
      }).catch(function(err){ wrap.textContent = 'Failed: ' + err.message; });
    }
    load();
    // Refetch when something else on the page changes what the list says,
    // as tables and display panels do: a setting saved beside the list (a
    // form whose invalidate names this source) changes its rows' text, and
    // without this the list kept describing the old setting until a reload.
    window.addEventListener('ui-data-changed', function(ev) {
      if (window.uiSourceHit(ev.detail && ev.detail.sources, cfg.source)) load();
    });
    return wrap;
  };

  function renderDotCell(col, value) {
    // Same badges array as the badge renderer, but only Color is
    // honored — the cell renders just a colored dot, no text. Used
    // for status indicators where a label is redundant ("Enabled"
    // next to a green dot is noise).
    var match = null;
    if (col.badges) {
      for (var i = 0; i < col.badges.length; i++) {
        var b = col.badges[i];
        if (b.value === value || (b.value === false && !value) || (b.value === true && !!value)) {
          match = b;
          break;
        }
      }
    }
    var color = match ? (match.color || 'mute') : 'mute';
    var cell = el('div', {class: 'ui-table-cell'});
    if (col.flex) cell.style.flex = col.flex;
    var label = match && match.label ? match.label : '';
    cell.appendChild(el('span', {class: 'ui-dot ' + color, title: label}));
    return cell;
  }
  function renderBadgeCell(col, value) {
    var match = null;
    if (col.badges) {
      for (var i = 0; i < col.badges.length; i++) {
        var b = col.badges[i];
        // Loose equality so JSON false/0/"" all match a Value: false rule.
        if (b.value === value || (b.value === false && !value) || (b.value === true && !!value)) {
          match = b;
          break;
        }
      }
    }
    var label = match ? match.label : (value == null ? '' : String(value));
    var color = match ? (match.color || 'mute') : 'mute';
    // ui-table-cell-badge: on a phone, where cells stack, a badge sits on
    // the row's name line rather than taking a line of its own.
    var cell = el('div', {class: 'ui-table-cell ui-table-cell-badge'});
    if (col.flex) cell.style.flex = col.flex;
    // No matching badge and no meaningful value → render an empty cell, not
    // an empty pill. Lets a column carry an "only when true" badge (e.g. a
    // draft "Needs secret" flag mapped solely for Value:true) without
    // boxing every other row with a blank badge.
    if (!match && (value == null || value === false || value === '')) {
      return cell;
    }
    // Spin: the state means work is going on, so it moves (a static badge
    // reads the same as a hung one).
    var kids = [label];
    if (match && match.spin) kids.unshift(el('span', {class: 'ui-watch-spinner'}));
    cell.appendChild(el('span', {class: 'ui-badge ' + color}, kids));
    return cell;
  }

  components.stack = function(cfg, ctx) {
    var wrap = el('div', {class: 'ui-stack' + (cfg.row ? ' row' : '')});
    (cfg.items || []).forEach(function(item) { mountComponent(item, wrap, ctx); });
    return wrap;
  };

  // subsection — a headed part of a section (see ui.Subsection): its title,
  // an optional subtitle and info detail, then its body.
  components.subsection = function(cfg, ctx) {
    var wrap = el('div', {class: 'ui-subsection'});
    if (cfg.id) wrap.id = cfg.id;
    wrap.appendChild(el('div', {class: 'ui-subsection-h'}, [
      el('span', {text: cfg.title || ''}),
      window.uiInfoIcon(cfg.detail),
    ]));
    if (cfg.subtitle) wrap.appendChild(el('div', {class: 'ui-section-sub'}, [cfg.subtitle]));
    if (cfg.body) mountComponent(cfg.body, wrap, ctx);
    return wrap;
  };

  // button — a single action button that POSTs to an endpoint. The
  // standalone-component form of a row-action button, so it can sit inside a
  // Stack / Expand panel. When mounted in a row expander, ctx is the row
  // record: only_if / hide_if gate rendering on a row field, and {row_key}
  // placeholders in the url were already substituted at expand time. On
  // success it refreshes any invalidate sources and surfaces a server message.
  components.button = function(cfg, ctx) {
    if (ctx) {
      if (cfg.only_if && !ctx[cfg.only_if]) return el('span', {style: 'display:none'});
      if (cfg.hide_if && ctx[cfg.hide_if]) return el('span', {style: 'display:none'});
    }
    var classes = 'ui-row-btn';
    if (cfg.variant) classes += ' ' + cfg.variant;
    var btn = el('button', {class: classes, onclick: async function() {
      if (cfg.confirm && !(await window.uiConfirm(cfg.confirm))) return;
      btn.disabled = true;
      fetchJSON(cfg.url, {method: cfg.method || 'POST'}).then(function(r) {
        btn.disabled = false;
        if (cfg.invalidate && window.uiInvalidate) window.uiInvalidate(cfg.invalidate);
        if (r && typeof r === 'object' && r.message) showToast(r.message);
      }).catch(function(err) {
        btn.disabled = false;
        showToast('Failed: ' + err.message);
      });
    }}, [cfg.label || '...']);
    return btn;
  };

  // toolbar — a standalone horizontal row of action buttons (ToolbarAction
  // shape). Lets any page host a reusable control bar; client
  // actions dispatch via window.UIClientActions (the same registry the panel
  // toolbars use), so a specialized seed agent's config controls work here.
  components.toolbar = function(cfg) {
    var bar = el('div', {style: 'display:flex;gap:0.4rem;align-items:center;flex-wrap:wrap'});
    (cfg.actions || []).forEach(function(a) {
      var cls = 'ui-row-btn';
      if (a.variant) cls += ' ' + a.variant;
      var btn = el('button', {type: 'button', class: cls, title: a.title || '', onclick: async function() {
        if (a.confirm && window.uiConfirm && !(await window.uiConfirm(a.confirm))) return;
        var method = a.method || 'POST';
        var url = a.url || '';
        if (method === 'client') {
          var fn = window.UIClientActions && window.UIClientActions[url];
          if (typeof fn === 'function') fn({button: btn, action: a});
          else console.error('toolbar: no handler for client action ' + url);
          return;
        }
        if (method.toUpperCase() === 'GET') { window.location.href = window.uiSafeURL(url); return; }
        fetch(url, {method: method, headers: {'Content-Type': 'application/json'}, body: '{}'})
          .then(function(r) { if (r.ok && a.redirect_url) window.uiGoTo(a.redirect_url); })
          .catch(function(err){ console.error('toolbar action failed: ' + err.message); });
      }}, [a.label || '?']);
      bar.appendChild(btn);
    });
    return bar;
  };

  // openComponentDialog mounts a component in a dialog: a ModalButton's
  // body, or a row action's. o is {title, subtitle, width, component, ctx};
  // the component gets ctx and a __closeModal hook, which a submit-mode
  // FormPanel calls on a successful save so the dialog dismisses instead of
  // sitting open looking inert.
  //
  // uiOpenModal, NOT a <dialog> of its own. ModalButton built a native
  // <dialog> and called showModal(), which renders in the browser's TOP
  // LAYER, above every z-index there is: the toast on a failed submit, or a
  // second modal opened from inside, landed underneath and could not be
  // seen. One implementation, so a dialog opened from a dialog stacks
  // (uiNextModalZ) and a toast at 9000 clears both.
  //
  // A dialog that IS a form with a submit button puts that button in the
  // footer beside Close, from either door: at the end of a long form it
  // scrolled out of sight, a level apart from Close, and the dialog read as
  // having nothing to press but Close. Close then stops being the primary
  // button; the submit is. A wizard puts Back and Next there too, so its
  // buttons are in one row with Close rather than one row by the steps and
  // Close alone under it.
  //
  // No click-outside-to-close: a text-selection drag ending past the dialog
  // edge would otherwise dismiss it mid-copy.
  //
  // A stack (a form with pickers and history around it) counts by the forms
  // at its top (dialogForms): with exactly one, that form's submit takes the
  // footer as a lone form's does, and saving it closes the dialog. With two
  // or more, each keeps its own submit beside its fields and saving one
  // leaves the dialog open, or the first save would close it on the others'
  // changes.
  function openComponentDialog(o) {
    var c = o.component || {};
    var forms = dialogForms(c);
    var footerSubmit = forms.length === 1 && !!forms[0].submit_label;
    return window.uiOpenModal({
      title: o.title || '',
      subtitle: o.subtitle || undefined,
      width: o.width || '520px',
      actions: footerSubmit ? [{label: 'Close'}] : undefined,
      // o.onClose: told once the dialog has gone, as uiOpenModal's is.
      onClose: o.onClose,
      mount: function(body, api) {
        if (!o.component) return;
        // The close hook is namespaced so it cannot collide with the
        // parent-record fields ctx also carries.
        var childCtx = {};
        for (var k in (o.ctx || {})) childCtx[k] = o.ctx[k];
        if (forms.length <= 1) childCtx.__closeModal = function() { api.close(); };
        if (footerSubmit) childCtx.__modalFooter = api.dialog.querySelector('.ui-modal-footer');
        mountComponent(c, body, childCtx);
      },
    });
  }
  // Apps open a component in a dialog the same way, from their own scripts
  // (a page's + New button), rather than mounting it into a bare modal and
  // leaving its Save under the fields.
  // dialogForms is the forms a dialog's component holds: itself when it is
  // one, the forms at a stack's top when it is a stack, none otherwise.
  function dialogForms(c) {
    if (c.type === 'form_panel') return [c];
    if (c.type !== 'stack') return [];
    return (c.items || []).filter(function(it) { return it && it.type === 'form_panel'; });
  }
  window.uiOpenComponentDialog = openComponentDialog;

  // ModalButton — a button that, on click, pops a <dialog> hosting an
  // inner component (typically a FormPanel). Framework owns the dialog
  // chrome (header, subtitle, scrollable body, Close, backdrop,
  // escape-to-close); apps just declare what's inside. Self-saving
  // children (FormPanel auto-save) don't need an explicit save button —
  // the Close button is dismissal. Each click constructs a fresh
  // dialog + mounts a fresh child so source GET fires every open.
  components.modal_button = function(cfg, ctx) {
    var row = el('div', {class: 'ui-modal-button-row'});
    var align = cfg.align || 'right';
    if (align === 'center') row.style.textAlign = 'center';
    else if (align === 'left') row.style.textAlign = 'left';
    else row.style.textAlign = 'right';

    var btnClass = 'ui-row-btn';
    if (cfg.variant) btnClass += ' ' + cfg.variant;
    function openOne(c) {
      return openComponentDialog({title: c.title || c.label || '', subtitle: c.subtitle,
        width: c.width, component: c.body, ctx: ctx});
    }
    // Items: a menu of dialogs. A menu of one is that one, under this label.
    var items = (cfg.items || []).filter(Boolean);
    if (items.length === 1) {
      cfg = Object.assign({}, items[0], {label: cfg.label || items[0].label});
      items = [];
    }
    if (!items.length) {
      var btn = el('button', {type: 'button', class: btnClass}, [cfg.label || 'Open']);
      btn.addEventListener('click', function() { return openOne(cfg); });
      row.appendChild(btn);
      return row;
    }
    // A uiDropdown, built when it opens and removed when it closes.
    var toggle = el('button', {type: 'button', class: btnClass + ' ui-row-menu-btn'}, [(cfg.label || 'Open') + ' \u25be']);
    toggle.addEventListener('click', function(ev) { if (ev && ev.stopPropagation) ev.stopPropagation(); });
    window.uiDropdown(toggle, {label: cfg.label || 'Open', items: items.map(function(it) {
      return {label: it.label || 'Open', title: it.subtitle, onClick: function() { openOne(it); }};
    })});
    row.appendChild(toggle);
    return row;
  };

  components.json_view = function(cfg, ctx) {
    var wrap = el('div', {class: 'ui-jsonview'});
    if (cfg.title) wrap.appendChild(el('div', {class: 'ui-jsonview-h'}, [cfg.title]));
    var pre = el('pre', {class: 'ui-jsonview-body'});
    var raw = ctx ? ctx[cfg.field] : null;
    if (raw == null) {
      pre.textContent = '(no data)';
    } else if (typeof raw === 'string') {
      // Try to parse strings that look like JSON for pretty-printing;
      // fall back to the raw string when that fails.
      try { pre.textContent = JSON.stringify(JSON.parse(raw), null, 2); }
      catch (e) { pre.textContent = raw; }
    } else {
      pre.textContent = JSON.stringify(raw, null, 2);
    }
    wrap.appendChild(pre);
    return wrap;
  };

  components.record_view = function(cfg, ctx) {
    var wrap = el('div', {class: 'ui-display'});
    function render(rec) {
      wrap.innerHTML = '';
      (cfg.pairs || []).forEach(function(p) { uiDisplayPair(wrap, rec, p); });
    }
    if (cfg.source) {
      fetchJSON(cfg.source).then(render).catch(function(err){ wrap.textContent = 'Failed: ' + err.message; });
    } else {
      render(ctx || {});
    }
    return wrap;
  };

