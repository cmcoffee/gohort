// A page notes its size as it is left, for the page after it to report with a
// slow load: in the desktop app a dashboard sat seconds before its first line
// ran, every time after a large agent page.
var fs = require('fs');
var src = fs.readFileSync(__dirname + '/../00_prelude.js', 'utf8');

var fail = 0;
function check(label, cond, got) {
  if (cond) console.log('ok   ' + label);
  else { fail++; console.log('FAIL ' + label + '\n  got ' + JSON.stringify(got)); }
}
var start = "window.addEventListener('pagehide', function() {";
var i = src.indexOf(start);
if (i < 0) { console.log('FAIL the page no longer notes its size as it is left'); process.exit(1); }
var depth = 0, j = src.indexOf('{', i);
for (; j < src.length; j++) {
  if (src[j] === '{') depth++;
  else if (src[j] === '}' && --depth === 0) break;
}
var listener = null, stored = {};
var window = {addEventListener: function(ev, fn) { if (ev === 'pagehide') listener = fn; }};
var sessionStorage = {setItem: function(k, v) { stored[k] = v; }};
var location = {pathname: '/an-app/'};
function els(n) { var a = []; a.length = n; return a; }
var frameDoc = {getElementsByTagName: function() { return els(40); }};
var document = {getElementsByTagName: function(tag) {
  if (tag === 'iframe') return [{contentDocument: frameDoc}, {get contentDocument() { throw new Error('cross-origin'); }}];
  return els(1200);
}};
eval(src.slice(i, j + 1) + ');');

check('a listener is registered for leaving', typeof listener === 'function', listener);
listener();
var got = JSON.parse(stored['ui-left-page'] || 'null');
check('it keeps where the page was', got && got.path === '/an-app/', got);
check('it keeps how many elements it had', got && got.elements === 1200, got);
check('it counts frames, and what a same-origin frame holds', got && got.frames === 2 && got.inFrames === 40, got);
check('it keeps when, so a stale note is not reported', got && typeof got.at === 'number' && Math.abs(Date.now() - got.at) < 5000, got);

if (fail) { console.log(fail + ' FAIL'); process.exit(1); }
