// A page notes its size as it is left, for the page after it to report with a
// slow load: in the desktop app a dashboard sat seconds before its first line
// ran, every time after a large agent page. It also notes how long it had been
// open, whether it had loaded, how much it added in its last two seconds, and
// how many animations it was running and how many of those follow a scroll.
var fs = require('fs');
var src = fs.readFileSync(__dirname + '/../00_prelude.js', 'utf8');

var fail = 0;
function check(label, cond, got) {
  if (cond) console.log('ok   ' + label);
  else { fail++; console.log('FAIL ' + label + '\n  got ' + JSON.stringify(got)); }
}
var start = "  (function() {\n    var added = [], readHeld = null;";
var i = src.indexOf(start);
if (i < 0) { console.log('FAIL the page no longer notes its size as it is left'); process.exit(1); }
var depth = 0, j = src.indexOf('{', i);
// the block is "(function() { ... })();": find its closing brace
for (; j < src.length; j++) {
  if (src[j] === '{') depth++;
  else if (src[j] === '}' && --depth === 0) break;
}
var listener = null, stored = {}, observed = null, observing = null;
var clock = 0;
var performance = {now: function() { return clock; }};
function MutationObserver(fn) { observed = fn; }
MutationObserver.prototype.observe = function(target, opts) { observing = opts; };
function node(kids) { return {nodeType: 1, getElementsByTagName: function() { return els(kids); }}; }
var textNode = {nodeType: 3};
var window = {addEventListener: function(ev, fn) { if (ev === 'pagehide') listener = fn; }};
var sessionStorage = {setItem: function(k, v) { stored[k] = v; }};
var location = {pathname: '/an-app/'};
function els(n) { var a = []; a.length = n; return a; }
var frameDoc = {getElementsByTagName: function() { return els(40); }};
var document = {readyState: 'interactive', getElementsByTagName: function(tag) {
  if (tag === 'iframe') return [{contentDocument: frameDoc}, {get contentDocument() { throw new Error('cross-origin'); }}];
  return els(1200);
}};
// What the page held comes from heldCounter, installed after the leave
// listener so that listener is not one of the counts.
var heldRead = {wl: 7, dl: 2}, listenerBeforeCounter = null, heldThrows = false;
function heldCounter(w, d) {
  listenerBeforeCounter = typeof listener === 'function' && w === window && d === document;
  return function() { if (heldThrows) throw new Error('no'); return heldRead; };
}
eval(src.slice(i, j + 1) + ')();');
check('the counter is installed after the leave listener', listenerBeforeCounter === true, listenerBeforeCounter);

check('a listener is registered for leaving', typeof listener === 'function', listener);
check('it watches the whole page for what is added', typeof observed === 'function' && observing && observing.subtree && observing.childList, observing);
clock = 1000;
observed([{addedNodes: [node(99), textNode]}]); // 100 elements, long before leaving
clock = 4000;
observed([{addedNodes: [node(29)]}, {addedNodes: [node(9)]}]); // 40, a moment before
observed([{addedNodes: [textNode]}]); // a ticking label adds no element
clock = 4500;
listener();
var got = JSON.parse(stored['ui-left-page'] || 'null');
check('it keeps where the page was', got && got.path === '/an-app/', got);
check('it keeps how many elements it had', got && got.elements === 1200, got);
check('it counts frames, and what a same-origin frame holds', got && got.frames === 2 && got.inFrames === 40, got);
check('it keeps how long the page had been open', got && got.open === 4500, got);
check('it keeps whether the page had finished loading', got && got.loaded === false, got);
check('it counts only the elements added in its last two seconds', got && got.added === 40, got);
document.readyState = 'complete';
listener();
got = JSON.parse(stored['ui-left-page'] || 'null');
check('a loaded page says so', got && got.loaded === true, got);
check('it keeps when, so a stale note is not reported', got && typeof got.at === 'number' && Math.abs(Date.now() - got.at) < 5000, got);
check('a browser that cannot list animations leaves the counts out', got && got.anims === undefined, got);

