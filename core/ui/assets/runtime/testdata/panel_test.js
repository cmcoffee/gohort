// Headless harness for the panel (assets/panel.js): run it against a small
// fake DOM, once as the page that opens a panel and once as the page inside
// one, and check what each does.
var fs = require('fs');
var src = fs.readFileSync(__dirname + '/../../panel.js', 'utf8');

var fail = 0;
function check(label, cond) {
  if (cond) console.log('ok   ' + label);
  else { fail++; console.log('FAIL ' + label); }
}

function fakeEl(tag) {
  var attrs = {}, listeners = {}, classes = {};
  var e = {
    tagName: tag.toUpperCase(), children: [], parentNode: null, style: {}, textContent: '',
    scrollWidth: 0, clientWidth: 0,
    setAttribute: function(k, v) { attrs[k] = String(v); if (k === 'id') e.id = String(v); },
    getAttribute: function(k) { return k in attrs ? attrs[k] : null; },
    hasAttribute: function(k) { return k in attrs; },
    appendChild: function(c) { c.parentNode = e; e.children.push(c); return c; },
    removeChild: function(c) { e.children.splice(e.children.indexOf(c), 1); c.parentNode = null; return c; },
    addEventListener: function(t, fn) { (listeners[t] = listeners[t] || []).push(fn); },
    removeEventListener: function(t, fn) { var l = listeners[t] || []; var i = l.indexOf(fn); if (i >= 0) l.splice(i, 1); },
    fire: function(t, ev) { (listeners[t] || []).slice().forEach(function(fn) { fn(ev); }); },
    focus: function() {},
    classList: {
      add: function(c) { classes[c] = true; },
      toggle: function(c, on) { if (on) classes[c] = true; else delete classes[c]; },
      contains: function(c) { return !!classes[c]; }
    }
  };
  Object.defineProperty(e, 'className', {
    get: function() { return Object.keys(classes).join(' '); },
    set: function(v) { classes = {}; String(v).split(/\s+/).forEach(function(c) { if (c) classes[c] = true; }); }
  });
  return e;
}

function fakeDocument() {
  var doc = fakeEl('#document');
  doc.documentElement = fakeEl('html');
  doc.head = fakeEl('head');
  doc.body = fakeEl('body');
  doc.createElement = fakeEl;
  doc.getElementById = function(id) {
    var all = doc.head.children.concat(doc.body.children);
    for (var i = 0; i < all.length; i++) if (all[i].id === id) return all[i];
    return null;
  };
  return doc;
}

function load(win, doc) {
  new Function('window', 'document', 'location', 'URL', src)(win, doc, win.location, URL);
}

// Which links stay in the panel: the part of the deployment it opened, on
// this deployment, and nothing else.
var start = src.indexOf('function uiPanelRoot(');
var end = src.indexOf('\n  function addStyle(');
var helpers = new Function('URL', src.slice(start, end) + '\nreturn {root: uiPanelRoot, keeps: uiPanelKeeps};')(URL);
var here = 'https://gohort.example/agents/chat?id=1';
check('a panel opens at the first path segment', helpers.root('/agents/chat?id=1', here) === '/agents/');
check('a top-level card opens at its own segment', helpers.root('/wiki/', here) === '/wiki/');
check('the root of the deployment is all of it', helpers.root('/', here) === '/');
check('a link within the part stays', helpers.keeps('/agents/other', here, '/agents/') === true);
check('the part itself without a slash stays', helpers.keeps('/agents', here, '/agents/') === true);
check('a link to the dashboard leaves', helpers.keeps('/', here, '/agents/') === false);
check('a link to another app leaves', helpers.keeps('/wiki/page', here, '/agents/') === false);
check('a lookalike prefix leaves', helpers.keeps('/agents-old/x', here, '/agents/') === false);
check('another site leaves', helpers.keeps('https://elsewhere.example/agents/x', here, '/agents/') === false);

