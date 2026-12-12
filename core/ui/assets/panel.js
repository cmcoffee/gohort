/* The panel: another page of this deployment opened beside the one you are
   on, in a frame, with its name, "Open full page" and Close along its top.
   One primitive for every host: the dashboard opens a card in it, and the
   desktop app opens a same-origin window.open in it.

   Two halves, one file:
   - window.uiOpenPanel({url, title}) on the page that opens it.
   - The page inside it. A frame the panel made carries data-ui-panel (the
     part of the deployment it opened, its first path segment). A page that
     finds itself in one hides the header a full page needs to find its way
     around (back arrows, title, Live, the bell; the page's own tabs and
     settings stay), and sends a link that leaves its own app to the main
     window rather than into the panel. Its own tabs are its navigation and
     stay in the panel, even to a sibling app (a hub's tabs are several).

   Loaded on its own (/_ui/panel.js) by a page without the runtime, and ahead
   of the runtime by every page that has it. Global and self-contained, so it
   runs once whichever arrives first. */
(function() {
  if (window.uiOpenPanel) return;

  // uiPanelRoot is the part of the deployment url opens: its first path
  // segment, "/agents/" for "/agents/chat?id=1". A page whose path starts
  // there stays in the panel.
  function uiPanelRoot(url, base) {
    var u;
    try { u = new URL(url, base); } catch (e) { return '/'; }
    var seg = u.pathname.split('/')[1] || '';
    return seg ? '/' + seg + '/' : '/';
  }

  // uiPanelKeeps says whether a link from a page in a panel opened at root
  // stays in the panel: it does while it is on this deployment and in that
  // part of it. Anything else is somewhere else, and goes to the main window.
  function uiPanelKeeps(href, here, root) {
    var u, h;
    try { u = new URL(href, here); h = new URL(here); } catch (e) { return true; }
    if (u.origin !== h.origin) return false;
    return (u.pathname + '/').indexOf(root) === 0;
  }

  function addStyle(id, css) {
    if (document.getElementById(id)) return;
    var s = document.createElement('style');
    s.id = id;
    s.textContent = css;
    (document.head || document.documentElement).appendChild(s);
  }

  // Above a page's own sticky bars and menus, below its dialogs (a dialog
  // opened over a panel is the panel's page asking something).
  var panelCSS = [
    '.ui-panel-scrim{position:fixed;inset:0;z-index:100000;background:var(--modal-scrim,rgba(0,0,0,0.45));}',
    '.ui-panel{position:fixed;top:0;right:0;bottom:0;z-index:100001;width:min(64rem,94vw);display:flex;flex-direction:column;',
    '  background:var(--bg-0,#0d1117);color:var(--text,#e6edf3);border-left:1px solid var(--border,#30363d);',
    '  box-shadow:var(--modal-shadow,0 12px 40px rgba(0,0,0,0.6));}',
    '.ui-panel-bar{display:flex;align-items:center;gap:0.5rem;padding:0.35rem 0.5rem 0.35rem 0.9rem;',
    '  padding-top:max(0.35rem,env(safe-area-inset-top));background:var(--bg-1,#161b22);border-bottom:1px solid var(--border,#30363d);}',
    '.ui-panel-title{flex:1;min-width:0;font-weight:600;white-space:nowrap;overflow:hidden;}',
    '.ui-panel-title.cut{-webkit-mask-image:linear-gradient(to right,#000 calc(100% - 1.75em),transparent);',
    '  mask-image:linear-gradient(to right,#000 calc(100% - 1.75em),transparent);}',
    '.ui-panel-btn{flex:none;min-height:2.25rem;min-width:2.25rem;padding:0 0.7rem;border:1px solid var(--border,#30363d);',
    '  border-radius:var(--btn-radius,6px);background:var(--bg-2,#21262d);color:var(--text,#e6edf3);font:inherit;cursor:pointer;}',
    '.ui-panel-btn:hover{border-color:var(--accent,#58a6ff);}',
    // Close is an icon, not a third button competing with the others.
    '.ui-panel-close{padding:0;font-size:1.1rem;line-height:1;border-color:transparent;background:transparent;color:var(--text-mute,#8b949e);}',
    '.ui-panel-close:hover{border-color:transparent;background:var(--bg-2,#21262d);color:var(--text,#e6edf3);}',
    '.ui-panel iframe{flex:1;width:100%;border:0;background:var(--bg-0,#0d1117);}',
    // Hidden until its page has loaded: a frame paints its blank document
    // white first, a flash on a dark page.
    '.ui-panel iframe.loading{visibility:hidden;}',
    '.ui-panel-wait{position:absolute;left:0;right:0;top:45%;text-align:center;color:var(--text-dim,#8b949e);pointer-events:none;}',
    // One item opens in the middle, as a dialog does; the whole screen on a
    // phone, as the side panel does.
    // It rises into place over a scrim that fades in, rather than appearing
    // all at once; its bar is part of it, not a strip laid across its top.
    '.ui-panel.ui-panel-center{top:50%;left:50%;right:auto;bottom:auto;transform:translate(-50%,-50%);',
    '  width:min(60rem,calc(100vw - 2rem));height:min(50rem,calc(100dvh - 2rem));',
    '  border:1px solid color-mix(in srgb,var(--border,#30363d) 80%,transparent);border-radius:var(--modal-radius,10px);overflow:hidden;',
    '  box-shadow:0 24px 64px rgba(0,0,0,0.45),0 2px 8px rgba(0,0,0,0.25);animation:ui-panel-rise .18s ease-out;}',
    '.ui-panel-center .ui-panel-bar{padding:0.6rem 0.55rem 0.6rem 1.15rem;padding-top:max(0.6rem,env(safe-area-inset-top));',
    '  background:var(--bg-0,#0d1117);border-bottom-color:color-mix(in srgb,var(--border,#30363d) 60%,transparent);}',
    '.ui-panel-center .ui-panel-title{font-size:1.05rem;}',
    '.ui-panel-scrim{animation:ui-panel-fade .18s ease-out;}',
    '@keyframes ui-panel-fade{from{opacity:0;}}',
    '@keyframes ui-panel-rise{from{opacity:0;transform:translate(-50%,calc(-50% + 0.75rem)) scale(0.985);}}',
    '@media (max-width:700px){.ui-panel{width:100vw;border-left:0;box-shadow:none;}.ui-panel-scrim{display:none;}',
    '  .ui-panel.ui-panel-center{top:0;left:0;transform:none;width:100vw;height:100%;border:0;border-radius:0;box-shadow:none;animation:ui-panel-fade .18s ease-out;}}',
    '@media (prefers-reduced-motion:reduce){.ui-panel,.ui-panel-scrim{animation:none !important;}}'
  ].join('\n');

  var current = null;

  // uiOpenPanel opens url beside this page. opts: {url, title, item, go}; a bare
  // string is the url. Without a title the panel shows the page's own.
  // item: the panel shows one thing (a run, a request), not an app to move
  // around in. It opens in the middle, as a dialog does, with no app tabs
  // and no "Open full page": the page holds nothing more. Without it the
  // panel is at the side with both, the way around a hub opened from its
  // card. go: {url, label}, a button that leaves this page for url: what is
  // doing the work the panel shows (the agent, the app), which is not in it.
  // One panel at a time: opening another closes the first. Closing only
  // closes the view: work the page started carries on on the server, as it
  // does when you leave a page, and opening it again rejoins it.
  window.uiOpenPanel = function(opts) {
    if (typeof opts === 'string') opts = {url: opts};
    opts = opts || {};
    if (!opts.url) return null;
    if (current) current.close();
    addStyle('ui-panel-style', panelCSS);

    var scrim = document.createElement('div');
    scrim.className = 'ui-panel-scrim';
    var panel = document.createElement('div');
    panel.className = opts.item ? 'ui-panel ui-panel-center' : 'ui-panel';
    panel.setAttribute('role', 'dialog');
    panel.setAttribute('aria-modal', 'true');

    var bar = document.createElement('div');
    bar.className = 'ui-panel-bar';
    var title = document.createElement('div');
    title.className = 'ui-panel-title';
    function setTitle(text) {
      title.textContent = text || '';
      title.title = text || '';
      panel.setAttribute('aria-label', text || 'Panel');
      title.classList.toggle('cut', title.scrollWidth > title.clientWidth);
    }
    var full = document.createElement('button');
    full.type = 'button';
    full.className = 'ui-panel-btn';
    full.textContent = 'Open full page';
    var close = document.createElement('button');
    close.type = 'button';
    close.className = 'ui-panel-btn ui-panel-close';
    close.title = 'Close (Esc)';
    close.setAttribute('aria-label', 'Close');
    close.textContent = '✕';
    bar.appendChild(title);
    if (opts.go && opts.go.url) {
      var go = document.createElement('button');
      go.type = 'button';
      go.className = 'ui-panel-btn ui-panel-go';
      go.textContent = opts.go.label || 'Go to it';
      go.addEventListener('click', function() { location.href = opts.go.url; });
      bar.appendChild(go);
    }
    if (!opts.item) bar.appendChild(full);
    bar.appendChild(close);

    var frame = document.createElement('iframe');
    frame.setAttribute('data-ui-panel', uiPanelRoot(opts.url, location.href));
    if (opts.item) frame.setAttribute('data-ui-panel-item', '');
    frame.className = 'loading';
    frame.src = opts.url;
    panel.appendChild(bar);
    panel.appendChild(frame);
    // Alive while it loads, then shown.
    var wait = document.createElement('div');
    wait.className = 'ui-panel-wait';
    var frames = '\u280b\u2819\u2839\u2838\u283c\u2834\u2826\u2827\u2807\u280f', tick = 0;
    wait.textContent = frames.charAt(0) + ' Loading';
    var spin = setInterval(function() { tick = (tick + 1) % frames.length; wait.textContent = frames.charAt(tick) + ' Loading'; }, 100);
    panel.appendChild(wait);
    function shown() {
      clearInterval(spin);
      frame.className = '';
      if (wait.parentNode) wait.parentNode.removeChild(wait);
    }
    frame.addEventListener('load', shown);

    // Where the panel's page is now, which is not where it opened once its
    // own links have moved it.
    function here() {
      try {
        var h = frame.contentWindow.location.href;
        if (h && h.indexOf('about:') !== 0) return h;
      } catch (e) {}
      return opts.url;
    }
    frame.addEventListener('load', function() {
      if (opts.title) return;
      var t = '';
      try { t = frame.contentDocument.title; } catch (e) {}
      setTitle(t);
    });
    full.addEventListener('click', function() { location.href = here(); });

    var root = document.documentElement;
    var overflow = root.style.overflow;
    function onKey(e) { if (e.key === 'Escape') handle.close(); }
    var handle = {
      frame: frame,
      close: function() {
        if (current !== handle) return;
        current = null;
        clearInterval(spin);
        document.removeEventListener('keydown', onKey);
        if (scrim.parentNode) scrim.parentNode.removeChild(scrim);
        if (panel.parentNode) panel.parentNode.removeChild(panel);
        root.style.overflow = overflow;
      }
    };
    close.addEventListener('click', handle.close);
    scrim.addEventListener('click', handle.close);
    document.addEventListener('keydown', onKey);
    var host = document.body || root;
    host.appendChild(scrim);
    host.appendChild(panel);
    root.style.overflow = 'hidden';
    setTitle(opts.title || '');
    current = handle;
    close.focus();
    return handle;
  };

  // The page inside a panel.
  var openedAt = '', item = false;
  try {
    openedAt = (window.frameElement && window.frameElement.getAttribute('data-ui-panel')) || '';
    item = !!openedAt && window.frameElement.hasAttribute('data-ui-panel-item');
  } catch (e) {}
  if (!openedAt) return;
  document.documentElement.classList.add('ui-in-panel');
  if (item) document.documentElement.classList.add('ui-panel-item');
  addStyle('ui-in-panel-style', [
    'html.ui-in-panel .ui-back-group,html.ui-in-panel .ui-page-mark,html.ui-in-panel .ui-page-title,',
    'html.ui-in-panel .ui-live-pill-wrap,html.ui-in-panel .ui-bell-wrap{display:none !important;}',
    'html.ui-in-panel .ui-page-header-left:not(:has(.ui-page-icons)){display:none;}',
    'html.ui-in-panel .ui-page-header:not(:has(.ui-page-icons,.ui-page-tabs)){display:none;}',
    'html.ui-panel-item .ui-page-tabs,html.ui-panel-item .ui-page-tabs-menu{display:none !important;}',
    'html.ui-panel-item .ui-page-header:not(:has(.ui-page-icons)){display:none;}'
  ].join('\n'));
  // A plain click on a link that leaves this page's own app takes the main
  // window there: the app the panel is showing now, which a tab may have
  // moved it to. The page's tabs, modified clicks, links into another window,
  // downloads, and links the page handles itself are left alone.
  document.addEventListener('click', function(ev) {
    if (ev.defaultPrevented || ev.button !== 0) return;
    if (ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey) return;
    var a = ev.target && ev.target.closest && ev.target.closest('a[href]');
    if (!a || a.hasAttribute('download')) return;
    var target = a.getAttribute('target');
    if (target && target !== '_self') return;
    var raw = a.getAttribute('href') || '';
    if (!raw || raw.charAt(0) === '#' || /^javascript:/i.test(raw)) return;
    if (a.closest('.ui-page-tabs')) return;
    if (uiPanelKeeps(a.href, location.href, uiPanelRoot(location.href, location.href))) return;
    ev.preventDefault();
    window.top.location.href = a.href;
  });
})();