var docTimeline = {};
document.timeline = docTimeline;
document.getAnimations = function() {
  var nop = function() {};
  return [{timeline: docTimeline, cancel: nop}, {timeline: {}, cancel: nop}, {timeline: {}, cancel: nop}, {timeline: null, cancel: nop}];
};
listener();
got = JSON.parse(stored['ui-left-page'] || 'null');
check('it counts the animations it was running', got && got.anims === 4, got);
check('it counts those that follow a scroll position', got && got.scrolled === 2, got);
check('a page left for good cancels the ones that follow a scroll', got && got.cancelled === 2, got);
check('it notes how long cancelling took', got && typeof got.cancelMs === 'number', got);
var cancels = [];
function anim(tl, name) { return {timeline: tl, cancel: function() { clock += 300; cancels.push(name); }}; }
document.getAnimations = function() {
  return [anim(docTimeline, 'spin'), anim({}, 'fade1'), anim({}, 'fade2')];
};
clock = 5000;
listener({persisted: false});
got = JSON.parse(stored['ui-left-page'] || 'null');
check('only the scroll-following ones are cancelled', cancels.join() === 'fade1,fade2', cancels);
check('the time taken is what cancelling took', got && got.cancelMs === 600, got);
cancels = [];
listener({persisted: true});
got = JSON.parse(stored['ui-left-page'] || 'null');
check('a page kept to come back to keeps its animations', cancels.length === 0 && got.cancelled === undefined && got.scrolled === 2, {cancels: cancels, got: got});
document.getAnimations = function() {
  return [{timeline: {}, cancel: function() { throw new Error('gone'); }}, anim({}, 'fade3')];
};
listener({persisted: false});
got = JSON.parse(stored['ui-left-page'] || 'null');
check('one that will not cancel does not stop the rest', got && got.cancelled === 1 && got.scrolled === 2, got);
document.getAnimations = function() { throw new Error('torn down'); };
listener();
got = JSON.parse(stored['ui-left-page'] || 'null');
check('a failing count still leaves the rest of the note', got && got.elements === 1200 && got.anims === undefined, got);

// Emptying: the note counts the page first, then the body is emptied and
// how long that took is noted; a page kept to come back to stays whole.
document.getAnimations = function() { return []; };
var emptied = false;
document.body = {set textContent(v) { if (v === '') { emptied = true; clock += 1650; } }};
var realGet = document.getElementsByTagName;
document.getElementsByTagName = function(tag) { return emptied ? [] : realGet(tag); };
clock = 9000;
listener({persisted: false});
got = JSON.parse(stored['ui-left-page'] || 'null');
check('a page left for good empties itself', emptied === true, emptied);
check('it counts the page before emptying it', got && got.elements === 1200 && got.frames === 2, got);
check('it notes how long emptying took', got && got.emptyMs === 1650, got);
emptied = false;
listener({persisted: true});
got = JSON.parse(stored['ui-left-page'] || 'null');
check('a page kept to come back to is not emptied', emptied === false && got.emptyMs === undefined, {emptied: emptied, got: got});
document.body = {set textContent(v) { throw new Error('no'); }};
delete stored['ui-left-page'];
listener({persisted: false});
got = JSON.parse(stored['ui-left-page'] || 'null');
check('a body that will not empty still leaves the note', got && got.elements === 1200 && got.emptyMs === undefined, got);
delete document.body;
delete stored['ui-left-page'];
listener({persisted: false});
got = JSON.parse(stored['ui-left-page'] || 'null');
check('a page with no body leaves the note', got && got.elements === 1200 && got.emptyMs === undefined, got);

// What it held goes into the note; a reader that fails leaves the note.
document.body = {set textContent(v) {}};
delete stored['ui-left-page'];
listener({persisted: true});
got = JSON.parse(stored['ui-left-page'] || 'null');
check('the note says what the page held', got && got.held && got.held.wl === 7 && got.held.dl === 2, got);
heldThrows = true;
delete stored['ui-left-page'];
listener({persisted: true});
got = JSON.parse(stored['ui-left-page'] || 'null');
check('a count that fails still leaves the note', got && got.elements === 1200 && got.held === undefined, got);

if (fail) { console.log(fail + ' FAIL'); process.exit(1); }
