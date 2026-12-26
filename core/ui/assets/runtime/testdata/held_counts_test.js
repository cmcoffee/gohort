// A page counts what it holds that could pile up while it is open, for the
// page after a slow load to report: the wait has only followed a page open a
// long time. Every call still reaches the browser's own function, and a
// count follows what the browser keeps.
var fs = require('fs');
var src = fs.readFileSync(__dirname + '/../00_prelude.js', 'utf8');

var fail = 0;
function check(label, cond, got) {
  if (cond) console.log('ok   ' + label);
  else { fail++; console.log('FAIL ' + label + '\n  got ' + JSON.stringify(got)); }
}
var start = '  function heldCounter(win, doc) {';
var i = src.indexOf(start);
if (i < 0) { console.log('FAIL the page no longer counts what it holds'); process.exit(1); }
var depth = 0, j = src.indexOf('{', i);
for (; j < src.length; j++) {
  if (src[j] === '{') depth++;
  else if (src[j] === '}' && --depth === 0) break;
}
eval(src.slice(i, j + 1));

// A target that keeps listeners as a browser does.
function fakeTarget() {
  var t = {kept: [], calls: 0};
  t.addEventListener = function(type, fn, opts) {
    t.calls++;
    t.self = this;
    var c = typeof opts === 'boolean' ? opts : !!(opts && opts.capture);
    if (!t.kept.some(function(e) { return e.t === type && e.f === fn && e.c === c; })) t.kept.push({t: type, f: fn, c: c, once: !!(opts && opts.once)});
    return 'added';
  };
  t.removeEventListener = function(type, fn, opts) {
    var c = typeof opts === 'boolean' ? opts : !!(opts && opts.capture);
    t.kept = t.kept.filter(function(e) { return !(e.t === type && e.f === fn && e.c === c); });
    return 'removed';
  };
  // A browser drops a fired once listener itself, never through the page's
  // removeEventListener.
  t.fire = function(type) {
    t.kept.filter(function(e) { return e.t === type; }).forEach(function(e) {
      if (e.once) t.kept = t.kept.filter(function(k) { return k !== e; });
      e.f();
    });
  };
  return t;
}

var timers = {}, nextId = 1;
function Obs(fn) {}
Obs.prototype.observe = function() { return 'observed'; };
Obs.prototype.disconnect = function() { return 'disconnected'; };
function Resize(fn) {}
Resize.prototype.observe = function() {};
Resize.prototype.unobserve = function() { return 'unobserved'; };
Resize.prototype.disconnect = function() {};
function Stream(url) { this.url = url; this.readyState = 0; }
Stream.prototype.close = function() { this.readyState = 2; };
var pending = [];
var win = fakeTarget(), doc = fakeTarget();
win.setTimeout = function(fn, ms) { var id = nextId++; timers[id] = {fn: fn, args: Array.prototype.slice.call(arguments, 2)}; return id; };
win.clearTimeout = function(id) { delete timers[id]; return 'cleared'; };
win.setInterval = function(fn, ms) { var id = nextId++; timers[id] = {fn: fn, every: true}; return id; };
win.clearInterval = function(id) { delete timers[id]; };
win.MutationObserver = Obs;
win.ResizeObserver = Resize;
win.EventSource = Stream;
win.fetch = function(u) { var r; var p = new Promise(function(res) { r = res; }); pending.push(r); return p; };
function runTimer(id) { var t = timers[id]; if (!t.every) delete timers[id]; return t.fn.apply(null, t.args || []); }

var read = heldCounter(win, doc);
var got = read();
check('a page that holds nothing counts nothing',
  got.wl === 0 && got.dl === 0 && got.top === '' && got.iv === 0 && got.to === 0 &&
  got.om === 0 && got.or === 0 && got.oi === undefined && got.es === 0 && got.ff === 0, got);

// Listeners
var onResize = function() {}, onKey = function() {};
check('adding still reaches the browser and returns what it returned', win.addEventListener('resize', onResize) === 'added' && win.kept.length === 1, win.kept.length);
check('a bare call still adds to the window', win.self === win, null);
win.addEventListener('resize', onResize);
check('the same listener twice is one, as the browser keeps it', read().wl === 1, read());
win.addEventListener('resize', onResize, true);
check('the same listener on capture is another', read().wl === 2, read());
win.addEventListener('resize', function() {});
win.addEventListener('resize', function() {});
doc.addEventListener('keydown', onKey);
got = read();
check('it counts the window and the document apart', got.wl === 4 && got.dl === 1, got);
check('it names the types holding the most', got.top === 'resize 4, keydown 1', got.top);
check('removing still reaches the browser', win.removeEventListener('resize', onResize, {capture: true}) === 'removed', null);
check('a removed listener leaves the count', read().wl === 3, read());
win.removeEventListener('resize', onResize);
check('removing the bubbling one too leaves the rest', read().wl === 2, read());
win.removeEventListener('resize', function() {});
check('removing one never added changes nothing', read().wl === 2, read());
var once = function() {};
doc.addEventListener('visibilitychange', once, {once: true});
check('a once listener counts while it waits', read().dl === 2, read());
doc.fire('visibilitychange');
check('a once listener leaves the count when it fires', read().dl === 1 && doc.kept.length === 1, {got: read(), kept: doc.kept.length});
var once2 = function() {};
doc.addEventListener('visibilitychange', once2, {once: true});
doc.removeEventListener('visibilitychange', once2);
check('a once listener removed first takes its watcher with it', read().dl === 1 && doc.kept.length === 1, {got: read(), kept: doc.kept.length});
var abortFns = [], signal = {aborted: false, addEventListener: function(t, fn) { abortFns.push(fn); }};
win.addEventListener('scroll', onKey, {signal: signal});
check('a listener with a signal counts', read().wl === 3, read());
abortFns.forEach(function(f) { f(); });
check('it leaves the count when the signal aborts', read().wl === 2, read());
win.addEventListener('scroll', onKey, {signal: {aborted: true}});
check('a signal already aborted adds nothing', read().wl === 2, read());
win.addEventListener('scroll', null);
check('no listener adds nothing', read().wl === 2, read());

