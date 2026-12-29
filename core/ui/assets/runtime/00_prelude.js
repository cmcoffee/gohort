(function() {
  'use strict';

  // The size of a page as it is left, for the page after it to report with
  // a slow load. In the desktop app the page left and the page opened share
  // one thread, and a dashboard has sat seconds before its first line ran
  // after a large page; this says how large, how long it had been open,
  // whether it had finished loading, and how many elements it added in its
  // last two seconds: a page still being built as it is left is the case to
  // tell apart. Same-origin frames are counted too, since a panel is one. And
  // how many animations it was running, and how many of those follow a scroll
  // position (each faded cut-off line has one), since an engine tears those
  // down too; left out where the browser cannot list them. A page left for
  // good (not kept to come back to) cancels those scroll-following ones
  // itself and notes how many and how long that took: a test of whether the
  // engine tearing them down is the wait, since the next page's report says
  // whether the wait went with them. It then empties its own body and notes
  // how long that took: the page is hidden by then, and if tearing the page
  // down is what the next one waits on, the cost moves here where it is
  // measured, and the wait goes with it. The note is counted first, and the
  // other pagehide handlers read no element (the console's acts only on a
  // page kept to come back to, which is never emptied). The wait has only
  // followed a page open a long time, so it also notes what the page held
  // that could pile up while open: listeners on the window and document,
  // timers, observers, open event streams and requests waiting (heldCounter
  // below); a count that climbs with the time a page was open is the leak.
  // A page that added most of itself in its last two seconds (a turn ended
  // and a panel redrew) also says where those went: the element each batch
  // was added into, by its id or its tag and first class, the three that
  // took the most, so a redraw names the container that did it.
  (function() {
    var added = [], readHeld = null;
    try {
      new MutationObserver(function(list) {
        var now = performance.now();
        for (var i = 0; i < list.length; i++) {
          var nodes = list[i].addedNodes, n = 0;
          for (var k = 0; k < nodes.length; k++) {
            if (nodes[k].nodeType === 1) n += 1 + nodes[k].getElementsByTagName('*').length;
          }
          if (n) added.push([now, n, addedInto(list[i].target)]);
        }
        if (added.length > 256) added = added.filter(function(a) { return now - a[0] < 2000; });
      }).observe(document, {childList: true, subtree: true});
    } catch (e) {}
    window.addEventListener('pagehide', function(ev) {
      try {
        var frames = document.getElementsByTagName('iframe'), inFrames = 0;
        for (var i = 0; i < frames.length; i++) {
          try { inFrames += frames[i].contentDocument.getElementsByTagName('*').length; } catch (e) {}
        }
        var now = performance.now(), recent = 0, into = {};
        for (var a = 0; a < added.length; a++) {
          if (now - added[a][0] < 2000) {
            recent += added[a][1];
            into[added[a][2]] = (into[added[a][2]] || 0) + added[a][1];
          }
        }
        var where = Object.keys(into).sort(function(x, y) { return into[y] - into[x] || (x < y ? -1 : 1); })
          .slice(0, 3).map(function(w) { return {w: w, n: into[w]}; });
        var anims, scrolled, cancelled, cancelMs;
        try {
          if (document.getAnimations) {
            var list = document.getAnimations(), follow = [];
            anims = list.length;
            for (var j = 0; j < list.length; j++) {
              if (list[j].timeline && list[j].timeline !== document.timeline) follow.push(list[j]);
            }
            scrolled = follow.length;
            if (!(ev && ev.persisted)) {
              var t0 = performance.now();
              cancelled = 0;
              for (var c = 0; c < follow.length; c++) {
                try { follow[c].cancel(); cancelled++; } catch (e) {}
              }
              cancelMs = Math.round(performance.now() - t0);
            }
          }
        } catch (e) {}
        var held;
        try { if (readHeld) held = readHeld(); } catch (e) {}
        var note = {path: location.pathname,
          elements: document.getElementsByTagName('*').length, frames: frames.length,
          inFrames: inFrames, open: Math.round(now), loaded: document.readyState === 'complete',
          added: recent, addedWhere: where, anims: anims, scrolled: scrolled, cancelled: cancelled,
          cancelMs: cancelMs, held: held};
        if (!(ev && ev.persisted) && document.body) {
          try {
            var t1 = performance.now();
            document.body.textContent = '';
            note.emptyMs = Math.round(performance.now() - t1);
          } catch (e) {}
        }
        note.at = Date.now();
        sessionStorage.setItem('ui-left-page', JSON.stringify(note));
      } catch (e) {}
    });
    try { readHeld = heldCounter(window, document); } catch (e) {}

    // addedInto names the element a batch was added into: its id, or its
    // tag and first class, short; the document itself as "document".
    function addedInto(t) {
      if (!t || t.nodeType !== 1) return t && t.nodeType === 9 ? 'document' : '?';
      if (t.id) return '#' + String(t.id).slice(0, 40);
      var c = typeof t.className === 'string' ? t.className.trim().split(/\s+/)[0] : '';
      return String(t.tagName || '?').toLowerCase() + (c ? '.' + c.slice(0, 40) : '');
    }
  })();

  // heldCounter keeps count of what a page holds that could pile up while
  // it is open, and returns a function that reads the counts. Installed
  // after the leave listener, so its own listener and observer are not
  // counted. It only counts: every call goes on to the browser's own
  // function with the same arguments and returns what that returned, and a
  // count that cannot be kept is left out, never guessed.
  //   - listeners on the window and the document, kept as the browser keeps
  //     them (the same function, type and capture is one listener), with the
  //     types holding the most; a once listener leaves the count when it
  //     fires, and one given a signal when the signal aborts.
  //   - repeating timers running and one-off timers waiting.
  //   - observers watching anything (mutation, resize, intersection); one the
  //     browser has collected leaves the count where it can say so.
  //   - event streams open, and requests made with fetch still waiting on a
  //     response.
  // Nothing here holds an element or an observer: the counts would otherwise
  // be a leak of their own.
  function heldCounter(win, doc) {
    var lists = {w: [], d: []};
    function watchListeners(target, list) {
      var add = target.addEventListener, rem = target.removeEventListener;
      if (typeof add !== 'function' || typeof rem !== 'function') return;
      function find(type, fn, capture) {
        for (var i = 0; i < list.length; i++) {
          var e = list[i];
          if (e.t === type && e.f === fn && e.c === capture) return i;
        }
        return -1;
      }
      function drop(type, fn, capture) {
        var i = find(type, fn, capture);
        if (i < 0) return;
        var e = list[i];
        list.splice(i, 1);
        if (e.h) { try { rem.call(target, type, e.h, capture); } catch (x) {} }
      }
      target.addEventListener = function(type, fn, opts) {
        var r = add.apply(this == null ? target : this, arguments);
        try {
          var capture = typeof opts === 'boolean' ? opts : !!(opts && opts.capture);
          var signal = opts && typeof opts === 'object' ? opts.signal : null;
          if (fn && !(signal && signal.aborted) && find(type, fn, capture) < 0) {
            var e = {t: String(type), f: fn, c: capture};
            list.push(e);
            if (opts && typeof opts === 'object' && opts.once) {
              e.h = function() { drop(type, fn, capture); };
              add.call(target, type, e.h, {capture: capture, once: true});
            }
            if (signal && signal.addEventListener) {
              signal.addEventListener('abort', function() { drop(type, fn, capture); });
            }
          }
        } catch (x) {}
        return r;
      };
      target.removeEventListener = function(type, fn, opts) {
        var r = rem.apply(this == null ? target : this, arguments);
        try { drop(String(type), fn, typeof opts === 'boolean' ? opts : !!(opts && opts.capture)); } catch (x) {}
        return r;
      };
    }
    watchListeners(win, lists.w);
    watchListeners(doc, lists.d);

    var intervals = {}, nIntervals = 0, timeouts = {}, nTimeouts = 0, timersKept = false;
    var setT = win.setTimeout, clearT = win.clearTimeout, setI = win.setInterval, clearI = win.clearInterval;
    function forget(id) {
      if (intervals[id]) { delete intervals[id]; nIntervals--; }
      if (timeouts[id]) { delete timeouts[id]; nTimeouts--; }
    }
    if (typeof setT === 'function' && typeof clearT === 'function' &&
        typeof setI === 'function' && typeof clearI === 'function') {
      timersKept = true;
      win.setTimeout = function(fn) {
        if (typeof fn !== 'function') return setT.apply(win, arguments);
        var args = Array.prototype.slice.call(arguments), id;
        args[0] = function() {
          if (timeouts[id]) { delete timeouts[id]; nTimeouts--; }
          return fn.apply(this, arguments);
        };
        id = setT.apply(win, args);
        if (!timeouts[id]) { timeouts[id] = 1; nTimeouts++; }
        return id;
      };
      win.setInterval = function() {
        var id = setI.apply(win, arguments);
        if (!intervals[id]) { intervals[id] = 1; nIntervals++; }
        return id;
      };
      win.clearTimeout = function(id) { forget(id); return clearT.apply(win, arguments); };
      win.clearInterval = function(id) { forget(id); return clearI.apply(win, arguments); };
    }

    var watching = {mutation: 0, resize: 0, intersection: 0}, kinds = {};
    var gone = typeof win.FinalizationRegistry === 'function' ?
      new win.FinalizationRegistry(function(rec) { if (rec.on) { rec.on = false; watching[rec.kind]--; } }) : null;
    function watchObservers(C, kind) {
      if (typeof C !== 'function' || !C.prototype) return;
      var P = C.prototype, obs = P.observe, disc = P.disconnect, unobs = P.unobserve;
      if (typeof obs !== 'function' || typeof disc !== 'function') return;
      kinds[kind] = true;
      function rec(o) {
        if (!o.__uiHeld) {
          o.__uiHeld = {kind: kind, on: false, n: 0, seen: typeof WeakSet === 'function' ? new WeakSet() : null};
          if (gone) gone.register(o, o.__uiHeld);
        }
        return o.__uiHeld;
      }
      P.observe = function(target) {
        var r = obs.apply(this, arguments);
        try {
          var h = rec(this);
          if (h.seen && target && typeof target === 'object' && !h.seen.has(target)) { h.seen.add(target); h.n++; }
          if (!h.on) { h.on = true; watching[kind]++; }
        } catch (x) {}
        return r;
      };
      P.disconnect = function() {
        var r = disc.apply(this, arguments);
        try {
          var h = this.__uiHeld;
          if (h) {
            if (h.on) { h.on = false; watching[kind]--; }
            h.n = 0;
            if (h.seen) h.seen = new WeakSet();
          }
        } catch (x) {}
        return r;
      };
      if (typeof unobs === 'function') {
        P.unobserve = function(target) {
          var r = unobs.apply(this, arguments);
          try {
            var h = this.__uiHeld;
            if (h && h.seen && h.seen.has(target)) {
              h.seen.delete(target);
              h.n--;
              if (h.n <= 0 && h.on) { h.on = false; watching[kind]--; }
            }
          } catch (x) {}
          return r;
        };
      }
    }
    watchObservers(win.MutationObserver, 'mutation');
    watchObservers(win.ResizeObserver, 'resize');
    watchObservers(win.IntersectionObserver, 'intersection');

    var streams = [], streamsKept = false;
    var ES = win.EventSource;
    if (typeof ES === 'function') {
      streamsKept = true;
      var Counted = function(url, init) {
        var es = arguments.length > 1 ? new ES(url, init) : new ES(url);
        streams = streams.filter(function(x) { return x.readyState !== 2; });
        streams.push(es);
        return es;
      };
      Counted.prototype = ES.prototype;
      Counted.CONNECTING = 0; Counted.OPEN = 1; Counted.CLOSED = 2;
      win.EventSource = Counted;
    }

    var waiting = 0, fetchKept = false, fetchFn = win.fetch;
    if (typeof fetchFn === 'function') {
      fetchKept = true;
      win.fetch = function() {
        var p = fetchFn.apply(win, arguments), done = false;
        waiting++;
        var end = function() { if (!done) { done = true; waiting--; } };
        try { p.then(end, end); } catch (x) { end(); }
        return p;
      };
    }

    return function() {
      var byType = {}, all = lists.w.concat(lists.d);
      for (var i = 0; i < all.length; i++) byType[all[i].t] = (byType[all[i].t] || 0) + 1;
      var top = Object.keys(byType).sort(function(a, b) { return byType[b] - byType[a] || (a < b ? -1 : 1); })
        .slice(0, 4).map(function(t) { return t + ' ' + byType[t]; }).join(', ');
      var out = {wl: lists.w.length, dl: lists.d.length, top: top};
      if (timersKept) { out.iv = nIntervals; out.to = nTimeouts; }
      if (kinds.mutation) out.om = watching.mutation;
      if (kinds.resize) out.or = watching.resize;
      if (kinds.intersection) out.oi = watching.intersection;
      if (streamsKept) out.es = streams.filter(function(x) { return x.readyState !== 2; }).length;
      if (fetchKept) out.ff = waiting;
      return out;
    };
  }

  // Storage polyfill, injected into EVERY authored document. The sandbox is
  // allow-scripts WITHOUT allow-same-origin, so the document has an opaque
  // origin and merely TOUCHING window.localStorage throws SecurityError —
  // which kills the whole script on line one. Authored pages reach for it
  // constantly (a high score, a saved draft, a theme), so without this a
  // large share of artifacts render blank or freeze on load with no visible
  // cause. Swap in an in-memory Storage: the API works, nothing persists
  // past the pane (which is the sandbox's point, and true of an artifact
  // either way). App pages' isolated frames (70_misc.js ISOLATE_SHIM) take
  // the same one: they are the same sandbox and the same opaque origin.
  var STORAGE_SHIM = '<script>(function(){' +
    'function mem(){var d={};return{getItem:function(k){k=String(k);' +
    'return Object.prototype.hasOwnProperty.call(d,k)?d[k]:null;},' +
    'setItem:function(k,v){d[String(k)]=String(v);},' +
    'removeItem:function(k){delete d[String(k)];},clear:function(){d={};},' +
    'key:function(i){var ks=Object.keys(d);return i<ks.length?ks[i]:null;},' +
    'get length(){return Object.keys(d).length;}};}' +
    '["localStorage","sessionStorage"].forEach(function(n){try{' +
    'var s=window[n];s.setItem("__probe","1");s.removeItem("__probe");}catch(e){' +
    'try{Object.defineProperty(window,n,{value:mem(),configurable:true});}catch(_){}}});' +
    '})();<' + '/script>';

  // Link shim for an authored document in the artifact pane. The sandbox has
  // no allow-popups, so a link there either loaded the other site inside the
  // pane (most refuse to be framed, so it went blank) or did nothing. Every
  // web link the document follows, by a click or by window.open, is handed
  // to the page instead (openFramedLink), which opens it in a new window. An
  // authored document has no pages of its own to move between, so a
  // relative link goes out too, as the full address it resolves to. A link
  // a handler has already taken is left alone, and so is an anchor.
  // App pages' isolated frames (70_misc.js ISOLATE_SHIM) carry their own
  // copy, which keeps a link inside the app in the frame.
  var LINK_SHIM = '<script>(function(){' +
    'function out(u){var r;try{r=new URL(u,document.baseURI);}catch(e){return false;}if(!/^https?:$/.test(r.protocol))return false;' +
      'parent.postMessage({__uiIsoOpen:1,url:r.href},"*");return true;}' +
    'addEventListener("click",function(e){if(e.defaultPrevented||e.button)return;var a=e.target&&e.target.closest&&e.target.closest("a[href]");if(!a)return;' +
      'var h=a.getAttribute("href")||"";if(!h||h.charAt(0)==="#")return;if(out(h))e.preventDefault();});' +
    'var OW=window.open;window.open=function(u){if(u&&out(String(u)))return null;return OW?OW.apply(window,arguments):null;};' +
    '})();<' + '/script>';

  // openFramedLink is the page's half of a framed document's link (the
  // __uiIsoOpen message from LINK_SHIM or ISOLATE_SHIM): only a web address,
  // and only right after the viewer clicked something, so a document cannot
  // open windows on its own. A click inside the frame counts as one on this
  // page too. Opened from here, the desktop app's own window.open hands it
  // to the system browser.
  function openFramedLink(url) {
    url = String(url || '');
    if (!/^https?:\/\//i.test(url)) return;
    var act = navigator.userActivation;
    if (act && !act.isActive) { console.warn('framed content asked to open ' + url + ' without a click; not opened'); return; }
    window.open(url, '_blank', 'noopener');
  }


  // --- helpers ----------------------------------------------------------
  // renderBulkBar adds a select-mode toggle pill above a side list.
  // When the pill is active:
  //   - Clicking a list item toggles its selection instead of opening it.
  //   - Selected items get the .selected highlight.
  //   - A bottom action bar shows Delete / Select all / Done buttons.
  // When inactive (default), items behave normally and the bar
  // collapses to just the "Select" pill.
  //
  // The caller drives it via:
  //   - state.mode (bool) — owned by the component, initially false
  //   - selectedMap (object) — mutated by item clicks
  //   - reload() — re-renders the list after any state change
  //   - onDelete() — runs the bulk action
  function renderBulkBar(items, listEl, state, selectedMap, idOf, reload, onDelete) {
    // The "Select" toggle now lives in the sidebar header (next to
    // "+ New") so users see it before scrolling. This bar only
    // surfaces while select mode is active and only renders the
    // contextual controls — Select all + Delete with a live count.
    if (!state.mode) return;
    var idKeys = Object.keys(selectedMap);
    var count = idKeys.length;

    var allActive = items.length > 0 && idKeys.length === items.length;
    var allBtn = el('button', {class: 'ui-row-btn', onclick: function() {
      if (allActive) {
        Object.keys(selectedMap).forEach(function(k){ delete selectedMap[k]; });
        reload();
        return;
      }
      // Scope Select-all to what the search currently SHOWS. Rows are appended
      // AFTER this bar is built, so read visibility at click time. When the list
      // tags its rows (data-bulk-id), select only the ones not hidden by the
      // active filter; otherwise fall back to every item (callers whose rows
      // aren't searchable behave exactly as before).
      var taggedRows = listEl.querySelectorAll('[data-bulk-id]');
      if (taggedRows.length) {
        taggedRows.forEach(function(row) {
          if (row.style.display === 'none') return;
          var k = row.getAttribute('data-bulk-id');
          if (k) selectedMap[k] = true;
        });
      } else {
        items.forEach(function(s){ var k = idOf(s); if (k) selectedMap[k] = true; });
      }
      reload();
    }}, [allActive ? 'Deselect all' : 'Select all']);
    listEl.appendChild(el('div', {class: 'ui-bulk-bar'}, [allBtn]));

    if (count > 0) {
      var delBtn = el('button', {class: 'ui-row-btn danger', onclick: onDelete}, ['Delete (' + count + ')']);
      listEl.appendChild(el('div', {class: 'ui-bulk-bar bottom'}, [delBtn]));
    }
  }

  // safeURL neutralizes a URL that would run script when followed or loaded
  // (javascript:, vbscript:), reading the scheme the way a browser does:
  // ignoring case and the whitespace and control characters it skips. Every
  // link, frame source and navigation the runtime builds passes through it,
  // since URLs arrive from page config and from data as often as from code,
  // and one "javascript:" among them runs as whoever is looking at the page.
  // Other schemes pass (data: is how downloads are offered; top-level data:
  // navigation is blocked by browsers themselves).
  // uiComposerEnterSends says whether a key press in a message box sends
  // the message. Enter sends and Shift+Enter starts a new line, on a
  // keyboard. On a touch screen's own keyboard the return key starts a new
  // line, as in a phone's messaging apps, and the round send button sends.
  // And an Enter that picks a word from an input method's candidates
  // (Japanese, Chinese) belongs to the input method, not to Send.
  function uiComposerEnterSends(ev) {
    if (ev.key !== 'Enter' || ev.shiftKey || ev.isComposing || ev.keyCode === 229) return false;
    return !(window.matchMedia && window.matchMedia('(hover: none) and (pointer: coarse)').matches);
  }

  function safeURL(u) {
    if (u == null) return u;
    var probe = String(u).replace(/[\u0000-\u0020\u007f-\u00a0]/g, '').toLowerCase();
    if (probe.indexOf('javascript:') === 0 || probe.indexOf('vbscript:') === 0) return '#';
    return u;
  }
  window.uiSafeURL = safeURL;

  function el(tag, opts, children) {
    var n = document.createElement(tag);
    if (opts) {
      for (var k in opts) {
        if (k === 'class') n.className = opts[k];
        else if (k === 'text') n.textContent = opts[k];
        else if (k === 'html') n.innerHTML = opts[k];
        else if (k.indexOf('on') === 0) n.addEventListener(k.slice(2), opts[k]);
        else if (k === 'href' || k === 'src') n.setAttribute(k, safeURL(opts[k]));
        else n.setAttribute(k, opts[k]);
      }
    }
    if (children) {
      for (var i = 0; i < children.length; i++) {
        var c = children[i];
        if (c == null) continue;
        n.appendChild(typeof c === 'string' ? document.createTextNode(c) : c);
      }
    }
    return n;
  }
  // uiStateGlyph(name, tone, title) — a 16px state mark for a list row.
  //
  // One circle family, five names, so a rail reads as one vocabulary rather
  // than a handful of borrowed symbols. The shapes were chosen by rendering
  // them at the size they ship at: at 16px anything whose meaning lives in a
  // thin gap (an open-vs-closed eye, a slashed bell, a broken link) collapses
  // into a blob, while closed circles and straight edges survive. The state
  // lives in the inner mark and the colour; `title` is what the reader gets on
  // hover and is the only place a caller may say anything domain-specific.
  //
  // Generic on purpose: core/ui names SHAPES (check / alert / pause / off /
  // dot), never what an app means by them. Apps map their own states onto
  // these names when they build a row.
  var UI_STATE_PATHS = {
    check: ['M22 33l7 8 14-16'],
    alert: ['M32 20v14'],
    pause: null, // drawn as two bars below
    off:   ['M16 48L48 16'],
    dot:   null, // drawn as a filled centre below
  };
  function uiStateGlyph(name, tone, title) {
    var ns = 'http://www.w3.org/2000/svg';
    var svg = document.createElementNS(ns, 'svg');
    svg.setAttribute('viewBox', '0 0 64 64');
    svg.setAttribute('width', '16');
    svg.setAttribute('height', '16');
    svg.setAttribute('fill', 'none');
    svg.setAttribute('stroke', 'currentColor');
    // 6 units in a 64 grid is 1.5px at 16px — thinner than that and the
    // downsample eats the stroke.
    svg.setAttribute('stroke-width', '6');
    svg.setAttribute('stroke-linecap', 'round');
    svg.setAttribute('stroke-linejoin', 'round');
    svg.setAttribute('class', 'ui-state-glyph ui-state-' + (tone || 'muted'));
    if (title) svg.setAttribute('aria-label', title);
    svg.setAttribute('role', 'img');
    var ring = document.createElementNS(ns, 'circle');
    ring.setAttribute('cx', '32'); ring.setAttribute('cy', '32'); ring.setAttribute('r', '23');
    svg.appendChild(ring);
    (UI_STATE_PATHS[name] || []).forEach(function(d) {
      var p = document.createElementNS(ns, 'path');
      p.setAttribute('d', d);
      svg.appendChild(p);
    });
    if (name === 'pause') {
      [24, 35].forEach(function(x) {
        var r = document.createElementNS(ns, 'rect');
        r.setAttribute('x', String(x)); r.setAttribute('y', '23');
        r.setAttribute('width', '6'); r.setAttribute('height', '18');
        r.setAttribute('rx', '2'); r.setAttribute('fill', 'currentColor');
        r.setAttribute('stroke', 'none');
        svg.appendChild(r);
      });
    }
    if (name === 'alert' || name === 'dot') {
      var c = document.createElementNS(ns, 'circle');
      c.setAttribute('cx', '32');
      c.setAttribute('cy', name === 'dot' ? '32' : '43');
      c.setAttribute('r', name === 'dot' ? '9' : '3.5');
      c.setAttribute('fill', 'currentColor');
      c.setAttribute('stroke', 'none');
      svg.appendChild(c);
    }
    // The tooltip goes on a wrapper: a <title> inside an inline SVG is not
    // reliably shown on hover across browsers, and the wrapper is also what
    // gives the mark a hit area of its own in a tight row.
    return el('span', {class: 'ui-state-mark', title: title || ''}, [svg]);
  }
  window.uiStateGlyph = uiStateGlyph;

  // uiActionGlyph(name) — a small filled mark for a button, before its label:
  // play, pause, or once (play with a bar after it: do it one time, now).
  // Drawn rather than typed, for the reason the notice bell is: an emoji is a
  // different picture on every platform, sits off the text's baseline, and
  // cannot take the button's colour. Filled shapes, no strokes, in the same
  // 64-unit grid as the state marks; currentColor, so a disabled or danger
  // button tints it with its text. Unknown names draw nothing.
  var UI_ACTION_SHAPES = {
    play:  [['path', {d: 'M20 14L50 32L20 50Z'}]],
    pause: [['rect', {x: '17', y: '14', width: '11', height: '36', rx: '2'}],
            ['rect', {x: '36', y: '14', width: '11', height: '36', rx: '2'}]],
    once:  [['path', {d: 'M12 14L40 32L12 50Z'}],
            ['rect', {x: '43', y: '14', width: '9', height: '36', rx: '2'}]],
  };
  function uiActionGlyph(name) {
    var shapes = UI_ACTION_SHAPES[name];
    if (!shapes) return null;
    var ns = 'http://www.w3.org/2000/svg';
    var svg = document.createElementNS(ns, 'svg');
    svg.setAttribute('viewBox', '0 0 64 64');
    svg.setAttribute('width', '12');
    svg.setAttribute('height', '12');
    svg.setAttribute('fill', 'currentColor');
    svg.setAttribute('aria-hidden', 'true');
    svg.setAttribute('class', 'ui-action-glyph');
    shapes.forEach(function(s) {
      var n = document.createElementNS(ns, s[0]);
      for (var k in s[1]) n.setAttribute(k, s[1][k]);
      svg.appendChild(n);
    });
    return svg;
  }
  window.uiActionGlyph = uiActionGlyph;

  // uiInfoIcon(detail, opts) — the ⓘ affordance that holds what the line
  // beside it had to drop.
  //
  // A config surface has two audiences at once: someone scanning for the
  // knob they came for, and someone who has found it and now needs to know
  // what it actually does. Writing for the second buries the first, which
  // is how a settings page turns into a wall. So the visible line is one
  // short sentence and everything else lives in here, one hover or tap
  // away — nothing is deleted, only moved off the scan path.
  //
  // Hover, focus and click all open it, because a touch device has no
  // hover and a keyboard has no pointer; Escape and the next outside
  // click close it. The panel positions itself against the viewport so a
  // field at the right edge of a narrow column does not open off-screen.
  //
  // Generic by construction: it renders whatever string it is handed and
  // knows nothing about who handed it over.
  var infoSeq = 0;
  function uiInfoIcon(detail, opts) {
    detail = String(detail == null ? '' : detail).trim();
    if (!detail) return null;
    opts = opts || {};
    var btn = el('button', {
      type: 'button',
      class: 'ui-info' + (opts.className ? ' ' + opts.className : ''),
      'aria-label': opts.label || 'More information',
      'aria-expanded': 'false',
      // Deliberately NO title attribute. It was here as a no-JS fallback,
      // which is a fallback for a case that cannot happen: the button is
      // created by this function, so if it exists the popover code exists
      // too. What it actually did was give every icon TWO tooltips, the
      // panel at 120ms and the browser's own about a second later, on top
      // of each other.
    }, ['ⓘ']);

    var pop = null, popID = '';
    function close() {
      if (!pop) return;
      pop.remove();
      pop = null;
      btn.setAttribute('aria-expanded', 'false');
      btn.removeAttribute('aria-describedby');
      document.removeEventListener('click', onDocClick, true);
      window.removeEventListener('keydown', onInfoKey, true);
      window.removeEventListener('resize', close);
      window.removeEventListener('scroll', close, true);
    }
    function onDocClick(ev) {
      if (pop && (pop.contains(ev.target) || btn.contains(ev.target))) return;
      close();
    }
    // On WINDOW capture, which runs before the document-level handlers the
    // modal stack uses, and stopping there: an open popover swallows the
    // Escape rather than letting it close the dialog the icon sits in.
    function onInfoKey(ev) {
      if (ev.key !== 'Escape' || !pop) return;
      ev.stopPropagation();
      close();
      btn.focus();
    }
    function open() {
      if (pop) return;
      popID = popID || ('ui-info-' + (++infoSeq));
      pop = el('div', {class: 'ui-info-pop', role: 'tooltip', id: popID});
      btn.setAttribute('aria-describedby', popID);
      // Paragraph breaks survive: a detail long enough to need the icon is
      // often long enough to have two thoughts in it.
      detail.split(/\n\s*\n/).forEach(function(para) {
        pop.appendChild(el('div', {class: 'ui-info-para'}, [para.replace(/\s*\n\s*/g, ' ')]));
      });
      document.body.appendChild(pop);
      btn.setAttribute('aria-expanded', 'true');
      position();
      document.addEventListener('click', onDocClick, true);
      window.addEventListener('keydown', onInfoKey, true);
      window.addEventListener('resize', close);
      window.addEventListener('scroll', close, true);
    }
    function position() {
      if (!pop) return;
      var r = btn.getBoundingClientRect();
      var pad = 8;
      var w = pop.offsetWidth;
      var left = r.left + r.width / 2 - w / 2;
      if (left + w > window.innerWidth - pad) left = window.innerWidth - pad - w;
      if (left < pad) left = pad;
      var top = r.bottom + 6;
      // Flip above when the panel would run off the bottom, so the last
      // field in a long form is as readable as the first.
      if (top + pop.offsetHeight > window.innerHeight - pad && r.top > pop.offsetHeight + pad) {
        top = r.top - pop.offsetHeight - 6;
      }
      pop.style.left = Math.round(left) + 'px';
      pop.style.top = Math.round(top) + 'px';
    }

    var hoverTimer = null;
    btn.addEventListener('mouseenter', function() {
      clearTimeout(hoverTimer);
      hoverTimer = setTimeout(open, 120);
    });
    btn.addEventListener('mouseleave', function() {
      clearTimeout(hoverTimer);
      // Only a hover-opened panel closes on leave; one opened by click or
      // focus stays until it is dismissed, so text can be selected.
      if (pop && !btn.dataset.pinned) hoverTimer = setTimeout(close, 200);
    });
    btn.addEventListener('focus', open);
    btn.addEventListener('blur', function() {
      if (!btn.dataset.pinned) close();
    });
    btn.addEventListener('click', function(ev) {
      ev.preventDefault();
      ev.stopPropagation();
      if (pop && btn.dataset.pinned) { delete btn.dataset.pinned; close(); return; }
      btn.dataset.pinned = '1';
      open();
    });
    return btn;
  }
  window.uiInfoIcon = uiInfoIcon;

  // uiAttachInfo(node, detail) — append an info icon to an existing node
  // (a label, a section title, a toggle row) and hand the node back, so a
  // render site adds the affordance in one expression instead of three.
  function uiAttachInfo(node, detail) {
    var icon = uiInfoIcon(detail);
    if (node && icon) node.appendChild(icon);
    return node;
  }
  window.uiAttachInfo = uiAttachInfo;


  function fetchJSON(url, opts) {
    // Live dashboard data — never serve a stale HTTP-cached copy. Embedded
    // webviews (e.g. the gohort-desktop WKWebView behind its proxy) will
    // otherwise cache a list GET on first fetch and keep returning the old
    // body, so a list that was empty when first opened stays empty even
    // after the underlying data changes (the "Add conversation picker is
    // empty in desktop but populated in a browser" bug). no-store forces a
    // fresh fetch every time; callers can still override via opts.cache.
    opts = Object.assign({cache: 'no-store'}, opts || {});
    return fetch(url, opts).then(function(r) {
      // The status rides on the error, so a caller can tell a thing that is
      // gone (404) from a failure worth trying again.
      if (!r.ok) return r.text().then(function(t){ var e = new Error(t || ('HTTP ' + r.status)); e.status = r.status; throw e; });
      var ct = r.headers.get('Content-Type') || '';
      return ct.indexOf('application/json') >= 0 ? r.json() : r.text();
    });
  }
  function relTime(iso) {
    if (!iso) return '';
    var t = new Date(iso).getTime();
    // Reject NaN, epoch, and Go's zero-value time.Time (year 0001,
    // serialized as "0001-01-01T00:00:00Z") which would otherwise
    // render as ~739763d ago. Any pre-epoch timestamp is treated as
    // "unknown" — we don't have legitimate pre-1970 records.
    if (!t || t <= 0) return '';
    var s = Math.round((Date.now() - t) / 1000);
    if (s < 60) return s + 's ago';
    if (s < 3600) return Math.round(s/60) + 'm ago';
    if (s < 86400) return Math.round(s/3600) + 'h ago';
    return Math.round(s/86400) + 'd ago';
  }
  // Shared minimal markdown renderer. Used by chat_panel for message
  // bubbles and pipeline_panel for transcript blocks. Top-level so
  // any component can call it without scope juggling.
  function mdToHTML(s) {
    // Quotes are escaped too. Link rules below put a URL straight into
    // href="...", so an unescaped " in model or user text could close the
    // attribute and add an event handler of its own.
    // Windows line ends are read as plain ones: "\r\n\r\n" never matched the
    // blank-line split, so a reply written with them was one paragraph.
    s = String(s).replace(/\r\n?/g, '\n').replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;').replace(/'/g, '&#39;');
    var fenceRe  = /```([\s\S]*?)```/g;
    var inlineRe = /`([^`\n]+)`/g;
    // Code is set aside before any other rule runs and put back at the end,
    // so nothing in it is read as markdown: a shell script's "# comment" is
    // not a heading (which dropped its #), "*.go" is not italic, "- x" is
    // not a list item, and a blank line does not split the block into
    // paragraphs. A held block stands as a paragraph of its own.
    var held = [];
    function hold(html) { held.push(html); return '\uE000' + (held.length - 1) + '\uE001'; }
    s = s.replace(/[\uE000\uE001]/g, '');
    // The rest of the opening fence's line is its language ("```text",
    // "```json"), not code: kept, it drew the word as the block's first line.
    // Only a single word is taken for one, so a fence written on one line
    // ("```npm install```") keeps its code.
    s = s.replace(fenceRe, function(_, body){
      var lang = (body.match(/^([A-Za-z0-9_+.#-]*)[ \t]*\n/) || [])[1] || '';
      body = body.replace(/^[A-Za-z0-9_+.#-]*[ \t]*\n/, '');
      var block = '<pre><code>' + body + '</code></pre>';
      // Code a person may be asked to run or trust carries Code Review;
      // output, logs and plain text do not, nor a one-word snippet.
      if (window.uiCodeReviewHTML && !/^(text|txt|plain|plaintext|output|log|logs|console|md|markdown)$/i.test(lang) &&
          (body.indexOf('\n') >= 0 || body.length >= 40)) {
        block = '<div class="ui-code-view">' + block + window.uiCodeReviewHTML(lang) + '</div>';
      }
      return '\n\n' + hold(block) + '\n\n';
    });
    s = s.replace(inlineRe, function(_, code){ return hold('<code>' + code + '</code>'); });
    // The rules inside a line: bold, emphasis and links. A function, because
    // a table cell is rendered with them on its own: run over the whole
    // reply, an asterisk in one cell paired with one in the next and the
    // emphasis ran across the cell edge.
    function inline(s) {
      s = s.replace(/\*\*([^*\n]+)\*\*/g, '<strong>$1</strong>');
      s = s.replace(/(^|[^*])\*([^*\n]+)\*/g, '$1<em>$2</em>');
      // _emphasis_ too, only at a word's edge: after a space, an opening
      // bracket or a quote, and before a space or punctuation. Underscores
      // sit inside names (max_tokens) and addresses (/a/_draft_/), which this
      // leaves alone; a reply's own notes are written as _(...)_.
      s = s.replace(/(^|[\s(\["'])_([^_\s](?:[^_\n]*[^_\s])?)_(?=$|[\s.,;:!?)\]"'])/g, '$1<em>$2</em>');
      // Markdown links — accept absolute http(s) URLs AND relative
      // paths starting with ?, #, or / so internal cross-links
      // (e.g. ?id=<id> for cross-links) render as anchors.
      // Absolute URLs open in a new tab; relative ones navigate the
      // same window so the page deep-link logic can pick them up.
      //
      // Each finished anchor is held, as code is, so no later pass can reach
      // into it. The autolink passes below used to find a second URL inside a
      // link's href and write a whole new anchor there, whose own href="
      // closed the first one's attribute: "[t](https://a https://x/onmouseover=
      // ...)" came out as an <a> with an event handler. A link whose address
      // has whitespace or an angle bracket in it is left as text, and "//"
      // (another site) is not a relative link.
      function linkOK(u) { return !/\s|&lt;|&gt;|[\uE000\uE001]/.test(u); }
      s = s.replace(/\[([^\]]+)\]\((https?:[^)]+)\)/g, function(m, text, url) {
        return linkOK(url) ? hold('<a href="' + url + '" target="_blank" rel="noopener">' + text + '</a>') : m;
      });
      s = s.replace(/\[([^\]]+)\]\(([?#/][^)]+)\)/g, function(m, text, url) {
        if (!linkOK(url) || /^\/[\/\\]/.test(url)) return m;
        return hold('<a href="' + url + '">' + text + '</a>');
      });
      // CommonMark angle-bracket autolinks — <https://url>. The escape
      // pass above turned the brackets into &lt; / &gt;, so match those.
      // This MUST run before the bare-URL pass: otherwise that pass's
      // [^\s<)] char class (which doesn't exclude &) swallows the
      // trailing &gt; into the href, producing a broken link ending in
      // a literal '>'. Non-greedy so the URL stops at its own &gt;
      // closer rather than a later one on the same line.
      s = s.replace(/&lt;(https?:\/\/[^\s<\uE000\uE001]+?)&gt;/g, function(_, url) {
        return hold('<a href="' + url + '" target="_blank" rel="noopener">' + url + '</a>');
      });
      // Auto-link bare http/https URLs that didn't go through the
      // [text](url) replacement above. The (^|[^"'>=]) prefix avoids
      // matching URLs already inside href="..." attributes or as the
      // text content of a freshly-built <a> tag (>url</a>). Trailing
      // punctuation like ".," common at end of sentences gets pulled
      // out of the match.
      s = s.replace(/(^|[^"'>=])(https?:\/\/[^\s<)\uE000\uE001]+?)([.,;:!?]?(?=\s|$|<|\)|[\uE000\uE001]))/g, function(_, pre, url, post) {
        return pre + hold('<a href="' + url + '" target="_blank" rel="noopener">' + url + '</a>') + post;
      });
      return s;
    }
    // GFM tables: a header row, a separator row of dashes (colons for
    // alignment, outer pipes optional), then the rows up to a blank line or a
    // line with no pipe. No blank line is needed before one, since models
    // rarely leave it. Run after code is held, so a pipe inside inline code
    // is not a cell edge; "\|" is a pipe in a cell. A ragged row is padded or
    // cut to the header's width. Two columns at least: a single "| x |" line
    // is as likely to be prose. The table is held whole, its cells rendered
    // by inline() one at a time.
    var tableSep = /^\s*\|?\s*:?-+:?\s*(\|\s*:?-+:?\s*)+\|?\s*$/;
    function tableRow(line) {
      var t = line.trim();
      if (t.charAt(0) === '|') t = t.substring(1);
      if (t.charAt(t.length - 1) === '|' && t.charAt(t.length - 2) !== '\\') t = t.substring(0, t.length - 1);
      var cells = [], cur = '';
      for (var i = 0; i < t.length; i++) {
        var ch = t.charAt(i);
        if (ch === '\\' && t.charAt(i + 1) === '|') { cur += '|'; i++; continue; }
        if (ch === '|') { cells.push(cur.trim()); cur = ''; continue; }
        cur += ch;
      }
      cells.push(cur.trim());
      return cells;
    }
    function tableCell(tag, text, align) {
      var style = align ? ' style="text-align:' + align + '"' : '';
      return '<' + tag + style + '>' + inline(text) + '</' + tag + '>';
    }
    var lines = s.split('\n'), kept = [];
    for (var li = 0; li < lines.length; li++) {
      var line = lines[li];
      if (line.indexOf('|') < 0 || li + 1 >= lines.length || !tableSep.test(lines[li + 1])) { kept.push(line); continue; }
      var head = tableRow(line);
      if (head.length < 2) { kept.push(line); continue; }
      var align = tableRow(lines[li + 1]).map(function(c) {
        var l = c.charAt(0) === ':', r = c.charAt(c.length - 1) === ':';
        return l && r ? 'center' : r ? 'right' : l ? 'left' : '';
      });
      var html = '<table><thead><tr>';
      for (var hi = 0; hi < head.length; hi++) html += tableCell('th', head[hi], align[hi]);
      html += '</tr></thead><tbody>';
      var ri = li + 2;
      for (; ri < lines.length && lines[ri].trim() !== '' && lines[ri].indexOf('|') >= 0; ri++) {
        var cells = tableRow(lines[ri]);
        html += '<tr>';
        for (var ci = 0; ci < head.length; ci++) html += tableCell('td', cells[ci] || '', align[ci]);
        html += '</tr>';
      }
      html += '</tbody></table>';
      kept.push('', hold(html), '');
      li = ri - 1;
    }
    s = kept.join('\n');
    // Blockquotes: a run of lines opening with ">" (written "&gt;" by the
    // escape pass) is one quote, each line rendered as any line is and kept
    // on a line of its own, and a ">" with nothing after it starts a new
    // paragraph in it. A quote inside a quote is shown as one. Code was set
    // aside before, so a ">" in a block of code is left as it is.
    var quoteLine = /^ {0,3}&gt;/;
    lines = s.split('\n'); kept = [];
    for (var qi = 0; qi < lines.length; qi++) {
      if (!quoteLine.test(lines[qi])) { kept.push(lines[qi]); continue; }
      var paras = [[]];
      for (; qi < lines.length && quoteLine.test(lines[qi]); qi++) {
        var body = lines[qi].replace(/^ {0,3}(?:&gt; ?)+/, '');
        if (!body.trim()) { if (paras[paras.length - 1].length) paras.push([]); continue; }
        paras[paras.length - 1].push(inline(body));
      }
      qi--;
      var quoted = paras.filter(function(p) { return p.length; })
        .map(function(p) { return '<p>' + p.join('<br>') + '</p>'; }).join('');
      kept.push('', '<blockquote>' + quoted + '</blockquote>', '');
    }
    s = kept.join('\n');
    s = inline(s);
    // Side-coded headings — h3 lines starting with FOR or AGAINST
    // get rendered with side classes so side-coded sections
    // surface as visually distinct color-coded blocks. Verdict h2
    // gets an amber accent class for legacy parity. Generic
    // headings fall through to plain h1/h2/h3.
    //
    // Each replacement appends an extra \n so when the source has
    // a heading immediately followed by text on the next line
    // (single newline, no blank — common LLM output), the
    // paragraph splitter below sees a double newline between the
    // heading and the loose text and wraps that text in a p tag.
    // Without this, raw text after a heading bypasses the p
    // wrapper and any rule keyed off h2-plus-p never matches.
    s = s.replace(/^### (FOR)\b([^\n]*)$/gm,
      '<h3 class="ui-pl-side-h ui-pl-side-for">$1$2</h3>\n');
    s = s.replace(/^### (AGAINST)\b([^\n]*)$/gm,
      '<h3 class="ui-pl-side-h ui-pl-side-against">$1$2</h3>\n');
    s = s.replace(/^### (.+)$/gm, '<h3>$1</h3>\n');
    s = s.replace(/^## (.+)$/gm, '<h2>$1</h2>\n');
    s = s.replace(/^# (.+)$/gm, '<h1>$1</h1>\n');
    s = s.replace(/(^|\n)((?:[-*] .+(?:\n|$))+)/g, function(_, p, block) {
      var items = block.trim().split(/\n/).map(function(line){
        return '<li>' + line.replace(/^[-*]\s+/, '') + '</li>';
      }).join('');
      return p + '<ul>' + items + '</ul>';
    });
    s = s.split(/\n\n+/).map(function(block) {
      var t = block.trim();
      if (!t) return '';
      if (/^<(h[1-3]|pre|ul|ol|p|blockquote)/i.test(t) || /^\uE000\d+\uE001$/.test(t)) return t;
      // Side-coded paragraphs — content starting with "For:" or
      // "Against:" (bolded by an earlier pass) gets a side class
      // so the whole paragraph renders green / red. Matches
      // legacy display where each round emitted colored
      // For:/Against: lines.
      var sideMatch = t.match(/^<strong>(For|Against):<\/strong>/i);
      if (sideMatch) {
        var cls = sideMatch[1].toLowerCase() === 'for'
          ? 'ui-pl-side-for-p' : 'ui-pl-side-against-p';
        return '<p class="' + cls + '">' + t.replace(/\n/g, '<br>') + '</p>';
      }
      return '<p>' + t.replace(/\n/g, '<br>') + '</p>';
    }).join('');
    // Until none is left: a held table or link can hold code or a link of its
    // own, which one pass left as a bare placeholder.
    for (var pass = 0; pass < 4 && /\uE000\d+\uE001/.test(s); pass++) {
      s = s.replace(/\uE000(\d+)\uE001/g, function(_, i){ return held[+i]; });
    }
    // App-registered post-processors get a final crack at the
    // rendered HTML. Used for domain-specific markdown extensions
    // (a heading pattern unique to one app, etc.) that shouldn't
    // leak into the shared runtime.
    var exts = window.UIMarkdownExtensions || [];
    for (var ei = 0; ei < exts.length; ei++) {
      try { s = exts[ei](s) || s; } catch (_) {}
    }
    return s;
  }
  // Expose the DOM-constructor + markdown-renderer helpers so app
  // JS payloads (loaded via Page.ExtraHeadHTML) can build block
  // renderers without duplicating these. Per-renderer context (cfg
  // flags, etc.) is threaded through the renderer's second arg, so
  // these globals stay panel-agnostic.
  window.uiEl = el;
  window.uiMdToHTML = mdToHTML;
  // uiRenderMarkdown(target, raw) — the one call that renders markdown
  // into an element. Stamps the .ui-md prose class so the output gets
  // the canonical type scale instead of browser UA defaults, then sets
  // the HTML (mdToHTML has already run the extension post-processors).
  // Use this (or add the ui-md class yourself) for ANY element you fill
  // with rendered markdown — it is what keeps headings / code / lists
  // consistent across every surface.
  // uiStripMetaTags removes framework-internal markers from anything rendered
  // for the user — the reserved <gohort-meta>...</gohort-meta> convention plus
  // leaked delivery markers ([ATTACH:...], <<<ATTACH:...>>>...<<<END>>>). Mirrors core
  // StripMetaTags (Go) so the saved copy and the rendered copy agree.
  // The half-block rules matter as much as the balanced one: a reply cut at
  // the output limit resumes in a new segment, so an opener and its closer can
  // arrive in different strings and each half alone used to render verbatim.
  // Mid-stream this also hides a block from its opener until its closer lands,
  // instead of flashing the internal note and then removing it.
  window.uiStripMetaTags = function(s) {
    if (!s || (!/gohort-meta/i.test(s) && s.indexOf('[ATTACH') < 0 && s.indexOf('<<<ATTACH') < 0)) return s;
    return s
      .replace(/<gohort-meta\b[^>]*>[\s\S]*?<\/\s*gohort-meta\s*>/gi, '')
      .replace(/(^|[^<])gohort-meta\b[^>]*>[\s\S]*?<\/\s*gohort-meta\s*>/gi, '$1')
      .replace(/<gohort-meta\b[^>]*>[\s\S]*$/i, '')
      .replace(/^[\s\S]*?<\/\s*gohort-meta\s*>/i, '')
      .replace(/\[ATTACH:\s*[^\]]*\]/g, '')
      .replace(/<<<ATTACH:[\s\S]*?(?:ATTACH_END>>>|<<<END>>>)/gi, '')
      .replace(/[ \t]+\n/g, '\n')
      .replace(/\n{3,}/g, '\n\n')
      .trim();
  };
  // uiStripEmDashes — deterministic house-style enforcement at the DISPLAY
  // boundary: replace em-dashes (U+2014) with a comma so the model's em-dash
  // tic never reaches the user, regardless of whether a system-prompt rule
  // suppressed it. Mirrors core/textutil StripEmDashes (server side handles
  // saved/exported copies; this handles the live-rendered view, streamed
  // included). Code is preserved: anything inside a fenced ``` block or inline
  // `code` span is left untouched. Fast no-op when no em-dash is present.
  window.uiStripEmDashes = function(s) {
    s = String(s == null ? '' : s);
    if (s.indexOf('—') === -1) return s;
    var codeRe = /```[\s\S]*?```|`[^`\n]*`/g, out = '', last = 0, m;
    // lineStart: a segment after a code span starts mid-line, so its leading
    // comma is the dash after the code ("`x` — y" is "`x`, y"), not one to drop.
    function tx(seg, lineStart) {
      if (seg.indexOf('—') === -1) return seg;
      seg = seg.replace(/[ \t]*—[ \t]*/g, ', ');
      var head = '';
      if (!lineStart && seg.charAt(0) === ',') { head = ','; seg = seg.slice(1); }
      seg = head + seg.replace(/^,[ \t]*/gm, '');  // line-leading dash artifact
      seg = seg.replace(/, \n/g, ',\n');          // trailing space before newline
      return seg.replace(/, ,/g, ',');
    }
    function atLineStart(i) { return i === 0 || s.charAt(i - 1) === '\n'; }
    while ((m = codeRe.exec(s)) !== null) {
      out += tx(s.slice(last, m.index), atLineStart(last)) + m[0];   // prose transformed, code verbatim
      last = m.index + m[0].length;
    }
    return out + tx(s.slice(last), atLineStart(last));
  };
  window.uiRenderMarkdown = function(target, raw) {
    if (!target) return;
    target.classList.add('ui-md');
    target.innerHTML = mdToHTML(window.uiStripEmDashes(window.uiStripMetaTags(String(raw == null ? '' : raw))));
  };
  // uiStreamReveal paints streamed text evenly. The caller keeps the text
  // itself, complete and current, exactly as before; the revealer decides
  // only how much of it is on screen, growing that a few characters per
  // display frame at the rate the text has been arriving. So a reply types
  // out evenly however its chunks land: a token at a time from a local
  // server, a sentence at a time from a hosted API, or a burst after a
  // network stall.
  //
  // Display only, on purpose. An earlier version held the EVENTS back
  // behind the text, and text went missing: a view reset threw away what
  // was held while the rejoin count already included it, and a hidden tab
  // (no display frames) held everything until the tab came back. Here
  // nothing waits and nothing can be dropped: whatever finishes, resets or
  // reloads a bubble shows its true text. The reveal runs about PACER_LAG
  // behind the stream, the reserve that rides out a pause upstream.
  //
  //   update(text) the text is now this (grown by a chunk)
  //   jump(text)   the text is now this, all of it on screen (the caller
  //                has painted it, or it replaced the old text outright)
  //   finish()     paint all of it now and stop
  //   stop()       stop, for a caller about to draw the finished text
  //
  // opts.instant(), when it returns true, shows each update whole: a
  // rejoin replaying what already streamed should not type it out again.
  var PACER_LAG = 0.35; // seconds of text kept in reserve; covers a model server's usual pauses
  var PACER_FLOOR = 0.7; // the slowest the reveal goes while the reserve drains, as a share of the arrival rate
  window.uiStreamReveal = function(paint, opts) {
    opts = opts || {};
    var text = '', shown = 0, rate = 0, carry = 0;
    var lastUpdate = 0, lastTick = 0, cancel = null;
    function now() {
      return (window.performance && performance.now) ? performance.now() : Date.now();
    }
    function schedule() {
      if (cancel || shown >= text.length) return;
      // A hidden tab gets no display frames; a timer still runs there, so
      // the text keeps up (and is current when the tab comes back).
      if (typeof requestAnimationFrame === 'function' && !(typeof document !== 'undefined' && document.hidden)) {
        var id = requestAnimationFrame(tick);
        cancel = function() { cancelAnimationFrame(id); };
      } else {
        var t = setTimeout(tick, 16);
        cancel = function() { clearTimeout(t); };
      }
    }
    function halt() {
      if (cancel) { cancel(); cancel = null; }
      lastTick = 0;
    }
    function tick() {
      cancel = null;
      var t = now(), dt = lastTick ? t - lastTick : 16;
      lastTick = t;
      var backlog = text.length - shown;
      if (backlog <= 0) { lastTick = 0; return; }
      var n;
      if (dt > 250) {
        n = backlog; // frames stopped for a while: catch up at once
      } else if (!rate) {
        n = backlog / 8; // no rate yet: ease the first text in
      } else {
        // A jitter buffer: keep about PACER_LAG of text in reserve, revealing
        // faster when more than that waits and slower when less does. A model
        // server pauses now and then (vLLM stalls ~200ms while it reads in
        // another request's prompt), and revealing right at the stream's edge
        // ran dry and stopped with it; with a reserve the typing slows for a
        // moment instead. A burst speeds it up the same way.
        //
        // The slowest it goes is PACER_FLOOR of the arrival rate. The end of a
        // reply looks exactly like a pause (the text stops arriving, and the
        // closing event comes only after the reply's checks run), so the
        // reserve drains the same way there: at 0.2 the last line visibly
        // crawled. 0.7 still stretches the reserve over a stall of about half
        // a second, the vLLM pause it is for, and the end eases off by a
        // third instead of slowing to a fifth.
        var reserve = rate * PACER_LAG;
        var pace = Math.max(PACER_FLOOR, Math.min(backlog / reserve, 4));
        n = rate * dt / 1000 * pace + carry;
        // Far behind (a replay outside its window): catch up in a few frames.
        if (backlog > reserve * 4) n += (backlog - reserve * 4) / 8;
      }
      var step = Math.max(1, Math.floor(n));
      carry = n - Math.floor(n);
      shown = Math.min(text.length, shown + step);
      // Never between the two halves of a surrogate pair (an emoji).
      var c = text.charCodeAt(shown - 1);
      if (shown < text.length && c >= 0xD800 && c <= 0xDBFF) shown++;
      paint(text.slice(0, shown));
      if (shown < text.length) schedule();
      else lastTick = 0;
    }
    return {
      update: function(next) {
        next = String(next || '');
        // Text that changed rather than grew is shown as it now is.
        if (next.lastIndexOf(text.slice(0, shown), 0) !== 0) {
          halt();
          text = next;
          shown = next.length;
          paint(text);
          return;
        }
        var t = now(), grew = next.length - text.length;
        // The arrival rate, from the gap since the last update. A long gap
        // is the model thinking or calling a tool, not its writing speed.
        if (grew > 0 && lastUpdate && t - lastUpdate < 1000) {
          var inst = grew * 1000 / Math.max(t - lastUpdate, 8);
          rate = rate ? rate * 0.8 + inst * 0.2 : inst;
        }
        if (grew > 0) lastUpdate = t;
        text = next;
        if (opts.instant && opts.instant()) {
          halt();
          shown = text.length;
          paint(text);
          return;
        }
        schedule();
      },
      jump: function(next) {
        halt();
        text = String(next || '');
        shown = text.length;
      },
      finish: function() {
        halt();
        if (shown < text.length) { shown = text.length; paint(text); }
      },
      stop: halt,
    };
  };

  // uiReplayWindow tells a revealer when a stream is replaying. arm() at a
  // (re)join; the window opens at the first thing that arrives after it,
  // because a replay comes in one rush the moment the stream starts, however
  // long connecting took. active() is the revealer's opts.instant. Nothing
  // depends on it being exact: too short, a replay's tail types out quickly;
  // too long, a moment of live text shows unsmoothed.
  window.uiReplayWindow = function(ms) {
    var armed = false, until = 0;
    function t() { return (window.performance && performance.now) ? performance.now() : Date.now(); }
    return {
      arm: function() { armed = true; until = 0; },
      // seen marks an arrival; call it for each event the stream delivers.
      seen: function() { if (armed) { armed = false; until = t() + ms; } },
      active: function() { return t() < until; },
    };
  };

  // uiStreamMarkdown returns a painter for markdown still arriving in
  // target. Only the block still being written renders again on each paint:
  // the finished blocks before it (up to the last blank line outside a code
  // fence) render once, as they finish, and stay. Re-rendering a whole long
  // reply every frame is what used to force a slow repaint interval. An open
  // code fence is closed for the render, so its code shows as code rather
  // than as markdown until its real closing fence arrives.
  window.uiStreamMarkdown = function(target) {
    var settledSrc = null, tail = [];
    function nodes(text) {
      if (!text) return [];
      var tmp = document.createElement('div');
      window.uiRenderMarkdown(tmp, text);
      return Array.prototype.slice.call(tmp.childNodes);
    }
    return function(src) {
      src = String(src || '');
      var cut = uiStreamSettledCut(src);
      var settled = src.slice(0, cut);
      // Text that changed rather than grew starts over.
      if (settledSrc == null || settled.lastIndexOf(settledSrc, 0) !== 0) {
        target.innerHTML = '';
        target.classList.add('ui-md');
        settledSrc = '';
        tail = [];
      }
      tail.forEach(function(n) { if (n.parentNode) n.parentNode.removeChild(n); });
      if (settled.length > settledSrc.length) {
        nodes(settled.slice(settledSrc.length)).forEach(function(n) { target.appendChild(n); });
        settledSrc = settled;
      }
      var rest = src.slice(cut);
      if ((rest.match(/```/g) || []).length % 2) rest += '\n```';
      tail = nodes(rest);
      tail.forEach(function(n) { target.appendChild(n); });
    };
  };

  // uiStreamSettledCut is where the finished blocks of in-progress markdown
  // end: just past the last blank line outside a code fence, unless what
  // follows it is a list item or an indented line, which may still belong
  // to the block above (a loose list, an item's second paragraph). Text
  // before the cut renders the same alone as in the whole document.
  function uiStreamSettledCut(src) {
    var cut = 0, inFence = false, at = 0;
    var lines = src.split('\n');
    for (var i = 0; i < lines.length - 1; i++) {
      var line = lines[i];
      at += line.length + 1;
      if (/^\s*```/.test(line)) { inFence = !inFence; continue; }
      if (inFence || line.trim() !== '') continue;
      var next = lines[i + 1];
      if (next.trim() === '' || /^(\s|[-*+]\s|\d+[.)]\s)/.test(next)) continue;
      cut = at;
    }
    return cut;
  }

  // Markdown extension registry — apps add post-processors that
  // run after base mdToHTML passes complete.
  if (!window.UIMarkdownExtensions) window.UIMarkdownExtensions = [];
  window.uiRegisterMarkdownExtension = function(fn) {
    if (typeof fn === 'function') window.UIMarkdownExtensions.push(fn);
  };
  // Block renderer registry — apps register types via JS shipped
  // through Page.ExtraHeadHTML. Hoisted to module scope (not buried
  // inside pipeline_panel's render function) so it exists at
  // DOMContentLoaded time, BEFORE the panel mounts. Without this,
  // an app's deferred DOMContentLoaded handler would find
  // uiRegisterBlockRenderer undefined and fail to register
  // anything.
  if (!window.UIBlockRenderers) window.UIBlockRenderers = {};
  window.uiRegisterBlockRenderer = function(name, fn) {
    if (typeof fn === 'function') window.UIBlockRenderers[name] = fn;
  };
  // Step-summary registry: an app says in words what one of its tools did,
  // for the step lines an agent panel shows (AgentLoopPanel.ShowSteps).
  // fn(args, output) returns the line ("Read main.go (120 lines)"); args is
  // the call's arguments as an object, output its result text, or null while
  // it runs. A tool with none, or a summary that returns nothing, shows its
  // name and arguments.
  if (!window.UIStepSummaries) window.UIStepSummaries = {};
  window.uiRegisterStepSummary = function(name, fn) {
    if (typeof fn === 'function') window.UIStepSummaries[name] = fn;
  };
  // Step groups: an app's routine tools (reading, listing, searching) share
  // one line where steps are shown, consecutive steps of them together, that
  // opens to the steps; the rest keep a line each. words(steps) says what the
  // group did ("Read 5 files, searched twice"); steps are [{name, args,
  // output}], output null while it runs. uiRegisterTurnSummary(fn) says the
  // same for a finished turn's steps, folded behind one line.
  if (!window.UIStepGroupOf) window.UIStepGroupOf = {};
  if (!window.UIStepGroupWords) window.UIStepGroupWords = {};
  window.uiRegisterStepGroup = function(key, names, words) {
    (names || []).forEach(function(n) { window.UIStepGroupOf[n] = key; });
    if (typeof words === 'function') window.UIStepGroupWords[key] = words;
  };
  window.uiRegisterTurnSummary = function(fn) {
    if (typeof fn === 'function') window.UITurnSummary = fn;
  };
  // uiRegisterSendInterceptor lets an app take a message before an agent
  // panel sends it (a "# remember this" line, say). fn(ctx) returns true to
  // take it; the panel then clears the box and sends nothing. ctx = {text,
  // attachments (how many are waiting), sessionId, input (the message box,
  // to put the text back if the app's own request fails), toast(msg)}.
  if (!window.UISendInterceptors) window.UISendInterceptors = [];
  window.uiRegisterSendInterceptor = function(fn) {
    if (typeof fn === 'function') window.UISendInterceptors.push(fn);
  };
  // Client-action registry — toolbar buttons with Method="client"
  // call into one of these handlers by name. Lets apps wire
  // browser-side actions (window.print, copy-to-clipboard with
  // custom shape, etc.) without needing a server round-trip.
  if (!window.UIClientActions) window.UIClientActions = {};
  // uiLeavesTheApp reports whether a destination is off this deployment.
  //
  // The test for whether a link should open a new tab. Leaving is the case
  // where a tab earns its keep, because the app stays where it was; going
  // somewhere else INSIDE the app is ordinary navigation, and making a tab for
  // it strands the back button and leaves the previous page open behind.
  //
  // An unparseable href is treated as internal: the fallback is a same-tab
  // navigation, which is recoverable, rather than a tab that cannot be.
  window.uiLeavesTheApp = function(href) {
    try {
      return new URL(href, location.href).origin !== location.origin;
    } catch (_) {
      return false;
    }
  };

  // uiGoTo navigates to dest, or REFRESHES when dest is the page already open.
  //
  // A form that saves and redirects back to itself is the common shape for an
  // editor with several independent parts — a page of several forms posts one
  // and comes back for the next. Done with location.href that is a NAVIGATION,
  // so every save pushes another history entry for the same URL, and the back
  // arrow then walks them one at a time: you press ‹ and stay exactly where you
  // were, once per edit you made.
  //
  // The arrow cannot fix this from its end. It jumps past this page's own
  // sub-navigation by counting in-page steps it recorded itself, and a
  // server-side redirect creates a fresh document that recorded nothing, so the
  // count reads zero however many saves are stacked behind it.
  //
  // Compared without the hash, which addresses a section of this page rather
  // than another page.
  //
  // Only the checked URL is ever followed. A javascript: URL checks to "#",
  // which is this page, so the same-page branch used to replace() with the
  // raw URL it had just refused and run it: an app button's redirect_url
  // ran script for whoever pressed it.
  window.uiGoTo = function(dest) {
    var safe = safeURL(dest);
    try {
      var probe = document.createElement('a');
      probe.href = safe;
      if (probe.pathname + probe.search === location.pathname + location.search) {
        location.replace(safe);
        return;
      }
    } catch (_) {}
    location.href = safe;
  };

  window.uiRegisterClientAction = function(name, fn) {
    if (typeof fn === 'function') window.UIClientActions[name] = fn;
  };
  // uiResolveBlock — settle an actionable persisted card durably (see
  // AgentLoopPanel.BlockResolveURL). Stubbed here for the same reason the
  // registries are: a renderer may call it on a surface that has no agent
  // panel to override it, and a card whose answer went through must not
  // blow up on the way to recording that it did. The panel replaces this
  // with the real implementation when it mounts.
  window.uiResolveBlock = function() {};

  // uiConfirm / uiAlert / uiPrompt — always-async dialog wrappers. Use
  // these instead of native confirm() / alert() / prompt() anywhere in
  // the runtime or apps; callers await the result (uiPrompt resolves to
  // the entered string or null on cancel; uiConfirm to a bool).
  //
  // Native dialogs are inconsistent across hosts and broken in some:
  // Wails' WKWebView on macOS leaves runJavaScriptConfirmPanel /
  // AlertPanel / TextInputPanel unimplemented, so confirm() returns
  // false, alert() does nothing, prompt() returns null. Resolution
  // order:
  //   1. a host-injected impl (window.__uiConfirmImpl / __uiAlertImpl /
  //      __uiPromptImpl) — e.g. gohort-desktop's native-styled modal;
  //   2. otherwise uiDefaultModal — a themed in-page dialog that matches
  //      the rest of the UI.
  // We NO LONGER fall through to native confirm/alert/prompt, so every
  // host gets a real, consistent dialog instead of the browser's
  // default chrome.
  function uiDefaultModal(opts) {
    opts = opts || {};
    return new Promise(function(resolve) {
      var dlg = document.createElement('dialog');
      dlg.className = 'ui-modal-dialog';
      var msg = document.createElement('div');
      msg.className = 'ui-modal-msg';
      msg.textContent = opts.msg || '';
      dlg.appendChild(msg);
      var input = null;
      if (opts.kind === 'prompt') {
        // Multiline when the caller asks for it. A one-line box tells the
        // person what length of answer is wanted, so asking for a sentence
        // or two in an <input> gets a few words back.
        if (opts.multiline) {
          input = document.createElement('textarea');
          input.rows = opts.rows || 4;
        } else {
          input = document.createElement('input');
          input.type = 'text';
        }
        input.className = 'ui-modal-input';
        if (opts.placeholder) input.placeholder = opts.placeholder;
        input.value = (opts.def != null ? opts.def : '');
        dlg.appendChild(input);
      }
      var actions = document.createElement('div');
      actions.className = 'ui-modal-actions';
      function done(v) { try { dlg.close(); } catch (_) {} dlg.remove(); resolve(v); }
      function mkBtn(label, primary, val) {
        var b = document.createElement('button');
        b.type = 'button';
        b.className = 'ui-row-btn' + (primary ? ' primary' : '');
        b.textContent = label;
        b.addEventListener('click', function() {
          done(opts.kind === 'prompt' && primary ? (input ? input.value : null) : val);
        });
        return b;
      }
      if (opts.kind === 'confirm') {
        actions.appendChild(mkBtn('Cancel', false, false));
        actions.appendChild(mkBtn(opts.ok || 'OK', true, true));
      } else if (opts.kind === 'prompt') {
        actions.appendChild(mkBtn('Cancel', false, null));
        actions.appendChild(mkBtn(opts.ok || 'OK', true, null));
      } else {
        actions.appendChild(mkBtn(opts.ok || 'OK', true, undefined));
      }
      dlg.appendChild(actions);
      // Escape closes with the cancel value; Enter confirms / submits.
      dlg.addEventListener('cancel', function(e) {
        e.preventDefault();
        done(opts.kind === 'confirm' ? false : (opts.kind === 'prompt' ? null : undefined));
      });
      dlg.addEventListener('keydown', function(e) {
        // Enter submits, except inside a multiline box where it is how you
        // write a second line. There, Ctrl/Cmd+Enter submits.
        if (e.key !== 'Enter' || opts.kind === 'alert') return;
        if (opts.multiline && !(e.ctrlKey || e.metaKey)) return;
        e.preventDefault();
        done(opts.kind === 'confirm' ? true : (input ? input.value : null));
      });
      document.body.appendChild(dlg);
      if (typeof dlg.showModal === 'function') dlg.showModal(); else dlg.setAttribute('open', '');
      if (input) { input.focus(); try { input.select(); } catch (_) {} }
      else { var bs = actions.querySelectorAll('button'); if (bs.length) bs[bs.length - 1].focus(); }
    });
  }
  window.uiToast = function(msg) { showToast(msg); };
  window.uiConfirm = function(msg) {
    if (typeof window.__uiConfirmImpl === 'function') return Promise.resolve(window.__uiConfirmImpl(msg));
    return uiDefaultModal({kind: 'confirm', msg: msg});
  };
  window.uiAlert = function(msg) {
    if (typeof window.__uiAlertImpl === 'function') return Promise.resolve(window.__uiAlertImpl(msg));
    return uiDefaultModal({kind: 'alert', msg: msg});
  };
  // uiPrompt(msg, def, opts) — opts.multiline gives a textarea (opts.rows,
  // opts.placeholder), for an ask whose honest answer is a sentence rather
  // than a word. A host-injected impl takes precedence and may not offer
  // multiline, so a caller must treat the box size as a courtesy, not a
  // guarantee.
  window.uiPrompt = function(msg, def, opts) {
    opts = opts || {};
    if (typeof window.__uiPromptImpl === 'function') return Promise.resolve(window.__uiPromptImpl(msg, def));
    return uiDefaultModal({kind: 'prompt', msg: msg, def: def,
      multiline: opts.multiline, rows: opts.rows, placeholder: opts.placeholder, ok: opts.ok});
  };
  // uiChoose(msg, options) — one of several, as a list of buttons in the
  // shared modal, for the place a page used to window.prompt() a list and
  // ask the person to type a name back from it. options: strings, or
  // {label, value, detail}. Resolves the chosen value, or null when the
  // dialog is dismissed by Cancel, Escape or the backdrop.
  window.uiChoose = function(msg, options) {
    return new Promise(function(resolve) {
      var done = false;
      var m = window.uiOpenModal({
        title: msg,
        width: '480px',
        actions: [{label: 'Cancel'}],
        mount: function(body, api) {
          var list = document.createElement('div');
          list.className = 'ui-choose';
          (options || []).forEach(function(o) {
            var opt = (o && typeof o === 'object') ? o : {label: String(o), value: o};
            var b = document.createElement('button');
            b.type = 'button';
            b.className = 'ui-choose-opt';
            var lab = document.createElement('span');
            lab.className = 'ui-choose-label';
            lab.textContent = opt.label == null ? String(opt.value) : String(opt.label);
            b.appendChild(lab);
            if (opt.detail) {
              var d = document.createElement('span');
              d.className = 'ui-choose-detail';
              d.textContent = String(opt.detail);
              b.appendChild(d);
            }
            b.addEventListener('click', function() { done = true; resolve(opt.value); api.close(); });
            list.appendChild(b);
          });
          body.appendChild(list);
          var first = list.querySelector('button');
          if (first) first.focus();
        },
      });
      // The modal has no close hook; its overlay leaving the document is the
      // dismissal, whichever way it happened.
      var obs = new MutationObserver(function() {
        if (document.body.contains(m.overlay)) return;
        obs.disconnect();
        if (!done) resolve(null);
      });
      obs.observe(document.body, {childList: true});
    });
  };
  // Data-source invalidation. Apps and components fire this when a
  // write completes so any list/table fetched from the same source
  // can refetch. Pattern:
  //   window.uiInvalidate('api/queue')          // exact URL match
  //   window.uiInvalidate(['api/queue', ...])    // multiple sources
  // Listeners (Tables, etc.) compare their cfg.source to detail and
  // call their own reload() on match. Avoids polling and avoids
  // wiring every action handler to a specific list refresh.
  window.uiInvalidate = function(source) {
    var sources = Array.isArray(source) ? source : [source];
    try {
      window.dispatchEvent(new CustomEvent('ui-data-changed',
        {detail: {sources: sources}}));
    } catch (_) {}
  };
  // uiSourceHit — does one of the announced sources name the data a view reads
  // from `mine`? The same URL, or the same endpoint with another query. A write
  // names the record it changed (api/x?name=a) while a list reads the whole set
  // (api/x, or api/x?slug={slug}), and an exact comparison left that list
  // showing the old rows until the page was reloaded. Comparing the part before
  // '?' costs at worst one extra fetch.
  window.uiSourceHit = function(sources, mine) {
    if (!sources || !mine) return false;
    mine = String(mine);
    var base = mine.split('?')[0];
    for (var i = 0; i < sources.length; i++) {
      var s = String(sources[i]);
      if (s === mine || s.split('?')[0] === base) return true;
    }
    return false;
  };
  // uiInvalidateSaved — fire invalidation after a FORM save: the form's declared
  // invalidate sources PLUS the endpoint it just wrote to (post_url, else source).
  // This makes a list reading the SAME endpoint refresh automatically — so "add a
  // record → it appears in the table" works even when the author didn't set an
  // explicit invalidate. The common form→list pattern stays live with no wiring.
  window.uiInvalidateSaved = function(cfg) {
    var inv = (cfg && Array.isArray(cfg.invalidate)) ? cfg.invalidate.slice() : [];
    var target = cfg && (cfg.post_url || cfg.source);
    if (target && inv.indexOf(target) < 0) inv.push(target);
    if (inv.length) window.uiInvalidate(inv);
  };
  // Message decorator registry — fires after a message is finalized
  // (markdown pass complete). Apps register a function that gets
  // {role, id, wrap, body, rawText} and can append affordances to
  // the wrap (e.g. "Save to TechWriter" / "Save to Workspace"
  // buttons under each assistant reply). One registry is shared
  // across panels so a single registration covers chat / agent
  // loop / pipeline reply rendering uniformly.
  if (!window.UIMessageDecorators) window.UIMessageDecorators = [];
  window.uiRegisterMessageDecorator = function(fn) {
    if (typeof fn === 'function') window.UIMessageDecorators.push(fn);
  };

  // window.uiOpenModal — THE shared modal primitive. A plain fixed-overlay
  // div, NOT native <dialog>: <dialog>+showModal renders blank on some iOS /
  // older-Android WebViews, so every gohort modal routes through this. It
  // owns the overlay, centered card, scrollable body, Escape-to-close, and
  // teardown. No backdrop-click-to-close — a text-selection drag that ends on
  // the backdrop would dismiss the modal mid-copy; dismiss via Escape or a
  // footer button.
  //
  // Options:
  //   title      string  — header text (omit to skip the header)
  //   subtitle   string  — secondary description under the header
  //   width      string  — CSS max-width (default "640px")
  //   closeLabel string  — label for the default Close button
  //   actions    array   — footer buttons [{label, primary?, onClick?(api, btn)}].
  //              Omit for a single Close button; pass [] for NO footer (the
  //              mount callback can build its own footer against api.close).
  //              A button with no onClick just closes.
  //   mount      fn(bodyEl, api) — called after the modal is shown; fill bodyEl.
  //
  // Returns { overlay, dialog, body, close, primaryButton }. `dialog` is the
  // card element; `close` tears the whole overlay down.
  // Modal STACKING. Every overlay used to be created at a flat
  // z-index:1000 — this one, and the ones apps build themselves — so a
  // dialog opened from inside a dialog landed on the same layer as the
  // one it came from, separated only by DOM order, with the first still
  // visible underneath and Escape closing both at once.
  //
  // uiNextModalZ hands out an increasing layer and uiReleaseModalZ
  // gives it back. Exported because an app with its own dialog has to
  // share ONE counter with this file: two counters is the same bug with
  // more code. Mark the overlay with data-ui-modal so Escape can tell
  // what is above it.
  var modalDepth = 0;
  window.uiNextModalZ = function() {
    modalDepth++;
    return 1000 + modalDepth * 10;
  };
  window.uiReleaseModalZ = function() {
    if (modalDepth > 0) modalDepth--;
  };

  // window.uiAnchorMenu — a dropdown that has to escape the pane it opens from.
  //
  // A menu positioned absolutely inside a sidebar is at the mercy of every
  // ancestor between it and the page: the rail is overflow:hidden, on a phone it
  // is a transformed full-screen drawer, and a list_position:"modal" panel puts
  // the whole rail inside a dialog body that scrolls. Any one of those clips or
  // traps it, and the symptom is a button that does nothing — the menu opened,
  // it just has nowhere to be.
  //
  // Fixed positioning from the toggle's own rect takes every ancestor out of the
  // question. Same answer the toolbar group menus already use; this is that,
  // shared, so the next menu does not rediscover it.
  //
  // z-index sits above the modal stack (1000 + depth*10) and below toasts
  // (9000), because a menu opened from inside a dialog must be over it, and
  // nothing a menu does should bury a message about what just happened.
  //
  // opts.align "right" hangs the menu off the toggle's right edge; anything
  // else hangs it off the left. Either way it is pulled back on screen rather
  // than allowed off the edge on a narrow one.
  //
  // It drops below the toggle and scrolls inside itself when it is taller than
  // the room there. It opens upward only when it does not fit below and there
  // is more room above, which on a phone is a toggle near the bottom.
  // uiEdgeFade(strip) marks a row that scrolls sideways with the side it
  // has more on (ui-strip-more-left / -right, a fade in runtime.css), so a
  // cut-off button or tab reads as "swipe" rather than as the end of the
  // row. Kept current as the row scrolls, resizes, and as its items come
  // and go. Any row that can scroll sideways: a tab bar, a section rail, a
  // toolbar strip.
  window.uiEdgeFade = function(strip) {
    if (!strip) return;
    // Touches the class only when it changes: the observer below watches
    // class attributes, and re-setting one it already has would wake it
    // again, round and round.
    function mark(cls, on) {
      if (strip.classList.contains(cls) !== on) strip.classList.toggle(cls, on);
    }
    function update() {
      var room = strip.scrollWidth - strip.clientWidth;
      var more = room > 2;
      mark('ui-strip-more-left', more && strip.scrollLeft > 2);
      mark('ui-strip-more-right', more && strip.scrollLeft < room - 2);
    }
    strip.addEventListener('scroll', update, {passive: true});
    window.addEventListener('resize', update);
    if (window.ResizeObserver) new ResizeObserver(update).observe(strip);
    if (window.MutationObserver) {
      new MutationObserver(update).observe(strip, {childList: true, subtree: true, attributes: true, attributeFilter: ['style', 'class']});
    }
    setTimeout(update, 0);
  };

  // uiRevealInRow(row, item) scrolls a sideways-scrolling row (a phone's tab
  // strip) so item sits in view, centred where the row allows. Only the row
  // moves, never the page. Deferred a frame, so it works on a row that was
  // only just put on the page.
  window.uiRevealInRow = function(row, item) {
    if (!row || !item) return;
    setTimeout(function() {
      if (row.scrollWidth <= row.clientWidth + 2) return;
      var r = row.getBoundingClientRect(), i = item.getBoundingClientRect();
      row.scrollLeft += (i.left - r.left) - (r.width - i.width) / 2;
    }, 0);
  };

  // uiFoldText(text, opts) is text that is never cut where it cannot be read.
  // Short text (up to opts.fold characters, 240 by default) is one plain span,
  // as it would have been. Longer text shows its first opts.lines lines (3),
  // with "more" to open the whole of it in place and "less" to fold it again;
  // "more" shows only while the fold actually hides some of it. opts.fold 0
  // folds any text by its lines alone (an agent's description above its form:
  // two lines, whatever their length). The whole text is on the page and
  // nothing is fetched to open it; the cut fades (ui-cut-fade-y). "more" is
  // quiet on purpose: small and muted, a way into the rest, not something to
  // act on. opts.class and opts.style go on the outer element; opts.pre keeps
  // the text's own line breaks. The one fold helper: there was a second
  // (uiClampMore) doing the same job, folded into this one.
  window.uiFoldText = function(text, opts) {
    opts = opts || {};
    text = String(text == null ? '' : text);
    var fold = opts.fold == null ? 240 : opts.fold, lines = opts.lines || 3;
    var style = opts.style || '';
    var wrap = opts.pre ? 'white-space:pre-wrap;' : '';
    var at = {style: style};
    if (opts['class']) at['class'] = opts['class'];
    if (text.length <= fold) {
      if (wrap) at.style = style + (style ? ';' : '') + wrap;
      return el('span', at, [text]);
    }
    // Cut by a max-height of its lines, the end fading where it is cut
    // (ui-cut-fade-y in runtime.css): no browser ellipsis character.
    var clamp = 'max-height:calc(' + lines + ' * 1lh);overflow:hidden;animation:ui-cut-fade-y linear both;animation-timeline:scroll(self block);';
    var body = el('span', {class: 'ui-fold-text', style: 'display:block;' + wrap + clamp}, [text]);
    var open = false;
    var toggle = el('button', {type: 'button', class: 'ui-fold-more', 'aria-expanded': 'false',
      style: 'background:none;border:none;padding:0;margin-top:0.15rem;cursor:pointer;font:inherit;font-size:var(--fs-2xs, 0.72rem);font-style:normal;color:var(--text-mute, #999);opacity:0.85',
      onclick: function(ev) {
        if (ev) ev.stopPropagation();
        open = !open;
        body.style.cssText = 'display:block;' + wrap + (open ? 'overflow-wrap:anywhere' : clamp);
        // The label's own text node is edited, not replaced: WebKit drops a
        // click whose target text was swapped out under it.
        toggle.firstChild.nodeValue = open ? 'less' : 'more';
        toggle.setAttribute('aria-expanded', open ? 'true' : 'false');
      }}, ['more']);
    // "more" only when the clamp cuts something. Past opts.fold is a guess
    // made by length: text that fits its lines at the width it has, a wide
    // card's, had a "more" that opened nothing. Checked once it is laid out
    // and again whenever its size changes (a narrower window, a panel shown
    // after it was built); before that it shows, so nothing is ever hidden.
    function fits() {
      if (open || !body.isConnected || !body.clientHeight) return;
      toggle.style.display = body.scrollHeight > body.clientHeight + 1 ? '' : 'none';
    }
    if (typeof window.ResizeObserver === 'function') {
      try { new window.ResizeObserver(fits).observe(body); } catch (_) {}
    }
    setTimeout(fits, 0);
    at.style = style + (style ? ';' : '') + 'display:block';
    return el('div', at, [body, toggle]);
  };

  // uiExpandingLine(ta, opts) makes a textarea in a list of entries read as one
  // line, and open to its whole text while it is edited or from the arrow it
  // hands back. The arrow shows only when there is more to see than the line.
  // For a list whose entries are short enough to scan but some run long: a
  // one-line box hides the end of those, and a box as tall as every entry
  // makes the list hard to scan.
  //
  // opts.oneLine: each entry is one stored line (a list kept one per line), so
  // the box never takes a newline: Enter is refused and a pasted break becomes
  // a space, or the save would split one entry into two.
  // opts.buttonClass: the arrow's class, to match the row's other buttons
  // (default ui-icon-btn).
  // opts.onInput(value): called on each edit, after a pasted break is folded.
  // opts.openRows: the least it opens to, so a form's multi-line field still
  // reads as room to write in while it is being edited (default 1).
  //
  // Returns the arrow, for the caller to place. The height follows the text,
  // with no scrollbar or resize handle, and is refitted when the box's width
  // changes, which includes a box built while hidden being shown, and when
  // its value is set from code (a suggestion, a preset) rather than typed.
  window.uiExpandingLine = function(ta, opts) {
    opts = opts || {};
    var openRows = Math.max(1, opts.openRows || 1);
    ta.rows = 1;
    ta.classList.add('ui-xline');
    var more = document.createElement('button');
    more.type = 'button';
    more.className = opts.buttonClass || 'ui-icon-btn';
    var pinned = false; // opened from the arrow, so leaving the box keeps it open
    function isOpen() { return ta.classList.contains('is-open'); }
    // One line, measured off the box: the page sizes every box border-box, so
    // a height in em alone would clip the text inside a padded field.
    function oneLine() {
      if (!window.getComputedStyle) return '';
      var cs = window.getComputedStyle(ta);
      var px = function(v) { return parseFloat(v) || 0; };
      var line = px(cs.lineHeight) || px(cs.fontSize) * 1.4;
      if (!line) return '';
      var box = px(cs.paddingTop) + px(cs.paddingBottom);
      if (cs.boxSizing === 'border-box') box += px(cs.borderTopWidth) + px(cs.borderBottomWidth);
      return Math.ceil(line + box) + 'px';
    }
    function sync(open) {
      if (isOpen() !== open) ta.classList.toggle('is-open', open);
      ta.wrap = open ? 'soft' : 'off';
      ta.rows = open ? openRows : 1;
      if (open) {
        ta.style.height = 'auto';
        // 0 while the box is off screen; the width watch below refits it
        // once it is shown.
        if (ta.scrollHeight > 0) ta.style.height = ta.scrollHeight + 'px';
      } else {
        ta.style.height = oneLine(); // '' falls back to the stylesheet's line
        ta.scrollLeft = 0; ta.scrollTop = 0; // which starts at the start
      }
      var clipped = ta.scrollWidth > ta.clientWidth + 1 || ta.scrollHeight > ta.clientHeight + 1;
      var show = open || clipped;
      more.hidden = !show;
      // Style too: a button class that sets display (ui-icon-btn is
      // inline-flex) outranks the hidden attribute.
      more.style.display = show ? '' : 'none';
      more.textContent = open ? '⌃' : '⌄';
      more.title = open ? 'Show on one line' : 'Show all of it';
      more.setAttribute('aria-expanded', open ? 'true' : 'false');
    }
    if (opts.oneLine) {
      ta.addEventListener('keydown', function(e) { if (e.key === 'Enter') e.preventDefault(); });
    }
    ta.addEventListener('input', function() {
      if (opts.oneLine && ta.value.indexOf('\n') >= 0) {
        var at = ta.selectionStart;
        ta.value = ta.value.replace(/\s*\n\s*/g, ' ');
        try { ta.selectionStart = ta.selectionEnd = Math.min(at, ta.value.length); } catch (_) {}
      }
      if (opts.onInput) opts.onInput(ta.value);
      sync(isOpen());
    });
    ta.addEventListener('focus', function() { sync(true); });
    ta.addEventListener('blur', function() { if (!pinned) sync(false); });
    // Held on press so the box keeps focus: otherwise its blur closes it
    // first and the click opens it straight back.
    more.addEventListener('mousedown', function(e) { e.preventDefault(); });
    more.addEventListener('click', function() {
      pinned = !isOpen();
      sync(pinned);
    });
    // Width only, since fitting changes the height. The arrow appearing only
    // narrows the box, which only adds to what is hidden, so this settles
    // rather than flipping back and forth.
    if (window.ResizeObserver) {
      var width = -1;
      new ResizeObserver(function() {
        if (ta.clientWidth !== width) { width = ta.clientWidth; sync(isOpen()); }
      }).observe(ta);
    } else {
      setTimeout(function() { sync(isOpen()); }, 0);
    }
    // A value set from code fires no input event, so a suggestion or a preset
    // landing in a closed box would leave its arrow saying there is nothing
    // more. Setting this one box's value refits it, through the element's own
    // property underneath.
    var proto = Object.getPrototypeOf(ta);
    var native = proto && Object.getOwnPropertyDescriptor(proto, 'value');
    if (native && native.get && native.set) {
      Object.defineProperty(ta, 'value', {
        configurable: true,
        get: function() { return native.get.call(ta); },
        set: function(v) { native.set.call(ta, v); sync(isOpen()); },
      });
    }
    return more;
  };

  window.uiAnchorMenu = function(toggle, menu, opts) {
    opts = opts || {};
    var shown = opts.display || 'block';
    document.body.appendChild(menu);
    menu.style.position = 'fixed';
    menu.style.zIndex = '8000';
    menu.style.display = 'none';
    function place() {
      var r = toggle.getBoundingClientRect();
      var vh = window.innerHeight || 0;
      menu.style.maxHeight = '';
      // Measured while displayed, so the height and width are the real ones.
      var h = menu.offsetHeight || 0;
      var below = vh - r.bottom - 8, above = r.top - 8;
      if (vh && h > below && above > below) {
        menu.style.maxHeight = Math.floor(above) + 'px';
        menu.style.top = Math.round(r.top - 4 - Math.min(h, above)) + 'px';
      } else {
        menu.style.top = Math.round(r.bottom + 4) + 'px';
        if (vh) menu.style.maxHeight = Math.floor(Math.max(120, below)) + 'px';
      }
      menu.style.overflowY = 'auto';
      var w = menu.offsetWidth;
      var left = (opts.align === 'right') ? (r.right - w) : r.left;
      var maxLeft = window.innerWidth - w - 4;
      if (left > maxLeft) left = maxLeft;
      if (left < 4) left = 4;
      menu.style.left = Math.round(left) + 'px';
    }
    // A fixed menu does not travel with what it is anchored to, so anything
    // that moves the toggle underneath it leaves it pointing at nothing.
    // Listened for only while open: a menu built on every press (a table
    // row's) would otherwise leave two listeners behind each time.
    function onResize() { api.close(); }
    // Scrolling the menu's own list is not the toggle moving.
    function onScroll(ev) {
      if (ev && ev.target && menu.contains && menu.contains(ev.target)) return;
      api.close();
    }
    var listening = false;
    function listen(on) {
      if (on === listening || !window.addEventListener) return;
      listening = on;
      if (on) {
        window.addEventListener('resize', onResize);
        window.addEventListener('scroll', onScroll, true);
      } else if (window.removeEventListener) {
        window.removeEventListener('resize', onResize);
        window.removeEventListener('scroll', onScroll, true);
      }
    }
    var api = {
      isOpen: function() { return !!menu.style.display && menu.style.display !== 'none'; },
      close: function() {
        var was = api.isOpen();
        menu.style.display = 'none';
        listen(false);
        if (was && typeof opts.onClose === 'function') opts.onClose();
      },
      open: function() { menu.style.display = shown; place(); listen(true); },
      toggle: function() { if (api.isOpen()) api.close(); else api.open(); },
    };
    return api;
  };

  // uiDropdown(toggle, opts) is a menu, or a small panel, that drops from
  // toggle: the one shape every "▾" on a page takes. uiAnchorMenu places it;
  // this owns the rest, so no caller writes it again:
  //   - built when it opens and taken off the page when it closes, so a
  //     button redrawn on every refresh leaves nothing behind;
  //   - closed by a click anywhere else, by Escape (focus goes back to the
  //     toggle, and a dialog under it stays open), by choosing an item, and
  //     when the page scrolls or resizes under it;
  //   - one open at a time: opening one closes any other, unless it opens
  //     from inside that one;
  //   - aria-haspopup, aria-expanded and aria-controls on the toggle, and in
  //     a menu the arrow keys, Home and End move between its items.
  // opts:
  //   items  - a list, or a function giving one when it opens. Each is
  //            {label, detail, title, onClick(ctx), href, disabled, danger,
  //            checked}, {separator: true}, or {heading: 'text'}. onClick
  //            gets {toggle, item, dropdown}, after the menu has closed.
  //   fill   - function(box, dropdown) instead of items: anything at all in
  //            the same box (a list of notices, a form, a page's own
  //            buttons). role 'menu' (the default) keeps the arrow keys and
  //            closes on a click of a button in it; role 'dialog' is a panel
  //            that stays open while it is used.
  //   role, align ('left' or 'right'), label (the box's accessible name),
  //   className (added to the box), onOpen(dropdown), onClose(dropdown),
  //   wire (default true: a click on toggle opens and closes it; false
  //   when the caller does that itself).
  // Returns {open, close, toggle, isOpen, box()}.
  var uiDropdownOpen = null, uiDropdownSeq = 0;
  window.uiDropdown = function(toggle, opts) {
    opts = opts || {};
    var role = opts.role || 'menu';
    var id = 'ui-dropdown-' + (++uiDropdownSeq);
    var box = null, anchor = null;
    toggle.setAttribute('aria-haspopup', role === 'dialog' ? 'dialog' : 'menu');
    toggle.setAttribute('aria-expanded', 'false');

    function choices() {
      if (!box) return [];
      return Array.prototype.filter.call(box.querySelectorAll('button, a[href], [role="menuitem"]'), function(n) {
        return !n.disabled && n.offsetParent !== null;
      });
    }
    function onDropdownOutside(ev) {
      if (!box) return;
      if (box.contains(ev.target) || toggle.contains(ev.target)) return;
      dd.close();
    }
    function onDropdownKey(ev) {
      if (!box) return;
      if (ev.key === 'Escape') {
        // Captured on the window, ahead of a dialog's own Escape: one press
        // closes the menu, not the dialog it opened from.
        ev.preventDefault();
        ev.stopPropagation();
        dd.close();
        if (toggle.focus) toggle.focus();
        return;
      }
      if (role !== 'menu' || !box.contains(document.activeElement) && document.activeElement !== toggle) return;
      var list = choices();
      if (!list.length) return;
      var at = list.indexOf(document.activeElement), next = -1;
      if (ev.key === 'ArrowDown') next = at < 0 ? 0 : (at + 1) % list.length;
      else if (ev.key === 'ArrowUp') next = at < 0 ? list.length - 1 : (at - 1 + list.length) % list.length;
      else if (ev.key === 'Home') next = 0;
      else if (ev.key === 'End') next = list.length - 1;
      if (next < 0) return;
      ev.preventDefault();
      list[next].focus();
    }
    function item(it) {
      if (it.separator) {
        var sep = document.createElement('div');
        sep.className = 'ui-dropdown-sep';
        sep.setAttribute('role', 'separator');
        return sep;
      }
      if (it.heading) {
        var h = document.createElement('div');
        h.className = 'ui-dropdown-heading';
        h.textContent = it.heading;
        return h;
      }
      var b = document.createElement('button');
      b.type = 'button';
      b.className = 'ui-dropdown-item' + (it.danger ? ' danger' : '');
      var checkable = Object.prototype.hasOwnProperty.call(it, 'checked');
      b.setAttribute('role', checkable ? 'menuitemcheckbox' : 'menuitem');
      if (checkable) b.setAttribute('aria-checked', it.checked ? 'true' : 'false');
      if (it.title) b.title = it.title;
      if (it.disabled) b.disabled = true;
      var label = document.createElement('span');
      label.className = 'ui-dropdown-label';
      label.textContent = it.label || '';
      b.appendChild(label);
      if (it.detail) {
        var d = document.createElement('span');
        d.className = 'ui-dropdown-detail';
        d.textContent = it.detail;
        b.appendChild(d);
      }
      b.addEventListener('click', function(ev) {
        if (it.disabled) return;
        // A menu item is a choice: the menu goes first, so whatever it opens
        // (a dialog, another menu) is not closed along with it.
        dd.close();
        if (it.href) { window.location.href = it.href; return; }
        if (typeof it.onClick === 'function') it.onClick({toggle: toggle, item: it, dropdown: dd, event: ev});
      });
      return b;
    }
    function build() {
      var b = document.createElement('div');
      b.id = id;
      b.className = 'ui-dropdown' + (role === 'dialog' ? ' ui-dropdown-panel' : '') + (opts.className ? ' ' + opts.className : '');
      b.setAttribute('role', role);
      if (opts.label) b.setAttribute('aria-label', opts.label);
      if (typeof opts.fill === 'function') {
        opts.fill(b, dd);
        // Buttons a fill puts in a menu are its choices: one pressed is chosen.
        // Not one that opens a menu of its own (aria-haspopup): that opens
        // from inside this one, which stays open beneath it.
        if (role === 'menu') b.addEventListener('click', function(ev) {
          var t = ev.target;
          while (t && t !== b && !(t.tagName === 'BUTTON' || t.tagName === 'A')) t = t.parentNode;
          if (t && t !== b && !(t.getAttribute && t.getAttribute('aria-haspopup'))) setTimeout(function() { dd.close(); }, 0);
        });
      } else {
        var list = typeof opts.items === 'function' ? opts.items() : opts.items;
        (list || []).forEach(function(it) { if (it) b.appendChild(item(it)); });
      }
      return b;
    }

    var dd = {
      isOpen: function() { return !!box; },
      box: function() { return box; },
      open: function() {
        if (box) return;
        if (uiDropdownOpen && uiDropdownOpen !== dd) {
          var other = uiDropdownOpen.box();
          if (!(other && other.contains(toggle))) uiDropdownOpen.close();
        }
        box = build();
        anchor = window.uiAnchorMenu(toggle, box, {align: opts.align, display: 'flex', onClose: function() { dd.close(); }});
        anchor.open();
        toggle.setAttribute('aria-expanded', 'true');
        toggle.setAttribute('aria-controls', id);
        document.addEventListener('click', onDropdownOutside, true);
        window.addEventListener('keydown', onDropdownKey, true);
        uiDropdownOpen = dd;
        if (typeof opts.onOpen === 'function') opts.onOpen(dd);
      },
      close: function() {
        if (!box) return;
        var was = box;
        box = null;
        document.removeEventListener('click', onDropdownOutside, true);
        window.removeEventListener('keydown', onDropdownKey, true);
        if (anchor) { var a = anchor; anchor = null; a.close(); }
        if (was.parentNode) was.parentNode.removeChild(was);
        toggle.setAttribute('aria-expanded', 'false');
        toggle.removeAttribute('aria-controls');
        if (uiDropdownOpen === dd) uiDropdownOpen = null;
        if (typeof opts.onClose === 'function') opts.onClose(dd);
      },
      toggle: function() { if (box) dd.close(); else dd.open(); },
    };
    if (opts.wire !== false) toggle.addEventListener('click', function() { dd.toggle(); });
    return dd;
  };

  // uiActionMenu opens a small menu under button, for a control that holds
  // more than one thing (a page's ⚙ when the app has two kinds of setting).
  // Each item runs a registered client action ({label, action}) or goes to
  // a page ({label, url}); title is its tooltip. A second click on the
  // button, or a click anywhere else, closes it.
  window.uiActionMenu = function(button, items) {
    var dd = button._uiActionMenu;
    if (!dd) {
      dd = button._uiActionMenu = window.uiDropdown(button, {wire: false, items: function() { return dd.items; }});
    }
    if (dd.isOpen()) { dd.close(); return; }
    dd.items = (items || []).map(function(it) {
      return {label: it.label, title: it.title, href: it.url, onClick: function() {
        var fn = window.UIClientActions && window.UIClientActions[it.action];
        if (typeof fn === 'function') fn({button: button, item: it});
      }};
    });
    dd.open();
  };

  window.uiOpenModal = function(opts) {
    opts = opts || {};
    // The look is the shared modal one (.ui-modal-overlay / .ui-modal-box in
    // runtime.css); only what varies per call is set here.
    var overlay = document.createElement('div');
    overlay.className = 'ui-modal-overlay';
    overlay.style.zIndex = String(window.uiNextModalZ());
    var dlg = document.createElement('div');
    dlg.className = 'ui-modal-box';
    if (opts.width) dlg.style.maxWidth = opts.width;
    // A dialog to assistive technology, and the page behind it inert to it.
    dlg.setAttribute('role', 'dialog');
    dlg.setAttribute('aria-modal', 'true');
    overlay.appendChild(dlg);
    // Where focus was, so closing hands it back: a keyboard user returns to
    // the button that opened the dialog, not to the top of the page.
    var opener = document.activeElement;
    var released = false;
    var discardOK = false;
    function close() {
      // A form in here holding unsaved changes (uiGuardUnsaved): closing
      // throws them away, so it asks, as leaving the page does.
      if (!discardOK && typeof window.uiUnsavedWithin === 'function' && window.uiUnsavedWithin(dlg)) {
        window.uiConfirm('Discard your unsaved changes?').then(function(ok) {
          if (!ok) return;
          discardOK = true;
          close();
        });
        return;
      }
      // A view inside the dialog can own a BACK step. While one is showing,
      // Close and Escape return to what it replaced instead of dismissing the
      // whole modal: leaving a sub-view should not cost you the dialog you
      // opened it from, and the alternative is a nested modal, which costs two
      // layers of focus and Escape handling to edit one thing.
      //
      // Declared on the element (data-ui-modal-back + an __uiModalBack
      // function) so a component nested anywhere inside needs no handle on the
      // modal that happens to be hosting it.
      var back = dlg.querySelector('[data-ui-modal-back]');
      if (back && typeof back.__uiModalBack === 'function') {
        back.__uiModalBack();
        return;
      }
      overlay.remove();
      document.removeEventListener('keydown', onKey);
      if (!released) {
        released = true;
        window.uiReleaseModalZ();
        // opts.onClose: told once that the dialog has gone, however it went
        // (Escape, the close button, a click outside, an action that closed
        // it), for a caller that has to act on what happened inside it.
        if (typeof opts.onClose === 'function') {
          try { opts.onClose(); } catch (e) { console.error('uiOpenModal onClose failed:', e); }
        }
      }
      if (opener && opener.focus && document.body.contains(opener)) {
        try { opener.focus({preventScroll: true}); } catch (_) {}
      }
    }
    function focusables() {
      var all = dlg.querySelectorAll('a[href], button:not([disabled]), input:not([disabled]):not([type="hidden"]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])');
      return Array.prototype.filter.call(all, function(n) { return n.offsetParent !== null; });
    }
    // Escape closes the TOP dialog only. Each open modal registers its
    // own listener, so without this every one of them closed at once —
    // cancelling a picker took the form that opened it with it.
    // Tab, the same way: it cycles inside the TOP dialog, rather than walking
    // out into the page behind the scrim, where nothing can be seen or used.
    function onKey(ev) {
      if (ev.key !== 'Escape' && ev.key !== 'Tab') return;
      var mine = Number(overlay.style.zIndex) || 0;
      var others = document.querySelectorAll('[data-ui-modal]');
      for (var i = 0; i < others.length; i++) {
        if ((Number(others[i].style.zIndex) || 0) > mine) return; // something is above us
      }
      if (ev.key === 'Tab') {
        var f = focusables();
        if (!f.length) { ev.preventDefault(); return; }
        var first = f[0], last = f[f.length - 1], at = document.activeElement;
        if (!dlg.contains(at)) { ev.preventDefault(); first.focus(); }
        else if (ev.shiftKey && at === first) { ev.preventDefault(); last.focus(); }
        else if (!ev.shiftKey && at === last) { ev.preventDefault(); first.focus(); }
        return;
      }
      ev.stopPropagation();
      close();
    }
    overlay.setAttribute('data-ui-modal', '1');
    document.addEventListener('keydown', onKey);
    if (opts.title) {
      var h = document.createElement('h3');
      h.className = 'ui-modal-title';
      h.id = 'ui-modal-title-' + overlay.style.zIndex;
      dlg.setAttribute('aria-labelledby', h.id);
      h.textContent = opts.title;
      dlg.appendChild(h);
    }
    if (opts.subtitle) {
      var sub = document.createElement('p');
      sub.className = 'ui-modal-sub';
      sub.textContent = opts.subtitle;
      dlg.appendChild(sub);
    }
    var body = document.createElement('div');
    // flex:1 1 auto (not flex:1) — flex-basis:0 collapses to zero height in
    // WKWebView inside an indefinite-height flex column (the card).
    body.style.cssText = 'overflow-y:auto;flex:1 1 auto;min-height:0;padding-right:0.3rem;display:flex;flex-direction:column;gap:1rem;-webkit-overflow-scrolling:touch';
    dlg.appendChild(body);
    var api = { overlay: overlay, dialog: dlg, body: body, close: close, primaryButton: null };
    // Footer: omit opts.actions -> single Close (opts.closeLabel renames it);
    // otherwise one button per entry. A mount's own buttons join it through
    // api.addAction. [] (no footer) is not for app dialogs: one that used it
    // put its buttons in its content (modal_footer_test.go refuses it).
    var actions = opts.actions;
    var defaultClose = actions === undefined;
    if (defaultClose) actions = [{label: opts.closeLabel || 'Close', primary: true}];
    var bar = null;
    function footer() {
      if (!bar) {
        bar = document.createElement('div');
        bar.className = 'ui-modal-footer';
        dlg.appendChild(bar);
      }
      return bar;
    }
    if (actions && actions.length) {
      actions.forEach(function(a) {
        var btn = document.createElement('button');
        btn.type = 'button';
        btn.className = 'ui-row-btn' + (a.primary ? ' primary' : '');
        btn.textContent = a.label;
        btn.addEventListener('click', function() {
          if (typeof a.onClick === 'function') a.onClick(api, btn);
          else close();
        });
        if (a.primary && !api.primaryButton) api.primaryButton = btn;
        footer().appendChild(btn);
      });
    }
    // api.addAction(btn): a button the mount built (Save, Stop, Apply) goes
    // in the footer after Close, so a dialog's buttons sit together in one
    // row instead of one at the end of the content and Close below it. A
    // primary one takes over from the default Close, which then reads as
    // the way out rather than the thing to press. Removing the button
    // (btn.remove()) takes it out of the row again.
    api.addAction = function(btn) {
      if (!btn) return btn;
      if (btn.type !== 'button' && btn.tagName === 'BUTTON') btn.type = 'button';
      var primary = /(^|\s)primary(\s|$)/.test(btn.className || '');
      if (primary && defaultClose && api.primaryButton) {
        api.primaryButton.className = 'ui-row-btn';
        defaultClose = false;
        api.primaryButton = btn;
      } else if (primary && !api.primaryButton) {
        api.primaryButton = btn;
      }
      footer().appendChild(btn);
      return btn;
    };
    // On the box too, so content that was not handed api (a component's or a
    // card's own script, mounted inside a dialog it did not open) can put its
    // button in the footer: el.closest('.ui-modal-box').addAction(btn).
    dlg.addAction = api.addAction;
    document.body.appendChild(overlay);
    if (typeof opts.mount === 'function') {
      try { opts.mount(body, api); } catch (e) {
        console.error('uiOpenModal mount failed:', e);
      }
    }
    // Focus moves in once the content is there: the first field, else the
    // main button. On a touch screen the dialog itself, so opening one does
    // not throw up the keyboard over what it says.
    setTimeout(function() {
      if (!overlay.isConnected || dlg.contains(document.activeElement)) return;
      var coarse = window.matchMedia && window.matchMedia('(pointer: coarse)').matches;
      var target = null;
      if (!coarse) {
        var f = focusables();
        target = dlg.querySelector('[autofocus]') ||
          f.filter(function(n) { return /^(INPUT|TEXTAREA|SELECT)$/.test(n.tagName); })[0] ||
          api.primaryButton || f[0] || null;
      }
      if (!target) { dlg.tabIndex = -1; target = dlg; }
      try { target.focus({preventScroll: true}); } catch (_) {}
    }, 0);
    return api;
  };

  // window.uiOpenSimpleModal — backward-compatible wrapper over uiOpenModal.
  // Kept so existing callers keep working; the second mount arg is the card
  // element with .close()/.remove() wired to the full teardown, matching the
  // old <dialog> contract those callers relied on (some call dlg.close();
  // dlg.remove() to dismiss). Returns { dialog, body, close }.
  window.uiOpenSimpleModal = function(opts) {
    opts = opts || {};
    var userMount = opts.mount;
    var m = window.uiOpenModal({
      title: opts.title,
      subtitle: opts.subtitle,
      width: opts.width || '680px',
      closeLabel: opts.closeLabel || 'Close',
      onClose: opts.onClose,
      mount: function(body, api) {
        // Preserve the legacy dlg.close()/dlg.remove() idiom: both tear the
        // whole overlay down, not just the inner card.
        api.dialog.close = api.close;
        api.dialog.remove = api.close;
        api.dialog.addAction = api.addAction;
        if (typeof userMount === 'function') userMount(body, api.dialog);
      },
    });
    return { dialog: m.dialog, body: m.body, close: m.close };
  };

  // window.uiOpenArtifactPane — THE shared viewer/previewer pane. A fixed
  // drawer that slides in from the right and renders an HTML surface
  // beside whatever page is showing. Two content modes with distinct
  // trust postures:
  //
  //   html — LLM/app-authored document, rendered via srcdoc in a
  //          SANDBOXED iframe (allow-scripts only): scripts run but the
  //          document has an opaque origin — no cookies, no parent DOM,
  //          no direct same-origin fetches. Dashboards, reports, mockups.
  //          Live data reaches it ONLY through the declared-allowlist
  //          bridge below (data_urls + gohort.fetch).
  //   url  — a SAME-ORIGIN relative path ("/apps/foo/"), rendered as a
  //          normal iframe WITHOUT sandbox: it's this app's own page,
  //          the same trust as the user opening it in a tab. Used to
  //          preview real served surfaces (a just-authored custom app).
  //          Anything not starting with a single "/" is refused.
  //
  // Singleton: opening while a pane is up replaces its content in place
  // (keyed by opts.id).
  //
  // Options:
  //   id        string — artifact identity; a repeat open with the same id
  //             updates the existing pane instead of flashing a new one
  //   title     string — header text
  //   html      string — a complete, self-contained HTML document (srcdoc)
  //   url       string — same-origin relative path to preview (wins over html)
  //   data_urls array  — html mode only: same-origin GET paths the document
  //             may fetch live through the postMessage bridge. The pane
  //             injects a gohort.fetch(path) helper into the document; a
  //             request for any path NOT on this list is refused up here
  //             in the privileged side, so the artifact can only see the
  //             endpoints it declared.
  //
  // Returns { update(opts), close, isOpen() }. Also exposed as
  // window.__uiArtifactPane while open so block renderers can live-update
  // a pane the user already has showing.
  window.uiOpenArtifactPane = function(opts) {
    opts = opts || {};
    var cur = window.__uiArtifactPane;
    if (cur && cur.isOpen()) { cur.update(opts); return cur; }
    var pane = document.createElement('div');
    pane.style.cssText = 'position:fixed;top:0;right:0;bottom:0;z-index:900;display:flex;flex-direction:column;' +
      'width:min(92vw, max(430px, 46vw));background:var(--bg-1);color:var(--text);' +
      'border-left:1px solid var(--border);box-shadow:-8px 0 24px rgba(0,0,0,0.25)';
    // Header: title + open-in-tab + close.
    var hdr = document.createElement('div');
    hdr.style.cssText = 'display:flex;align-items:center;gap:0.5rem;padding:0.5rem 0.8rem;padding-top:calc(0.5rem + env(safe-area-inset-top, 0px));border-bottom:1px solid var(--border);flex:0 0 auto';
    var ttl = document.createElement('div');
    ttl.style.cssText = 'flex:1 1 auto;min-width:0;font-size:var(--fs-sm, 0.85rem);font-weight:600;white-space:nowrap;overflow:hidden;text-overflow:clip;animation:ui-cut-fade-x linear both;animation-timeline:scroll(self inline)';
    var popBtn = document.createElement('button');
    popBtn.type = 'button'; popBtn.className = 'ui-row-btn'; popBtn.textContent = '↗';
    popBtn.title = 'Open in a new tab';
    // Print: the browser's dialog, which is also how an artifact becomes a PDF
    // (Save as PDF). It prints the artifact's own document, not this page.
    var printBtn = document.createElement('button');
    printBtn.type = 'button'; printBtn.className = 'ui-row-btn'; printBtn.textContent = '⎙';
    printBtn.title = 'Print, or save as PDF';
    // Download: the authored document as an .html file that opens anywhere.
    var downloadBtn = document.createElement('button');
    downloadBtn.type = 'button'; downloadBtn.className = 'ui-row-btn'; downloadBtn.textContent = '⬇';
    downloadBtn.title = 'Download as an HTML file';
    // Save: one button per place this user may keep a document
    // (/api/document-sinks, which apps register into). The pane names none
    // of them; the server's list does.
    var sinkBar = document.createElement('span');
    sinkBar.style.cssText = 'display:inline-flex;gap:0.3rem';
    var closeBtn = document.createElement('button');
    closeBtn.type = 'button'; closeBtn.className = 'ui-row-btn'; closeBtn.textContent = '✕';
    closeBtn.title = 'Close';
    hdr.appendChild(ttl); hdr.appendChild(sinkBar); hdr.appendChild(printBtn); hdr.appendChild(downloadBtn);
    hdr.appendChild(popBtn); hdr.appendChild(closeBtn);
    pane.appendChild(hdr);
    // Left-edge drag handle — resize by dragging toward/away from the chat.
    var grip = document.createElement('div');
    grip.style.cssText = 'position:absolute;left:-3px;top:0;bottom:0;width:7px;cursor:col-resize;z-index:1';
    pane.appendChild(grip);
    grip.addEventListener('mousedown', function(ev) {
      ev.preventDefault();
      var startX = ev.clientX, startW = pane.getBoundingClientRect().width;
      function move(e) {
        var w = Math.min(window.innerWidth * 0.92, Math.max(320, startW + (startX - e.clientX)));
        pane.style.width = w + 'px';
      }
      function up() { document.removeEventListener('mousemove', move); document.removeEventListener('mouseup', up); }
      document.addEventListener('mousemove', move);
      document.addEventListener('mouseup', up);
    });
    var frame = document.createElement('iframe');
    frame.style.cssText = 'flex:1 1 auto;min-height:0;width:100%;border:0;background:#fff';
    // Let a document that wants the screen take it, and audio start without a
    // second gesture — an interactive artifact (a game, a player) is otherwise
    // blocked by policy it can't see.
    frame.setAttribute('allow', 'autoplay; fullscreen');
    pane.appendChild(frame);
    // Keystrokes only reach the artifact while the FRAME holds focus, so an
    // interactive document is inert until something focuses it — a game looks
    // frozen on arrow keys and space. Hand focus over on load, but never pull
    // it out of a field the user is typing in: the pane opens by itself when a
    // tool emits an artifact mid-conversation.
    frame.addEventListener('load', function() {
      var a = document.activeElement;
      if (a && (a.isContentEditable || /^(input|textarea|select)$/i.test(a.tagName || ''))) return;
      try { frame.contentWindow.focus(); } catch (_) {}
    });
    // sameOriginPath accepts only a relative path on THIS origin: one
    // leading "/" (not "//host"), no scheme, no backslash (a browser reads
    // "/\host" as "//host"). Everything else is refused — the url mode
    // renders UNsandboxed, so it must never frame foreign content.
    //
    // No control character or space either: a browser drops tabs and
    // newlines from a URL, so "/\t/evil.example" passed the checks above and
    // became "//evil.example", another site framed with no sandbox. And it
    // must resolve to this origin, which is the property all of this is for.
    function sameOriginPath(u) {
      if (typeof u !== 'string' || u.charAt(0) !== '/' || u.charAt(1) === '/' || u.indexOf('\\') >= 0) return false;
      if (/[\u0000-\u0020\u007f-\u00a0]/.test(u)) return false;
      try { return new URL(u, location.origin).origin === location.origin; } catch (_) { return false; }
    }
    var state = {id: '', html: '', url: '', dataUrls: [], dataKey: ''};
    // gohort.fetch shim, injected into authored documents that declared
    // data_urls. Child side of the bridge: postMessage the request up,
    // resolve/reject on the reply. The parent side (onBridgeMsg below) is
    // the privileged half that enforces the allowlist and does the real
    // same-origin GET. The closing script tag is split so this string can
    // never terminate an enclosing <script> block.
    // STORAGE_SHIM is defined at the top of the runtime: an app page's
    // isolated frame (ISOLATE_SHIM, 70_misc.js) takes the same polyfill.
    var BRIDGE_SHIM = '<script>(function(){var seq=0,pend={};' +
      'window.addEventListener("message",function(ev){if(ev.source!==window.parent)return;' +
      'var d=ev.data;if(!d||d.gohort_fetch_id==null||!pend[d.gohort_fetch_id])return;' +
      'var p=pend[d.gohort_fetch_id];delete pend[d.gohort_fetch_id];' +
      'if(d.ok)p.res({ok:true,status:d.status,body:d.body});' +
      'else p.rej(new Error(d.body||("HTTP "+d.status)));});' +
      'window.gohort={fetch:function(url){seq++;var id=seq;' +
      'return new Promise(function(res,rej){pend[id]={res:res,rej:rej};' +
      'window.parent.postMessage({gohort_fetch:url,gohort_fetch_id:id},"*");' +
      'setTimeout(function(){if(pend[id]){delete pend[id];rej(new Error("gohort.fetch timeout"));}},20000);});}};' +
      '})();<' + '/script>';
    // PRINT_SHIM lets the pane's Print button print the authored document.
    // The page cannot call print() on a sandboxed frame from outside, so it
    // asks: one message, honoured only when it comes from the parent.
    var PRINT_SHIM = '<script>addEventListener("message",function(e){' +
      'if(e.source===window.parent&&e.data&&e.data.__uiArtifactPrint)window.print();});<' + '/script>';
    // The shims go in as early as the document allows — a page that reads
    // storage or calls gohort.fetch in its first inline script must find them
    // already installed.
    function withShims(html, dataUrls) {
      var shim = STORAGE_SHIM + PRINT_SHIM + LINK_SHIM + ((dataUrls && dataUrls.length) ? BRIDGE_SHIM : '');
      var m = html.match(/<head[^>]*>/i);
      if (m) return html.replace(m[0], m[0] + shim);
      return shim + html;
    }
    function update(o) {
      o = o || {};
      state.id = o.id || state.id;
      if (o.title != null) ttl.textContent = o.title || 'Artifact';
      if (o.url != null && o.url !== '' && sameOriginPath(o.url)) {
        // Preview mode: our own served page, normal iframe (no sandbox —
        // the app's page needs its own cookies/scripts to function, and
        // it's the same trust as the user opening the path in a tab).
        if (o.url !== state.url) {
          state.url = o.url; state.html = '';
          state.dataUrls = []; state.dataKey = '';
          frame.removeAttribute('srcdoc');
          frame.removeAttribute('sandbox');
          frame.setAttribute('src', o.url);
        }
      } else if (o.html != null) {
        // Authored-document mode: sandboxed srcdoc. allow-scripts WITHOUT
        // allow-same-origin — opaque origin, no cookies/storage/parent
        // DOM. Do not widen that. allow-modals is the one addition: a
        // sandboxed frame cannot print without it (Print, and so Save as
        // PDF), and what else it allows is the page's own alert and confirm,
        // which reach nothing outside the frame. Sandbox must be in place
        // before the content attribute so the new document loads under it.
        var dataUrls = Array.isArray(o.data_urls) ? o.data_urls.filter(sameOriginPath) : [];
        var dataKey = dataUrls.join('|');
        if (o.html !== state.html || dataKey !== state.dataKey) {
          state.html = o.html; state.url = '';
          state.dataUrls = dataUrls; state.dataKey = dataKey;
          frame.removeAttribute('src');
          frame.setAttribute('sandbox', 'allow-scripts allow-modals');
          frame.setAttribute('srcdoc', withShims(o.html, dataUrls));
        }
      }
      // Download and Save are for an authored document; a preview of one of
      // our own pages is already at its address.
      var authored = !!state.html;
      downloadBtn.style.display = authored ? '' : 'none';
      sinkBar.style.display = authored ? 'inline-flex' : 'none';
    }
    // Parent half of the live-data bridge. Only answers the CURRENT
    // frame's document, and only for GET paths on the artifact's declared
    // allowlist (exact path match; query string free). The response text
    // goes back into the sandboxed page — nothing else crosses.
    function pathAllowed(u) {
      if (!sameOriginPath(u)) return false;
      var path = u.split('?')[0].split('#')[0];
      for (var i = 0; i < state.dataUrls.length; i++) {
        if (state.dataUrls[i] === path) return true;
      }
      return false;
    }
    function onBridgeMsg(ev) {
      if (ev.source !== frame.contentWindow) return;
      var d = ev.data;
      // A link the document follows (LINK_SHIM), and only from an authored
      // document: a preview of our own page is unsandboxed and opens its own.
      if (d && d.__uiIsoOpen) { if (state.html) openFramedLink(d.url); return; }
      if (!d || typeof d.gohort_fetch !== 'string' || d.gohort_fetch_id == null) return;
      var url = d.gohort_fetch, id = d.gohort_fetch_id;
      function reply(ok, status, body) {
        try { frame.contentWindow.postMessage({gohort_fetch_id: id, ok: ok, status: status, body: body}, '*'); } catch (_) {}
      }
      if (!pathAllowed(url)) {
        reply(false, 0, 'path not in this artifact\'s data_urls allowlist');
        return;
      }
      fetch(url, {credentials: 'same-origin'})
        .then(function(r) { return r.text().then(function(t) { reply(r.ok, r.status, t); }); })
        .catch(function(e) { reply(false, 0, String(e && e.message || e)); });
    }
    window.addEventListener('message', onBridgeMsg);
    function close() {
      window.removeEventListener('message', onBridgeMsg);
      pane.remove();
      if (window.__uiArtifactPane === api) window.__uiArtifactPane = null;
    }
    popBtn.addEventListener('click', function() {
      try {
        if (state.url) { window.open(safeURL(state.url), '_blank'); return; }
        // A blob URL has the origin of the page that made it, so the
        // document opened as one ran on this origin with the viewer's
        // session: whatever the model wrote into it, outside the pane's
        // sandbox. The new tab is a page holding it in a frame sandboxed
        // exactly as the pane's is, the HTML escaped into srcdoc.
        var esc = String(state.html || '').replace(/&/g, '&amp;').replace(/"/g, '&quot;');
        var page = '<!doctype html><meta charset="utf-8"><title>' +
          String(ttl.textContent || 'Artifact').replace(/[&<>"]/g, function(c) {
            return {'&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;'}[c];
          }) + '</title><style>html,body{margin:0;height:100%}iframe{border:0;width:100%;height:100%;display:block}</style>' +
          '<iframe sandbox="allow-scripts allow-modals" srcdoc="' + esc + '"></iframe>';
        window.open(URL.createObjectURL(new Blob([page], {type: 'text/html'})), '_blank');
      } catch (_) {}
    });
    // A file name from the title: what a person would type, not an id.
    function artifactFileName() {
      var t = String(ttl.textContent || 'Artifact').replace(/[\\/:*?"<>|\u0000-\u001f]+/g, ' ').replace(/\s+/g, ' ').trim();
      return (t || 'Artifact').slice(0, 120) + '.html';
    }
    downloadBtn.addEventListener('click', function() {
      if (!state.html) return;
      // The copy says what it is. A live artifact's data came through this
      // page, which a file on disk does not have: its fetch helper is stubbed
      // so the page shows its own starting state instead of failing.
      var head = '<!-- Saved from gohort ' + new Date().toISOString() + '. A copy: it does not update. -->';
      if (state.dataUrls && state.dataUrls.length) {
        head += '<script>window.gohort={fetch:function(){return Promise.reject(new Error("This saved copy has no live data."));}};<' + '/script>';
      }
      var html = String(state.html);
      var m = html.match(/<head[^>]*>/i);
      var out = m ? html.replace(m[0], m[0] + head) : head + html;
      try {
        var a = document.createElement('a');
        a.href = URL.createObjectURL(new Blob([out], {type: 'text/html'}));
        a.download = artifactFileName();
        document.body.appendChild(a);
        a.click();
        setTimeout(function() { URL.revokeObjectURL(a.href); a.remove(); }, 1000);
      } catch (_) {}
    });
    function saveTo(sink, btn) {
      if (!state.html) return;
      var label = btn.textContent;
      btn.disabled = true; btn.textContent = 'Saving...';
      fetch('/api/document-sinks/save?name=' + encodeURIComponent(sink.name), {
        method: 'POST', credentials: 'same-origin',
        headers: {'Content-Type': 'application/json'},
        body: JSON.stringify({title: ttl.textContent || '', html: state.html})
      }).then(function(r) {
        if (!r.ok) return r.text().then(function(t) { throw new Error(t || ('HTTP ' + r.status)); });
        return r.json();
      }).then(function(d) {
        btn.textContent = 'Saved';
        window.uiToast(sink.label.replace(/^Save to /, 'Saved to ') + (d && d.title ? ' as "' + d.title + '"' : '') + '.');
        setTimeout(function() { btn.textContent = label; btn.disabled = false; }, 2500);
      }).catch(function(e) {
        btn.textContent = label; btn.disabled = false;
        window.uiAlert('Could not save: ' + String(e && e.message || e));
      });
    }
    fetch('/api/document-sinks', {credentials: 'same-origin'})
      .then(function(r) { return r.ok ? r.json() : []; })
      .then(function(list) {
        (list || []).forEach(function(sink) {
          var b = document.createElement('button');
          b.type = 'button'; b.className = 'ui-row-btn';
          b.textContent = String(sink.label || sink.name);
          b.addEventListener('click', function() { saveTo(sink, b); });
          sinkBar.appendChild(b);
        });
      }).catch(function() {});
    printBtn.addEventListener('click', function() {
      try {
        // Our own served page is same-origin and unsandboxed: print it
        // directly. An authored document is asked to print itself.
        if (state.url) { frame.contentWindow.print(); return; }
        frame.contentWindow.postMessage({__uiArtifactPrint: 1}, '*');
      } catch (_) {}
    });
    closeBtn.addEventListener('click', close);
    var api = {
      update: update,
      close: close,
      isOpen: function() { return document.body.contains(pane); },
      matches: function(id) { return !!id && id === state.id; },
    };
    document.body.appendChild(pane);
    update(opts);
    window.__uiArtifactPane = api;
    return api;
  };

  // Default renderer for the generic "html_artifact" block — the server
  // side of the viewer pane (e.g. a show_html tool call). Drops a compact
  // card into the conversation with an Open button, and auto-opens the
  // pane when the block arrives live with open:true (replayed blocks
  // omit the flag, so reloading a session never pops the pane unasked).
  // Re-emitting the same block id routes into onUpdate: the card retitles
  // and an open pane showing this artifact refreshes in place. Payload is
  // either {html} (authored document, sandboxed) or {url} (same-origin
  // page preview) — see uiOpenArtifactPane for the trust postures.
  window.uiRegisterBlockRenderer('html_artifact', function(d) {
    var state = {id: d.id || '', title: d.title || 'Artifact', html: d.html || '', url: d.url || '',
                 dataUrls: Array.isArray(d.data_urls) ? d.data_urls : []};
    function paneOpts() {
      return {id: state.id, title: state.title, html: state.html, url: state.url, data_urls: state.dataUrls};
    }
    var wrap = document.createElement('div');
    wrap.style.cssText = 'display:flex;align-items:center;gap:0.6rem;margin:0.5rem 0;padding:0.55rem 0.8rem;' +
      'border:1px solid var(--border);border-left:3px solid var(--accent, #6366f1);border-radius:6px;background:var(--bg-1)';
    var icon = document.createElement('span');
    var label = document.createElement('div');
    label.style.cssText = 'flex:1 1 auto;min-width:0;font-size:var(--fs-sm, 0.85rem);white-space:nowrap;overflow:hidden;text-overflow:clip;animation:ui-cut-fade-x linear both;animation-timeline:scroll(self inline)';
    // openPane says why when the pane cannot open. A throw while building it
    // used to leave Open doing nothing at all, with nothing on a phone (no
    // console) to say what had gone wrong. quiet is the automatic open on a
    // live card: that one only logs, and a tap on Open then says it aloud.
    function openPane(quiet) {
      try {
        window.uiOpenArtifactPane(paneOpts());
      } catch (e) {
        var why = 'Could not open "' + state.title + '": ' + (e && e.message || e);
        if (window.console) console.error(why, e);
        if (!quiet) (window.uiAlert || window.alert)(why);
      }
    }
    var btn = document.createElement('button');
    btn.type = 'button'; btn.className = 'ui-row-btn'; btn.textContent = 'Open';
    btn.addEventListener('click', function() { openPane(false); });
    wrap.appendChild(icon); wrap.appendChild(label); wrap.appendChild(btn);
    function refresh() {
      icon.textContent = state.url ? '🖥️' : '📊';
      label.textContent = state.title;
    }
    refresh();
    if (d.open) openPane(true);
    return {
      wrap: wrap,
      body: label,
      onUpdate: function(nd) {
        if (nd.title != null) state.title = nd.title;
        if (nd.html != null) { state.html = nd.html; state.url = ''; }
        if (nd.url != null && nd.url !== '') { state.url = nd.url; state.html = ''; }
        if (Array.isArray(nd.data_urls)) state.dataUrls = nd.data_urls;
        refresh();
        var pane = window.__uiArtifactPane;
        if (pane && pane.isOpen() && pane.matches(state.id)) {
          pane.update(paneOpts());
        } else if (nd.open) {
          openPane(true);
        }
      },
    };
  });

  // Default renderer for the generic "link_hint" block — a navigation
  // card an agent emits to point the user at a page (e.g. a show_link
  // tool call). Same trust rule as table link columns: same-origin
  // paths ("/...", but not protocol-relative "//...") and http(s) URLs
  // get a real anchor; anything else renders the card without one.
  // Always a new tab — the conversation stays put.
  window.uiRegisterBlockRenderer('link_hint', function(d) {
    var state = {title: d.title || 'Link', url: d.url || '', text: d.text || ''};
    var wrap = document.createElement('div');
    wrap.style.cssText = 'display:flex;align-items:center;gap:0.6rem;margin:0.5rem 0;padding:0.55rem 0.8rem;' +
      'border:1px solid var(--border);border-left:3px solid var(--accent, #6366f1);border-radius:6px;background:var(--bg-1)';
    var icon = document.createElement('span');
    icon.textContent = '🔗';
    var label = document.createElement('div');
    label.style.cssText = 'flex:1 1 auto;min-width:0;font-size:var(--fs-sm, 0.85rem);overflow:hidden';
    var title = document.createElement('div');
    title.style.cssText = 'white-space:nowrap;overflow:hidden;text-overflow:clip;animation:ui-cut-fade-x linear both;animation-timeline:scroll(self inline)';
    var note = document.createElement('div');
    note.style.cssText = 'font-size:var(--fs-xs, 0.78rem);color:var(--text-mute);white-space:nowrap;overflow:hidden;text-overflow:clip;animation:ui-cut-fade-x linear both;animation-timeline:scroll(self inline)';
    label.appendChild(title); label.appendChild(note);
    var a = document.createElement('a');
    a.className = 'ui-row-btn';
    a.style.cssText = 'text-decoration:none;display:inline-flex;align-items:center';
    a.textContent = 'Open';
    wrap.appendChild(icon); wrap.appendChild(label); wrap.appendChild(a);
    function safeHref(u) {
      u = String(u || '');
      if (/^https?:\/\//.test(u)) return u;
      if (u.charAt(0) === '/' && u.charAt(1) !== '/') return u;
      return '';
    }
    function refresh() {
      title.textContent = state.title;
      note.textContent = state.text;
      note.style.display = state.text ? '' : 'none';
      var href = safeHref(state.url);
      if (href) {
        a.setAttribute('href', href);
        a.setAttribute('target', '_blank');
        a.setAttribute('rel', 'noopener');
        a.style.display = 'inline-flex';
      } else {
        a.removeAttribute('href');
        a.style.display = 'none';
      }
    }
    refresh();
    return {
      wrap: wrap,
      body: title,
      onUpdate: function(nd) {
        if (nd.title != null) state.title = nd.title;
        if (nd.url != null) state.url = nd.url;
        if (nd.text != null) state.text = nd.text;
        refresh();
      },
    };
  });

  function fmt(value, format) {
    if (value == null) return '';
    if (format === 'reltime') return relTime(value);
    if (format === 'fromnow') return fromNow(value);
    if (format === 'bytes')   return fmtBytes(value);
    if (format === 'duration') return fmtDuration(value);
    if (format === 'thousands') return fmtThousands(value);
    return String(value);
  }
  // fromNow renders an ISO timestamp as a signed relative time —
  // future ("in 5m") or past ("5m ago"). Reltime only handles past.
  // Use for fields like "run_at" on scheduled tasks where the value
  // is almost always in the future.
  function fromNow(iso) {
    if (!iso) return '';
    var t = new Date(iso).getTime();
    if (!t) return '';
    var diff = t - Date.now(); // positive = future
    var future = diff > 0;
    var s = Math.abs(Math.round(diff / 1000));
    var label;
    if (s < 5)        label = 'now';
    else if (s < 60)  label = s + 's';
    else if (s < 3600) label = Math.round(s/60) + 'm';
    else if (s < 86400) label = Math.round(s/3600) + 'h';
    else label = Math.round(s/86400) + 'd';
    if (label === 'now') return 'now';
    return future ? ('in ' + label) : (label + ' ago');
  }
  function fmtThousands(n) {
    var v = Number(n);
    if (isNaN(v)) return String(n);
    return v.toLocaleString();
  }
  function fmtBytes(b) {
    var n = Number(b);
    if (isNaN(n)) return String(b);
    if (n < 1024) return n + ' B';
    if (n < 1024*1024) return (n/1024).toFixed(1) + ' KB';
    if (n < 1024*1024*1024) return (n/(1024*1024)).toFixed(1) + ' MB';
    return (n/(1024*1024*1024)).toFixed(2) + ' GB';
  }
  function fmtDuration(s) {
    var n = Number(s);
    if (isNaN(n)) return String(s);
    if (n < 60) return n.toFixed(0) + 's';
    if (n < 3600) return (n/60).toFixed(0) + 'm';
    if (n < 86400) return (n/3600).toFixed(1) + 'h';
    return (n/86400).toFixed(1) + 'd';
  }
  function substitute(template, record, keepUnknown) {
    // Allow lowercase, uppercase, digits, underscore, and dots so dotted
    // paths like "tool.name" work for endpoints with nested records.
    // keepUnknown=true leaves placeholders intact when the record has
    // no matching field — used by the Expand-time pre-substitution so
    // a nested component's later per-row substitution can still resolve
    // its own placeholders (e.g. inner Table's id-placeholder survives
    // outer expand's chat_id pass when the outer rec has no id field).
    return template.replace(/\{([A-Za-z0-9_.]+)\}/g, function(match, key) {
      var v = lookup(record, key);
      if (v == null) return keepUnknown ? match : '';
      return encodeURIComponent(v);
    });
  }
  // lookup walks a dotted path through an object: "tool.name" against
  // {tool:{name:"x"}} returns "x". Also handles plain field lookups
  // (no dot) — just returns obj[path]. Returns undefined for any
  // intermediate null/undefined, so callers can treat the result as
  // a single optional value without nested null checks.
  function lookup(obj, path) {
    if (obj == null) return undefined;
    if (path.indexOf('.') < 0) return obj[path];
    var parts = path.split('.');
    var cur = obj;
    for (var i = 0; i < parts.length; i++) {
      if (cur == null) return undefined;
      cur = cur[parts[i]];
    }
    return cur;
  }
  // uiDisplayPair renders ONE DisplayPair into wrap, reading its value out of
  // data by dotted or flat path.
  //
  // One function because DisplayPair is one type and was being rendered by
  // two: record_view implemented items + block and ignored status_field,
  // display_panel implemented status_field and ignored items + block. Both
  // spellings are documented on the Go struct, so whichever component an
  // author reached for, some fields they had written silently did nothing —
  // an array pair in a display_panel came out as the string "[object
  // Object]". A field that is serialized, documented, and never read is the
  // shape this codebase keeps paying for; the fix is one renderer, not a
  // third subset.
  // uiKeepBlockScroll carries the scroll position of a container's block
  // pairs across a redraw: call it before the old content goes, and call what
  // it returns once the new content is in. A refreshing panel rebuilt its
  // blocks from scratch, so a reader scrolled into one was thrown back to the
  // top on every tick. A follow block that was at its end (or is new) is
  // taken to its end again.
  function uiKeepBlockScroll(container) {
    var kept = {};
    container.querySelectorAll('pre[data-pair]').forEach(function(pr) {
      kept[pr.getAttribute('data-pair')] = {
        top: pr.scrollTop,
        atEnd: pr.scrollHeight - pr.scrollTop - pr.clientHeight < 8
      };
    });
    function apply() {
      container.querySelectorAll('pre[data-pair]').forEach(function(pr) {
        var k = kept[pr.getAttribute('data-pair')];
        if (pr.hasAttribute('data-follow') && (!k || k.atEnd)) pr.scrollTop = pr.scrollHeight;
        else if (k) pr.scrollTop = k.top;
      });
    }
    return function() {
      apply();
      // Not laid out yet on a first render, so heights read zero: again
      // once it is.
      requestAnimationFrame(apply);
    };
  }
  window.uiKeepBlockScroll = uiKeepBlockScroll;

  // uiCodeViewOf is node as it shows: with a Code Review button in its
  // corner when kind names it as code (DisplayPair.Code), else as it is.
  function uiCodeViewOf(node, kind, about) {
    if (!kind || !window.uiCodeReviewHTML) return node;
    if (!String(node.textContent || '').trim()) return node;
    var view = el('div', {class: 'ui-code-view'});
    view.appendChild(node);
    view.insertAdjacentHTML('beforeend', window.uiCodeReviewHTML(kind, about));
    return view;
  }

  // uiPairCodeKind is what a pair offers to review in record: its Code,
  // unless the field its CodeUnless names holds a value there.
  function uiPairCodeKind(p, record) {
    if (!p.code) return '';
    if (p.code_unless) {
      var other = lookup(record, p.code_unless);
      if (other != null && String(other).trim() !== '') return '';
    }
    return p.code;
  }

  function uiDisplayPair(wrap, data, p) {
    // A LIST pair: the field is an array. Objects render from p.items
    // sub-pairs; scalars from a single sub-pair with an empty field.
    // Nothing here knows what the list holds.
    if (p.items && p.items.length) {
      var arr = lookup(data, p.field);
      if (p.hide_empty && !(Array.isArray(arr) && arr.length)) return;
      var rowL = el('div', {class: 'ui-display-row ui-display-row-block'}, [
        el('span', {class: 'ui-display-label'}, [p.label]),
      ]);
      if (Array.isArray(arr) && arr.length) {
        var list = el('div', {class: 'ui-display-list'});
        arr.forEach(function(item) {
          var itemEl = el('div', {class: 'ui-display-list-item'});
          p.items.forEach(function(sp) {
            var raw = sp.field ? lookup(item, sp.field) : item;
            if (raw == null || raw === '') return;
            var sub = el('div', {class: 'ui-display-list-field'});
            if (sp.label) sub.appendChild(el('span', {class: 'ui-display-list-key'}, [sp.label + ': ']));
            // Sub-pairs honour block too: a command template or a script body
            // inside a list item is the case that needs it most, and it was
            // the one place a <pre> was never reachable.
            if (sp.block || sp.code) {
              var subPre = el('pre', {class: 'ui-display-value-block'});
              subPre.textContent = String(fmt(raw, sp.format));
              sub.appendChild(uiCodeViewOf(subPre, uiPairCodeKind(sp, item), (p.label ? p.label + ': ' : '') + (sp.label || '')));
            } else {
              sub.appendChild(el('span', {class: 'ui-display-list-val' + (sp.mono ? ' mono' : '')}, [fmt(raw, sp.format)]));
            }
            itemEl.appendChild(sub);
          });
          list.appendChild(itemEl);
        });
        rowL.appendChild(list);
      } else {
        rowL.appendChild(el('span', {class: 'ui-display-value mute'}, ['\u2014']));
      }
      wrap.appendChild(rowL);
      return;
    }

    var rawValue = lookup(data, p.field);
    if (p.hide_empty && (rawValue == null || rawValue === '')) return;
    var value = fmt(rawValue, p.format);

    // A BLOCK pair: multi-line content on its own row, under the label.
    if (p.block || p.code) {
      var pre = el('pre', {class: 'ui-display-value-block'});
      pre.textContent = (value == null || value === '') ? '' : String(value);
      var head = el('span', {class: 'ui-display-label'}, [p.label]);
      if (p.copy && pre.textContent) {
        head = el('div', {class: 'ui-display-block-head'}, [head, uiCopyButton(pre)]);
      }
      var rowB = el('div', {class: 'ui-display-row ui-display-row-block'}, [head]);
      // Named, so a panel that redraws can put the reader back where they
      // were (uiKeepBlockScroll); follow pins it to the newest line.
      pre.setAttribute('data-pair', p.field || p.label || '');
      if (p.follow) pre.setAttribute('data-follow', '1');
      rowB.appendChild(uiCodeViewOf(pre, uiPairCodeKind(p, data), p.label));
      wrap.appendChild(rowB);
      return;
    }

    // Severity comes from the payload, never from here: only the server knows
    // whether false is good news.
    var cls = 'ui-display-value' + (p.mono ? ' mono' : '');
    var sev = p.status_field ? String(lookup(data, p.status_field) || '') : '';
    if (sev === 'ok' || sev === 'warn' || sev === 'bad') cls += ' ' + sev;
    wrap.appendChild(el('div', {class: 'ui-display-row'}, [
      el('span', {class: 'ui-display-label'}, [p.label]),
      el('span', {class: cls}, [value]),
    ]));
  }

  // uiCopyButton is a compact Copy button for the text of el: the async
  // clipboard where the page may use it, else the text selected and copied.
  function uiCopyButton(src) {
    var b = el('button', {type: 'button', class: 'ui-row-btn compact'}, ['Copy']);
    b.addEventListener('click', function() {
      var text = src.textContent || '';
      var done = function() { showToast('Copied.'); };
      var bySelection = function() {
        var r = document.createRange();
        r.selectNodeContents(src);
        var sel = window.getSelection();
        sel.removeAllRanges();
        sel.addRange(r);
        try {
          if (document.execCommand('copy')) { done(); return; }
        } catch (_) {}
        showToast('Copy failed: the text is selected, copy it by hand.');
      };
      if (navigator.clipboard && navigator.clipboard.writeText) {
        navigator.clipboard.writeText(text).then(done).catch(bySelection);
      } else {
        bySelection();
      }
    });
    return b;
  }

  // Exported as window.uiToast so an APP can raise one. It was a prelude
  // local, so every app that wanted to say "that worked" had either to use
  // uiAlert, which takes a click to dismiss and reads as a problem, or to
  // hand-roll a floating div and get the z-index wrong over a dialog.
  function showToast(msg) {
    var t = el('div', {class: 'ui-toast'}, [msg]);
    // ABOVE every modal layer. Dialogs start at 1000 and climb by 10 as
    // they stack, so 9000 clears any depth anybody will ever reach. At
    // z-index 50 a toast raised while a dialog was open rendered BEHIND
    // the backdrop — so a submit that failed inside a modal reset its
    // button and said nothing anybody could see, which reads as a
    // button that does nothing.
    // Its look and placement are .ui-toast's (runtime.css).
    document.body.appendChild(t);
    setTimeout(function(){ t.remove(); }, 2500);
  }

  // busyButton shows a button working until stop(): a spinner frame and,
  // past three seconds, the seconds elapsed, in place of its label. The rule
  // for anything a click waits on, because a static "..." reads the same as a
  // request that hung. stoppable keeps the button live, for a caller whose
  // next click stops the work (and says so on hover); otherwise it is
  // disabled while it works.
  function busyButton(btn, stoppable) {
    var saved = Array.prototype.slice.call(btn.childNodes);
    var title = btn.title;
    var frames = '⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏', fi = 0, started = Date.now();
    btn.classList.add('ui-busy');
    if (stoppable) btn.title = 'Working - click to stop';
    else btn.disabled = true;
    function paint() {
      var secs = Math.round((Date.now() - started) / 1000);
      btn.textContent = frames.charAt(fi++ % frames.length) + (secs >= 3 ? ' ' + secs + 's' : '');
    }
    paint();
    var timer = setInterval(paint, 120);
    return {stop: function() {
      clearInterval(timer);
      btn.textContent = '';
      saved.forEach(function(n) { btn.appendChild(n); });
      btn.title = title;
      btn.classList.remove('ui-busy');
      btn.disabled = false;
    }};
  }
  // For an app's own script, whose buttons wait on requests too: the same
  // spinner, and the same disabling that stops a second click sending the
  // request twice while the first is still working.
  window.uiBusyButton = busyButton;

  // parseRules splits a free-form rules string into an array of
  // individual rule strings. Splits on newlines, strips common bullet
  // and number prefixes ("1. ", "2)", "- ", "* ") so existing rules
  // round-trip through the rules-list editor without doubling-up.
  function parseRules(s) {
    if (!s) return [];
    return s.split(/\r?\n/).map(function(line) {
      var t = line.trim();
      t = t.replace(/^\d+[.)]\s*/, '');
      t = t.replace(/^[-*]\s+/, '');
      return t;
    }).filter(function(t){ return t !== ''; });
  }

  // --- per-row modes on a rules field (FormField.RowModes) --------------
  //
  // A row's mode is the marker its line starts with; the default mode has
  // none. ONE marker is read, never a run: a line that stacks two ("? ~ x")
  // keeps the second in its text, visible, rather than the picker silently
  // settling on one and rewriting the line without the other. Pure, so the
  // harness can drive them without a DOM.
  function uiRuleModeOf(line, modes) {
    var s = String(line || '').replace(/^\s+/, '');
    var hit = -1;
    for (var i = 0; i < (modes || []).length; i++) {
      var mk = modes[i].marker || '';
      if (mk && s.indexOf(mk) === 0 && (hit < 0 || mk.length > modes[hit].marker.length)) { hit = i; }
    }
    if (hit < 0) { return {mode: 0, body: s}; }
    return {mode: hit, body: s.slice(modes[hit].marker.length).replace(/^\s+/, '')};
  }
  // The line for a body in a mode. An empty body keeps its marker, so a mode
  // picked on a row not typed into yet is not lost; the field drops rows
  // with no body when it saves.
  function uiRuleModeLine(mode, body, modes) {
    body = String(body || '').trim();
    var mk = (modes && modes[mode] && modes[mode].marker) || '';
    if (!mk) { return body; }
    return body ? mk + ' ' + body : mk;
  }
  // uiRuleParts reads a line's mode marker (FormField.RowModes, one, as
  // uiRuleModeOf does) and its tags (FormField.RowTags: Prefix+name, any
  // number, before or after the marker), and the body after them. A name is
  // letters, digits, "_" and "-", lower-cased, a trailing "-" not part of it.
  function uiRuleParts(line, modes, prefix) {
    var s = String(line || '').replace(/^\s+/, '');
    var mode = 0, modeTaken = false, tags = [];
    for (;;) {
      if (!modeTaken) {
        var m = uiRuleModeOf(s, modes);
        if (m.mode !== 0 || (modes && modes[0] && modes[0].marker && s.indexOf(modes[0].marker) === 0)) {
          mode = m.mode; modeTaken = true; s = m.body; continue;
        }
      }
      if (prefix && s.indexOf(prefix) === 0) {
        var hit = /^[A-Za-z0-9_-]+/.exec(s.slice(prefix.length));
        var name = hit ? hit[0].replace(/-+$/, '') : '';
        if (name) {
          if (tags.indexOf(name.toLowerCase()) < 0) { tags.push(name.toLowerCase()); }
          s = s.slice(prefix.length + name.length).replace(/^\s+/, '');
          continue;
        }
      }
      break;
    }
    return {mode: mode, tags: tags, body: s};
  }
  // uiRuleLine is a line from its parts: the mode marker, the tags, then the
  // body. An empty body keeps the rest, as uiRuleModeLine does.
  function uiRuleLine(mode, tags, body, modes, prefix) {
    var out = [];
    var mk = (modes && modes[mode] && modes[mode].marker) || '';
    if (mk) { out.push(mk); }
    (tags || []).forEach(function(t) { out.push(prefix + t); });
    body = String(body || '').trim();
    if (body) { out.push(body); }
    return out.join(' ');
  }
  // end rule modes

  // renderSideHeader builds the standard sidebar header used by chat,
  // pipeline, and article-editor panels. Layout is:
  //   [Label (flex:1), ...extras, + New, × close (mobile only)]
  // so + New always sits at the right edge on desktop and × close
  // takes that spot on mobile when the drawer is open. Returns the
  // built header element plus references to the close + new buttons
  // so callers can wire additional behavior (e.g. tw's collapse, or
  // Select toggle that lives between extras and + New).
  //
  // opts:
  //   label       — the header label text ("Sessions", "Articles")
  //   className   — header class ('ui-chat-side-h' or 'ui-tw-side-h')
  //   newLabel    — text for the + New button (default: '+ New')
  //   newTitle    — tooltip for the + New button
  //   onNew       — click handler for + New
  //   onClose     — click handler for × close (mobile)
  //   leftExtras  — components inserted between label and Select/New
  //   rightExtras — components inserted between Select/New and close
  function renderSideHeader(opts) {
    var sideClose = el('button', {
      class: 'ui-chat-side-close', title: 'Close',
      onclick: opts.onClose,
    }, ['×']);
    var sideNew = el('button', {
      class: 'ui-chat-new', title: opts.newTitle || '',
      onclick: opts.onNew,
    }, [opts.newLabel || '+ New']);
    // The label stretches so the controls after it hug the right edge. By
    // its class, not by being first: a control a caller puts before it (a
    // back arrow) would otherwise take :first-child and leave every button
    // bunched against the title.
    var children = [el('span', {class: 'ui-chat-side-h-label', text: opts.label})];
    (opts.leftExtras || []).forEach(function(c) { children.push(c); });
    // Optional split control: a caret beside + New opens a menu of
    // alternate new-session modes (opts.newVariants — each {label, title,
    // onSelect}). Generic — core/ui knows nothing about what a variant
    // means; the caller wires onSelect. Absent variants → plain button.
    if (opts.noNew) {
      // Fixed-set list (a fixed catalog) — no create button.
    } else if (opts.newVariants && opts.newVariants.length) {
      var nvCaret = el('button', {type: 'button', class: 'ui-chat-new ui-chat-new-caret', title: 'New session options'}, ['▾']);
      // A uiDropdown, right-aligned to the caret and on the body for the same
      // reason as the "⋯" beside it: nested in the rail it is clipped by
      // overflow:hidden, by the mobile drawer's transform, and by the dialog
      // that hosts the rail when list_position is "modal".
      window.uiDropdown(nvCaret, {align: 'right', label: 'New session options', className: 'ui-side-menu',
        items: opts.newVariants.map(function(v) {
          return {label: v.label, title: v.title || '', onClick: function() {
            if (typeof v.onSelect === 'function') v.onSelect();
          }};
        })});
      children.push(el('div', {class: 'ui-side-menu-wrap ui-chat-new-wrap'}, [sideNew, nvCaret]));
    } else {
      children.push(sideNew);
    }
    (opts.rightExtras || []).forEach(function(c) { children.push(c); });
    children.push(sideClose);
    return {
      elt: el('div', {class: opts.className || 'ui-chat-side-h'}, children),
      closeBtn: sideClose,
      newBtn: sideNew,
    };
  }

  // makeDrawer wires the mobile sidebar drawer used by chat, pipeline,
  // and article-editor panels. Builds the mobile-only header (hamburger
  // + title + optional + button) and the backdrop, plus open/close
  // functions that toggle the side drawer's "open" class. Each panel
  // appends mobileHdr to its main column and backdrop to its wrap.
  //
  // opts:
  //   title           — initial mobile title text
  //   hamburgerTitle  — tooltip on the ☰ button
  //   newTitle, onNew — optional "+ N" button on the mobile header
  //   newLabel        — label for the new button (default '+')
  function makeDrawer(side, opts) {
    var backdrop    = el('div', {class: 'ui-chat-backdrop'});
    var mobileHdr   = el('div', {class: 'ui-chat-mobile-hdr'});
    var mobileTitle = el('div', {class: 'ui-chat-mobile-title'}, [opts.title || '']);
    function openDrawer()  { side.classList.add('open');    backdrop.classList.add('show'); }
    function closeDrawer() { side.classList.remove('open'); backdrop.classList.remove('show'); }
    backdrop.onclick = closeDrawer;
    mobileHdr.appendChild(el('button', {
      class: 'ui-chat-hamburger', title: opts.hamburgerTitle || 'Menu',
      onclick: openDrawer,
    }, ['☰']));
    mobileHdr.appendChild(mobileTitle);
    if (opts.onNew) {
      mobileHdr.appendChild(el('button', {
        class: 'ui-chat-hamburger', title: opts.newTitle || 'New',
        onclick: function() { opts.onNew(); closeDrawer(); },
      }, [opts.newLabel || '+']));
    }
    return {
      mobileHdr:   mobileHdr,
      backdrop:    backdrop,
      mobileTitle: mobileTitle,
      openDrawer:  openDrawer,
      closeDrawer: closeDrawer,
    };
  }

  // uiLoading(label) — the toolkit's "working on it" mark, for anything that
  // fetches before it can show. A bare "Loading..." cannot be told apart from a
  // hung one, so this moves: the braille spinner, the label, and the seconds
  // once past three. It fades in after 300ms, so a fast load never flashes it.
  // One shared ticker drives every one on the page and stops itself when the
  // last is gone (replaced by the content it was holding the place of).
  var LOADING_FRAMES = '\u280b\u2819\u2839\u2838\u283c\u2834\u2826\u2827\u2807\u280f';
  var loadingTicker = null;
  function tickLoading() {
    var marks = document.querySelectorAll('.ui-loading');
    if (!marks.length) { clearInterval(loadingTicker); loadingTicker = null; return; }
    var now = Date.now();
    var frame = LOADING_FRAMES.charAt(Math.floor(now / 100) % LOADING_FRAMES.length);
    for (var i = 0; i < marks.length; i++) {
      var m = marks[i];
      m.firstChild.textContent = frame;
      var secs = Math.floor((now - (m.__uiT0 || now)) / 1000);
      m.lastChild.textContent = secs >= 3 ? secs + 's' : '';
    }
  }
  // opts.immediate skips the fade, for a button whose label the mark replaces:
  // a button gone blank for 300ms reads as broken, not as fast.
  function uiLoading(label, opts) {
    var mark = el('span', {class: 'ui-loading' + (opts && opts.immediate ? ' now' : ''), role: 'status'}, [
      el('span', {class: 'ui-loading-spin', 'aria-hidden': 'true'}, [LOADING_FRAMES.charAt(0)]),
      el('span', {class: 'ui-loading-label'}, [label || 'Loading']),
      el('span', {class: 'ui-loading-secs'}),
    ]);
    mark.__uiT0 = Date.now();
    if (!loadingTicker) loadingTicker = setInterval(tickLoading, 100);
    return mark;
  }
  window.uiLoading = uiLoading;

  // uiFmtElapsed(secs) - how long work ran or has been running, the one way
  // gohort writes it: "41s", "3m10s", "1h04m". The server writes the same
  // (textutil.Elapsed), so a time a page ticks and a time it was sent never
  // read differently side by side.
  function uiFmtElapsed(secs) {
    var s = Math.max(0, Math.floor(Number(secs) || 0));
    function two(n) { return (n < 10 ? '0' : '') + n; }
    if (s < 60) return s + 's';
    if (s < 3600) return Math.floor(s / 60) + 'm' + two(s % 60) + 's';
    return Math.floor(s / 3600) + 'h' + two(Math.floor(s % 3600 / 60)) + 'm';
  }
  window.uiFmtElapsed = uiFmtElapsed;

  // uiTimeMark(start, end) - how long a piece of work has run, as a mark of
  // its own that never shrinks or fades. A time at the end of a status line
  // was the part faded off, and a time the server wrote went stale between
  // fetches; this one is ticked here, from when the work started. Running (no
  // end): a spinner and the elapsed time. Finished: "took 3m10s · 12m ago".
  // start and end are ISO times or epoch milliseconds; with no usable start
  // the mark is empty. Hover gives the clock times.
  //
  // One shared ticker drives every mark on the page and stops itself when the
  // last is gone. Text changes on its own node, in place: a row that is a
  // link keeps its clicks (WebKit drops a click on text that was replaced).
  var timeTicker = null;
  function timeOf(v) {
    if (v == null || v === '') return 0;
    var t = typeof v === 'number' ? v : new Date(v).getTime();
    return t > 0 ? t : 0; // Go's zero time is before the epoch: unknown
  }
  // Finished work's "ago" has no seconds: a count ticking every second on
  // something that is over reads as something still running.
  function timeAgo(ms) {
    var m = Math.floor(ms / 60000);
    if (m < 1) return 'just now';
    if (m < 60) return m + 'm ago';
    if (m < 1440) return Math.floor(m / 60) + 'h ago';
    return Math.floor(m / 1440) + 'd ago';
  }
  function setTimeText(node, text) { if (node.nodeValue !== text) node.nodeValue = text; }
  function paintTime(m, now) {
    if (m.__uiT1) {
      setTimeText(m.__uiText, 'took ' + uiFmtElapsed((m.__uiT1 - m.__uiT0) / 1000) + ' \u00b7 ' + timeAgo(now - m.__uiT1));
      return;
    }
    setTimeText(m.__uiSpin, LOADING_FRAMES.charAt(Math.floor(now / 100) % LOADING_FRAMES.length));
    setTimeText(m.__uiText, uiFmtElapsed((now - m.__uiT0) / 1000));
  }
  function tickTimes() {
    var marks = document.querySelectorAll('.ui-time');
    if (!marks.length) { clearInterval(timeTicker); timeTicker = null; return; }
    var now = Date.now();
    for (var i = 0; i < marks.length; i++) {
      if (marks[i].__uiT0) paintTime(marks[i], now);
    }
  }
  function uiTimeMark(start, end) {
    var t0 = timeOf(start), t1 = timeOf(end);
    var mark = el('span', {class: 'ui-time' + (t1 ? ' done' : ' running')});
    if (!t0) return mark;
    if (t1 && t1 < t0) t1 = t0;
    mark.__uiT0 = t0;
    mark.__uiT1 = t1;
    mark.__uiText = document.createTextNode('');
    if (!t1) {
      mark.__uiSpin = document.createTextNode('');
      mark.appendChild(el('span', {class: 'ui-time-spin', 'aria-hidden': 'true'}, [mark.__uiSpin]));
    }
    mark.appendChild(mark.__uiText);
    var clock = function(t) { return new Date(t).toLocaleTimeString([], {hour: 'numeric', minute: '2-digit', second: '2-digit'}); };
    mark.title = 'Started ' + clock(t0) + (t1 ? ', ended ' + clock(t1) : '');
    paintTime(mark, Date.now());
    // Running marks spin every frame; finished ones only refresh their
    // "ago", which the same ticker does while any mark is on the page.
    if (!timeTicker) timeTicker = setInterval(tickTimes, 100);
    return mark;
  }
  window.uiTimeMark = uiTimeMark;

  // uiImagePaste(textarea, uploadURL) — pictures into a markdown textarea.
  // Paste a screenshot or drop an image file and it uploads (POST multipart
  // "file" to uploadURL, which answers {markdown}) and lands as markdown where
  // the cursor was. A placeholder holds the spot while it uploads, so typing on
  // does not lose the position, and is removed if the upload fails. Returns
  // {pick()}, a file picker into the same flow: a phone has no screenshot on
  // the clipboard to paste.
  var imagePasteSeq = 0;
  function uiImagePaste(ta, uploadURL) {
    function changed() { ta.dispatchEvent(new Event('input', {bubbles: true})); }
    function insertAt(text) {
      var v = ta.value, start = ta.selectionStart || 0, end = ta.selectionEnd || 0;
      var before = v.substring(0, start), after = v.substring(end);
      // An image is its own paragraph: blank lines around it, not glued
      // to the text the cursor was in.
      var lead = !before ? '' : /\n\n$/.test(before) ? '' : /\n$/.test(before) ? '\n' : '\n\n';
      var trail = !after ? '' : /^\n\n/.test(after) ? '' : /^\n/.test(after) ? '\n' : '\n\n';
      ta.value = before + lead + text + trail + after;
      ta.selectionStart = ta.selectionEnd = (before + lead + text).length;
      changed();
    }
    function replaceToken(token, text) {
      var i = ta.value.indexOf(token);
      if (i < 0) return;
      ta.value = ta.value.slice(0, i) + text + ta.value.slice(i + token.length);
      changed();
    }
    function upload(file) {
      if (!file || !/^image\//.test(file.type || '')) return;
      var token = '![Uploading image ' + (++imagePasteSeq) + '...]()';
      insertAt(token);
      var fd = new FormData();
      fd.append('file', file, file.name || 'image.png');
      fetch(uploadURL, {method: 'POST', credentials: 'same-origin', body: fd})
        .then(function(r) {
          if (!r.ok) return r.text().then(function(t) { throw new Error(t || ('HTTP ' + r.status)); });
          return r.json();
        })
        .then(function(d) { replaceToken(token, (d && d.markdown) || ''); })
        .catch(function(err) {
          replaceToken(token, '');
          window.uiAlert('Could not add the image: ' + ((err && err.message) || err));
        });
    }
    function imageFiles(list) {
      return Array.prototype.filter.call(list || [], function(f) { return f && /^image\//.test(f.type || ''); });
    }
    ta.addEventListener('paste', function(ev) {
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
      files.forEach(upload);
    });
    function dragHasFiles(ev) {
      var types = (ev.dataTransfer && ev.dataTransfer.types) || [];
      return Array.prototype.indexOf.call(types, 'Files') >= 0;
    }
    ta.addEventListener('dragover', function(ev) {
      if (!dragHasFiles(ev)) return;
      ev.preventDefault();
      ta.classList.add('ui-drop-target');
    });
    ta.addEventListener('dragleave', function() { ta.classList.remove('ui-drop-target'); });
    ta.addEventListener('drop', function(ev) {
      ta.classList.remove('ui-drop-target');
      var files = imageFiles(ev.dataTransfer && ev.dataTransfer.files);
      if (!files.length) return;
      ev.preventDefault();
      ta.focus();
      files.forEach(upload);
    });
    return {
      pick: function() {
        var input = document.createElement('input');
        input.type = 'file';
        input.accept = 'image/png,image/jpeg,image/gif,image/webp';
        input.multiple = true;
        input.addEventListener('change', function() { imageFiles(input.files).forEach(upload); });
        input.click();
      },
    };
  }
  window.uiImagePaste = uiImagePaste;

  // makePaneSwitch — on a phone, a panel's panes one at a time behind a switch
  // in its mobile header, instead of stacked into slivers where neither is
  // readable. opts.panes is [{key, label, els: [elements]}], the first shown by
  // default; a pane's elements get .ui-pane-off while another is showing, and
  // that class only hides anything below 700px, so a wider screen shows
  // everything side by side as before.
  //
  // opts.watch {key, el, selector} lights a dot on that pane's tab when the
  // count of selector under el grows while the pane is hidden: a reply landing
  // while you read the other pane. Counted, so a ticking timer cannot light it,
  // and armed only after a first visit, so history loading with the page does
  // not either. Returns {el, show(key)}; mount el in the mobile header.
  function makePaneSwitch(opts) {
    var btns = {}, current = null;
    var watch = opts.watch || null;
    var seen = 0, armed = false;
    var bar = el('div', {class: 'ui-pane-switch', role: 'tablist'});
    function count() { return watch ? watch.el.querySelectorAll(watch.selector).length : 0; }
    function apply(key) {
      current = key;
      opts.panes.forEach(function(p) {
        var on = p.key === key;
        btns[p.key].classList.toggle('active', on);
        btns[p.key].setAttribute('aria-selected', on ? 'true' : 'false');
        (p.els || []).forEach(function(e) { if (e) e.classList.toggle('ui-pane-off', !on); });
      });
      if (watch && key === watch.key) {
        btns[key].classList.remove('unread');
        seen = count();
        armed = true;
      }
    }
    function show(key) {
      apply(key);
      // The pane coming back was display:none and measured nothing; let the
      // full-height sizing run again now that it has a box.
      window.dispatchEvent(new Event('resize'));
    }
    opts.panes.forEach(function(p) {
      var b = el('button', {type: 'button', class: 'ui-pane-switch-btn', role: 'tab'},
        [p.label, el('span', {class: 'ui-pane-switch-dot', 'aria-hidden': 'true'})]);
      b.addEventListener('click', function() { show(p.key); });
      btns[p.key] = b;
      bar.appendChild(b);
    });
    if (watch && window.MutationObserver) {
      new window.MutationObserver(function() {
        var n = count();
        // offsetParent is null only while the watched pane is switched off.
        var hidden = watch.el.offsetParent === null;
        if (armed && hidden && n > seen && current !== watch.key) btns[watch.key].classList.add('unread');
        if (!hidden) seen = n;
      }).observe(watch.el, {childList: true, subtree: true});
    }
    apply(opts.panes[0].key);
    return {el: bar, show: show};
  }

  // makeSideSearch builds the small search input rendered below the
  // sidebar header. Returns the input element. Filters elements
  // matching itemSelector (default '.ui-chat-side-item') under the
  // given list element by matching their textContent.
  function makeSideSearch(sideList, itemSelector) {
    var input = el('input', {
      type: 'search', class: 'ui-chat-side-search',
      placeholder: 'Search...',
      autocomplete: 'off', autocorrect: 'off', spellcheck: 'false',
    });
    var sel = itemSelector || '.ui-chat-side-item';
    // applyFilter re-runs the show/hide pass against the CURRENT rows. Exposed
    // on the input so a list that rebuilds itself (select-mode toggle, bulk
    // delete) can re-apply the active query — otherwise the rebuilt rows come
    // back all-visible and the filter is silently lost.
    function applyFilter() {
      var q = (input.value || '').trim().toLowerCase();
      sideList.querySelectorAll(sel).forEach(function(it) {
        if (!q) { it.style.display = ''; return; }
        var hay = (it.textContent || '').toLowerCase();
        it.style.display = hay.indexOf(q) >= 0 ? '' : 'none';
      });
    }
    input.addEventListener('input', applyFilter);
    input.applyFilter = applyFilter;
    return input;
  }

  // --- auto-refresh ------------------------------------------------------
  // One poller for every component that re-fetches on an interval.
  //
  // Each renderer used to write its own bare setInterval, which has three
  // problems the copies all shared. It never stops, so a dashboard left open in
  // a background tab polls for as long as the tab lives — and a source_script
  // panel's "poll" runs a sandboxed script on the server, sometimes with an
  // outbound fetch behind it, so an unattended tab quietly spends real budget.
  // It never checks whether the last fetch finished, so a slow source stacks
  // requests. And returning to a hidden tab showed stale data until the next
  // tick came round.
  //
  // uiAutoRefresh fixes all three in one place: nothing fires while the page is
  // hidden, a tick is skipped while the previous one is still running, and
  // becoming visible again refreshes immediately rather than waiting out the
  // interval. fn may return a promise; if it does, that is what "still running"
  // means. Returns a stop function.
  function uiAutoRefresh(ms, fn) {
    ms = Number(ms) || 0;
    if (ms <= 0 || typeof fn !== 'function') return function(){};
    var busy = false, stopped = false;
    function tick() {
      if (stopped || busy || document.hidden) return;
      busy = true;
      var done = function(){ busy = false; };
      try {
        var r = fn();
        if (r && typeof r.then === 'function') { r.then(done, done); return; }
      } catch (e) { /* a throwing source must not wedge the poller */ }
      done();
    }
    var timer = setInterval(tick, ms);
    // Catch up on return rather than making the reader wait a full interval for
    // data that was already stale when they looked away.
    function onVisible() { if (!document.hidden) tick(); }
    document.addEventListener('visibilitychange', onVisible);
    return function stop() {
      stopped = true;
      clearInterval(timer);
      document.removeEventListener('visibilitychange', onVisible);
    };
  }
  window.uiAutoRefresh = uiAutoRefresh;

  // --- component renderers ---------------------------------------------
  var components = {};