// The page that opens one.
var doc = fakeDocument();
var win = {location: {href: 'https://gohort.example/'}};
load(win, doc);
check('it defines uiOpenPanel', typeof win.uiOpenPanel === 'function');
var first = win.uiOpenPanel({url: '/agents/chat?id=1', title: 'Helper'});
var panel = doc.body.children.filter(function(c) { return c.className === 'ui-panel'; })[0];
check('the panel is on the page', !!panel);
check('its frame names the part it opened', first.frame.getAttribute('data-ui-panel') === '/agents/');
check('its frame loads the card', first.frame.src === '/agents/chat?id=1');
check('a card keeps its app tabs', !first.frame.hasAttribute('data-ui-panel-item'));
check('the page behind stops scrolling', doc.documentElement.style.overflow === 'hidden');
check('the frame is hidden until its page loads', first.frame.className === 'loading');
check('a spinner shows while it loads', panel.children.some(function(c) { return c.className === 'ui-panel-wait'; }));
first.frame.fire('load', {});
check('loaded, the frame shows', first.frame.className === '');
check('loaded, the spinner goes', !panel.children.some(function(c) { return c.className === 'ui-panel-wait'; }));
var bar = panel.children[0];
check('it is named as the card is', bar.children[0].textContent === 'Helper');
check('a card opens at the side', panel.className === 'ui-panel');
check('a card has Open full page', bar.children.some(function(b) { return b.textContent === 'Open full page'; }));
check('one item leaves the app tabs off', win.uiOpenPanel({url: '/runs?id=1', item: true}).frame.hasAttribute('data-ui-panel-item'));
var mid = doc.body.children.filter(function(c) { return c.className === 'ui-panel ui-panel-center'; })[0];
check('one item opens in the middle', !!mid);
check('one item has no Open full page', mid && !mid.children[0].children.some(function(b) { return b.textContent === 'Open full page'; }));
check('without go there is no Go to', mid && !mid.children[0].children.some(function(b) { return b.className === 'ui-panel-btn ui-panel-go'; }));
win.uiOpenPanel({url: '/runs?id=2', item: true, go: {url: '/agents/?agent=a1', label: 'Go to Helper'}});
var goBtn = doc.body.children.filter(function(c) { return c.className === 'ui-panel ui-panel-center'; })[0].children[0].children.filter(function(b) { return b.className === 'ui-panel-btn ui-panel-go'; })[0];
check('go puts its button on the bar', !!goBtn && goBtn.textContent === 'Go to Helper');
goBtn.fire('click', {});
check('Go to leaves this page for what it names', win.location.href === '/agents/?agent=a1');
win.location.href = 'https://gohort.example/';
doc.body.children.filter(function(c) { return c.className === 'ui-panel-scrim'; })[0].fire('click', {});
check('a click outside it closes it', doc.body.children.length === 0);
win.uiOpenPanel('/wiki/');
check('opening another replaces the first', doc.body.children.filter(function(c) { return c.className === 'ui-panel'; }).length === 1);
doc.fire('keydown', {key: 'Escape'});
check('Esc closes it', doc.body.children.length === 0);
check('the page behind scrolls again', doc.documentElement.style.overflow === undefined || doc.documentElement.style.overflow === '');
check('a page that is in no panel is not marked as one', !doc.documentElement.classList.contains('ui-in-panel'));
var before = win.uiOpenPanel;
load(win, doc);
check('loading it again keeps the first', win.uiOpenPanel === before);

// The page inside one.
function insidePanel(frameAttr, at, item) {
  var d = fakeDocument();
  var frame = fakeEl('iframe');
  if (frameAttr) frame.setAttribute('data-ui-panel', frameAttr);
  if (item) frame.setAttribute('data-ui-panel-item', '');
  var top = {location: {href: 'https://gohort.example/'}};
  var w = {location: {href: at || 'https://gohort.example/agents/chat'}, frameElement: frame, top: top};
  load(w, d);
  d.at = w.location.href;
  return {doc: d, top: top};
}
function click(doc, href, opts) {
  opts = opts || {};
  var a = fakeEl('a');
  a.setAttribute('href', href);
  if (opts.target) a.setAttribute('target', opts.target);
  a.href = new URL(href, doc.at).href;
  a.closest = function(sel) {
    if (sel === 'a[href]') return a;
    if (sel === '.ui-page-tabs') return opts.tab ? {} : null;
    return null;
  };
  var ev = {button: 0, target: a, defaultPrevented: false, metaKey: !!opts.meta,
    preventDefault: function() { ev.defaultPrevented = true; }};
  doc.fire('click', ev);
  return ev.defaultPrevented;
}
var p = insidePanel('/agents/');
check('a page in a panel is marked as one', p.doc.documentElement.classList.contains('ui-in-panel'));
check('a page opened from a card keeps its app tabs', !p.doc.documentElement.classList.contains('ui-panel-item'));
check('a page in an item panel is marked as one', insidePanel('/runs/', 'https://gohort.example/runs/?id=1', true).doc.documentElement.classList.contains('ui-panel-item'));
check('the item panel hides the app tabs', /html\.ui-panel-item \.ui-page-tabs[,{]/.test(src));
check('a link within the part stays in the panel', !click(p.doc, '/agents/other') && p.top.location.href === 'https://gohort.example/');
check('a link elsewhere goes to the main window', click(p.doc, '/wiki/') && p.top.location.href === 'https://gohort.example/wiki/');
p = insidePanel('/agents/');
check('a modified click is left to the browser', !click(p.doc, '/wiki/', {meta: true}));
check('a link into another window is left alone', !click(p.doc, '/wiki/', {target: '_blank'}));
p = insidePanel('/agents/');
check('the page\'s own tab to another app stays in the panel', !click(p.doc, '/wiki/', {tab: true}) && p.top.location.href === 'https://gohort.example/');
// A tab moved the panel to another app: that app is the page's own now.
p = insidePanel('/agents/', 'https://gohort.example/wiki/page');
check('a link within the app a tab moved to stays', !click(p.doc, '/wiki/other') && p.top.location.href === 'https://gohort.example/');
check('a link from there back to the first app leaves', click(p.doc, '/agents/x') && p.top.location.href === 'https://gohort.example/agents/x');
p = insidePanel('');
check('a frame the panel did not make is not a panel', !p.doc.documentElement.classList.contains('ui-in-panel') && !click(p.doc, '/wiki/'));

if (fail) { console.log(fail + ' FAIL'); process.exit(1); }