// Timers
var ran = [];
var t1 = win.setTimeout(function(a, b) { ran.push(a + b); return 'ran'; }, 10, 2, 3);
var t2 = win.setTimeout(function() {}, 10);
check('waiting timeouts count', read().to === 2, read());
check('a timeout still runs its function with its arguments', runTimer(t1) === 'ran' && ran[0] === 5, ran);
check('a timeout that ran leaves the count', read().to === 1, read());
check('clearing still reaches the browser', win.clearTimeout(t2) === 'cleared' && !timers[t2], null);
check('a cleared timeout leaves the count', read().to === 0, read());
var iv = win.setInterval(function() {}, 1000);
win.setInterval(function() {}, 1000);
runTimer(iv);
check('repeating timers count, and running does not end one', read().iv === 2, read());
win.clearInterval(iv);
check('a cleared repeating timer leaves the count', read().iv === 1, read());
var t3 = win.setTimeout(function() {}, 5);
win.clearInterval(t3);
check('either clear ends either kind, as in a browser', read().to === 0, read());
win.setTimeout('code', 5);
check('a timeout given text still reaches the browser and is not counted', read().to === 0 && Object.keys(timers).length === 2, read());

// Observers
var o1 = new Obs(), o2 = new Obs();
check('observing still reaches the browser', o1.observe({}) === 'observed', null);
o1.observe({});
o2.observe({});
check('an observer watching counts once however much it watches', read().om === 2, read());
check('disconnecting still reaches the browser', o1.disconnect() === 'disconnected', null);
check('a disconnected observer leaves the count', read().om === 1, read());
o1.disconnect();
check('disconnecting twice counts once', read().om === 1, read());
var r1 = new Resize(), a = {}, b = {};
r1.observe(a); r1.observe(b); r1.observe(a);
check('a resize observer counts', read().or === 1, read());
check('unobserving still reaches the browser', r1.unobserve(a) === 'unobserved', null);
check('it watches while anything is left', read().or === 1, read());
r1.unobserve({});
check('unobserving what it never watched changes nothing', read().or === 1, read());
r1.unobserve(b);
check('it leaves the count when nothing is left', read().or === 0, read());
r1.observe(a);
check('watching again counts again', read().or === 1, read());
r1.disconnect();
check('a disconnect after watching again leaves it', read().or === 0, read());

// Streams and fetches
var s1 = new win.EventSource('/a'), s2 = new win.EventSource('/b');
check('a stream is the browser\'s own', s1 instanceof Stream && s1.url === '/a', s1);
check('the stream constants are kept', win.EventSource.CLOSED === 2 && win.EventSource.OPEN === 1, null);
check('open streams count', read().es === 2, read());
s1.close();
check('a closed stream leaves the count', read().es === 1, read());
var f1 = win.fetch('/x');
win.fetch('/y');
check('a fetch still returns the browser\'s promise', f1 instanceof Promise, null);
check('fetches waiting count', read().ff === 2, read());
pending[0]('done');
Promise.resolve().then(function() {}).then(function() {
  check('a fetch answered leaves the count', read().ff === 1, read());
  var bad = fakeTarget();
  bad.fetch = function() { throw new Error('offline'); };
  var readBad = heldCounter(bad, fakeTarget());
  var threw = false;
  try { bad.fetch('/z'); } catch (e) { threw = e.message === 'offline'; }
  check('a fetch that throws still throws and is not counted', threw && readBad().ff === 0, readBad());

  // A browser without a kind leaves that count out instead of guessing.
  var bare = heldCounter({addEventListener: function() {}, removeEventListener: function() {}}, {});
  got = bare();
  check('what a browser lacks is left out', got.iv === undefined && got.to === undefined && got.om === undefined &&
    got.or === undefined && got.es === undefined && got.ff === undefined && got.dl === 0, got);
  if (fail) { console.log(fail + ' FAIL'); process.exit(1); }
});
