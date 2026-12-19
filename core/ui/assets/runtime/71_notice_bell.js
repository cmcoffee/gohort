  // The notifications bell, in the shared page header.
  //
  // Deployment-wide rather than one app's: anything that runs on its own can
  // have something to tell its owner, and the place to find that out must not
  // be inside whichever app happened to write it. So this rides the chrome the
  // framework renders for every page, beside the live pill, and speaks only to
  // /api/notifications — a framework endpoint, no app named anywhere in here.
  //
  // Muted until there is something unread. A bell that is always lit is one
  // nobody reads, and the quiet state carrying information is the whole point.
  //
  // The dashboard renders its own copy of this panel, because it is hand-rolled
  // HTML that never loads this runtime. Neither copy holds any of the rules:
  // the store, the fold-with-a-count and the read semantics are all in
  // core/notices, and both only render what /api/notifications returns.

  // Drawn rather than typed. The glyph used to be the 🔔 emoji, which is not
  // one shape: every platform draws its own, at its own size, off its own
  // baseline, and a phone renders a large colour bitmap where a desktop
  // renders a small one. That is why it sat wrong on mobile — and a colour
  // emoji cannot be muted either, which is the whole design of this control:
  // quiet until there is something unread. At 0.55 opacity a colour bell goes
  // washed-out rather than muted, and the two read differently.
  //
  // Filled, no strokes, in the 64-unit viewBox the rest of the runtime's
  // glyphs use — checked by rasterizing to 16px and looking, which is how
  // anything this small gets judged here rather than by reasoning about it.
  // currentColor throughout, so opacity and the unread state do the work.
  function uiBellGlyph() {
    var ns = 'http://www.w3.org/2000/svg';
    var svg = document.createElementNS(ns, 'svg');
    svg.setAttribute('viewBox', '0 0 64 64');
    svg.setAttribute('class', 'ui-bell-glyph');
    svg.setAttribute('fill', 'currentColor');
    svg.setAttribute('aria-hidden', 'true');
    [
      'M32 6c-9 0-16 7-16 16v8c0 7-2 11-6 15-1 1 0 3 2 3h40c2 0 3-2 2-3-4-4-6-8-6-15v-8c0-9-7-16-16-16z',
      'M23 53h18c-1 6-4 9-9 9s-8-3-9-9z'
    ].forEach(function(d) {
      var path = document.createElementNS(ns, 'path');
      path.setAttribute('d', d);
      svg.appendChild(path);
    });
    return svg;
  }

  // bellBodyFits is about three lines of a notice body at the bell's width;
  // a longer one is drawn cut, with More.
  var bellBodyFits = 180;

  function uiNoticeBell() {
    var wrap = el('div', {class: 'ui-bell-wrap'});
    var count = el('span', {class: 'ui-bell-count'});
    var btn = el('button', {
      class: 'ui-bell', type: 'button', title: 'Notifications', 'aria-label': 'Notifications'
    }, [uiBellGlyph(), count]);
    wrap.appendChild(btn);
    // The list is a uiDropdown panel: placed over everything, closed by a
    // click elsewhere, Escape or a scroll, and off the page while closed.
    // panel is its box while it is open; the newest list is kept so the box
    // can be filled the moment it opens.
    var panel = null, shown = [];
    var dropdown = window.uiDropdown(btn, {role: 'dialog', align: 'right', label: 'Notifications', wire: false,
      className: 'ui-bell-panel',
      fill: function(box) { panel = box; render(shown); },
      onClose: function() { panel = null; }});

    function post(url) {
      return fetch(url, {method: 'POST'}).then(load).catch(function() {});
    }

    function render(items) {
      shown = items;
      if (!panel) return;
      panel.innerHTML = '';
      var head = el('div', {class: 'ui-bell-head'}, ['Notifications']);
      if (items.length) {
        // Only when there is something to act on. Two dead buttons over an
        // empty list is the same fault as a control offering a state its row
        // cannot hold.
        head.appendChild(el('button', {class: 'ui-bell-act', type: 'button',
          onclick: function() { post('/api/notifications/read'); }}, ['Mark all read']));
        // Clear is safe to offer because nothing here is the only record of
        // anything: a condition that is still true says so again on its next
        // occurrence. Confirmed anyway, since it acts on rows the reader may
        // not have scrolled to.
        head.appendChild(el('button', {class: 'ui-bell-act', type: 'button',
          onclick: function() {
            window.uiConfirm('Clear all notifications? Anything still happening will tell you again.').then(function(okd) { if (okd) { post('/api/notifications/dismiss'); } });
          }}, ['Clear all']));
      }
      panel.appendChild(head);
      if (!items.length) {
        panel.appendChild(el('div', {class: 'ui-bell-empty'}, ['Nothing yet.']));
        return;
      }
      items.forEach(function(it) {
        var row = el('div', {class: 'ui-bell-item' + (it.read ? '' : ' unread')});
        // A notice with a link takes its reader there, and is read on the
        // way. Only a path on this site: the server keeps nothing else.
        var link = typeof it.link === 'string' && it.link.charAt(0) === '/' && it.link.charAt(1) !== '/' ? it.link : '';
        if (link) {
          var a = el('a', {class: 'ui-bell-title ui-bell-link', href: link, style: 'display:block;text-decoration:none'}, [it.title || '']);
          a.addEventListener('click', function(ev) {
            if (!it.read) {
              try { fetch('/api/notifications/read?id=' + encodeURIComponent(it.id), {method: 'POST', keepalive: true}); } catch (e) {}
            }
            // Something waiting on the person opens over the page they are
            // on, as the dashboard's Waiting on you does: they answer it
            // and carry on where they were. A modified click still takes
            // the link, to a tab of its own.
            if (it.kind === 'blocked' && window.uiOpenPanel && ev.button === 0 &&
                !(ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey)) {
              ev.preventDefault();
              dropdown.close();
              window.uiOpenPanel({url: link, title: 'Pending Requests', item: true});
              setTimeout(load, 500);
            }
          });
          row.appendChild(a);
        } else {
          row.appendChild(el('div', {class: 'ui-bell-title'}, [it.title || '']));
        }
        // A long body shows its first lines, faded, with More beside the
        // row's other actions: a notice that carries a whole request filled
        // the list with one row. Decided by its length, not by measuring:
        // the list is drawn while closed too, where nothing has a height.
        var body = null;
        if (it.body) {
          var long = it.body.length > bellBodyFits || it.body.split('\n').length > 3;
          body = el('div', {class: 'ui-bell-body' + (long ? ' cut' : '')}, [it.body]);
          row.appendChild(body);
        }
        // The count is stated only when it is more than one. "1 time" on every
        // row is noise, and the repeating ones are what a reader is scanning
        // for.
        var when = it.when || '';
        if (it.count > 1) { when += ' - ' + it.count + ' times'; }
        var meta = el('div', {class: 'ui-bell-meta'}, [el('span', {}, [when])]);
        if (body && body.className.indexOf(' cut') >= 0) {
          var more = el('button', {class: 'ui-bell-act', type: 'button'}, ['More']);
          more.onclick = function(ev) {
            ev.stopPropagation();
            var open = body.classList.toggle('open');
            // The label's own text node, edited in place: a swapped node
            // drops the next click in WebKit.
            more.firstChild.nodeValue = open ? 'Less' : 'More';
          };
          meta.appendChild(more);
        }
        if (!it.read) {
          meta.appendChild(el('button', {class: 'ui-bell-act', type: 'button',
            onclick: function() { post('/api/notifications/read?id=' + encodeURIComponent(it.id)); }}, ['Mark read']));
        }
        meta.appendChild(el('button', {class: 'ui-bell-act', type: 'button',
          onclick: function() { post('/api/notifications/dismiss?id=' + encodeURIComponent(it.id)); }}, ['Dismiss']));
        row.appendChild(meta);
        panel.appendChild(row);
      });
    }

    function load() {
      return fetch('/api/notifications').then(function(r) {
        if (!r.ok) { throw new Error('unavailable'); }
        return r.json();
      }).then(function(d) {
        var n = (d && d.unread) || 0;
        // Hidden with VISIBILITY rather than display, matching the live pill:
        // a control that leaves the layout on its own schedule makes the header
        // jump every time it polls.
        wrap.style.visibility = 'visible';
        btn.className = 'ui-bell' + (n > 0 ? ' unread' : '');
        count.textContent = n > 99 ? '99+' : String(n);
        render((d && d.notices) || []);
      }).catch(function() {
        // A header that cannot reach the API still has to render. No bell is
        // the right answer here: an empty one would say "nothing to tell you",
        // which is a claim this cannot make when it could not ask.
        wrap.style.visibility = 'hidden';
      });
    }

    btn.onclick = function() {
      if (dropdown.isOpen()) { dropdown.close(); return; }
      dropdown.open();
      load();
    };

    load();
    // Slower than the live pill's ten seconds on purpose. The pill answers
    // "is something running right now"; this answers "did anything happen",
    // and nothing here is worth a request every ten seconds on every open tab.
    setInterval(load, 30000);
    return wrap;
  }

  // Something on the page is waiting on the person: an approval card, a
  // question only they can answer. A turn that stops on one while they are in
  // another tab used to wait in silence, so the tab's title says how many are
  // waiting, and a browser notification goes out when the page does not have
  // their attention (uiWaitingAway) and they have allowed notifications. Generic: whatever waits calls
  // uiWaitingStart with a key of its own and uiWaitingEnd with the same key
  // once it is answered or gone; nothing here knows what it was.
  //
  // Asking the browser's permission takes a click, so nothing here asks on
  // its own: a surface offers the choice on something the person presses,
  // while uiWaitingCanAsk says it is still open.
  //
  // Whether this browser sends them is the person's choice, kept in this
  // browser as the permission is: a switch (the ui_browser_notifications
  // region, wherever a page places it) and a one-time offer where something
  // waits, either answer remembered. "Off" stops them even with the
  // browser's permission, which a page can never take back.
  var uiWaiting = {};
  var UI_WAITING_PREF = 'ui.waiting.notify';
  function uiWaitingPref() {
    try { return window.localStorage.getItem(UI_WAITING_PREF) || ''; } catch (_) { return ''; }
  }
  var UI_WAITING_PREFIX = /^\(\d+\) Waiting for you - /;
  function uiWaitingRetitle() {
    var n = Object.keys(uiWaiting).length;
    var own = String(document.title || '').replace(UI_WAITING_PREFIX, '');
    document.title = n > 0 ? '(' + n + ') Waiting for you - ' + own : own;
  }
  // uiWaitingAway: the page does not have the person's attention. A hidden
  // tab, and also a window that is showing but not in front: a browser
  // window behind another app's, or a desktop app's window (whose page is
  // never "hidden" while it is open) with another app in front.
  function uiWaitingAway() {
    if (document.hidden) return true;
    return typeof document.hasFocus === 'function' && !document.hasFocus();
  }
  window.uiWaitingStart = function(key, label) {
    if (!key || uiWaiting[key]) return;
    uiWaiting[key] = String(label || 'Something is waiting for you');
    uiWaitingRetitle();
    if (!uiWaitingAway() || window.uiWaitingNotifyState() !== 'on') return;
    try {
      var note = new Notification(String(document.title || '').replace(UI_WAITING_PREFIX, '') || 'Waiting for you',
        {body: uiWaiting[key], tag: 'ui-waiting-' + key});
      note.onclick = function() { try { window.focus(); } catch (_) {} note.close(); };
    } catch (_) {}
  };
  window.uiWaitingEnd = function(key) {
    if (!key || !uiWaiting[key]) return;
    delete uiWaiting[key];
    uiWaitingRetitle();
  };
  // uiWaitingNotifyState is where this browser stands: "on" (it tells the
  // person), "off" (they said not to, or have not said yes yet), "blocked"
  // (the browser refuses, which only its settings undo), "unsupported".
  window.uiWaitingNotifyState = function() {
    if (typeof Notification === 'undefined') return 'unsupported';
    if (Notification.permission === 'denied') return 'blocked';
    if (uiWaitingPref() === 'off') return 'off';
    return Notification.permission === 'granted' ? 'on' : 'off';
  };
  // uiWaitingCanAsk: the person has answered neither the offer nor the
  // browser, so a surface may offer the choice.
  window.uiWaitingCanAsk = function() {
    return typeof Notification !== 'undefined' && Notification.permission === 'default' && uiWaitingPref() === '';
  };
  // uiWaitingSetNotify records the person's choice for this browser, asking
  // the browser's permission when they turn it on and it has not been asked
  // (it must be called from a click), then calls done with the state.
  window.uiWaitingSetNotify = function(on, done) {
    try { window.localStorage.setItem(UI_WAITING_PREF, on ? 'on' : 'off'); } catch (_) {}
    var finished = false;
    var finish = function() {
      if (finished) return;
      finished = true;
      if (typeof done === 'function') done(window.uiWaitingNotifyState());
    };
    if (on && typeof Notification !== 'undefined' && Notification.permission === 'default') {
      try {
        var p = Notification.requestPermission(finish);
        if (p && typeof p.then === 'function') p.then(finish, finish);
      } catch (_) { finish(); }
      return;
    }
    finish();
  };
  window.uiWaitingAsk = function() { window.uiWaitingSetNotify(true); };

  // ui_browser_notifications is the switch for this browser, drawn in a
  // ClientRegion the way a form draws a toggle field.
  window.uiRegisterClientAction('ui_browser_notifications', function(c) {
    var input = el('input', {type: 'checkbox', class: 'ui-switch'});
    var label = el('label', {class: 'ui-form-label', style: 'margin-bottom:0;flex:1;cursor:pointer'}, ['Browser notifications']);
    var help = el('div', {class: 'ui-form-help'});
    label.addEventListener('click', function() { if (!input.disabled) input.click(); });
    var says = {
      on: 'On in this browser: when something waits for your answer while you are in another tab or app, this browser tells you.',
      off: 'Off in this browser. Switch it on to be told when something waits for your answer while you are in another tab or app; the browser asks you to allow it the first time.',
      blocked: 'This browser blocks notifications from this site. Allow them in the browser\'s site settings, then switch this on.',
      unsupported: 'This browser cannot show notifications from a web page.'
    };
    function show(state) {
      state = state || window.uiWaitingNotifyState();
      input.checked = state === 'on';
      input.disabled = state === 'blocked' || state === 'unsupported';
      help.textContent = says[state] || '';
    }
    input.addEventListener('change', function() { window.uiWaitingSetNotify(input.checked, show); });
    show();
    c.host.appendChild(el('div', {class: 'ui-form-field ui-form-toggle-field'}, [
      el('div', {style: 'display:flex;align-items:center;gap:0.7rem'}, [input, label]), help]));
  });
