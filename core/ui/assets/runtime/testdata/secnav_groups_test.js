// A page-level section rail (buildSecNav) draws a group's name above the
// first section of each run sharing it, and a rail inside a tab draws none.

var fs = require('fs');
var src = fs.readFileSync(__dirname + '/../99_epilogue.js', 'utf8');

var fail = 0;
function check(name, cond, extra) {
  if (cond) { console.log('ok   ' + name); return; }
  fail++;
  console.log('FAIL ' + name + (extra === undefined ? '' : '  ' + extra));
}

function mkNode(tag) {
  var n = {
    tagName: tag, className: '', style: {}, _attrs: {}, _kids: [], _on: {}, parentNode: null,
    classList: {
      add: function (c) { if (!this.contains(c)) n.className = (n.className + ' ' + c).trim(); },
      remove: function (c) { n.className = n.className.split(' ').filter(function (x) { return x && x !== c; }).join(' '); },
      contains: function (c) { return n.className.split(' ').indexOf(c) >= 0; },
      toggle: function (c, on) { if (on === undefined ? !this.contains(c) : on) this.add(c); else this.remove(c); },
    },
    setAttribute: function (k, v) { this._attrs[k] = String(v); },
    appendChild: function (k) { this._kids.push(k); k.parentNode = n; return k; },
    addEventListener: function (e, f) { (this._on[e] = this._on[e] || []).push(f); },
  };
  return n;
}
function el(tag, opts, kids) {
  var n = mkNode(tag);
  for (var k in (opts || {})) {
    if (k === 'class') n.className = opts[k];
    else n.setAttribute(k, opts[k]);
  }
  (kids || []).forEach(function (c) {
    if (c == null) return;
    n.appendChild(typeof c === 'string' ? {text: c, _kids: []} : c);
  });
  return n;
}
function text(n) {
  return (n._kids || []).map(function (k) { return k.text !== undefined ? k.text : text(k); }).join('');
}

var from = src.indexOf('  function buildSecNav(mountEl, secs, groupSlug) {');
var to = src.indexOf('  if (tabbed) {', from);
if (from < 0 || to < from) { console.log('FAIL buildSecNav moved in 99_epilogue.js'); process.exit(1); }

function rail(secs, groupSlug) {
  var win = {location: {hash: ''}, addEventListener: function () {}};
  var build = new Function('el', 'window', 'inGrid', 'secnavSlug', 'uiPushPageStep', 'uiStampPageStep', 'uiPageDepth',
    src.slice(from, to) + '\nreturn buildSecNav;')(el, win, false,
    function (t) { return String(t || '').toLowerCase().replace(/[^a-z0-9]+/g, '-'); },
    function () {}, function () {}, function () {});
  var mount = mkNode('div');
  build(mount, secs, groupSlug);
  var r = mount._kids[0]._kids[0];
  return r._kids.map(function (k) {
    return (k.className.indexOf('ui-secnav-group') >= 0 ? '# ' : '') + text(k);
  });
}

var secs = [
  {title: 'The machine', group: 'Steps'}, {title: 'look', group: 'Steps'}, {title: 'Add a step', group: 'Steps'},
  {title: 'Try it', group: 'Try and run'},
  {title: 'Worth a look', group: 'Checks'},
];
var got = rail(secs).join(' | ');
check('each group is named once, above its first section',
  got === '# Steps | The machine | look | Add a step | # Try and run | Try it | # Checks | Worth a look', got);

var inTab = rail(secs, 'general').join(' | ');
check('a rail inside a tab draws no group names (the group is the tab)', inTab.indexOf('#') < 0, inTab);

var plain = rail([{title: 'A'}, {title: 'B'}]).join(' | ');
check('sections with no group draw no headings', plain === 'A | B', plain);

if (fail) process.exit(1);
