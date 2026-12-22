  components.empty_state = function(cfg) {
    var wrap = el('div', {class: 'ui-empty'});
    if (cfg.icon) wrap.appendChild(el('div', {class: 'ui-empty-icon'}, [cfg.icon]));
    if (cfg.title) wrap.appendChild(el('div', {class: 'ui-empty-title'}, [cfg.title]));
    if (cfg.hint) wrap.appendChild(el('div', {class: 'ui-empty-hint'}, [cfg.hint]));
    if (cfg.action_label && cfg.action_url) {
      var btn = el('button', {class: 'ui-empty-action'}, [cfg.action_label]);
      btn.addEventListener('click', function() {
        if ((cfg.action_method || 'GET').toUpperCase() === 'GET') { window.location.href = window.uiSafeURL(cfg.action_url); return; }
        fetch(cfg.action_url, {method: cfg.action_method}).then(function(){ location.reload(); });
      });
      wrap.appendChild(btn);
    }
    return wrap;
  };

  // workbench_panel — three columns: item list (left), markdown viewer of the
  // selected item (center), chat (right). Owns the shared selection state the
  // three sub-surfaces lack on their own: clicking a list row loads that record
  // into the viewer. New affordance + chat are mounted sub-components (reuse
  // modal_button/form_panel + agent_loop_panel). See ui.WorkbenchPanel.
  components.workbench_panel = function(cfg) {
    var itemKey   = cfg.item_key   || 'id';
    var itemLabel = cfg.item_label || 'title';
    var bodyField = cfg.body_field || 'content';
    var editField = cfg.edit_field || 'markdown';
    var selectedId = null;
    // Direct editing (edit_url): the last record fetched for the viewer, so the
    // Edit toggle can open a textarea over its source without a second fetch,
    // and whether that textarea is open right now (refreshes hold off).
    var lastRec = null, lastRecId = null;
    var editing = false;
    var editBtn = null, editorTA = null, editorSave = null;
    var coauthor = null; // the open editor's co-author (propose_edits)
    // editableText is the record's source to edit, or null when it has none
    // to offer. A co-authored document with no body yet is an empty one:
    // a record just created has only what its New form asked for.
    function editableText(rec) {
      if (!rec) return null;
      var v = rec[editField];
      if (typeof v === 'string') return v;
      if (cfg.propose_edits && v == null) return '';
      return null;
    }

    var root = el('div', {class: 'ui-wb' + (cfg.reader ? ' ui-wb-reader' : '')});

    // --- LEFT: list -------------------------------------------------------
    var left = el('div', {class: 'ui-wb-col ui-wb-list'});
    var head = el('div', {class: 'ui-wb-head'}, [el('span', {class: 'ui-wb-head-t', text: cfg.list_title || 'Items'})]);
    var headActions = el('div', {class: 'ui-wb-head-actions'});
    // Record-scoped header actions (e.g. Edit) sit to the LEFT of the New button,
    // grouped on the right of the header. Enabled only when a record is selected,
    // dispatched through the same runViewerAction path as the viewer toolbar.
    if (cfg.list_actions && cfg.list_actions.length) {
      cfg.list_actions.forEach(function(a) {
        if (a.kind === 'menu') { headActions.appendChild(buildActionMenu(a)); return; }
        var b = el('button', {class: 'ui-wb-action-btn', text: a.label});
        // A LIBRARY action is about the collection, not about whichever record
        // is open, so a selection is not a precondition for it — and gating it
        // on one makes the two that matter most on an EMPTY library (import
        // something, set the house rules) the two you cannot click.
        if (a.scope === 'library') b.setAttribute('data-ui-lib-action', '1');
        else b.disabled = true;
        b.addEventListener('click', function() { runViewerAction(a, b); });
        headActions.appendChild(b);
      });
    }
    if (cfg.new_button) {
      var nbWrap = el('div', {class: 'ui-wb-new'});
      mountComponent(cfg.new_button, nbWrap);
      headActions.appendChild(nbWrap);
    }
    head.appendChild(headActions);
    left.appendChild(head);
    var listBody = el('div', {class: 'ui-wb-list-body'});
    left.appendChild(listBody);

    // --- CENTER: viewer ---------------------------------------------------
    var center = el('div', {class: 'ui-wb-col ui-wb-viewer'});
    // Optional per-document action toolbar (export / history / audit). Buttons
    // act on the selected record; disabled until one is selected.
    var actionBar = null, moreMenu = null;
    // A co-authored document IS its editor (propose_edits): no Edit toggle,
    // whose "Cancel" beside the editor's own read as two ways to lose a draft.
    var editToggle = cfg.edit_url && !cfg.propose_edits;
    if ((cfg.viewer_actions && cfg.viewer_actions.length) || editToggle || cfg.full_view) {
      actionBar = el('div', {class: 'ui-wb-actions'});
      // The Edit toggle leads the bar: it changes what the rest of the bar acts
      // on (the source, not the rendering), so it should be the first thing read.
      // An app that wants something ahead of it marks the toggle's place with
      // an action of kind "edit".
      var editPlaced = (cfg.viewer_actions || []).some(function(a) { return a.kind === 'edit'; });
      if (editToggle) {
        editBtn = el('button', {class: 'ui-wb-action-btn ui-wb-edit-btn', text: cfg.edit_label || 'Edit'});
        editBtn.disabled = true;
        // While editing, the toggle keeps its own name, pressed, and closes
        // the editor (asking first when there is a draft to lose). It read
        // Cancel, beside the editor's own Cancel.
        editBtn.addEventListener('click', function() {
          if (!editing) { openEditor(); return; }
          var unsaved = editorTA && editorTA.value !== (editableText(lastRec) || '');
          (unsaved ? window.uiConfirm('Close the editor? What you changed since the last Save goes.') : Promise.resolve(true))
            .then(function(ok) { if (ok && editing) { closeEditor(); renderRecord(lastRec); } });
        });
        if (!editPlaced) actionBar.appendChild(editBtn);
      }
      (cfg.viewer_actions || []).forEach(function(a) {
        if (a.kind === 'edit') {
          if (editBtn) actionBar.appendChild(editBtn);
          return;
        }
        if (a.kind === 'menu') {
          actionBar.appendChild(buildActionMenu(a));
          return;
        }
        var b = el('button', {class: 'ui-wb-action-btn', text: a.label});
        // A LIBRARY action is about the collection, not about whichever record
        // is open, so a selection is not a precondition for it — and gating it
        // on one makes the two that matter most on an EMPTY library (import
        // something, set the house rules) the two you cannot click.
        if (a.scope === 'library') b.setAttribute('data-ui-lib-action', '1');
        else b.disabled = true;
        b.addEventListener('click', function() { runViewerAction(a, b); });
        actionBar.appendChild(b);
      });
      if (cfg.full_view) actionBar.appendChild(fullViewButton());
      center.appendChild(actionBar);

      // Phone: one row. Wrapped, a long toolbar took four or five rows and
      // half the screen above the document. Below 700px the bar keeps the
      // buttons that fit, in order, and the rest move into a More menu at the
      // end of the row. The buttons themselves move (not copies), so their
      // handlers and their enabled state go with them; wider screens get
      // everything back in the bar.
      var moreWrap = el('div', {class: 'ui-wb-action-wrap ui-wb-more'});
      var moreBtn = el('button', {type: 'button', class: 'ui-wb-action-btn', 'data-ui-lib-action': '1',
        title: 'More actions'}, ['More ▾']);
      // moreMenu holds the buttons that moved, open or not (the enable pass
      // reaches them there); the dropdown puts it in its box when it opens.
      moreMenu = el('div', {class: 'ui-wb-more-items'});
      var moreDropdown = window.uiDropdown(moreBtn, {align: 'right', label: 'More actions',
        className: 'ui-wb-menu ui-wb-more-menu', fill: function(box) { box.appendChild(moreMenu); }});
      moreWrap.appendChild(moreBtn);
      var barItems = Array.prototype.slice.call(actionBar.children);
      actionBar.appendChild(moreWrap);
      moreWrap.style.display = 'none';
      var narrow = window.matchMedia ? window.matchMedia('(max-width: 700px)') : null;
      var fitQueued = false;
      function fitActions() {
        fitQueued = false;
        barItems.forEach(function(it) { actionBar.insertBefore(it, moreWrap); });
        moreWrap.style.display = 'none';
        // Hidden (the chat is showing) measures zero; fit again once shown.
        if (!narrow || !narrow.matches || !actionBar.clientWidth) { moreDropdown.close(); return; }
        if (actionBar.scrollWidth <= actionBar.clientWidth) return;
        moreWrap.style.display = '';
        for (var i = barItems.length - 1; i >= 1 && actionBar.scrollWidth > actionBar.clientWidth; i--) {
          moreMenu.insertBefore(barItems[i], moreMenu.firstChild);
        }
      }
      function queueFit() {
        if (fitQueued) return;
        fitQueued = true;
        if (window.requestAnimationFrame) window.requestAnimationFrame(fitActions);
        else setTimeout(fitActions, 16);
      }
      if (window.ResizeObserver) new ResizeObserver(queueFit).observe(center);
      window.addEventListener('resize', queueFit);
      queueFit();
    }
    // While the chat works on the open record, a live line over it says so:
    // a spinner, the steps taken and the one under way, the seconds, and a
    // Stop. The chat column shows the same run, but the record is what is
    // being looked at, and on a phone the chat is behind its tab. It follows
    // the chat's own turn events (ui-agent-turn-started / -step / -done),
    // and comes back when the chat rejoins a run on a page opened mid-way.
    var workLine = el('div', {class: 'ui-wb-working', role: 'status'});
    var workText = el('span', {class: 'ui-wb-working-text'});
    var workStop = el('button', {class: 'ui-row-btn ui-wb-working-stop', text: 'Stop'});
    workLine.appendChild(workText);
    workLine.appendChild(workStop);
    workLine.style.display = 'none';
    center.appendChild(workLine);
    var viewerBody = el('div', {class: 'ui-wb-viewer-body'});
    center.appendChild(viewerBody);
    // Files the open record keeps (files_field): what the chat's agent made
    // for it and kept there, newest first, each played or opened in place.
    // Below the document, so it stays in view while the editor is open.
    var filesBox = null, filesShown = '';
    if (cfg.files_field && cfg.file_url) {
      filesBox = el('div', {class: 'ui-wb-files'});
      filesBox.style.display = 'none';
      center.appendChild(filesBox);
    }

    // --- RIGHT: chat ------------------------------------------------------
    // Build the chat in LIVE JS from the stored chat's ENDPOINTS, rather than
    // mounting whatever panel type the spec baked in. This forces an
    // agent_loop_panel (the panel whose SSE parser matches chat/send's wire
    // format — a single-mode ChatPanel silently drops those frames), so a
    // workbench authored before this fix renders correctly WITHOUT a rebuild.
    // No-list (no session URLs) + lock_activity = one clean chat window.
    var right = el('div', {class: 'ui-wb-col ui-wb-chat'});
    var chatCfg = cfg.chat || {};
    // Carry the app's OWN chat config through. This used to be rebuilt field by
    // field from a fixed list of six, which silently discarded everything else
    // an app declared — a mid-turn inject_url, a session rail, a truncate_url —
    // with no error anywhere: the field simply never reached the panel, and the
    // app author is left looking at their own correct-looking Go.
    //
    // What the workbench genuinely imposes is forced, and only that:
    //   type          — chat/send emits the agent_loop_panel SSE format
    //                   (sse.Send); a ChatPanel's parser ignores those frames,
    //                   so its replies never render. Forcing it also means a
    //                   workbench authored before that was understood renders
    //                   correctly with no rebuild.
    //   lock_activity — the chat is the third of three columns and has no room
    //                   for an activity pane beside it.
    // Everything else is the app's call, including whether to offer a session
    // rail at all: declare the three session URLs and it appears (collapsed,
    // behind a hamburger), omit them and the column stays one clean window.
    var chatMount = {};
    for (var ck in chatCfg) {
      if (Object.prototype.hasOwnProperty.call(chatCfg, ck)) chatMount[ck] = chatCfg[ck];
    }
    chatMount.type          = 'agent_loop_panel';
    chatMount.lock_activity = true;
    chatMount.send_url      = chatCfg.send_url   || 'chat/send';
    chatMount.cancel_url    = chatCfg.cancel_url || 'chat/cancel';
    chatMount.empty_text    = chatCfg.empty_text || 'Ask the assistant to draft or add a section.';
    chatMount.placeholder   = chatCfg.placeholder || 'Ask the assistant...';
    if (chatMount.markdown === undefined) chatMount.markdown = true;
    // reader: documents to read, not write, so there is no chat beside them.
    if (!cfg.reader) mountComponent(chatMount, right);

    // Mobile: the list column becomes a slide-in drawer, reusing the same
    // makeDrawer machinery (hamburger header + backdrop) as the chat/
    // pipeline/article sidebars. The header only renders <=700px via the
    // shared ui-chat-mobile-hdr rules; on desktop nothing changes. A ✕ in
    // the list header closes the drawer, and so does selecting an item —
    // the phone flow is hamburger → pick → read.
    var drawer = makeDrawer(left, {
      title: cfg.list_title || 'Items',
      hamburgerTitle: 'Show ' + (cfg.list_title || 'items'),
    });
    var wbClose = el('button', {class: 'ui-wb-close', title: 'Close', onclick: drawer.closeDrawer}, ['✕']);
    head.insertBefore(wbClose, head.firstChild);

    // Phone: the viewer and the chat one at a time, behind a switch in the
    // drawer header (makePaneSwitch). Stacked, each got a sliver of a small
    // screen and neither was readable. A reply landing in the hidden chat
    // lights a dot on its tab.
    // A reader has one pane, so nothing to switch between.
    var panes = {show: function() {}};
    if (!cfg.reader) {
      panes = makePaneSwitch({
        panes: [
          {key: 'viewer', label: cfg.viewer_label || 'Document', els: [center]},
          {key: 'chat',   label: cfg.chat_label || 'Assistant',  els: [right]},
        ],
        watch: {key: 'chat', el: right,
          selector: '.ui-agent-msg-assistant:not(.ui-agent-thinking), .ui-agent-msg-failed'},
      });
      drawer.mobileHdr.appendChild(panes.el);
    }

    // --- full view (full_view) -----------------------------------------------
    // Hides the list and the chat so the open record has the page, at the
    // viewer's reading width. In the page, not the browser's full screen:
    // there Escape belongs to the browser, so closing a dialog with it would
    // also leave the view. Remembered per page, in this browser.
    function fullViewButton() {
      var key = 'ui-wb-full:' + location.pathname;
      var on = false;
      // A window with its right-hand panel: filled while the assistant shows,
      // an empty outline while it is hidden.
      var shown = '<svg viewBox="0 0 16 16" width="14" height="14" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linejoin="round" aria-hidden="true"><rect x="1.5" y="2.5" width="13" height="11" rx="1.5"/><path d="M10 2.5v11" /><rect x="10" y="2.5" width="4.5" height="11" fill="currentColor" stroke="none"/></svg>';
      var hidden = '<svg viewBox="0 0 16 16" width="14" height="14" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linejoin="round" aria-hidden="true"><rect x="1.5" y="2.5" width="13" height="11" rx="1.5"/><path d="M10 2.5v11" /></svg>';
      var b = el('button', {type: 'button', class: 'ui-wb-action-btn ui-wb-full-btn', 'data-ui-lib-action': '1'});
      function set(v, keep) {
        on = !!v;
        root.classList.toggle('ui-wb-full', on);
        b.classList.toggle('active', on);
        b.setAttribute('aria-pressed', on ? 'true' : 'false');
        b.innerHTML = on ? hidden : shown;
        var tip = on ? 'Show the assistant again (Esc)' : 'Hide the assistant: the document takes its room';
        b.title = tip; b.setAttribute('aria-label', tip);
        if (keep) { try { if (on) localStorage.setItem(key, '1'); else localStorage.removeItem(key); } catch (e) {} }
      }
      b.addEventListener('click', function() { set(!on, true); });
      // Escape leaves it, unless something on top of the page (a dialog, a
      // menu, the editor) is what Escape is for.
      document.addEventListener('keydown', function(ev) {
        if (!on || ev.key !== 'Escape' || ev.defaultPrevented) return;
        var t = ev.target;
        if (t && (t.closest && t.closest('textarea, input, select, [contenteditable="true"], .ui-modal, [role="dialog"], [role="menu"]'))) return;
        var over = document.querySelectorAll('.ui-modal-overlay, .ui-modal-dialog, [role="dialog"], [role="menu"]');
        for (var i = 0; i < over.length; i++) { if (over[i].getClientRects().length) return; }
        set(false, true);
      });
      var was = false;
      try { was = localStorage.getItem(key) === '1'; } catch (e) {}
      set(was, false);
      return b;
    }

    root.appendChild(drawer.mobileHdr);
    root.appendChild(left);
    root.appendChild(center);
    if (!cfg.reader) root.appendChild(right);
    root.appendChild(drawer.backdrop);

    // wbFileKind is how a kept file is shown, from its content type.
    function wbFileKind(type) {
      type = String(type || '');
      if (type.indexOf('audio/') === 0) return 'audio';
      if (type.indexOf('video/') === 0) return 'video';
      if (type.indexOf('image/') === 0) return 'image';
      return 'other';
    }
    function wbFileSize(n) {
      n = Number(n) || 0;
      if (n >= 1048576) return (n / 1048576).toFixed(1) + ' MB';
      if (n >= 1024) return Math.round(n / 1024) + ' KB';
      return n + ' B';
    }
    // renderFiles lists the open record's kept files. A refresh that finds
    // the same list leaves it alone: every chat round re-fetches the record,
    // and rebuilding the players would stop the take someone is listening to.
    function renderFiles(rec) {
      if (!filesBox) return;
      var list = (rec && Array.isArray(rec[cfg.files_field])) ? rec[cfg.files_field] : [];
      var sig = selectedId + '|' + list.map(function(f) { return f && f.name; }).join('|');
      if (sig === filesShown) return;
      filesShown = sig;
      filesBox.innerHTML = '';
      filesBox.style.display = list.length ? '' : 'none';
      // The editor gives up its tall minimum to the strip, or its Save row
      // ends up below the fold.
      center.classList.toggle('ui-wb-has-files', list.length > 0);
      if (!list.length) return;
      filesBox.appendChild(el('div', {class: 'ui-wb-files-head', text: (cfg.files_label || 'Files') + ' (' + list.length + ')'}));
      var rows = el('div', {class: 'ui-wb-files-list'});
      list.slice().reverse().forEach(function(f) { if (f && f.name) rows.appendChild(fileRow(f)); });
      filesBox.appendChild(rows);
    }
    function fileRow(f) {
      var url = cfg.file_url.replace('{id}', encodeURIComponent(selectedId)).replace('{name}', encodeURIComponent(f.name));
      var title = f.title || f.name;
      var row = el('div', {class: 'ui-wb-file'});
      var when = f.added ? new Date(f.added) : null;
      var meta = wbFileSize(f.size) + (when && !isNaN(when) ? ' \u00b7 ' + when.toLocaleString() : '');
      var head = el('div', {class: 'ui-wb-file-head'}, [
        el('div', {class: 'ui-wb-file-title', text: title}),
        el('div', {class: 'ui-wb-file-meta', text: meta}),
      ]);
      var btns = el('div', {class: 'ui-wb-file-btns'});
      var dl = el('a', {class: 'ui-row-btn', text: 'Download', href: url, download: f.name});
      var rm = el('button', {class: 'ui-row-btn', type: 'button', text: 'Remove'});
      rm.addEventListener('click', function() {
        window.uiConfirm('Remove "' + title + '"? The file goes with it.').then(function(ok) {
          if (!ok) return;
          rm.disabled = true;
          fetch(url, {method: 'DELETE', credentials: 'same-origin'}).then(function(r) {
            if (!r.ok) throw new Error('HTTP ' + r.status);
            if (selectedId) loadViewer(selectedId);
          }).catch(function(e) { rm.disabled = false; showToast('Could not remove it: ' + e.message); });
        });
      });
      btns.appendChild(dl); btns.appendChild(rm);
      head.appendChild(btns);
      row.appendChild(head);
      var kind = wbFileKind(f.type);
      if (kind === 'audio') row.appendChild(el('audio', {class: 'ui-wb-file-media', controls: true, preload: 'none', src: url}));
      else if (kind === 'video') row.appendChild(el('video', {class: 'ui-wb-file-media', controls: true, preload: 'metadata', src: url}));
      else if (kind === 'image') row.appendChild(el('img', {class: 'ui-wb-file-img', loading: 'lazy', alt: title, src: url}));
      else row.appendChild(el('a', {class: 'ui-wb-file-open', text: 'Open', href: url, target: '_blank', rel: 'noopener'}));
      return row;
    }

    function showEmpty() {
      setActionsEnabled(false);
      closeEditor();
      renderFiles(null);
      lastRec = null; lastRecId = null;
      if (editBtn) editBtn.disabled = true;
      viewerBody.innerHTML = '';
      var e = el('div', {class: 'ui-empty'});
      if (cfg.empty_icon)  e.appendChild(el('div', {class: 'ui-empty-icon',  text: cfg.empty_icon}));
      e.appendChild(el('div', {class: 'ui-empty-title', text: cfg.empty_title || 'Nothing selected'}));
      if (cfg.empty_hint)  e.appendChild(el('div', {class: 'ui-empty-hint',  text: cfg.empty_hint}));
      viewerBody.appendChild(e);
    }

    function highlight() {
      var rows = listBody.querySelectorAll('.ui-wb-item');
      for (var i = 0; i < rows.length; i++) {
        rows[i].classList.toggle('active', rows[i].getAttribute('data-id') === selectedId);
      }
    }

    function setActionsEnabled(on) {
      // Record-scoped buttons live in BOTH the viewer toolbar and the list header
      // (e.g. Edit next to New) — toggle both so they enable/disable together.
      // On a phone some of them sit in the toolbar's More menu instead.
      var scopes = [actionBar, headActions, moreMenu];
      for (var s = 0; s < scopes.length; s++) {
        if (!scopes[s]) continue;
        var btns = scopes[s].querySelectorAll('.ui-wb-action-btn');
        for (var i = 0; i < btns.length; i++) {
          // Library actions sit in these bars but do not follow the selection.
          if (btns[i].hasAttribute('data-ui-lib-action')) continue;
          btns[i].disabled = !on;
        }
      }
      // The Edit toggle follows the RECORD, not the selection: only a record
      // that carries its editable source can be edited here.
      if (editBtn) editBtn.disabled = !(on && editableText(lastRec) !== null);
    }

    // --- direct editing (edit_url) ------------------------------------------
    // openEditor swaps the rendered document for a textarea over the record's
    // source field. Save posts the text back and re-renders; Cancel (or the
    // toggle) drops the draft. Ctrl/Cmd+S saves, Escape cancels.
    function openEditor() {
      if (!cfg.edit_url || editableText(lastRec) === null) return;
      editing = true;
      if (editBtn) { editBtn.classList.add('active'); editBtn.setAttribute('aria-pressed', 'true'); }
      viewerBody.innerHTML = '';
      var wrap = el('div', {class: 'ui-wb-edit'});
      var ta = el('textarea', {class: 'ui-wb-edit-ta', spellcheck: 'true'});
      ta.value = editableText(lastRec);
      var row = el('div', {class: 'ui-wb-edit-actions'});
      var save = el('button', {class: 'ui-row-btn primary', text: 'Save'});
      var cancel = el('button', {class: 'ui-row-btn', text: cfg.propose_edits ? 'Revert' : 'Cancel'});
      var status = el('span', {class: 'ui-wb-edit-status'});
      row.appendChild(save); row.appendChild(cancel);
      // Pictures: paste a screenshot or drop a file into the page, or pick
      // one (a phone has no screenshot to paste). Lands as markdown at the
      // cursor.
      if (cfg.image_upload_url && window.uiImagePaste) {
        var pics = window.uiImagePaste(ta, cfg.image_upload_url.replace('{id}', encodeURIComponent(selectedId)));
        var addImg = el('button', {class: 'ui-row-btn', type: 'button', text: 'Add image'});
        addImg.addEventListener('click', function() { pics.pick(); });
        row.appendChild(addImg);
        status.textContent = 'Paste or drop a screenshot to add it.';
      }
      row.appendChild(status);
      wrap.appendChild(ta); wrap.appendChild(row);
      viewerBody.appendChild(wrap);
      editorTA = ta;
      ta.focus();
      // Co-authored: what is highlighted is what the chat is about, with the
      // page's quick actions beside it there, and what the chat proposes is
      // reviewed here. On a phone a proposal brings the document back.
      if (cfg.propose_edits && window.uiCoauthor) {
        coauthor = window.uiCoauthor(ta, {
          host: root,
          actions: cfg.selection_actions || [],
          showDocument: function() { panes.show('viewer'); },
        });
      }
      function doSave() {
        if (!selectedId) return;
        save.disabled = true; status.textContent = 'Saving...';
        var url = cfg.edit_url.replace('{id}', encodeURIComponent(selectedId));
        var body = {id: selectedId};
        body[editField] = ta.value;
        fetch(url, {method: 'POST', credentials: 'same-origin', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(body)})
          .then(function(r) { if (!r.ok) return r.text().then(function(t) { throw new Error(t || ('HTTP ' + r.status)); }); })
          .then(function() {
            closeEditor();
            if (cfg.refresh_on && cfg.refresh_on.length && window.uiInvalidate) window.uiInvalidate(cfg.refresh_on);
            loadList();
            loadViewer(selectedId);
          })
          .catch(function(err) {
            save.disabled = false; status.textContent = '';
            showToast('Save failed: ' + (err && err.message || err));
          });
      }
      editorSave = doSave;
      save.addEventListener('click', doSave);
      cancel.addEventListener('click', function() {
        if (!cfg.propose_edits) { closeEditor(); renderRecord(lastRec); return; }
        // A co-authored document stays in its editor: Revert puts the saved
        // text back, after asking when there is something to lose.
        var saved = editableText(lastRec) || '';
        var go = ta.value === saved ? Promise.resolve(true) : window.uiConfirm('Put back the saved text? What you changed since the last Save goes.');
        go.then(function(ok) {
          if (!ok) return;
          closeEditor(); renderRecord(lastRec); openEditor();
        });
      });
      ta.addEventListener('keydown', function(ev) {
        if ((ev.ctrlKey || ev.metaKey) && (ev.key === 's' || ev.key === 'S')) { ev.preventDefault(); doSave(); }
        // Escape cancels a plain edit. A co-authored document is open for
        // writing the whole time, so a stray Escape there never discards.
        else if (ev.key === 'Escape' && !cfg.propose_edits) { ev.preventDefault(); closeEditor(); renderRecord(lastRec); }
      });
    }
    function closeEditor() {
      editing = false;
      editorTA = null; editorSave = null;
      if (coauthor) { coauthor.destroy(); coauthor = null; }
      if (editBtn) { editBtn.classList.remove('active'); editBtn.setAttribute('aria-pressed', 'false'); }
    }

    // A picture dropped or pasted on the rendered document, with no editor
    // open, goes into the document where it landed: the section under the
    // drop (an ancestor carrying data-section-id), or the end for a paste,
    // which has no place. Uploaded with place=1 and the server puts it in,
    // then the record reloads. Only for a record this reader may edit, which
    // is the same test the Edit button makes.
    function canPlacePictures() {
      return !!cfg.image_upload_url && !editing && !!selectedId && !!lastRec && typeof lastRec[editField] === 'string';
    }
    function placePicture(file, sectionId) {
      if (!file || !/^image\//.test(file.type || '')) return;
      var url = cfg.image_upload_url.replace('{id}', encodeURIComponent(selectedId)) +
        (cfg.image_upload_url.indexOf('?') >= 0 ? '&' : '?') + 'place=1' +
        (sectionId ? '&section=' + encodeURIComponent(sectionId) : '');
      var fd = new FormData();
      fd.append('file', file, file.name || 'image.png');
      showToast('Adding picture...');
      fetch(url, {method: 'POST', credentials: 'same-origin', body: fd})
        .then(function(r) {
          if (!r.ok) return r.text().then(function(t) { throw new Error(t || ('HTTP ' + r.status)); });
          return r.json();
        })
        .then(function(d) {
          showToast(d && d.section ? ('Picture added to ' + d.section) : 'Picture added');
          if (cfg.refresh_on && cfg.refresh_on.length && window.uiInvalidate) window.uiInvalidate(cfg.refresh_on);
          loadViewer(selectedId);
        })
        .catch(function(err) { showToast('Could not add the picture: ' + ((err && err.message) || err)); });
    }
    function pictureFiles(list) {
      return Array.prototype.filter.call(list || [], function(f) { return f && /^image\//.test(f.type || ''); });
    }
    viewerBody.addEventListener('dragover', function(ev) {
      if (!canPlacePictures()) return;
      var types = (ev.dataTransfer && ev.dataTransfer.types) || [];
      if (Array.prototype.indexOf.call(types, 'Files') < 0) return;
      ev.preventDefault();
      viewerBody.classList.add('ui-drop-target');
    });
    viewerBody.addEventListener('dragleave', function() { viewerBody.classList.remove('ui-drop-target'); });
    viewerBody.addEventListener('drop', function(ev) {
      viewerBody.classList.remove('ui-drop-target');
      if (!canPlacePictures()) return;
      var files = pictureFiles(ev.dataTransfer && ev.dataTransfer.files);
      if (!files.length) return;
      ev.preventDefault();
      var part = ev.target && ev.target.closest ? ev.target.closest('[data-section-id]') : null;
      var sectionId = part ? part.getAttribute('data-section-id') : '';
      files.forEach(function(f) { placePicture(f, sectionId); });
    });
    // A paste lands at the end: it has no place on the page. Only when
    // nothing that takes text has focus, so a field keeps its own paste.
    document.addEventListener('paste', function(ev) {
      if (!canPlacePictures() || !root.isConnected) return;
      var a = document.activeElement;
      if (a && (a.isContentEditable || /^(input|textarea|select)$/i.test(a.tagName || ''))) return;
      var items = (ev.clipboardData && ev.clipboardData.items) || [];
      var files = [];
      for (var i = 0; i < items.length; i++) {
        if (items[i].kind === 'file' && /^image\//.test(items[i].type || '')) {
          var f = items[i].getAsFile();
          if (f) files.push(f);
        }
      }
      if (!files.length) return;
      ev.preventDefault();
      files.forEach(function(f) { placePicture(f, ''); });
    });

    // markFigures marks the pictures that stand on their own line (nothing
    // beside them but other blocks, or a link around one alone), which wide
    // screens let spread past the text. A picture inside a sentence is not
    // marked: moved, it would leave the words it sits among.
    var BLOCK_TAG = /^(P|DIV|PRE|TABLE|UL|OL|DL|H[1-6]|BLOCKQUOTE|HEADER|FOOTER|SECTION|ARTICLE|NAV|ASIDE|FIGURE|HR|DETAILS)$/;
    function standsAlone(node) {
      var sibs = node.parentNode ? node.parentNode.childNodes : [];
      for (var i = 0; i < sibs.length; i++) {
        var s = sibs[i];
        if (s === node) continue;
        if (s.nodeType === 3 && s.textContent.trim()) return false;
        if (s.nodeType === 1 && !BLOCK_TAG.test(s.tagName)) return false;
      }
      return true;
    }
    function markFigures(box) {
      box.querySelectorAll('img').forEach(function(img) {
        var holder = img;
        if (img.parentElement && img.parentElement.tagName === 'A' && standsAlone(img)) holder = img.parentElement;
        if (standsAlone(holder)) img.classList.add('ui-wb-fig');
      });
    }

    // renderRecord paints a fetched record into the viewer: title, then the
    // body as trusted server HTML or as markdown, or the empty-document hint.
    function renderRecord(rec) {
      if (!rec) { showEmpty(); return; }
      viewerBody.innerHTML = '';
      if (cfg.viewer_title_field && rec[cfg.viewer_title_field]) {
        viewerBody.appendChild(el('h2', {class: 'ui-wb-viewer-title', text: rec[cfg.viewer_title_field]}));
      }
      var bodyVal = (rec[bodyField] || '').trim();
      if (bodyVal) {
        var md = el('div', {class: 'ui-wb-md'});
        viewerBody.appendChild(md);
        // body_is_html: trusted server-rendered document HTML (ToC + sections);
        // otherwise render the field as markdown.
        if (cfg.body_is_html) { md.innerHTML = bodyVal; }
        else { uiRenderMarkdown(md, bodyVal); }
        markFigures(md);
      } else {
        // Empty doc — guide the user to the ACTUAL commit path (the chat reply's
        // "Add to document" button), not "ask the assistant" (which led people to
        // a separate agent tool that writes elsewhere).
        var hint = el('div', {class: 'ui-wb-md-empty'});
        hint.appendChild(el('div', {text: 'This is empty.'}));
        if (!cfg.reader) hint.appendChild(el('div', {text: 'Ask the assistant on the right for a section, then click "Add to document" under its reply to drop it in here.'}));
        viewerBody.appendChild(hint);
      }
    }

    // buildActionMenu renders a Kind:"menu" toolbar action as a dropdown button
    // whose children dispatch through the normal runViewerAction path. Generic —
    // any app can collapse related actions into one button (e.g. Export → HTML /
    // PDF / Markdown). The trigger keeps the .ui-wb-action-btn class so it enables
    // and disables with the rest of the bar when a record is (de)selected.
    function buildActionMenu(a) {
      var wrap = el('div', {class: 'ui-wb-action-wrap'});
      var trigger = el('button', {class: 'ui-wb-action-btn', text: (a.label || 'More') + ' ▾'});
      // A library menu (Scope on the menu) is usable with nothing open, and its
      // items inherit that scope unless they set their own.
      if (a.scope === 'library') trigger.setAttribute('data-ui-lib-action', '1');
      else trigger.disabled = true;
      // A uiDropdown, its items made each time it opens: those that follow
      // the open record (only_if, count_field) are as it is now.
      function runFor(child) {
        if (child.scope || !a.scope) return child;
        var run = {};
        for (var k in child) if (Object.prototype.hasOwnProperty.call(child, k)) run[k] = child[k];
        run.scope = a.scope;
        return run;
      }
      window.uiDropdown(trigger, {label: a.label || 'More', className: 'ui-wb-menu', items: function() {
        return (a.children || []).filter(function(c) {
          return !c.only_if || !!(lastRec && lastRec[c.only_if]);
        }).map(function(c) {
          var n = c.count_field && lastRec ? Number(lastRec[c.count_field]) : 0;
          return {label: c.label + (n > 0 ? ' (' + n + ')' : ''), onClick: function() { runViewerAction(runFor(c), trigger); }};
        });
      }});
      wrap.appendChild(trigger);
      return wrap;
    }

    // runViewerAction dispatches a viewer toolbar button against the open record.
    // An optional a.confirm gates the action behind the themed uiConfirm modal.
    function runViewerAction(a, btn) {
      // A library action is about the collection, so it runs with nothing open.
      // This check used to stop every action without a selection, which left
      // library buttons enabled (Scope lifted the gating) but doing nothing.
      if (!selectedId && a.scope !== 'library') return;
      if (a.confirm) {
        window.uiConfirm(a.confirm).then(function(ok) { if (ok) doViewerAction(a, btn); });
        return;
      }
      doViewerAction(a, btn);
    }
    // openComposeChooser asks how the user wants this done, then sends it.
    //
    // The shape is deliberately small: a list of ways this control gets used,
    // the first one preselected, and a Send. One click for the usual case, one
    // more for the unusual one. A free-text row (option.input) reveals a box
    // seeded with that option's text, so "like the default but..." is an edit
    // rather than a retype — and it is visibly there, which a pre-filled
    // composer never manages to say about itself.
    //
    // core/ui knows nothing about what any option MEANS; the app declares the
    // rows and the text each one sends.
    function openComposeChooser(a, fill) {
      var opts = a.compose_options || [];
      var picked = 0;
      var rows = [], box = null;
      function syncBox() {
        var o = opts[picked] || {};
        if (!box) return;
        box.style.display = o.input ? '' : 'none';
        if (o.input) {
          box.placeholder = o.placeholder || 'Describe what you want...';
          // Seed once per selection rather than on every keystroke, or an edit
          // would be wiped by the radio it belongs to.
          if (box.dataset.seededFor !== String(picked)) {
            box.value = fill(o.text) || '';
            box.dataset.seededFor = String(picked);
          }
        }
      }
      window.uiOpenSimpleModal({
        title: a.compose_title || a.label || 'Choose',
        width: '460px',
        mount: function(body, dlg) {
          var list = el('div', {class: 'ui-wb-compose-opts'});
          opts.forEach(function(o, i) {
            var radio = el('input', {type: 'radio', name: 'ui-compose-opt', value: String(i)});
            if (i === 0) radio.checked = true;
            radio.addEventListener('change', function() {
              if (!radio.checked) return;
              picked = i;
              syncBox();
              if ((opts[picked] || {}).input && box) box.focus();
            });
            var label = el('label', {class: 'ui-wb-compose-opt'}, [
              radio,
              el('div', {}, [
                el('div', {class: 'ui-wb-compose-opt-t', text: o.label || ('Option ' + (i + 1))}),
                o.help ? el('div', {class: 'ui-wb-compose-opt-h', text: o.help}) : el('span', {}),
              ]),
            ]);
            rows.push(radio);
            list.appendChild(label);
          });
          body.appendChild(list);
          box = el('textarea', {class: 'ui-wb-compose-box', rows: '4', style: 'display:none'});
          // Enter sends, matching the composer this feeds. Shift+Enter is a
          // newline, for the same reason it is there.
          box.addEventListener('keydown', function(ev) {
            if (ev.key === 'Enter' && !ev.shiftKey) { ev.preventDefault(); go(); }
          });
          body.appendChild(box);
          syncBox();
          function go() {
            var o = opts[picked] || {};
            var msg = o.input ? (box.value || '').trim() : fill(o.text);
            if (!msg) { box.focus(); return; }
            try { dlg.close(); dlg.remove(); } catch (e) {}
            window.uiComposeMessage(msg, {send: true});
          }
          // Beside Close in the footer, which is the way out: a Cancel of
          // its own made two buttons that both closed the window.
          var send = el('button', {class: 'ui-row-btn primary', text: a.label || 'Send'});
          send.addEventListener('click', go);
          dlg.addAction(send);
        },
      });
    }

    function doViewerAction(a, btn) {
      var url = (a.url || '').replace('{id}', encodeURIComponent(selectedId));
      if (a.kind === 'client') {
        // Browser-side action — dispatch by name (a.url carries the action
        // name) to a handler registered via window.uiRegisterClientAction.
        // The handler gets the open record id + a refresh hook so app-specific
        // toolbar behavior (open a picker, copy, print, ...) stays out of core/ui.
        var fn = window.UIClientActions && window.UIClientActions[a.url];
        if (typeof fn === 'function') {
          fn({recordId: selectedId, button: btn, action: a, refresh: function(){ loadViewer(selectedId); }});
        } else {
          showToast('No handler for client action: ' + a.url);
        }
        return;
      }
      if (a.kind === 'download') {
        window.open(window.uiSafeURL(url), '_blank');
        return;
      }
      // A macro: put the prompt in the chat composer and give the user the
      // cursor. The panel in the chat column publishes uiComposeMessage; a
      // workbench with no chat column has no composer, and saying so is better
      // than a button that looks like it worked.
      if (a.kind === 'compose') {
        if (typeof window.uiComposeMessage !== 'function') {
          showToast('No conversation on this page to write into.');
          return;
        }
        var fill = function(t) { return (t || '').replace('{id}', selectedId || ''); };
        // With options declared this is a chooser: pick how you want it done and
        // it goes. Without them it seeds the composer and stops — right when
        // there is exactly one sensible instruction and nothing to choose.
        if (a.compose_options && a.compose_options.length) {
          openComposeChooser(a, fill);
          return;
        }
        if (!window.uiComposeMessage(fill(a.compose))) showToast('Nothing to compose for: ' + a.label);
        return;
      }
      if (a.kind === 'report') {
        var orig = btn.textContent;
        btn.disabled = true; btn.textContent = a.spinner || 'Working...';
        // Cancellable: the working modal's Stop aborts the request, which
        // cancels the server-side run (the handler drives its agent loop off the
        // request context). It sits in the footer beside Close, which only
        // hides the window: the report still opens when it is done.
        var controller = (typeof AbortController !== 'undefined') ? new AbortController() : null;
        var cancelled = false, workDlg = null;
        function closeWork() { if (workDlg) { try { workDlg.close(); workDlg.remove(); } catch(e){} workDlg = null; } }
        function restore() { btn.disabled = false; btn.textContent = orig; }
        window.uiOpenSimpleModal({title: a.label, width: '420px', mount: function(body, dlg) {
          workDlg = dlg;
          body.appendChild(el('div', {class: 'ui-wb-working'}, [
            el('span', {class: 'ui-spinner'}), el('span', {text: a.spinner || 'Working...'}),
          ]));
          dlg.addAction(el('button', {class: 'ui-row-btn', text: 'Stop', onclick: function() {
            cancelled = true;
            if (controller) { try { controller.abort(); } catch(e){} }
            closeWork(); restore();
          }}));
        }});
        var fopts = {method: 'POST', credentials: 'same-origin'};
        if (controller) fopts.signal = controller.signal;
        fetch(url, fopts)
          .then(function(r){ return r.ok ? r.json() : r.text().then(function(t){ throw new Error(t); }); })
          .then(function(d) {
            restore(); closeWork();
            if (a.invalidate && a.invalidate.length && window.uiInvalidate) window.uiInvalidate(a.invalidate);
            window.uiOpenSimpleModal({title: a.label, width: '720px', mount: function(body, dlg) {
              var md = el('div', {class: 'ui-wb-md'});
              body.appendChild(md);
              uiRenderMarkdown(md, (d && d.report) || '_(no report)_');
              // Optional follow-up action the report handler returned (d.apply).
              // Two shapes, and which one an app picks is a real decision:
              //
              //   ap.compose — send the instruction AND the findings to the chat,
              //     where the work is visible as it happens and the author can
              //     stop or redirect it mid-turn. Right when the apply is a
              //     judgement call.
              //   ap.url — POST the report back to an endpoint, replace the modal
              //     with the returned summary. Right when the apply is mechanical.
              //
              // The compose shape SENDS. It reads like the seed-and-stop the
              // toolbar macros use, but the situation is not the same: THIS
              // modal is the review. The findings are on screen directly above
              // the button, so the author has already read what they are
              // agreeing to, and parking a copy in the composer asks them to
              // agree to it twice.
              //
              // The report markdown rides along either way (as {report} in the
              // POST body, as the composed message's body block), so neither
              // shape makes the agent re-derive findings already computed. Kept
              // generic — core/ui never knows what "apply" means for an app.
              var ap = d && d.apply;
              // The apply button goes in the footer beside Close.
              if (ap && ap.compose) {
                var cBtn = el('button', {class: 'ui-row-btn primary', text: ap.label || 'Apply'});
                cBtn.addEventListener('click', function() {
                  if (typeof window.uiComposeMessage !== 'function') {
                    showToast('No conversation on this page to write into.');
                    return;
                  }
                  // Close FIRST: the send scrolls the conversation and starts a
                  // turn, and a report modal still sitting over it hides the work
                  // the click just started.
                  try { dlg.close(); dlg.remove(); } catch (e) {}
                  // compose_body over the raw report: an app whose report came
                  // from outside itself sends the FENCED form, so what the agent
                  // receives is marked as material to evaluate rather than as
                  // something the author asked for.
                  window.uiComposeMessage(ap.compose.replace('{id}', selectedId || ''),
                    {body: ap.compose_body || (d && d.report) || '', send: true});
                });
                dlg.addAction(cBtn);
              } else if (ap && ap.url) {
                var applyBtn = el('button', {class: 'ui-row-btn primary', text: ap.label || 'Apply'});
                applyBtn.addEventListener('click', function() {
                  function go() {
                    var aurl = (ap.url || '').replace('{id}', encodeURIComponent(selectedId));
                    applyBtn.disabled = true; applyBtn.textContent = ap.spinner || 'Applying...';
                    fetch(aurl, {method: 'POST', credentials: 'same-origin', headers: {'Content-Type': 'application/json'}, body: JSON.stringify({report: (d && d.report) || ''})})
                      .then(function(r){ return r.ok ? r.json() : r.text().then(function(t){ throw new Error(t); }); })
                      .then(function(res) {
                        if (ap.invalidate && ap.invalidate.length && window.uiInvalidate) window.uiInvalidate(ap.invalidate);
                        applyBtn.remove();
                        uiRenderMarkdown(md, (res && res.report) || '_Applied._');
                      })
                      .catch(function(err) { applyBtn.disabled = false; applyBtn.textContent = ap.label || 'Apply'; window.uiAlert((ap.label || 'Apply') + ' failed: ' + (err && err.message || err)); });
                  }
                  if (ap.confirm) { window.uiConfirm(ap.confirm).then(function(ok){ if (ok) go(); }); } else { go(); }
                });
                dlg.addAction(applyBtn);
              }
            }});
          })
          .catch(function(err) {
            restore(); closeWork();
            if (cancelled || (err && err.name === 'AbortError')) return; // user cancelled — silent
            window.uiAlert((a.label || 'Action') + ' failed: ' + (err && err.message || err));
          });
        return;
      }
      // A version's time as a person reads it ("3h ago, Dec 21, 7:31 AM"),
      // the stored value on hover. One that is not a time is shown as given.
      function histWhen(at) {
        var t = at ? Date.parse(at) : NaN;
        if (isNaN(t)) return at || '';
        var d = new Date(t);
        return relTime(at) + ', ' + d.toLocaleString([], {month: 'short', day: 'numeric', hour: 'numeric', minute: '2-digit'});
      }
      if (a.kind === 'history') {
        fetch(url, {credentials: 'same-origin'})
          .then(function(r){ return r.ok ? r.json() : []; })
          .then(function(items) {
            window.uiOpenSimpleModal({title: a.label, width: '560px', mount: function(body, dlg) {
              if (!items || !items.length) {
                body.appendChild(el('div', {class: 'ui-wb-hist-empty', text: 'No history yet.'}));
                return;
              }
              items.forEach(function(it) {
                var row = el('div', {class: 'ui-wb-hist-row'});
                row.appendChild(el('div', {class: 'ui-wb-hist-meta'}, [
                  el('span', {class: 'ui-wb-hist-note', text: it.note || '(change)'}),
                  el('span', {class: 'ui-wb-hist-at', text: histWhen(it.at), title: it.at || ''}),
                ]));
                // Read a version without taking it. The usual reason to open
                // history is that one section went missing and you want it
                // back — restoring to find out what it said would throw away
                // everything written since.
                if (a.preview_url) {
                  var vb = el('button', {class: 'ui-wb-action-btn', text: 'View'});
                  vb.addEventListener('click', function() {
                    var purl = a.preview_url.replace('{id}', encodeURIComponent(selectedId)).replace('{rev}', encodeURIComponent(it.id));
                    vb.disabled = true; vb.textContent = 'Opening...';
                    fetchJSON(purl)
                      .then(function(res) {
                        vb.disabled = false; vb.textContent = 'View';
                        window.uiOpenSimpleModal({title: (res && res.title) || it.note || 'Earlier version', width: '900px', mount: function(pbody) {
                          var wrap = el('div', {class: 'ui-wb-hist-preview'});
                          // Server-built and trusted, same posture as the
                          // viewer's own body_is_html.
                          if (res && res.html) { wrap.innerHTML = res.html; }
                          else { uiRenderMarkdown(wrap, (res && res.markdown) || '_This version recorded nothing._'); }
                          pbody.appendChild(wrap);
                        }});
                      })
                      .catch(function(err) {
                        vb.disabled = false; vb.textContent = 'View';
                        window.uiAlert('Could not open that version: ' + (err && err.message || err));
                      });
                  });
                  row.appendChild(vb);
                }
                var rb = el('button', {class: 'ui-wb-action-btn', text: 'Restore'});
                rb.addEventListener('click', function() {
                  window.uiConfirm('Restore this version? The current state is saved to history first, so this is undoable.').then(function(ok) {
                    if (!ok) return;
                    var rurl = (a.restore_url || '').replace('{id}', encodeURIComponent(selectedId)).replace('{rev}', encodeURIComponent(it.id));
                    rb.disabled = true; rb.textContent = 'Restoring...';
                    fetch(rurl, {method: 'POST', credentials: 'same-origin'})
                      .then(function(r){ if (!r.ok) throw new Error('HTTP ' + r.status); })
                      .then(function() { try { dlg.close(); dlg.remove(); } catch(e){} loadList(); loadViewer(selectedId); })
                      .catch(function(err) { rb.disabled = false; rb.textContent = 'Restore'; window.uiAlert('Restore failed: ' + (err && err.message || err)); });
                  });
                });
                row.appendChild(rb);
                body.appendChild(row);
              });
            }});
          });
        return;
      }
    }

    // A co-authored document goes with every chat send, as it is on screen,
    // unsaved edits included, so the agent reads and quotes what the person
    // sees (uiCoauthor adds the selected passage beside it).
    if (cfg.propose_edits) {
      root.setAttribute('data-ui-send-context', '');
      root.uiSendContext = function() {
        if (!selectedId) return {};
        var text = editing && editorTA ? editorTA.value : (editableText(lastRec) || '');
        return {document: {id: selectedId, text: text}};
      };
    }

    // window.uiWorkbenchOpen(id) opens a record as a click on it in the list
    // would: for an app opening one it has just made (a create dialog's
    // on_success). The workbench on the page; there is one.
    window.uiWorkbenchOpen = function(id) { if (id) loadViewer(String(id)); };

    function loadViewer(id) {
      selectedId = id;
      // open_param: the open record is in the address, so it can be linked
      // to, and a reload comes back to it.
      if (cfg.open_param && window.history && history.replaceState) {
        try {
          var here = new URL(location.href);
          if (here.searchParams.get(cfg.open_param) !== id) {
            here.searchParams.set(cfg.open_param, id);
            here.hash = '';
            history.replaceState(history.state, '', here.toString());
          }
        } catch (e) {}
      }
      // Expose the open record as this subtree's scope, so a panel mounted
      // inside the workbench can ask its own endpoints about THIS record
      // ({scope} in its URLs) instead of the server having to remember which
      // one was opened last. A latched answer is wrong the moment there are two
      // tabs, and stale the moment a fetch lands out of order.
      root.setAttribute('data-ui-scope', id || '');
      if (work && work.id !== id) hideWork();
      highlight();
      setActionsEnabled(true);
      // Tell the server which document is open, so the chat agent's co-author
      // tool writes into THIS record.
      if (cfg.active_url) {
        try {
          fetch(cfg.active_url, {
            method: 'POST',
            headers: {'Content-Type': 'application/json'},
            body: JSON.stringify({id: id}),
          });
        } catch (e) {}
      }
      if (!cfg.record_url) return;
      var url = cfg.record_url.replace('{id}', encodeURIComponent(id));
      fetchJSON(url).then(function(rec) {
        if (selectedId !== id) return; // a newer click won
        var switched = lastRecId !== id;
        lastRec = rec; lastRecId = id;
        renderFiles(rec);
        if (editBtn) editBtn.disabled = editableText(rec) === null;
        // A refresh of the record being edited (a co-author write, a round
        // ending) must not replace the textarea; switching records does.
        if (editing && !switched) return;
        if (editing) closeEditor();
        // The phone's title bar names the open record, however it was opened
        // (a row, a link in a document, the address).
        if (switched && rec && rec[itemLabel]) drawer.mobileTitle.textContent = rec[itemLabel];
        renderRecord(rec);
        // A co-authored document opens straight into its editor: writing it
        // is what the page is for.
        if (cfg.propose_edits && cfg.edit_url) openEditor();
      }).catch(function() {});
    }

    // Delete endpoint: explicit delete_url, else DELETE the same record endpoint
    // the viewer reads (record_url). Falling back to record_url means EXISTING
    // workbench specs (authored before delete_url existed) still get the affordance
    // from live JS — no recreate needed.
    var delURL = cfg.reader ? '' : (cfg.delete_url || cfg.record_url || '');
    function deleteItem(id, label, under) {
      if (!delURL) return;
      var url = delURL.replace('{id}', encodeURIComponent(id));
      function go(u) {
        fetch(u, {method: 'DELETE'}).then(function(r) {
          if (r && r.ok === false) return r.text().then(function(t) { window.uiAlert(t || 'Could not delete it.'); });
          if (selectedId === id) { selectedId = null; root.setAttribute('data-ui-scope', ''); showEmpty(); }
          loadList();
        }).catch(function() {});
      }
      // A row with rows under it (parent_field) says what happens to them.
      if (under > 0) {
        var noun = cfg.child_noun || 'items';
        window.uiChoose('Delete "' + (label || 'this item') + '"? It has ' + under + ' ' + noun + ' under it.', [
          {label: 'Delete it and its ' + noun, value: 'delete', detail: 'Everything under it goes too.'},
          {label: 'Delete only it', value: 'lift', detail: 'Its ' + noun + ' move up a level.'},
        ]).then(function(how) {
          if (how) go(url + (url.indexOf('?') >= 0 ? '&' : '?') + 'children=' + how);
        });
        return;
      }
      window.uiConfirm('Delete "' + (label || 'this item') + '"?').then(function(ok) { if (ok) go(url); });
    }

    // The rows folded open in a nested list (parent_field), kept across the
    // list's reloads.
    var openRows = {};

    function loadList() {
      fetchJSON(cfg.list_url).then(function(items) {
        listBody.innerHTML = '';
        if (!items || !items.length) {
          listBody.appendChild(el('div', {class: 'ui-wb-list-empty', text: cfg.list_empty || 'No items yet.'}));
          return;
        }
        // Nested (parent_field): each row under the row it names, when that
        // row is in the list; the rest at the top, in the order given.
        var pf = cfg.parent_field;
        var ids = {}, kids = {}, parentOf = {};
        items.forEach(function(it) { ids[String(it[itemKey] != null ? it[itemKey] : '')] = true; });
        var tops = [];
        items.forEach(function(it) {
          var id = String(it[itemKey] != null ? it[itemKey] : '');
          var p = pf ? String(it[pf] || '') : '';
          if (p && p !== id && ids[p]) { (kids[p] = kids[p] || []).push(it); parentOf[id] = p; }
          else tops.push(it);
        });
        // The way to the open record is folded open.
        for (var up = parentOf[selectedId], n = 0; up && n < 50; up = parentOf[up], n++) openRows[up] = true;
        function countUnder(id, seen) {
          var c = 0;
          (kids[id] || []).forEach(function(k) {
            var kid = String(k[itemKey]);
            if (seen[kid]) return;
            seen[kid] = true;
            c += 1 + countUnder(kid, seen);
          });
          return c;
        }
        var drawn = {};
        function draw(it, depth) {
          var id = String(it[itemKey] != null ? it[itemKey] : '');
          if (drawn[id]) return;
          drawn[id] = true;
          var label = it[itemLabel] || '(untitled)';
          var row = el('div', {class: 'ui-wb-item', 'data-id': id});
          var hasKids = !!(kids[id] && kids[id].length);
          if (pf) {
            row.setAttribute('data-depth', String(depth));
            row.style.paddingLeft = ((6 + depth * 11) / 10) + 'rem';
            var fold = el('button', {class: 'ui-wb-fold', type: 'button',
              title: hasKids ? (openRows[id] ? 'Fold' : 'Open') : '',
              text: hasKids ? (openRows[id] ? '▾' : '▸') : ''});
            if (hasKids) {
              fold.setAttribute('aria-expanded', openRows[id] ? 'true' : 'false');
              fold.addEventListener('click', function(ev) {
                ev.stopPropagation();
                if (openRows[id]) delete openRows[id]; else openRows[id] = true;
                loadList();
              });
            } else {
              fold.disabled = true;
              fold.setAttribute('aria-hidden', 'true');
            }
            row.appendChild(fold);
          }
          row.appendChild(el('span', {class: 'ui-wb-item-label', text: label}));
          row.addEventListener('click', function() {
            loadViewer(id);
            drawer.mobileTitle.textContent = label;
            // A reader's row with rows under it opens to them as well: a
            // subject is picked to see what is in it.
            if (cfg.reader && hasKids && !openRows[id]) { openRows[id] = true; loadList(); return; }
            drawer.closeDrawer();
            panes.show('viewer');
          });
          if (delURL) {
            var del = el('button', {class: 'ui-wb-item-del', title: 'Delete', text: '×'});
            del.addEventListener('click', function(ev) { ev.stopPropagation(); deleteItem(id, label, hasKids ? countUnder(id, {}) : 0); });
            row.appendChild(del);
          }
          listBody.appendChild(row);
          if (hasKids && openRows[id]) kids[id].forEach(function(k) { draw(k, depth + 1); });
        }
        tops.forEach(function(it) { draw(it, 0); });
        // Not drawn: folded away under a closed row, or in a chain of parents
        // that loops and so never reaches the top. The second is drawn at the
        // top rather than lost.
        items.forEach(function(it) {
          var id = String(it[itemKey] != null ? it[itemKey] : '');
          if (drawn[id]) return;
          var up = id, seen = {};
          while (parentOf[up] && !seen[up]) { seen[up] = true; up = parentOf[up]; }
          if (!parentOf[up]) return;
          draw(it, 0);
        });
        highlight();
      }).catch(function() {});
    }

    // Co-author: each assistant reply gets an "Add to <noun>" button that appends
    // that reply's markdown to the OPEN record's body field and saves it (an
    // upsert), then invalidates so the viewer shows the new section. One global
    // decorator — there is one workbench per page, and it captures selectedId
    // live. No-op until a record is selected.
    // Default-on when the pieces exist (record_url to read/write + a chat),
    // opt out with coauthor:false. Gating on EXISTING fields means workbench
    // specs authored before the coauthor flag still get the affordance live.
    // Not applicable when the body is server-rendered HTML (nothing to append
    // markdown to — the agent edits via its own tools in that case).
    var coauthorOn = (cfg.coauthor !== false) && !cfg.reader && !!cfg.record_url && !!cfg.chat && !cfg.body_is_html;
    if (coauthorOn && window.uiRegisterMessageDecorator) {
      window.uiRegisterMessageDecorator(function(msg) {
        if (!msg || msg.role !== 'assistant' || !msg.wrap) return;
        var raw = (msg.rawText || '').trim();
        if (!raw) return;
        var btn = el('button', {class: 'ui-wb-coauthor-btn', text: cfg.coauthor_verb || 'Add to document'});
        btn.addEventListener('click', function() {
          if (!selectedId) { window.uiAlert('Select an item on the left first, then add this to it.'); return; }
          if (!cfg.record_url) return;
          btn.disabled = true; btn.textContent = 'Adding...';
          var getURL = cfg.record_url.replace('{id}', encodeURIComponent(selectedId));
          fetchJSON(getURL).then(function(rec) {
            rec[bodyField] = ((rec[bodyField] || '').trim() + '\n\n' + raw).trim();
            return fetch(cfg.save_url || cfg.list_url, {
              method: 'POST',
              headers: {'Content-Type': 'application/json'},
              body: JSON.stringify(rec),
            });
          }).then(function() {
            btn.textContent = 'Added ✓';
            if (window.uiInvalidate) window.uiInvalidate(cfg.list_url);
          }).catch(function() {
            btn.disabled = false; btn.textContent = cfg.coauthor_verb || 'Add to document';
          });
        });
        msg.wrap.appendChild(btn);
      });
    }

    // A create (the New modal's form posts to list_url + Invalidates it) or a
    // co-author write fires ui-data-changed; refresh the list, and re-fetch the
    // open record so an appended section appears without a manual reload.
    window.addEventListener('ui-data-changed', function(e) {
      var srcs = (e.detail && e.detail.sources) || [];
      var hitList = srcs.indexOf(cfg.list_url) >= 0;
      var hitRec = (cfg.refresh_on || []).some(function(s) { return srcs.indexOf(s) >= 0; });
      if (hitList) loadList();
      if ((hitList || hitRec) && selectedId) loadViewer(selectedId);
    });

    // The embedded chat fires this when a round completes; the agent's co-author
    // tool may have appended a section to the open record, so re-fetch it.
    window.addEventListener('ui-chat-round-done', function() {
      if (selectedId) loadViewer(selectedId);
    });

    // The working line (workLine, above). work is the run being shown: the
    // record it is on, when it was seen to start, the steps so far.
    var WORK_FRAMES = '⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏';
    var work = null, workTick = null, workHide = null, workReload = null;
    function ownTurn(e) {
      var p = e && e.detail && e.detail.panel;
      return !!(p && right.contains && right.contains(p));
    }
    function workWho() { return cfg.chat_label || 'Assistant'; }
    function drawWork() {
      if (!work) return;
      var secs = Math.floor((Date.now() - work.started) / 1000);
      var parts = [workWho() + (work.stopping ? ' is stopping' : ' is working on this')];
      // A run that keeps a checklist says how far through it is; otherwise
      // the calls it has made.
      if (work.list) parts.push(work.list.done + ' of ' + work.list.total + (work.list.label && work.list.done < work.list.total ? ', now ' + work.list.label : ''));
      else if (work.steps) parts.push(work.steps + (work.steps === 1 ? ' step' : ' steps') + (work.last ? ', now ' + work.last : ''));
      if (secs >= 3) parts.push(secs + 's');
      workText.textContent = WORK_FRAMES.charAt(work.frame++ % WORK_FRAMES.length) + ' ' + parts.join(' - ');
    }
    function hideWork() {
      work = null;
      if (workTick) { clearInterval(workTick); workTick = null; }
      if (workHide) { clearTimeout(workHide); workHide = null; }
      if (workReload) { clearTimeout(workReload); workReload = null; }
      workLine.style.display = 'none';
      workLine.removeAttribute('data-done');
    }
    window.addEventListener('ui-agent-turn-started', function(e) {
      if (!ownTurn(e) || !selectedId) return;
      if (work && work.id === selectedId) return;
      hideWork();
      work = {id: selectedId, started: Date.now(), steps: 0, last: '', frame: 0};
      workLine.style.display = '';
      workStop.style.display = '';
      drawWork();
      workTick = setInterval(drawWork, 120);
    });
    window.addEventListener('ui-agent-turn-step', function(e) {
      // Opening another record ends the line (hideWork in loadViewer), so a
      // run still here is the open record's.
      if (!ownTurn(e) || !work) return;
      work.steps++;
      work.last = String((e.detail && e.detail.name) || '').replace(/_/g, ' ');
      drawWork();
      // What the step before wrote shows as the run goes, not only at its
      // end: one re-read of the record per pause in the steps.
      if (workReload) clearTimeout(workReload);
      workReload = setTimeout(function() { workReload = null; if (work && selectedId === work.id) loadViewer(selectedId); }, 1500);
    });
    window.addEventListener('ui-agent-turn-progress', function(e) {
      if (!ownTurn(e) || !work) return;
      var d = e.detail || {};
      work.list = {done: d.done || 0, total: d.total || 0, label: String(d.label || '')};
      drawWork();
    });
    window.addEventListener('ui-agent-turn-done', function(e) {
      if (!ownTurn(e) || !work) return;
      var w = work;
      if (workTick) { clearInterval(workTick); workTick = null; }
      if (workReload) { clearTimeout(workReload); workReload = null; }
      // Its own ending, kept a moment, so the last thing on screen is not a
      // tick that reads as having stopped part way.
      var secs = Math.floor((Date.now() - w.started) / 1000);
      var parts = [workWho() + (w.stopping ? ' stopped' : ' finished')];
      if (w.list) parts.push(w.list.done + ' of ' + w.list.total + ' done');
      else if (w.steps) parts.push(w.steps + (w.steps === 1 ? ' step' : ' steps'));
      parts.push(secs + 's');
      workText.textContent = parts.join(' - ');
      workStop.style.display = 'none';
      workLine.setAttribute('data-done', '1');
      work = null;
      workHide = setTimeout(hideWork, 6000);
    });
    workStop.addEventListener('click', function() {
      if (!work) return;
      var cancel = right.querySelector && right.querySelector('.ui-agent-cancel');
      if (!cancel) return;
      work.stopping = true;
      drawWork();
      cancel.click();
    });

    // A small handle on the root: select a record, and reach the open editor,
    // without going through synthetic DOM events. What the panel's own tests
    // drive, and what an app needs if it ever grows a toolbar button that has
    // to open or save the editor itself.
    root.loadViewer = loadViewer;
    root.editorTextarea = function() { return editing ? editorTA : null; };
    root.editorSave = function() { if (editing && editorSave) editorSave(); };

    // A document read rather than written in place (highlight_ask): what is
    // highlighted in the viewer, rendered or in an editor opened over it, is
    // what the chat is about, with the page's quick actions beside it. The
    // agent changes the document its own way. A co-authored one already has
    // this from its editor.
    if (cfg.highlight_ask && !cfg.propose_edits && window.uiHighlightContext) {
      window.uiHighlightContext(viewerBody, {host: root, actions: cfg.selection_actions || []});
    }

    // open_param: a link to this page naming a record opens it here, in
    // place, rather than loading the page again; and the page opens the
    // record its address names.
    if (cfg.open_param) {
      viewerBody.addEventListener('click', function(ev) {
        var a = ev.target && ev.target.closest ? ev.target.closest('a[href]') : null;
        if (!a || ev.defaultPrevented || ev.button !== 0 || ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey) return;
        var to;
        try { to = new URL(a.getAttribute('href'), location.href); } catch (e) { return; }
        var id = to.searchParams.get(cfg.open_param);
        if (!id || to.origin !== location.origin || to.pathname !== location.pathname) return;
        ev.preventDefault();
        loadViewer(id);
        loadList();
        if (viewerBody.scrollTo) viewerBody.scrollTo(0, 0);
      });
    }

    showEmpty();
    if (cfg.open_param) {
      var wanted = null;
      try { wanted = new URLSearchParams(location.search).get(cfg.open_param); } catch (e) {}
      if (wanted) loadViewer(wanted);
    }
    loadList();
    return root;
  };

  // upload_panel — pick or drop files, upload each with its own progress bar,
  // retry the one that failed, then optionally finalize and poll a status
  // endpoint until server-side processing finishes. See ui.UploadPanel.
  //
  // XMLHttpRequest, not fetch: fetch gives no upload progress events, so a
  // large POST behind it is indistinguishable from a hang. One request per
  // file, so a failure is isolated to the file that failed.
  components.upload_panel = function(cfg) {
    var field    = cfg.field || 'file';
    var pollMs   = (cfg.poll_seconds || 3) * 1000;
    var multiple = cfg.multiple !== false;
    var items    = [];   // {file, row, bar, status, state}
    var started  = false;

    var root  = el('div', {class: 'ui-upload'});
    var drop  = el('div', {class: 'ui-upload-drop'}, ['Drop files here, or ']);
    var input = el('input', {type: 'file', style: 'display:none'});
    if (cfg.accept) input.accept = cfg.accept;
    if (multiple) input.multiple = true;
    var pick = el('button', {type: 'button', class: 'ui-row-btn'}, ['choose files']);
    pick.addEventListener('click', function(){ input.click(); });
    drop.appendChild(pick);
    drop.appendChild(input);

    var list   = el('div', {class: 'ui-upload-list'});
    var status = el('div', {class: 'ui-upload-status'});
    var goBtn  = el('button', {type: 'button', class: 'ui-row-btn primary'}, [cfg.button_label || 'Upload']);
    goBtn.disabled = true;

    root.appendChild(drop);
    if (cfg.note) root.appendChild(el('div', {class: 'ui-form-hint'}, [cfg.note]));
    root.appendChild(list);
    root.appendChild(goBtn);
    root.appendChild(status);

    function human(n) {
      if (n < 1024) return n + ' B';
      var u = ['KB','MB','GB','TB'], i = -1;
      do { n = n / 1024; i++; } while (n >= 1024 && i < u.length - 1);
      return n.toFixed(1) + ' ' + u[i];
    }

    function addFiles(files) {
      for (var i = 0; i < files.length; i++) {
        (function(f) {
          if (cfg.max_bytes && f.size > cfg.max_bytes) {
            // Refused here rather than after transferring it: the server
            // would reject it too, but only once the bytes had crossed the
            // wire, which for a file this size is the whole cost.
            status.textContent = f.name + ' is ' + human(f.size) + ', over the ' + human(cfg.max_bytes) + ' limit.';
            return;
          }
          var bar   = el('div', {class: 'ui-upload-bar-fill'});
          var state = el('span', {class: 'ui-upload-state'}, ['queued']);
          var row = el('div', {class: 'ui-upload-row'}, [
            el('div', {class: 'ui-upload-name'}, [f.name + '  (' + human(f.size) + ')']),
            el('div', {class: 'ui-upload-bar'}, [bar]),
            state,
          ]);
          list.appendChild(row);
          items.push({file: f, row: row, bar: bar, state: state, done: false});
        })(files[i]);
      }
      goBtn.disabled = items.length === 0 || started;
    }

    input.addEventListener('change', function(){ addFiles(input.files); input.value = ''; });
    drop.addEventListener('dragover', function(e) {
      e.preventDefault();
      drop.classList.add('over');
    });
    drop.addEventListener('dragleave', function(){ drop.classList.remove('over'); });
    drop.addEventListener('drop', function(e) {
      e.preventDefault();
      drop.classList.remove('over');
      if (e.dataTransfer && e.dataTransfer.files) addFiles(e.dataTransfer.files);
    });

    // uploadOne resolves true on success, false on failure. It never rejects:
    // the caller stops the batch on a false, and a rejected promise here would
    // just be an error nobody rendered.
    function uploadOne(item, isFirst) {
      return new Promise(function(resolve) {
        var url = cfg.url;
        if (isFirst && cfg.reset_param) {
          url += (url.indexOf('?') >= 0 ? '&' : '?') + encodeURIComponent(cfg.reset_param) + '=1';
        }
        var fd = new FormData();
        fd.append(field, item.file, item.file.name);
        var xhr = new XMLHttpRequest();
        xhr.open('POST', url, true);
        xhr.upload.addEventListener('progress', function(e) {
          if (!e.lengthComputable) return;
          var pct = Math.round(e.loaded * 100 / e.total);
          item.bar.style.width = pct + '%';
          item.state.textContent = pct + '%';
        });
        xhr.addEventListener('load', function() {
          if (xhr.status >= 200 && xhr.status < 300) {
            item.bar.style.width = '100%';
            item.state.textContent = 'staged';
            item.done = true;
            resolve(true);
            return;
          }
          item.state.textContent = 'failed';
          item.row.classList.add('failed');
          status.textContent = item.file.name + ': ' + (xhr.responseText || ('HTTP ' + xhr.status));
          addRetry(item);
          resolve(false);
        });
        xhr.addEventListener('error', function() {
          item.state.textContent = 'failed';
          item.row.classList.add('failed');
          status.textContent = item.file.name + ': the connection dropped.';
          addRetry(item);
          resolve(false);
        });
        xhr.send(fd);
      });
    }

    // addRetry puts a per-file retry button on the failed row. Retrying ONE
    // file is the point of uploading them separately — a batch that fails on
    // its last file should not re-send the ones that already landed.
    function addRetry(item) {
      if (item.retry) return;
      item.retry = el('button', {type: 'button', class: 'ui-row-btn'}, ['Retry']);
      item.retry.addEventListener('click', function() {
        item.retry.disabled = true;
        item.row.classList.remove('failed');
        item.state.textContent = 'queued';
        item.bar.style.width = '0%';
        uploadOne(item, false).then(function(ok) {
          if (item.retry) { item.retry.remove(); item.retry = null; }
          if (ok) runRemaining();
          else if (item.retry) item.retry.disabled = false;
        });
      });
      item.row.appendChild(item.retry);
    }

    // runRemaining uploads every not-yet-done file in order, then finalizes.
    function runRemaining() {
      var pending = items.filter(function(i){ return !i.done; });
      var anyDone = items.some(function(i){ return i.done; });
      var chain = Promise.resolve(true);
      pending.forEach(function(item, idx) {
        chain = chain.then(function(ok) {
          if (!ok) return false;
          return uploadOne(item, idx === 0 && !anyDone);
        });
      });
      return chain.then(function(ok) {
        if (!ok) return;
        if (!cfg.finalize_url) { finish(); return; }
        status.textContent = 'Starting...';
        return fetch(cfg.finalize_url, {
          method: 'POST',
          headers: {'Content-Type': 'application/json'},
          body: JSON.stringify(cfg.finalize_body || {}),
        }).then(function(r) {
          if (!r.ok) return r.text().then(function(t) { status.textContent = 'Failed to start: ' + t; });
          poll();
        });
      });
    }

    goBtn.addEventListener('click', function() {
      if (!items.length) return;
      started = true;
      goBtn.disabled = true;
      pick.disabled = true;
      status.textContent = 'Uploading...';
      runRemaining();
    });

    function labelFor(state) {
      if (cfg.status_labels && cfg.status_labels[state]) return cfg.status_labels[state];
      return state;
    }

    function poll() {
      if (!cfg.status_url) { finish(); return; }
      fetch(cfg.status_url)
        .then(function(r){ return r.ok ? r.json() : null; })
        .then(function(rec) {
          if (!rec) { status.textContent = 'Lost track of the status: reload to see where it got to.'; return; }
          var state = String(rec[cfg.status_field || 'state'] || '');
          var failed = (cfg.status_failed || []).indexOf(state) >= 0;
          var done   = (cfg.status_done || []).indexOf(state) >= 0;
          if (failed) {
            var why = cfg.status_error_field ? rec[cfg.status_error_field] : '';
            status.textContent = why ? ('Failed: ' + why) : 'Failed.';
            pick.disabled = false;
            return;
          }
          if (done) { finish(); return; }
          status.textContent = labelFor(state) || 'Working...';
          setTimeout(poll, pollMs);
        })
        .catch(function() {
          // A transient fetch failure while polling is not a failed job —
          // keep watching rather than reporting an outcome we do not have.
          setTimeout(poll, pollMs);
        });
    }

    function finish() {
      status.textContent = 'Done.';
      if (cfg.reload_on_done) setTimeout(function(){ window.location.reload(); }, 600);
    }

    return root;
  };

  // client_region — a region of the page the APP fills itself.
  //
  // The framework owns the chrome (a section in a tab, its title, its place in
  // the page) and hands the app an element. Everything inside it is the app's,
  // which is what lets a surface the app already has live inside a page rather
  // than only inside a modal of its own.
  //
  // Named, not embedded: cfg.action is a handler registered through
  // window.uiRegisterClientAction, the same seam row and view actions use. This
  // component knows nothing about what gets drawn, which is the point - core/ui
  // stays domain-agnostic and the app keeps its own code.
  //
  // The handler is called AFTER the element is in the document, because the
  // thing it mounts routinely measures or focuses, and neither works on an
  // element with no layout. mountComponent appends what this returns, so the
  // call has to wait a tick rather than run inline.
  //
  // A page's head registers its handlers once the runtime is up, retrying
  // until it is, so a region can be drawn before its handler arrives: it
  // waits a few seconds for one before saying there is none.
  components.client_region = function(cfg, ctx) {
    var host = el('div', {class: 'ui-client-region'});
    var waited = 0;
    setTimeout(function draw() {
      var fn = (window.UIClientActions || {})[cfg.action];
      if (typeof fn !== 'function') {
        if (waited++ < 100) { setTimeout(draw, 30); return; }
        host.appendChild(el('div', {class: 'ui-card', text: 'This area is not available: no handler named ' + (cfg.action || '(none)') + ' is registered.'}));
        return;
      }
      try {
        fn({host: host, args: cfg.args || {}, ctx: ctx});
      } catch (e) {
        console.error('client_region ' + cfg.action + ' failed:', e);
        host.appendChild(el('div', {class: 'ui-card', text: 'This area could not be drawn: ' + (e && e.message || e)}));
      }
    }, 0);
    return host;
  };

  // --- isolated content ------------------------------------------------
  //
  // cfg.isolate renders a Card's or Frame's HTML in a SANDBOXED iframe: its
  // scripts run, but with no origin, so they cannot read this page, its
  // cookies or storage, or call any endpoint as the viewer. A page that hosts
  // HTML its viewer did not write (one user's app shown to another) sets it.
  //
  // The one thing such content legitimately needs is its own data. A shim in
  // the frame routes a RELATIVE fetch, and a relative <img src>, to this page
  // by message; this page performs it with the viewer's session only when the
  // path starts with one of cfg.isolate_fetch, and answers with the body.
  // Anything else (another app, the admin API, an absolute URL) is refused.
  var ISOLATE_SHIM = '<script>(function(){' +
    'var n=0,p={};' +
    'addEventListener("message",function(e){var d=e.data;if(!d||!d.__uiIsoReply)return;var c=p[d.id];if(!c)return;delete p[d.id];' +
      'if(d.dialog){c.res(d.value);return;}' +
      'if(d.error){c.rej(new Error(d.error));return;}' +
      // A status that carries no body (204, 205, 304) takes none: given one,
      // Response throws, the promise never settles, and the page's call
      // hangs (an app's view-state save answers 204).
      'var nb=d.status===204||d.status===205||d.status===304;' +
      'c.res(new Response(nb?null:d.body,{status:d.status,headers:{"Content-Type":d.type||"application/octet-stream"}}));});' +
    // A body crosses as itself where the browser can clone it (a Blob, a
    // File, an ArrayBuffer, a typed array), so an upload arrives as bytes;
    // FormData cannot be cloned and crosses as its entries. String(body)
    // turned every one of them into "[object Blob]".
    'function bod(b){if(b==null)return null;if(typeof b==="string")return b;' +
      'if((typeof Blob!=="undefined"&&b instanceof Blob)||b instanceof ArrayBuffer||ArrayBuffer.isView(b))return b;' +
      'if(typeof FormData!=="undefined"&&b instanceof FormData){var a=[];b.forEach(function(v,k){a.push([k,v]);});return{__uiForm:a};}' +
      'return String(b);}' +
    'function ask(u,o){o=o||{};return new Promise(function(res,rej){var id=++n;p[id]={res:res,rej:rej};' +
      'var h=o.headers||{},ct=h["Content-Type"]||h["content-type"]||"";' +
      'parent.postMessage({__uiIso:1,id:id,url:String(u),method:o.method||"GET",body:bod(o.body),ctype:ct,keepalive:!!o.keepalive,quiet:!!o.quiet},"*");});}' +
    // The page's own dialogs, from inside the frame: uiConfirm, uiAlert and
    // uiPrompt here ask the page to show its modal and answer with what was
    // chosen, so a question an app asks looks like every other question
    // gohort asks, and is answered where the browser's own would show
    // nothing. alert() is rebound to it too, since nothing waits on an
    // alert; confirm() and prompt() must return at once and stay the
    // browser's, so a document uses the promise forms instead.
    'function dlg(k,m,d){return new Promise(function(res){var id=++n;p[id]={res:res,rej:res};' +
      'parent.postMessage({__uiIsoDialog:1,id:id,kind:k,msg:String(m==null?"":m),def:d==null?"":String(d)},"*");});}' +
    'window.uiConfirm=function(m){return dlg("confirm",m);};window.uiAlert=function(m){return dlg("alert",m);};' +
    'window.uiPrompt=function(m,d){return dlg("prompt",m,d);};window.alert=function(m){dlg("alert",m);};' +
    // mine is a URL as the relay takes it: relative, or null when it is not
    // the app's own. A library hands fetch a Request, whose url the browser
    // has already resolved to an absolute one against the page's base, so an
    // absolute URL under that base is turned back into the relative path.
    'function rel(s){return !!s&&!/^(data|blob):|^[a-z][a-z0-9+.-]*:|^\\/\\//i.test(s);}' +
    'function mine(s){s=String(s);if(rel(s))return s;try{var b=new URL(".",document.baseURI).href;if(b.indexOf("http")===0&&s.indexOf(b)===0)return s.slice(b.length);}catch(e){}return null;}' +
    'window.fetch=function(u,o){var q=u&&u.url?u:null,m=mine(q?q.url:u);if(m===null)' +
      'return Promise.reject(new Error("isolated content can only fetch its own data"));return ask(m,o||(q?{method:q.method}:o));};' +
    'function img(x){var s=x.getAttribute&&x.getAttribute("src");if(!s||/^(data|blob):|^[a-z][a-z0-9+.-]*:|^\\/\\//i.test(s)||x.__uiIso)return;' +
      'x.__uiIso=1;ask(s).then(function(r){return r.blob();}).then(function(b){x.src=URL.createObjectURL(b);' +
        'if(x.tagName==="SOURCE"&&x.parentNode&&x.parentNode.load)x.parentNode.load();}).catch(function(){});}' +
    'function scan(r){(r.querySelectorAll?r.querySelectorAll("img[src],audio[src],video[src],source[src]"):[]).forEach(img);}' +
    // Images, sounds and requests a script makes in code never reach the
    // page, so the scan above never sees them: three.js loads a texture with
    // an Image it never attaches, a game plays new Audio('assets/hit.wav'),
    // and older loaders (a model, a level file) use XMLHttpRequest. Each one
    // resolved a relative path against a document with no origin and failed.
    // A relative src set in code and a relative XHR now go through the relay
    // like a fetch; an absolute one is left to the browser, as before.
    'function srcHook(P){var d=P&&Object.getOwnPropertyDescriptor(P,"src");if(!d||!d.set)return;Object.defineProperty(P,"src",{configurable:true,enumerable:d.enumerable,get:function(){return d.get.call(this);},set:function(v){var s=mine(v),x=this;if(s===null){d.set.call(x,v);return;}x.__uiIso=1;ask(s).then(function(r){if(r.status<200||r.status>299)throw new Error("status "+r.status);return r.blob();}).then(function(b){d.set.call(x,URL.createObjectURL(b));}).catch(function(){x.dispatchEvent(new Event("error"));});}});}' +
    'if(window.HTMLImageElement)srcHook(window.HTMLImageElement.prototype);' +
    'if(window.HTMLMediaElement)srcHook(window.HTMLMediaElement.prototype);' +
    'if(window.Audio){var OA=window.Audio,A=function(u){var a=new OA();if(u!==undefined)a.src=u;return a;};A.prototype=OA.prototype;window.Audio=A;}' +
    'if(window.XMLHttpRequest){var OX=window.XMLHttpRequest;window.XMLHttpRequest=class extends OX{' +
    'open(m,u){var s=mine(u);if(s!==null){this.__r={m:m||"GET",u:s,h:{}};return;}this.__r=null;return super.open.apply(this,arguments);}' +
    'setRequestHeader(k,v){if(this.__r){this.__r.h[k]=v;return;}return super.setRequestHeader(k,v);}' +
    'overrideMimeType(t){if(this.__r)return;return super.overrideMimeType(t);}' +
    'getResponseHeader(k){if(this.__r)return /^content-type$/i.test(k)?(this.__t||null):null;return super.getResponseHeader(k);}' +
    'getAllResponseHeaders(){if(this.__r)return this.__t?"content-type: "+this.__t+"\\r\\n":"";return super.getAllResponseHeaders();}' +
    'abort(){if(this.__r){this.__a=1;return;}return super.abort();}' +
    'send(b){var r=this.__r,x=this;if(!r)return super.send(b);' +
    'function set(k,v){Object.defineProperty(x,k,{configurable:true,value:v});}' +
    'function fin(st,buf){if(x.__a)return;var rt=x.responseType||"",txt="",out=null;' +
    'if(buf&&(rt===""||rt==="text"||rt==="json"))txt=new TextDecoder().decode(buf);' +
    'if(buf)out=rt==="arraybuffer"?buf:rt==="blob"?new Blob([buf],{type:x.__t||""}):rt==="json"?(function(){try{return JSON.parse(txt);}catch(e){return null;}})():txt;' +
    'set("status",st);set("statusText",st?String(st):"");set("readyState",4);set("response",out);set("responseURL",r.u);if(rt===""||rt==="text")set("responseText",txt);' +
    'var n=buf?buf.byteLength:0;x.dispatchEvent(new Event("readystatechange"));' +
    'x.dispatchEvent(new ProgressEvent(st?"load":"error",{lengthComputable:!!buf,loaded:n,total:n}));x.dispatchEvent(new ProgressEvent("loadend",{loaded:n,total:n}));}' +
    'ask(r.u,{method:r.m,body:b,headers:r.h}).then(function(res){x.__t=res.headers.get("Content-Type")||"";return res.arrayBuffer().then(function(buf){fin(res.status,buf);});},function(){fin(0,null);});}};}' +
    // A link out of the app opens in a new window, asked of the page. Left to
    // the frame, a plain link loaded the other site INSIDE the card (where
    // most sites refuse to be framed, so the card went blank), and a
    // target=_blank one opened a popup still under this sandbox, or nothing
    // at all in a desktop webview, which blocks popups and only opens a
    // link the outer page hands it. A link that stays inside the app is the
    // app's own business and is left alone; so is one a handler has taken.
    'function out(u){var r;try{r=new URL(u,document.baseURI);}catch(e){return false;}if(!/^https?:$/.test(r.protocol))return false;' +
      'parent.postMessage({__uiIsoOpen:1,url:r.href},"*");return true;}' +
    'addEventListener("click",function(e){if(e.defaultPrevented||e.button)return;var a=e.target&&e.target.closest&&e.target.closest("a[href]");if(!a)return;' +
      'var h=a.getAttribute("href")||"";if(!h||h.charAt(0)==="#")return;if(mine(h)!==null&&a.getAttribute("target")!=="_blank")return;if(out(h))e.preventDefault();});' +
    'var OW=window.open;window.open=function(u){if(u&&out(String(u)))return null;return OW?OW.apply(window,arguments):null;};' +
    'function height(){parent.postMessage({__uiIsoHeight:Math.ceil(document.documentElement.scrollHeight)},"*");}' +
    'addEventListener("DOMContentLoaded",function(){scan(document);new MutationObserver(function(m){m.forEach(function(x){x.addedNodes.forEach(function(nd){if(/^(IMG|AUDIO|VIDEO|SOURCE)$/.test(nd.tagName||""))img(nd);else scan(nd);});});height();})' +
      '.observe(document.documentElement,{childList:true,subtree:true});' +
      'if(window.ResizeObserver)new ResizeObserver(height).observe(document.documentElement);height();});' +
    '})();<\/script>';

  // A frame's document is drawn by the browser on a canvas of ITS colour
  // scheme, and when that differs from the page around it the canvas is made
  // opaque: a document that says nothing of its scheme is light, so on a dark
  // page an app's card was a white box, or a white flash until its own
  // background painted. Each app frame takes the page's scheme (the theme's
  // first-paint meta), on the frame and in its document, so the canvas stays
  // see-through and the page shows behind it. A document that sets its own
  // scheme or background still has the last word.
  function pageScheme() {
    var m = document.querySelector('meta[name="color-scheme"]');
    var c = ((m && m.getAttribute('content')) || '').trim();
    return /^[a-z]+(?: [a-z]+)*$/.test(c) ? c : 'normal';
  }
  function schemeHead() { return '<meta name="color-scheme" content="' + pageScheme() + '">'; }
  // withScheme puts it after the document's doctype when it has one, so a
  // standards-mode document stays one.
  function withScheme(html) {
    html = html || '';
    var m = /^\s*<!doctype[^>]*>/i.exec(html);
    return m ? m[0] + schemeHead() + html.slice(m[0].length) : schemeHead() + html;
  }

  // hideUntilLoaded keeps a frame out of sight until its document has loaded.
  // An engine draws a frame that has not painted yet on a canvas of its own,
  // and WebKit (the desktop app's view) makes that canvas white whatever the
  // colour scheme says, so an app's cards and pages flashed white as they
  // came in. Hidden, there is nothing to see until the document has drawn
  // itself. Shown after a moment regardless, so a frame that never loads is
  // not lost. Call it after the frame's style is final: cssText resets it.
  function hideUntilLoaded(f) {
    f.style.opacity = '0';
    var show = function() { f.style.opacity = ''; };
    f.addEventListener('load', show, {once: true});
    setTimeout(show, 1500);
  }

  function isolatedFrame(cfg, autoHeight) {
    var f = document.createElement('iframe');
    f.setAttribute('sandbox', 'allow-scripts allow-forms allow-popups allow-modals allow-pointer-lock');
    var allowed = (cfg.isolate_fetch || []).map(String);
    // permitted is checked on the URL as the BROWSER will fetch it, not as
    // written: the parser turns "%2e%2e" into "..", a backslash into "/", and
    // resolves dot segments, so a string test for ".." let "data/%2e%2e/..."
    // and "data\\..\\..." walk out of the app to any gohort endpoint, with
    // the viewer's session. Encoded separators and dots are refused outright:
    // the server resolves those in its own way.
    function permitted(u) {
      if (/^[a-z][a-z0-9+.-]*:/i.test(u) || u.indexOf('//') === 0 || u.charAt(0) === '/' || u.indexOf('\\') >= 0) return false;
      var base, res;
      try { base = new URL('.', location.href); res = new URL(u, location.href); } catch (_) { return false; }
      if (res.origin !== location.origin || res.pathname.indexOf(base.pathname) !== 0) return false;
      if (/%2f|%5c|%2e/i.test(res.pathname)) return false;
      var rel = res.pathname.slice(base.pathname.length);
      return allowed.some(function(pre) { return pre && rel.indexOf(pre) === 0; });
    }
    window.addEventListener('message', function(e) {
      if (e.source !== f.contentWindow || !e.data) return;
      var d = e.data;
      if (d.__uiIsoHeight && autoHeight) {
        f.style.height = Math.min(Math.max(d.__uiIsoHeight, 40), 20000) + 'px';
        return;
      }
      // A dialog the document asks this page to show: the page's own modal,
      // answered back with what was chosen (see the frame's dlg).
      if (d.__uiIsoDialog) {
        var show = d.kind === 'confirm' ? window.uiConfirm : d.kind === 'prompt' ? window.uiPrompt : window.uiAlert;
        Promise.resolve(show(d.msg, d.def)).then(function(v) {
          f.contentWindow.postMessage({__uiIsoReply: 1, id: d.id, dialog: 1, value: v === undefined ? null : v}, '*');
        }, function() {
          f.contentWindow.postMessage({__uiIsoReply: 1, id: d.id, dialog: 1, value: null}, '*');
        });
        return;
      }
      // A link the document asks to open (see the frame's out).
      if (d.__uiIsoOpen) { openFramedLink(d.url); return; }
      if (!d.__uiIso) return;
      function reply(r) { r.__uiIsoReply = 1; r.id = d.id; f.contentWindow.postMessage(r, '*'); }
      // Say what IS allowed: a bare refusal of an absolute path read as a
      // permissions problem, not as "write it relative".
      //
      // And say it on this page's console too. The refusal never reaches the
      // network, so a page check watching requests saw nothing at all and
      // reported the endpoint as never fetched, sending the author to rewire
      // a page whose only fault was how it wrote the path.
      if (!permitted(String(d.url || ''))) {
        var why = 'not allowed: ' + d.url + ' (isolated content fetches only relative paths starting with: ' + (allowed.join(', ') || 'nothing') + ')';
        console.error('isolated content fetch refused, ' + why);
        reply({error: why});
        return;
      }
      var opts = {method: d.method || 'GET', credentials: 'same-origin'};
      // keepalive lets a small save sent as the page closes finish after it
      // has gone (the browser caps such a body at 64 KB).
      if (d.keepalive && typeof d.body === 'string' && d.body.length < 60000) opts.keepalive = true;
      if (d.body != null && opts.method !== 'GET' && opts.method !== 'HEAD') {
        if (d.body.__uiForm) {
          // The browser writes the multipart boundary; a Content-Type set
          // here would leave the server without it.
          var fd = new FormData();
          d.body.__uiForm.forEach(function(kv) { fd.append(kv[0], kv[1]); });
          opts.body = fd;
        } else if (typeof d.body === 'string') {
          opts.body = d.body;
          opts.headers = {'Content-Type': d.ctype || 'application/json'};
        } else {
          opts.body = d.body;
          opts.headers = {'Content-Type': d.ctype || d.body.type || 'application/octet-stream'};
        }
      }
      // A request that is not a read may have started work, and the live pill
      // polls every ten seconds: a five-second model call behind a button
      // came and went between two polls, so the pill never lit. Look now,
      // and again when it ends so the pill does not hold a finished row.
      // A quiet write (a page saving where its reader was) is not work
      // anybody started, so it does not wake the pill.
      var writes = opts.method !== 'GET' && opts.method !== 'HEAD' && !d.quiet;
      if (writes && window.uiRefreshLive) window.uiRefreshLive();
      fetch(d.url, opts).then(function(r) {
        var type = r.headers.get('Content-Type') || '';
        return r.arrayBuffer().then(function(buf) { reply({status: r.status, type: type, body: buf}); });
      }).catch(function(err) { reply({error: String(err && err.message || err)}); })
        .then(function() { if (writes && window.uiRefreshLive) window.uiRefreshLive(); });
    });
    // The storage polyfill first: localStorage throws in an opaque origin,
    // and an app that saves a setting or a high score there died on its
    // first line.
    // isolate_prelude is the host's own markup for the top of every frame it
    // isolates: a page's helpers, written once by the host rather than by
    // each page.
    f.__uiSet = function(html) { f.setAttribute('srcdoc', schemeHead() + STORAGE_SHIM + ISOLATE_SHIM + (cfg.isolate_prelude || '') + (html || '')); };
    return f;
  }

  components.card = function(cfg) {
    var wrap = el('div', {class: 'ui-card'});
    if (cfg.isolate) {
      var iso = isolatedFrame(cfg, true);
      iso.style.cssText = 'display:block;width:100%;border:0;background:transparent;height:40px;color-scheme:' + pageScheme();
      hideUntilLoaded(iso);
      iso.__uiSet(cfg.html);
      wrap.appendChild(iso);
      if (cfg.source) {
        fetch(cfg.source, {credentials: 'same-origin', cache: 'no-store'})
          .then(function(r) { return r.ok ? r.text() : null; })
          .then(function(body) {
            if (body === null) return;
            var html = body;
            if (body.charAt(0) === '{') {
              try { var d = JSON.parse(body); if (d && typeof d.html === 'string') html = d.html; } catch (_) {}
            }
            iso.__uiSet(html);
          }).catch(function() {});
      }
      return wrap;
    }
    // Re-execute any inline <script> tags. innerHTML doesn't run them
    // (per HTML5), so we manually clone each script into a fresh
    // element the browser will execute. Keep this for the escape-hatch
    // case where the Card's body needs to fetch + render data.
    function paint(html) {
      wrap.innerHTML = html || '';
      wrap.querySelectorAll('script').forEach(function(old) {
        var s = document.createElement('script');
        for (var i = 0; i < old.attributes.length; i++) {
          s.setAttribute(old.attributes[i].name, old.attributes[i].value);
        }
        s.text = old.textContent;
        old.parentNode.replaceChild(s, old);
      });
    }
    paint(cfg.html);

    if (!cfg.source) return wrap;

    // A sourced card is server-rendered content that goes stale. The
    // fetch takes the fragment as TEXT: an endpoint that already serves
    // a picture (an SVG, a rendered list) can be pointed at directly,
    // and {"html": "..."} is accepted for the ones that answer in JSON.
    function reload() {
      return fetch(cfg.source, {credentials: 'same-origin', cache: 'no-store'})
        .then(function(r) { return r.ok ? r.text() : null; })
        .then(function(body) {
          if (body === null) return;   // a failed refresh keeps the last good paint
          var html = body;
          if (body.charAt(0) === '{') {
            try { var d = JSON.parse(body); if (d && typeof d.html === 'string') html = d.html; }
            catch (_) {}
          }
          paint(html);
          // The card's content is new ELEMENTS, so anything a page hung
          // on the old ones — a "you are here" mark, a measured height —
          // has to go on again. Bubbles, so one listener on the page can
          // serve every card in it.
          wrap.dispatchEvent(new CustomEvent('ui-card-refreshed',
            {bubbles: true, detail: {source: cfg.source}}));
        })
        .catch(function() {});
    }
    if (!cfg.html) reload();

    // What changed is rarely the card's own source: a diagram of the
    // stages is redrawn when a STAGE is saved. Prefix match, because the
    // write a form broadcasts carries the record it wrote in its query.
    var watch = (cfg.refresh_on || []).concat([cfg.source]);
    var pending = null;
    window.addEventListener('ui-data-changed', function(ev) {
      var sources = (ev.detail && ev.detail.sources) || [];
      var hit = sources.some(function(src) {
        src = String(src);
        return watch.some(function(w) { return w && src.indexOf(w) === 0; });
      });
      if (!hit) return;
      // One redraw per burst: a panel fires a save per field group, and
      // three of those should not be three fetches of the same block.
      clearTimeout(pending);
      pending = setTimeout(reload, 250);
    });
    uiAutoRefresh(cfg.auto_refresh_ms, reload);
    return wrap;
  };

  // frame — a complete HTML document in its own iframe (srcdoc), so its
  // reset/body CSS styles ITSELF instead of the page hosting it and its
  // 100vh means the frame box. No sandbox: same origin as the page that
  // served it, so relative fetches ('data/<source>'), cookies and storage
  // work exactly as they do in an inlined card.
  components.frame = function(cfg) {
    var wrap = el('div', {class: 'ui-frame' + (cfg.fill ? ' ui-frame-fill' : '')});
    var f = document.createElement('iframe');
    // Fill (Frame.Fill): the window below the page chrome to begin with, then
    // the room actually left below the frame, measured by fitFillFrames.
    f.style.cssText = 'display:block;width:100%;border:0;background:transparent;border-radius:8px;color-scheme:' + pageScheme() + ';' +
      (cfg.fill ? 'height:calc(var(--ui-vh, 100dvh) - var(--ui-chrome-h, 90px));min-height:320px'
                : 'height:' + (cfg.height || 'min(80vh, 860px)'));
    f.setAttribute('allow', 'autoplay; fullscreen');
    if (cfg.isolate) {
      var iso = isolatedFrame(cfg, false);
      iso.style.cssText = f.style.cssText;
      iso.setAttribute('allow', 'autoplay; fullscreen');
      iso.__uiSet(cfg.html);
      f = iso;
    } else {
      f.setAttribute('srcdoc', withScheme(cfg.html));
    }
    hideUntilLoaded(f);
    // Keyboard-driven documents (games, editors) are inert until the frame
    // holds focus. Take it on load unless the user is typing somewhere.
    f.addEventListener('load', function() {
      var a = document.activeElement;
      if (a && (a.isContentEditable || /^(input|textarea|select)$/i.test(a.tagName || ''))) return;
      try { f.contentWindow.focus(); } catch (_) {}
    });
    wrap.appendChild(f);
    // Measured once it is on the page: before that it has no top to measure.
    if (cfg.fill && window.requestAnimationFrame) {
      requestAnimationFrame(function() { if (window.uiSyncViewport) window.uiSyncViewport(); });
    }
    return wrap;
  };

  components.error = function(cfg) {
    return el('div', {class: 'ui-card', text: 'UI error: ' + (cfg.message || 'unknown')});
  };
