
  function mountComponent(cfg, parent, ctx) {
    if (!cfg) return;
    var fn = components[cfg.type];
    if (!fn) {
      parent.appendChild(el('div', {class: 'ui-card', text: 'Unknown component: ' + cfg.type}));
      return;
    }
    // ctx is the parent record (when mounted inside an Expand) — lets
    // nested components read the row data without a redundant fetch.
    parent.appendChild(fn(cfg, ctx));
  }

  // Public entry so app-specific JS (client actions, modals) can mount a
  // declared component into any host — e.g. drop a chip_picker into a
  // uiOpenSimpleModal body instead of hand-rolling the DOM.
  window.uiMountComponent = mountComponent;

  // --- Pull-to-refresh: shared across all Tables on the page -----------
  var ptrCallbacks = [];
  function setupPTR(cb) { ptrCallbacks.push(cb); }
  (function() {
    var indicator = el('div', {class: 'ui-ptr'}, [el('span', {class: 'ui-spinner'}), 'Refreshing...']);
    document.body.appendChild(indicator);
    var startY = 0, pulling = false, triggered = false;
    var THRESHOLD = 70;
    document.addEventListener('touchstart', function(e) {
      if (window.scrollY > 0) { pulling = false; return; }
      startY = e.touches[0].clientY; pulling = true; triggered = false;
    }, {passive: true});
    document.addEventListener('touchmove', function(e) {
      if (!pulling) return;
      var dy = e.touches[0].clientY - startY;
      if (dy > THRESHOLD && !triggered) {
        triggered = true; indicator.classList.add('show');
      }
    }, {passive: true});
    document.addEventListener('touchend', function() {
      if (triggered) {
        ptrCallbacks.forEach(function(cb){ cb(); });
        setTimeout(function(){ indicator.classList.remove('show'); }, 600);
      }
      pulling = false; triggered = false;
    }, {passive: true});
  })();

  // --- Viewport measurement --------------------------------------------
  // Full-height panels (chat, agent, workbench, article/code editor) size
  // themselves as "the viewport minus the page chrome". They used to subtract
  // a hardcoded guess for that chrome — 70px on desktop, 120px on mobile —
  // and the guess is wrong on a phone: a 44px tap-target back link plus the
  // root's top and bottom padding plus the home-indicator safe area add up
  // past 120px, so the page overflowed by a dozen-odd pixels and the composer
  // sat just below the fold. That's the "input is too low" feel.
  //
  // Measure it instead. Two custom properties on <html>:
  //   --ui-chrome-h  real height of the page header + #ui-root's vertical
  //                  padding, i.e. everything a full-height panel shares the
  //                  viewport with.
  //   --ui-vh        the height actually visible right now. visualViewport
  //                  tracks the on-screen keyboard, so opening it shrinks the
  //                  panel rather than shoving the composer under the keys.
  //
  // The CSS keeps the old constants as var() fallbacks, so the first paint —
  // before this runs — looks exactly like it does today.
  function syncViewport() {
    var st = document.documentElement.style;
    var chrome = 0;
    var hdr = document.querySelector('.ui-page-header');
    if (hdr) chrome += hdr.getBoundingClientRect().height;
    var root = document.getElementById('ui-root');
    if (root) {
      var cs = getComputedStyle(root);
      chrome += (parseFloat(cs.paddingTop) || 0) + (parseFloat(cs.paddingBottom) || 0);
    }
    // Pinch-zoom also shrinks visualViewport. Sizing to it then would collapse
    // the panel to the zoomed window, so only trust it at natural scale.
    var vv = window.visualViewport;
    var vh = (vv && vv.scale && vv.scale <= 1.01) ? vv.height : window.innerHeight;
    // Round AWAY from a fit — ceil the chrome, floor the viewport — so a
    // fractional device pixel can only ever leave a hairline gap under the
    // panel, never overflow the page and start the scroll that put the
    // composer out of reach in the first place.
    st.setProperty('--ui-chrome-h', Math.ceil(chrome) + 'px');
    st.setProperty('--ui-vh', Math.floor(vh) + 'px');
    fitFullHeightPanels(vh);
    fitFillFrames(vh);
  }
  // fitFillFrames sizes each filling frame (Frame.Fill) to the room left below
  // its own top, the way fitFullHeightPanels measures a panel. Unlike a panel
  // it goes both ways: the frame's height is this measurement and nothing
  // else, so there is no CSS height to fall back on, and a phone keyboard
  // that closes, or a phone turned on its side, has to give the room back.
  function fitFillFrames(vh) {
    var frames = document.querySelectorAll('.ui-frame-fill > iframe');
    for (var i = 0; i < frames.length; i++) {
      var f = frames[i];
      var top = f.getBoundingClientRect().top + (window.scrollY || window.pageYOffset || 0);
      f.style.height = Math.max(320, Math.floor(vh - top - 8)) + 'px';
    }
  }
  // A full-height panel measures its OWN top instead of trusting the chrome
  // figure above.
  //
  // --ui-chrome-h counts the page header and #ui-root's padding, which is the
  // whole story on an app page. It is not the whole story inside ADMIN, where a
  // section renders below a nav and a section heading that are neither. The
  // panel then asks for more height than the page has left, overflows the
  // window, and the composer pinned to its bottom edge ends up below the fold:
  // the reported "you have to scroll down to reach the input".
  //
  // Measuring the element settles it for any host, because where the panel
  // actually starts already accounts for everything above it, named or not.
  // Document-space top (rect + scroll) on purpose: the question is whether the
  // panel fits with the page unscrolled, and reading a viewport-relative top
  // while the page is scrolled would feed the overflow back in as more height.
  //
  // SHRINK ONLY. If this measurement is ever wrong in the growing direction it
  // is ignored, so the worst case is the CSS height that was there before
  // rather than a new overflow of our own making.
  function fitFullHeightPanels(vh) {
    var panels = document.querySelectorAll('.ui-tw');
    for (var i = 0; i < panels.length; i++) {
      var p = panels[i];
      var top = p.getBoundingClientRect().top + (window.scrollY || window.pageYOffset || 0);
      // Leave the gutter the page would have had below the panel.
      var avail = Math.floor(vh - top - 8);
      if (avail < 320) continue;              // too small to be a real measurement
      if (avail >= p.offsetHeight) continue;  // already fits; do not grow it
      p.style.height = avail + 'px';
    }
  }
  // Coalesce bursts (a keyboard opening fires several resizes) into one pass
  // on the next frame — the measurement reads layout, so batching it keeps
  // the read out of the middle of the browser's own resize work.
  var vpPending = false;
  function scheduleViewportSync() {
    if (vpPending) return;
    vpPending = true;
    requestAnimationFrame(function() { vpPending = false; syncViewport(); });
  }
  window.uiSyncViewport = scheduleViewportSync;
  (function() {
    window.addEventListener('resize', scheduleViewportSync);
    window.addEventListener('orientationchange', scheduleViewportSync);
    if (window.visualViewport) {
      window.visualViewport.addEventListener('resize', scheduleViewportSync);
    }
  })();

  // --- Page mount ------------------------------------------------------
  // --- in-page history depth ------------------------------------------------
  //
  // A page's own sub-navigation lives in the history stack too. The section
  // rail addresses each section with a hash so a link can carry someone
  // straight to one, and every such move is an entry. That is right for the
  // BROWSER's back button, which means "undo my last step" and should walk
  // those sections.
  //
  // It is wrong for the header arrow, which means "leave this page". Retracing
  // blindly made the arrow step through the sub-menu the reader had just been
  // using, several presses before it did the one thing it is labelled for.
  //
  // So each in-page entry carries a COUNT of how many of them are behind it,
  // stored in the history entry itself rather than in a variable. State travels
  // with the entry, so the number stays correct after the reader has used the
  // browser's own back and forward buttons — which a counter kept on the side
  // cannot, because nothing tells it which direction they went.
  var uiLastPageDepth = 0;

  function uiPageDepth() {
    if (!window.history) return 0;
    var st = history.state;
    if (st && typeof st.ui_page_depth === 'number') {
      uiLastPageDepth = st.ui_page_depth;
      return st.ui_page_depth;
    }
    // Unlabelled, so answer zero — but do NOT forget what we last knew. An
    // entry somebody else pushed is about to be stamped relative to that
    // number, and reading it first must not be what destroys it.
    return 0;
  }

  // uiPushPageStep records one in-page move. Falls back to a plain hash set
  // where pushState is unavailable or refused: the section still opens and the
  // URL still addresses it, and the header arrow degrades to walking the trail
  // rather than to doing nothing.
  function uiPushPageStep(hash) {
    if (window.history && history.pushState) {
      try {
        history.pushState({ui_page_depth: uiPageDepth() + 1}, '', '#' + hash);
        uiLastPageDepth++;
        return;
      } catch (_) {}
    }
    window.location.hash = hash;
  }

  // uiStampPageStep labels an entry somebody ELSE pushed — a hash link inside
  // the content rather than a rail click. Unlabelled it reads as depth 0, and
  // the header arrow would land on the previous SECTION believing it was the
  // previous page.
  function uiStampPageStep() {
    if (!window.history || !history.replaceState) return;
    var st = history.state;
    if (st && typeof st.ui_page_depth === 'number') {
      uiLastPageDepth = st.ui_page_depth;
      return;
    }
    uiLastPageDepth++;
    try {
      history.replaceState({ui_page_depth: uiLastPageDepth}, '');
    } catch (_) {}
  }

  // uiArrivedFromInsideTheApp reports whether this page was reached by following
  // a link from another page of this same deployment — the condition under which
  // walking history backwards lands somewhere the user recognises.
  //
  // Two signals, and both are needed. history.length alone counts entries this
  // tab has accumulated for ANY site, so a tab that visited three other sites
  // before landing here by bookmark would claim a trail that leads out of the
  // app. document.referrer alone is empty on a reload of a page that WAS reached
  // by a link in some browsers, and is stripped entirely under a strict referrer
  // policy — so on its own it would quietly disable the whole behaviour rather
  // than fail loudly. Requiring both keeps the fallback honest: when we cannot
  // tell, the declared parent wins, which is exactly the old behaviour.
  function uiArrivedFromInsideTheApp() {
    if (!window.history || history.length <= 1) return false;
    var ref = document.referrer || '';
    if (!ref) return false;
    try {
      return new URL(ref, location.href).origin === location.origin;
    } catch (_) {
      return false;
    }
  }

  // renderPageBody draws a declared page's TABS and SECTIONS into any host.
  //
  // Extracted from mount(), which could only ever draw into #ui-root. A page
  // is a declaration, and there is no reason the only place it can appear is
  // a document of its own: an app wanting one of its pages inside a panel had
  // to either rebuild the surface by hand or embed a frame and inherit a
  // second document's worth of problems.
  //
  // Takes the host so the caller decides where. mount() passes #ui-root and
  // the page renders exactly as before; an overlay passes its own element and
  // gets the same tabs, the same sections, the same components.
  //
  // What stays in mount() is what belongs to a DOCUMENT rather than a page:
  // the header, the live menu, the footer. A host that already has those does
  // not want a second set.

  // The glyphs a nav entry may name as its icon, drawn as the bell is (64
  // units, filled, currentColor), so they sit the same on every platform.
  var uiNavGlyphs = {
    settings: ['M26.9 10.6 L27.7 3.3 L36.3 3.3 L37.1 10.6 L43.5 13.2 L49.2 8.7 L55.3 14.8 L50.8 20.5 L53.4 26.9 L60.7 27.7 L60.7 36.3 L53.4 37.1 L50.8 43.5 L55.3 49.2 L49.2 55.3 L43.5 50.8 L37.1 53.4 L36.3 60.7 L27.7 60.7 L26.9 53.4 L20.5 50.8 L14.8 55.3 L8.7 49.2 L13.2 43.5 L10.6 37.1 L3.3 36.3 L3.3 27.7 L10.6 26.9 L13.2 20.5 L8.7 14.8 L14.8 8.7 L20.5 13.2Z M32 22A10 10 0 1 0 32 42A10 10 0 1 0 32 22Z']
  };
  function uiNavGlyph(name) {
    var paths = uiNavGlyphs[name];
    if (!paths) return null;
    var ns = 'http://www.w3.org/2000/svg';
    var svg = document.createElementNS(ns, 'svg');
    svg.setAttribute('viewBox', '0 0 64 64');
    svg.setAttribute('class', 'ui-page-icon-glyph');
    svg.setAttribute('fill', 'currentColor');
    svg.setAttribute('fill-rule', 'evenodd');
    svg.setAttribute('aria-hidden', 'true');
    paths.forEach(function(d) {
      var path = document.createElementNS(ns, 'path');
      path.setAttribute('d', d);
      svg.appendChild(path);
    });
    return svg;
  }

  // navIcons is the page's nav entries that carry an icon, as controls just
  // right of the page's title, the size of the bell: the glyph with
  // its label written beside it. Null when there are none. An icon the
  // runtime does not draw leaves the label alone.
  function navIcons(cfg) {
    var items = (cfg.nav || []).filter(function(it) { return it.icon; });
    if (!items.length) return null;
    var box = el('div', {class: 'ui-page-icons'});
    items.forEach(function(it) {
      var kids = [];
      // The glyph alone, its label the tooltip; a glyph the runtime does
      // not draw leaves the label written instead.
      var glyph = uiNavGlyph(it.icon);
      if (glyph) kids.push(glyph);
      else kids.push(el('span', {class: 'ui-page-icon-label'}, [it.label || '']));
      var a = el('a', {
        class: 'ui-page-icon' + (it.active ? ' active' : ''),
        href: it.url || '#', title: it.label || '', 'aria-label': it.label || ''
      }, kids);
      if (it.action) {
        a.setAttribute('role', 'button');
        a.addEventListener('click', function(ev) {
          ev.preventDefault();
          var fn = window.UIClientActions && window.UIClientActions[it.action];
          if (typeof fn === 'function') fn({button: a, nav: it});
        });
      }
      box.appendChild(a);
    });
    return box;
  }

  // navStrip renders Page.Nav — the shared page menu for a multi-page app,
  // active page highlighted — or null when a page declares none. The tabs that
  // fit stay on the row; the rest fold into a More menu at its end.
  //
  // Belongs to the page HEADER and is laid out as a column of its grid, so it
  // has one caller. See renderPageBody for why a body rendering does not get
  // to borrow it.
  function navStrip(cfg) {
    // An entry with an icon is a control at the bar's end (navIcons), not a
    // tab.
    var items = (cfg.nav || []).filter(function(it) { return !it.icon; });
    if (!items.length) return null;
    var tabs = el('nav', {class: 'ui-page-tabs'});
    var current = null, links = [];
    items.forEach(function(it) {
      var a = el('a', {
        class: 'ui-page-tab' + (it.active ? ' active' : ''),
        href: it.url || '#',
      }, [it.label || '']);
      // An entry that runs a browser-side action (uiRegisterClientAction)
      // instead of going somewhere: the app's handler opens its dialog.
      if (it.action) {
        a.setAttribute('role', 'button');
        a.addEventListener('click', function(ev) {
          ev.preventDefault();
          var fn = window.UIClientActions && window.UIClientActions[it.action];
          if (typeof fn === 'function') fn({button: a, nav: it});
        });
      }
      if (it.active) current = a;
      links.push(a);
      tabs.appendChild(a);
    });
    // A row that scrolled hid its last tabs past the edge, with only a fade
    // to say they were there. So the tabs that do not fit move into a menu
    // behind a More button, last first, and the page you are on is never one
    // of them: the row still says where you are. The tabs themselves move
    // (not copies), and every one is back in the row before each fit.
    var more = el('button', {type: 'button', class: 'ui-page-tab ui-page-tab-more', 'aria-haspopup': 'menu'},
      ['More', el('span', {class: 'ui-page-tab-caret', 'aria-hidden': 'true'}, ['\u25BE'])]);
    // menu holds the tabs that moved, open or not; the dropdown (closed by a
    // click elsewhere, Escape or a pick) puts it in its box when it opens.
    var menu = el('div', {class: 'ui-page-tabs-items'});
    more.style.display = 'none';
    tabs.appendChild(more);
    var anchor = window.uiDropdown ? window.uiDropdown(more, {align: 'right', label: 'More pages',
      className: 'ui-page-tabs-menu', fill: function(box) { box.appendChild(menu); }}) : null;
    var width = -1;
    function fit() {
      // Hidden or not yet laid out measures zero: wait for a width.
      if (!anchor || !tabs.clientWidth || tabs.clientWidth === width) return;
      width = tabs.clientWidth;
      anchor.close();
      links.forEach(function(a) { tabs.insertBefore(a, more); });
      more.style.display = 'none';
      if (tabs.scrollWidth <= tabs.clientWidth) return;
      more.style.display = '';
      for (var i = links.length - 1; i >= 0 && tabs.scrollWidth > tabs.clientWidth; i--) {
        if (links[i] !== current) menu.insertBefore(links[i], menu.firstChild);
      }
    }
    // The row's width is set by the header, not by the tabs in it, so moving
    // them does not set this off again.
    if (window.ResizeObserver) new window.ResizeObserver(fit).observe(tabs);
    window.addEventListener('resize', fit);
    if (document.fonts && document.fonts.ready) document.fonts.ready.then(function() { width = -1; fit(); });
    // Without a menu to fold into, the row scrolls sideways as it always has.
    if (window.uiEdgeFade) window.uiEdgeFade(tabs);
    if (window.uiRevealInRow) window.uiRevealInRow(tabs, current);
    return tabs;
  }

  function renderPageBody(cfg, root) {
    // Page.Nav is deliberately NOT drawn here.
    //
    // It was, briefly, so that a link only the nav carried would exist on a
    // page read as a panel. That was wrong twice over: Nav is usually the
    // whole HUB menu, which the host surface is already showing, so it arrived
    // as a second copy of navigation the reader had; and .ui-page-tabs is laid
    // out for a column of the header GRID, so in ordinary body flow it drew on
    // top of whatever was beneath it.
    //
    // A page that needs a route out of itself from inside a panel puts it in a
    // SECTION, where both renderings draw it and it sits in the layout instead
    // of over it. See FormField Type "link".
    var inGrid = !!cfg.grid;
    var tabbed = !!cfg.tabbed;
    var sectionsHost = root;        // non-tabbed host
    var groupHosts = {};            // group name -> mount host (tabbed)
    var secNav = !!cfg.section_nav; // left-rail sub-nav of a group's sections
    // buildSecNav renders a left rail of section titles into mountEl; one
    // section is shown at a time. Each section stashes its own mount host
    // (s.__host) so hostForSection routes to the right sub-panel. Used both
    // inside a tab (a group's sections) and at page level on a non-tabbed page
    // (all sections form a single rail).
    // secnavSlug names a section for the URL: "Try it" → "try-it". The
    // same transform any server code linking INTO a page must apply
    // (see Go's ui.SectionSlug), which is what makes a graph node or a
    // shared link able to say "#verify" and land on the verify section.
    function secnavSlug(title) {
      return String(title || '').toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '');
  }
  // groupSlug is the slug of the tab this rail sits on (undefined for a
  // page-level rail), so a "#<tab>/<section>" address is answered only by the
  // rail on the tab it names (see ui.SectionOnTab).
  function buildSecNav(mountEl, secs, groupSlug) {
    var rail = el('div', {class: 'ui-secnav-rail'});
    var content = el('div', {class: 'ui-secnav-content'});
    mountEl.appendChild(el('div', {class: 'ui-secnav'}, [rail, content]));
    // A phone lays the rail out as one row that scrolls sideways.
    if (window.uiEdgeFade) window.uiEdgeFade(rail);
    var subPanels = [], items = [], slugs = [], lastGroup = '';
    function activate(si) {
      for (var k = 0; k < subPanels.length; k++) subPanels[k].classList.toggle('ui-tab-hidden', k !== si);
      for (var m = 0; m < items.length; m++) items[m].classList.toggle('active', m === si);
      // On a phone the rail is one sideways-scrolling row; keep the open
      // section in view there (a deep link can open one past the edge).
      if (items[si] && rail.scrollWidth > rail.clientWidth && items[si].scrollIntoView) {
        items[si].scrollIntoView({block: 'nearest', inline: 'nearest'});
      }
    }
    secs.forEach(function(s, si) {
      var sp = el('div', {class: 'ui-secnav-panel' + (si === 0 ? '' : ' ui-tab-hidden')});
      if (inGrid) { var sg = el('div', {class: 'ui-section-grid'}); sp.appendChild(sg); s.__host = sg; }
      else { s.__host = sp; }
      content.appendChild(sp);
      subPanels.push(sp);
      slugs.push(secnavSlug(s.title));
      // A page-level rail whose sections name a group says where each group
      // starts, so a long list reads as a few parts rather than one run of
      // entries. On a tabbed page the group is the tab, so a rail inside a
      // tab (groupSlug set) has nothing to add.
      if (groupSlug == null && s.group && s.group !== lastGroup) {
        rail.appendChild(el('div', {class: 'ui-secnav-group'}, [s.group]));
      }
      lastGroup = s.group || '';
      var ib = el('button', {type: 'button', class: 'ui-secnav-item' + (si === 0 ? ' active' : '')}, [s.title || ('Section ' + (si + 1))]);
      // Nesting: a rail whose sections are not a flat list says so.
      // Two entries that are ALTERNATIVES read exactly like two in
      // sequence otherwise, which is the distinction such a list most
      // needs to make.
      if (s.indent > 0) {
        ib.classList.add('nested');
        ib.style.paddingLeft = (0.75 + s.indent * 0.85) + 'rem';
      }
      ib.addEventListener('click', function() {
        activate(si);
        // The hash is the address of the open section, so a link can carry
        // someone to it and the browser's Back walks the trail. Pushed with
        // a depth on it so the header arrow can step over the whole trail at
        // once — see uiPushPageStep.
        if (slugs[si]) uiPushPageStep(slugs[si]);
      });
      items.push(ib);
      rail.appendChild(ib);
    });
    // Deep-linking: land on (or be sent to) #<slug>. hashchange covers
    // both a link clicked INSIDE the page (a graph node) and the back
    // button walking earlier sections.
    function activateHash() {
      var want = window.location.hash.replace(/^#/, '');
      var slash = want.indexOf('/');
      if (slash >= 0) {
        // Another tab's address is not this rail's to answer: acting on it
        // would quietly move this rail to a same-titled section of its own.
        if (groupSlug != null && secnavSlug(want.slice(0, slash)) !== groupSlug) return;
        want = want.slice(slash + 1);
      }
      if (!want) { if (slash < 0) activate(0); return; }
      var si = slugs.indexOf(secnavSlug(want));
      if (si >= 0) activate(si);
    }
    window.addEventListener('hashchange', function() {
      activateHash();
      uiStampPageStep();
    });
    activateHash();
    // Landing on #<slug> directly is depth zero: it is where this reader
    // started, so the header arrow leaves the page rather than clearing the
    // hash first.
    uiPageDepth();
  }
  if (tabbed) {
    var order = [], seenG = {}, secByGroup = {};
    (cfg.sections || []).forEach(function(s) {
      var g = s.group || 'General';
      if (!seenG[g]) { seenG[g] = true; order.push(g); secByGroup[g] = []; }
      secByGroup[g].push(s);
    });
    var tabbar = el('div', {class: 'ui-tabbar'});
    root.appendChild(tabbar);
    if (window.uiEdgeFade) window.uiEdgeFade(tabbar);
    var panels = [];
    // initial_tab opens the page on a tab by its name, for a shortcut that
    // means one part of the page (the first tab otherwise).
    var first = Math.max(0, order.indexOf(cfg.initial_tab || ''));
    var activeTab = first;
    var tabButtons = [];
    function selectTab(idx) {
      activeTab = idx;
      for (var i = 0; i < panels.length; i++) panels[i].classList.toggle('ui-tab-hidden', i !== idx);
      for (var j = 0; j < tabButtons.length; j++) tabButtons[j].classList.toggle('active', j === idx);
      // A phone's tab bar scrolls sideways: keep the open tab in view.
      if (window.uiRevealInRow) window.uiRevealInRow(tabbar, tabButtons[idx]);
    }
    // Which tabs hold a section of each slug, so #<slug> can reach a section
    // on ANOTHER tab. Each tab's rail already answers the hash for its own
    // sections; without this the answer was given on a hidden tab and the
    // link appeared to do nothing. A slug the open tab holds keeps it open.
    var tabsBySlug = {}, tabBySlug = {};
    order.forEach(function(g, idx) {
      tabBySlug[secnavSlug(g)] = idx;
      secByGroup[g].forEach(function(s) {
        var sl = secnavSlug(s.title);
        if (!sl) return;
        (tabsBySlug[sl] = tabsBySlug[sl] || []).push(idx);
      });
    });
    function tabForHash() {
      var raw = window.location.hash.replace(/^#/, '');
      var slash = raw.indexOf('/');
      if (slash >= 0) {
        // "#<tab>/<section>" names its tab, so there is nothing to guess.
        var ti = tabBySlug[secnavSlug(raw.slice(0, slash))];
        if (ti != null && ti !== activeTab) selectTab(ti);
        return;
      }
      var want = secnavSlug(raw);
      var tabs = want && tabsBySlug[want];
      if (!tabs || tabs.indexOf(activeTab) >= 0) return;
      selectTab(tabs[0]);
    }
    order.forEach(function(g, idx) {
      var panel = el('div', {class: 'ui-tabpanel' + (idx === first ? '' : ' ui-tab-hidden')});
      if (secNav && secByGroup[g].length > 1) {
        buildSecNav(panel, secByGroup[g], secnavSlug(g));
      } else {
        var host = panel;
        if (inGrid) { host = el('div', {class: 'ui-section-grid'}); panel.appendChild(host); }
        groupHosts[g] = host;
      }
      panels.push(panel);
      var btn = el('button', {type: 'button', class: 'ui-tab' + (idx === first ? ' active' : '')}, [g]);
      btn.addEventListener('click', function() { selectTab(idx); });
      tabButtons.push(btn);
      tabbar.appendChild(btn);
      root.appendChild(panel);
    });
    window.addEventListener('hashchange', tabForHash);
    tabForHash();
  } else if (secNav && (cfg.sections || []).length > 1) {
    // Page-level side-nav: no top tabs (a single conceptual area), just one
    // rail of all sections. Fits a flat management surface better than a long
    // scroll of stacked panels.
    buildSecNav(root, cfg.sections || []);
  } else if (inGrid) {
    sectionsHost = el('div', {class: 'ui-section-grid'});
    root.appendChild(sectionsHost);
  }
  // bareSectionHead writes a no-chrome section's title/subtitle above its
  // body. No card, no padding, no wrapper around the body — the panel keeps
  // managing its own layout, which is the whole reason it asked for
  // no_chrome; it just stops being the one section kind whose heading is
  // silently discarded.
  //
  // Nothing renders when there is no title and no subtitle, so every existing
  // no-chrome section (which sets neither) is untouched.
  function bareSectionHead(s, into) {
    if (!s.title && !s.subtitle) return;
    var head = el('div', {class: 'ui-section-bare-head'});
    if (s.title) {
      head.appendChild(window.uiAttachInfo(
        el('div', {class: 'ui-section-h'}, [el('span', {text: s.title})]),
        s.title ? s.detail : ''));
    }
    if (s.subtitle) {
      // The icon goes on the TITLE when there is one. A section with only a
      // subtitle has nowhere else to put it.
      head.appendChild(window.uiAttachInfo(
        el('div', {class: 'ui-section-sub'}, [s.subtitle]), s.title ? '' : s.detail));
    }
    into.appendChild(head);
  }
  // markMounted stamps every element a section mounted with data-ui-section,
  // so "how many sections actually rendered?" has ONE answer for chromed and
  // no-chrome sections alike. Anything reading the page from outside — a
  // headless render check, a screenshot tool — can count
  // '.ui-section,[data-ui-section]' instead of guessing at each panel's own
  // root class and reporting a working page as blank.
  function markMounted(nodes) {
    (nodes || []).forEach(function(n) {
      if (n && n.nodeType === 1 && !n.hasAttribute('data-ui-section')) {
        n.setAttribute('data-ui-section', '');
      }
    });
  }
  function hostForSection(s) {
    if (s.__host) return s.__host;
    if (tabbed) return groupHosts[s.group || 'General'] || sectionsHost;
    return sectionsHost;
  }
  (cfg.sections || []).forEach(function(s) {
    var host = hostForSection(s);
    // NoChrome sections skip the card wrapper — body mounts directly
    // with no padding/bg/border. Used when the contained component
    // (e.g. ChatPanel) manages its own layout and a card would just
    // create double-nested boxes. In grid mode they ride a full-width
    // slot so page order is preserved.
    if (s.no_chrome) {
      if (inGrid) {
        var ncWrap = el('div', {class: 'ui-section-wide'});
        bareSectionHead(s, ncWrap);
        if (s.body) mountComponent(s.body, ncWrap);
        markMounted([ncWrap]);
        host.appendChild(ncWrap);
      } else if (s.body) {
        bareSectionHead(s, host);
        // Mount directly, then MARK what landed. A no-chrome section has no
        // .ui-section card by design, so from outside the page it used to be
        // invisible — and a page built only of them (chat, workbench,
        // pipeline) counted zero sections and read as blank to anything
        // inspecting the DOM. The marker is inert: no class, no style, no
        // wrapper element that could break a panel's 100%-height layout.
        var before = host.childNodes.length;
        mountComponent(s.body, host);
        markMounted(Array.prototype.slice.call(host.childNodes, before));
      }
      return;
    }
    var section = el('div', {class: 'ui-section'});
    markMounted([section]);
    // Collapsible — when the section is declared with Collapsed:true
    // and HAS a title, render the title bar clickable with a caret
    // that hides/shows the subtitle + body. Without a title there's
    // nothing to click, so the flag is silently ignored.
    var collapsed = !!s.collapsed && !!s.title;
    var caret = null;
    var inner = el('div', {class: 'ui-section-inner'});
    if (s.title) {
      var headerWrap = el('div', {class: 'ui-section-h'}, [
        el('span', {text: s.title}),
        window.uiInfoIcon(s.detail),
        el('span', {class: 'ui-section-h-r'}),
      ]);
      if (collapsed) {
        headerWrap.style.cursor = 'pointer';
        headerWrap.style.userSelect = 'none';
        caret = document.createElement('span');
        caret.style.cssText = 'margin-right:0.4rem;display:inline-block;color:var(--text-mute);transition:transform 0.15s';
        caret.textContent = String.fromCharCode(9656); // ▸
        headerWrap.insertBefore(caret, headerWrap.firstChild);
      }
      section.appendChild(headerWrap);
      if (collapsed) {
        headerWrap.addEventListener('click', function(ev) {
          // Ignore clicks on the saving-indicator slot (.ui-section-h-r)
          // and any interactive controls a future caller might land there.
          if (ev.target && ev.target.closest && ev.target.closest('.ui-section-h-r')) return;
          var open = inner.style.display === 'none';
          inner.style.display = open ? '' : 'none';
          section.classList.toggle('ui-section-closed', !open);
          caret.style.transform = open ? 'rotate(90deg)' : '';
        });
      }
    }
    if (s.subtitle || (s.detail && !s.title)) {
      inner.appendChild(window.uiAttachInfo(
        el('div', {class: 'ui-section-sub'}, [s.subtitle || '']),
        s.title ? '' : s.detail));
    }
    if (s.body) mountComponent(s.body, inner);
    if (collapsed) { inner.style.display = 'none'; section.classList.add('ui-section-closed'); }
    section.appendChild(inner);
    if (inGrid && s.wide) section.classList.add('ui-section-wide');
    // Cap the CARD, not just its contents. A wide section spans every
    // grid column; on a large display that can be more width than the
    // body has anything to say. Capped, the card keeps its own edge and
    // stays left-aligned in the slot.
    if (s.max_width) section.style.maxWidth = s.max_width;
    host.appendChild(section);
  });

  // A full-height panel is a two-column layout that owns the viewport: a
  // rail beside a working column. Every hand-written page that hosts one sets
  // max_width 100%, arrived at independently each time — which is the tell
  // that the requirement belongs to the PANEL rather than to each page.
  //
  // A STORED page cannot make that call reliably. Its width was decided when
  // it was authored, so a page whose panel arrived later opens in a narrow
  // column with a sidebar eating a quarter of it, and the only repair is to
  // re-author it. Deciding it here, from what actually mounted, fixes the
  // pages already written and means an author cannot get it wrong.
  //
  // Keyed on the panel roots, deliberately not on "has any section": a
  // no-chrome section holding ordinary content keeps the column it asked for.
  if (root.querySelector('.ui-chat, .ui-agent, .ui-pl, .ui-wb, .ui-cw, .ui-tw')) {
    root.style.maxWidth = '100%';
  }

  // Masonry packing for grid sections. Plain CSS grid aligns every row to its
  // tallest card, leaving holes under shorter cards (the "missing puzzle pieces"
  // look). We give the grid a fine row track (the .ui-masonry CSS above) and set
  // each card's row span to ceil(height / track), so cards pack directly under
  // the one above. Only at >=2 columns; single-column (mobile) clears the spans.
  if (inGrid) {
    var masonryGrids = Array.prototype.slice.call(root.querySelectorAll('.ui-section-grid'));
    masonryGrids.forEach(function(g) { g.classList.add('ui-masonry'); });
    var layoutMasonry = function(grid) {
      if (grid.offsetParent === null) return; // hidden (inactive tab) — reruns when shown
      var cs = getComputedStyle(grid);
      var cols = cs.gridTemplateColumns.split(' ').filter(Boolean).length;
      var kids = Array.prototype.slice.call(grid.children);
      if (cols < 2) { kids.forEach(function(c) { c.style.gridRowEnd = ''; }); return; }
      var rowH = parseFloat(cs.gridAutoRows) || 1;
      var gap = parseFloat(cs.rowGap) || 0;
      // Reset, measure all, then assign — avoids interleaved read/write thrash
      // and the cards never paint mid-pass (one synchronous JS task).
      kids.forEach(function(c) { c.style.gridRowEnd = ''; });
      var spans = kids.map(function(c) {
        return Math.max(1, Math.ceil((c.getBoundingClientRect().height + gap) / (rowH + gap)));
      });
      kids.forEach(function(c, i) { c.style.gridRowEnd = 'span ' + spans[i]; });
    };
    var relayoutMasonry = function() { masonryGrids.forEach(layoutMasonry); };
    requestAnimationFrame(relayoutMasonry); // initial pass once layout settles
    var mrT = null;
    window.addEventListener('resize', function() {
      if (mrT) clearTimeout(mrT);
      mrT = setTimeout(relayoutMasonry, 120); // column count flips at the breakpoint
    });
    // Recompute when a card's own height changes — async Table loads, ShowWhen
    // toggles, collapsibles, and tab show/hide (display:none -> shown fires it).
    if (window.ResizeObserver) {
      var moT = null;
      var mo = new ResizeObserver(function() {
        if (moT) clearTimeout(moT);
        moT = setTimeout(relayoutMasonry, 60);
      });
      masonryGrids.forEach(function(grid) {
        Array.prototype.forEach.call(grid.children, function(c) { mo.observe(c); });
      });
    }
  }
  }
  // Public, so an app can render a declared page wherever it needs one.
  window.uiRenderPageBody = renderPageBody;

  function mount() {
    var configEl = document.getElementById('ui-config');
    if (!configEl) return;
    var cfg;
    try { cfg = JSON.parse(configEl.textContent); }
    catch (e) {
      document.getElementById('ui-root').textContent = 'UI config parse error: ' + e.message;
      return;
    }

    var root = document.getElementById('ui-root');
    if (cfg.max_width) root.style.maxWidth = cfg.max_width;

    // Page header — back link + visible title. Renders above any
    // sticky bar so the back-arrow is the very first thing on the
    // page, easy to reach without scrolling.
    if (cfg.back_url || cfg.show_title || (cfg.nav && cfg.nav.length)) {
      var header = el('div', {class: 'ui-page-header'});
      // Left group = column 1 of the header grid (back link + title). Bundling
      // them in their own track lets the title truncate within it while the
      // tabs stay centered in column 2 — the two can never overlap.
      var headerLeft = el('div', {class: 'ui-page-header-left'});
      if (cfg.back_url) {
        // Two arrows, two jobs. This used to be a single link that tried to be
        // both the previous page and the way out, and it could only ever guess
        // which one was meant — so it guessed, from history, and the guess is
        // what the long comment below is about. Now the reader says which:
        //   ‹  the page you came from
        //   «  the dashboard, always, one press
        var navGroup = el('div', {class: 'ui-back-group'});
        var homeURL = cfg.home_url || '/';
        // On the dashboard itself the dashboard arrow is a link to here.
        var homeLink = location.pathname === homeURL ? null : el('a', {
          class: 'ui-back-link ui-home-link', href: homeURL,
          title: 'Dashboard', 'aria-label': 'Dashboard'
        }, ['«']);
        var backLink = el('a', {class: 'ui-back-link', href: cfg.back_url, title: 'Back', 'aria-label': 'Back'}, ['‹']);
        // Retrace, when there is a trail to retrace.
        //
        // back_url is the page's SEMANTIC parent, which for a hub of peer apps
        // is the dashboard for all of them — so following it blindly skipped
        // the hub page you came from and dropped you at the top. That is what
        // the « arrow is for now, and this one no longer has to serve both.
        //
        // History knows the answer the declared parent cannot: it is where you
        // actually were. Walk it when this page was reached from inside the
        // deployment, and fall back to back_url when it was not — a bookmark, a
        // fresh tab, a pasted link, where going "back" would leave the app
        // entirely or do nothing at all.
        //
        // The href stays, and modified clicks are left alone: a back link is
        // still a LINK, and cmd/ctrl/shift/middle-clicking it to open the
        // parent in a new tab is a real affordance that preventDefault would
        // silently eat. It is also what runs with no JS.
        backLink.addEventListener('click', function(ev) {
          if (ev.defaultPrevented || ev.button !== 0) return;
          if (ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey) return;
          if (!uiArrivedFromInsideTheApp()) return;
          // Past this page's own sub-navigation in one press, not through it.
          // Clamped because history.go past the start of the stack is a no-op
          // in most browsers, and an arrow that does nothing is worse than one
          // that goes somewhere merely unideal — if the count is ever wrong,
          // this still moves.
          var steps = uiPageDepth() + 1;
          if (steps > history.length - 1) steps = history.length - 1;
          if (steps < 1) return;
          ev.preventDefault();
          history.go(-steps);
        });
        navGroup.appendChild(backLink);
        if (homeLink) navGroup.appendChild(homeLink);
        headerLeft.appendChild(navGroup);
      }
      if (cfg.show_title && cfg.title) {
        // title attr = full name, so a name truncated by the ellipsis in a
        // narrow column is still readable on hover.
        var mark = el('span', {class: 'ui-page-mark', 'aria-hidden': 'true'});
        mark.innerHTML = '<svg viewBox="6 8 52 44" width="17" height="14">' +
          '<rect x="23" y="8" width="18" height="18" rx="5"/>' +
          '<rect x="6" y="34" width="18" height="18" rx="5"/>' +
          '<rect x="40" y="34" width="18" height="18" rx="5"/></svg>';
        headerLeft.appendChild(mark);
        headerLeft.appendChild(el('h1', {class: 'ui-page-title', title: cfg.title}, [cfg.title]));
      }
      // The page's own controls (an app's Settings) sit just right of its
      // title, as part of it, apart from the live pill and the bell, which
      // are gohort's on every page.
      var icons = navIcons(cfg);
      if (icons) headerLeft.appendChild(icons);
      header.appendChild(headerLeft);
      // Top tabs — Page.Nav rendered inline on the header row (same line as the
      // back link): a shared page menu for a multi-page app, active page
      // highlighted. Scrolls horizontally on narrow screens rather than wrapping.
      var tabs = navStrip(cfg);
      if (tabs) header.appendChild(tabs);
      // Live-sessions pill — polls /api/live every 10s and shows a
      // running/queued count badge with a click-through popover. Lets
      // operators see at a glance from any framework page that
      // background work is in flight, plus jump straight to it. Skipped on
      // public pages (cfg.public): an anonymous surface has no session, so the
      // poll would just 302 to login, and the cross-user view isn't for it.
      if (!cfg.public) {
      var liveWrap = el('div', {class: 'ui-live-pill-wrap'});
      // Pill content matches legacy: glowing dot + "LIVE" label.
      // The dropdown lists each session with its app + state, which
      // is where the count is visible — the pill itself stays terse
      // ("LIVE" reads at a glance, a number doesn't).
      // Hidden with VISIBILITY, not display: the pill is taller than the rest
      // of the header, so removing it from layout let the header collapse and
      // every page below it jumped a few pixels each time work started or
      // finished. Keeping the box reserved means appearing costs nothing but
      // the paint. Nothing sits to its right, so the reserved width is free.
      var liveBtn = el('button', {class: 'ui-live-pill', title: 'Active sessions across all apps', style: 'visibility:hidden'},
        [el('span', {class: 'ui-live-dot'}), el('span', {class: 'ui-live-text'}, ['Live'])]);
      liveWrap.appendChild(liveBtn);
      header.appendChild(liveWrap);
      // Notifications — the same shape as the pill beside it, and beside it for
      // the same reason: what is happening now, and what happened while you
      // were not here. Deployment-wide rather than one app's, so it rides the
      // shared header on every page the framework renders.
      //
      // Muted until there is something unread. A bell that is always lit is one
      // nobody reads, and the whole value of this is that the quiet state is
      // informative.
      header.appendChild(uiNoticeBell());
      var liveItems = [];
      // The server resolves each entry's destination and applies the
      // viewer's app access, so an empty href here means "no way back" —
      // either the work has no owning page (an agent run, a queued task)
      // or access says no. Both land on the framework's live view.
      function liveHref(it) {
        return it.href || cfg.live_url || '#';
      }
      // One list of everything running. Other people's rows come masked from
      // the server (what they are working on is theirs alone), and the note
      // under the list says so whatever is in it, so a person knows their own
      // is masked the same way to everyone else.
      function renderLiveMenu() {
        if (!liveMenu) return;
        liveMenu.innerHTML = '';
        if (!liveItems.length) liveMenu.appendChild(el('div', {class: 'ui-live-empty'}, ['No active sessions.']));
        liveItems.forEach(renderLiveRow);
        liveMenu.appendChild(el('div', {class: 'ui-live-foot'}, ['* Job details are private and limited to owner.']));
      }
      function renderLiveRow(it) {
        var row = el('a', {
          class: 'ui-live-item' + (it.queued ? ' queued' : ' running'),
          // Prefer going back to the work itself (the server-resolved
          // href), falling back to the framework-supplied live view when
          // the entry offers nowhere to go. core/ui names no specific app
          // either way. '#' when neither is configured.
          href: liveHref(it),
        });
        row.appendChild(el('span', {class: 'ui-live-app'}, [it.app || '?']));
        // Work the viewer started (the server says, by .you).
        if (it.you) row.appendChild(el('span', {class: 'ui-live-you'}, ['You']));
        // Background work says so here rather than reading "Running" like
        // anything else — the state column is the one place a person looks
        // to find out what kind of thing this is.
        var state = it.queued ? 'Queued' : (it.background ? 'Background' : 'Running');
        row.appendChild(el('span', {class: 'ui-live-state' + (it.background && !it.queued ? ' background' : '')}, [state]));
        row.appendChild(el('span', {class: 'ui-live-label'}, [it.topic || it.label || 'Untitled']));
        // How long it has run, ticking here from when it started: the menu
        // is fetched when the set of work changes, so a time in the status
        // sat still between fetches. Before the status, whole, never faded.
        // Queued work has not started; work that does not say has no time.
        if (it.started && !it.queued) row.appendChild(uiTimeMark(it.started, it.ended));
        // The provider has been sending a status all along ("scheduled -
        // round 2 - web_search") and this menu never rendered it, so the one
        // field that said what the work was DOING was fetched every ten
        // seconds and dropped. Optional: not every provider sets one.
        if (it.status) {
          row.appendChild(el('span', {class: 'ui-live-status'}, [it.status]));
        }
        // A way to stop work that outlives the turn that started it. Only
        // when the entry declares one: most rows cannot be stopped from
        // here, and a button that does nothing is worse than none. core/ui
        // learns only that an endpoint exists and posts to it; which app,
        // which run, and whether this viewer may is all resolved server-side.
        if (it.cancel_url) {
          var stop = el('button', {class: 'ui-live-stop', title: 'Stop this'}, ['Stop']);
          stop.addEventListener('click', function(ev) {
            // The row is a link. Without this, stopping the work also
            // navigates away from the page you were reading.
            ev.preventDefault();
            ev.stopPropagation();
            stop.disabled = true;
            stop.textContent = 'Stopping...';
            fetch(it.cancel_url, {method: 'POST'}).then(function() {
              refreshLive();
            }).catch(function() {
              stop.disabled = false;
              stop.textContent = 'Stop';
            });
          });
          row.appendChild(stop);
        }
        row.addEventListener('click', function(ev) { openLiveRow(it, ev); });
        liveMenu.appendChild(row);
      }
      // A plain click opens the work over this page, in the panel the
      // dashboard opens it in, with the same "Go to" button on to what is
      // doing it (the server's goto), so the two look at running work the
      // same way. A modified click still takes the link, to a tab of its
      // own; a row that is this very page is left to the link, and so is one
      // with nowhere to go, whose '#' is this page too.
      function openLiveRow(it, ev) {
        if (!window.uiOpenPanel || ev.button !== 0 || ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey) return;
        var href = liveHref(it);
        if (!href || liveRowIsHere(href)) return;
        ev.preventDefault();
        closeLiveMenu();
        window.uiOpenPanel({url: href, title: it.topic || it.label || 'Untitled', item: true,
          go: it.goto ? {url: it.goto, label: it.goto_label} : null});
      }
      // liveRowIsHere says href is the page already open.
      function liveRowIsHere(href) {
        try {
          var u = new URL(href, location.href);
          return u.origin === location.origin && u.pathname === location.pathname && u.search === location.search;
        } catch (e) { return false; }
      }
      // liveTitle says the counts in words. Built as a list so the sentence
      // stays true when a category is empty — "2 running" rather than
      // "2 running and 0 in the background", which reads like a report on
      // something that is not happening.
      function liveTitle(fg, bg, queued) {
        var parts = [];
        if (fg) parts.push(fg + (fg === 1 ? ' session' : ' sessions') + ' you started');
        if (bg) parts.push(bg + ' running in the background');
        if (queued) parts.push(queued + ' queued');
        return parts.length ? parts.join(', ') : 'Active sessions across all apps';
      }
      // liveSeen is the work running at the last look, by id. When some of it
      // has ended, or new work has started, the page hears 'ui-live-changed'
      // {started, ended}: whatever it shows that work changes (a count, a
      // thread that a scheduled run just wrote to) can refresh then, instead
      // of when someone reloads.
      var liveSeen = null;
      function noteLiveChange(all) {
        var now = {}, started = [], ended = [];
        all.forEach(function(it) { if (it && it.id) now[it.id] = true; });
        if (liveSeen) {
          Object.keys(now).forEach(function(id) { if (!liveSeen[id]) started.push(id); });
          Object.keys(liveSeen).forEach(function(id) { if (!now[id]) ended.push(id); });
        }
        liveSeen = now;
        if (started.length || ended.length) {
          try { window.dispatchEvent(new CustomEvent('ui-live-changed', {detail: {started: started, ended: ended}})); } catch (e) {}
        }
      }
      var lastLive = 0;
      function refreshLive() {
        lastLive = Date.now();
        fetch('/api/live').then(function(r){ return r.json(); }).then(function(items) {
          items = items || [];
          noteLiveChange(items);
          items = items.filter(function(it){ return !it.spawned; });
          liveItems = items;
          var n = items.length;
          if (n === 0) {
            liveBtn.style.visibility = 'hidden';
            closeLiveMenu();
            return;
          }
          liveBtn.style.visibility = 'visible';
          // Class encodes the state so CSS can paint the dot. Four, because
          // the two kinds of activity are INDEPENDENT and both are worth
          // seeing:
          //
          //   running     green          only work you started
          //   background  indigo         only work that started on its own
          //   split       half and half  both at once
          //   queued      amber          nothing has started yet
          //
          // A precedence rule was the first shape and it was wrong: with
          // foreground winning, a scheduled job firing while you had any
          // thread open was invisible — which is precisely the case the
          // background color was added for. A split dot answers both
          // questions at once instead of ranking them.
          var running = items.filter(function(it){ return !it.queued; });
          var fg = running.filter(function(it){ return !it.background; }).length;
          var bg = running.length - fg;
          liveBtn.classList.toggle('running', fg > 0 && bg === 0);
          liveBtn.classList.toggle('background', bg > 0 && fg === 0);
          liveBtn.classList.toggle('split', fg > 0 && bg > 0);
          liveBtn.classList.toggle('queued', running.length === 0);
          // The tooltip carries what no color can: a dot is not readable to
          // everyone, and half a dot is less readable than a whole one.
          liveBtn.title = liveTitle(fg, bg, items.length - running.length);
          if (liveDropdown.isOpen()) renderLiveMenu();
        }).catch(function(){});
      }
      // An open menu re-reads the set every 2s. The change feed moves only
      // when work starts, ends or changes kind, and a row's seconds, round,
      // tool and latest line are none of those, so the menu sat on the moment
      // it opened. Only while it is open and the tab is shown: that is one
      // person watching.
      //
      // The menu is the shared dropdown, which closes it on a click elsewhere,
      // Escape and a scroll, and takes it off the page when it does. Every one
      // of those ends in its onClose, so the tick stops however it closed.
      var liveMenu = null; // the open menu's box, while it is open
      var liveMenuTimer = null;
      function stopLiveTick() {
        liveMenu = null;
        if (liveMenuTimer) { clearInterval(liveMenuTimer); liveMenuTimer = null; }
      }
      var liveDropdown = window.uiDropdown(liveBtn, {role: 'dialog', align: 'right', label: 'Work running now', wire: false,
        className: 'ui-live-menu', fill: function(box) { liveMenu = box; renderLiveMenu(); }, onClose: stopLiveTick});
      function openLiveMenu() {
        liveDropdown.open();
        if (!liveMenuTimer) {
          liveMenuTimer = setInterval(function() { if (!document.hidden) refreshLive(); }, 2000);
        }
      }
      function closeLiveMenu() {
        liveDropdown.close();
      }
      liveBtn.addEventListener('click', function() {
        if (liveDropdown.isOpen()) closeLiveMenu();
        else openLiveMenu();
      });
      refreshLive();
      // The change feed (/api/changes, core/changes): one long poll per page,
      // answered the moment work starts or ends or the viewer's sessions
      // change, so the pill, and whatever listens for 'ui-changes', follows
      // what happens instead of a clock. A hidden tab lets go of it (a held
      // request per tab adds up against the browser's per-site connections)
      // and catches up when shown: its versions are older, so the first answer
      // after says what moved. The first answer of all is only a baseline.
      var feedSeen = {live: '', sessions: ''}, feedPrimed = false, feedOK = false;
      var feedAbort = null, feedRunning = false;
      function followChanges() {
        if (feedRunning || document.hidden) return;
        feedRunning = true;
        feedAbort = window.AbortController ? new AbortController() : null;
        fetch('/api/changes?wait=1&live=' + encodeURIComponent(feedSeen.live) + '&sessions=' + encodeURIComponent(feedSeen.sessions),
          {cache: 'no-store', credentials: 'same-origin', signal: feedAbort ? feedAbort.signal : undefined})
          .then(function(r) { if (!r.ok) throw new Error('HTTP ' + r.status); return r.json(); })
          .then(function(v) {
            feedRunning = false;
            feedOK = true;
            var moved = [];
            ['live', 'sessions'].forEach(function(k) {
              var now = (v && v[k]) || '';
              if (feedPrimed && now !== feedSeen[k]) moved.push(k);
              feedSeen[k] = now;
            });
            feedPrimed = true;
            if (moved.indexOf('live') >= 0) refreshLive();
            if (moved.length) {
              try { window.dispatchEvent(new CustomEvent('ui-changes', {detail: {topics: moved}})); } catch (e) {}
            }
            setTimeout(followChanges, 0);
          })
          .catch(function(e) {
            feedRunning = false;
            feedOK = false;
            // Let go of by a hidden tab: ask again as soon as it is shown
            // (followChanges waits while hidden). Anything else waits a while.
            setTimeout(followChanges, (e && e.name === 'AbortError') ? 0 : 10000);
          });
      }
      document.addEventListener('visibilitychange', function() {
        if (document.hidden) { if (feedAbort) feedAbort.abort(); return; }
        followChanges();
      });
      followChanges();
      // The backstop: the poll it replaced, at a minute while the feed
      // answers and at its old ten seconds while it cannot.
      setInterval(function() {
        if (!feedOK || Date.now() - lastLive >= 60000) refreshLive();
      }, 10000);
      // A 10s poll is fine for background work nobody is watching, but it is
      // the wrong clock for work the user just started: asking a question and
      // watching the pill sit idle for most of the answer reads as the pill
      // being broken. Any surface that knows a run began can say so — the poll
      // stays as the backstop that catches everything else (another tab, a
      // schedule firing, a run that ended elsewhere).
      //
      // Two follow-ups because the race cuts both ways: the request may not
      // have reached the server yet when the first refresh lands, and a very
      // short turn may already be over by the second.
      window.uiRefreshLive = function() {
        refreshLive();
        setTimeout(refreshLive, 900);
        setTimeout(refreshLive, 2500);
      };
      } // end if(!cfg.public) — no live-sessions pill on public pages
      // Update the document title in case the rendered title differs.
      if (cfg.title) document.title = cfg.title;
      // Insert the header OUTSIDE #ui-root (a sibling above it) so the bar spans
      // the full viewport width while the content column below stays centered at
      // cfg.max_width. (Appending into root would constrain the bar to the narrow
      // column.)
      if (root.parentNode) root.parentNode.insertBefore(header, root);
      else root.appendChild(header);
    }

    if (cfg.sticky) mountComponent(cfg.sticky, root);

    // Section layout. Three modes, combinable:
    //  - tabbed (cfg.tabbed): a top button bar of the distinct section
    //    groups; each group is a panel shown one at a time. A panel is
    //    itself a grid when cfg.grid.
    //  - grid (cfg.grid): one responsive 2-col grid (1 col on mobile);
    //    Wide sections span full width.
    //  - plain: stacked directly on root.
    renderPageBody(cfg, root);

    if (cfg.footer) {
      var footer = el('div', {class: 'ui-footer'});
      if (cfg.footer_url) footer.appendChild(el('a', {class: 'ui-footer-link', href: cfg.footer_url}, [cfg.footer]));
      else footer.appendChild(el('span', {class: 'ui-footer-link'}, [cfg.footer]));
      root.appendChild(footer);
    }

    // Chrome is in the DOM now — measure it. Re-measure whenever the header's
    // own height changes: the nav tabs wrap to a second row on a narrow phone,
    // and a late webfont swap shifts it by a pixel or two.
    syncViewport();
    var hdrEl = document.querySelector('.ui-page-header');
    if (hdrEl && window.ResizeObserver) {
      new ResizeObserver(scheduleViewportSync).observe(hdrEl);
    }
  }

  if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', mount);
  else mount();
})();
