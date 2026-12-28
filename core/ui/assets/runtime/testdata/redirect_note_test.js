// "Do this instead" on a note still waiting for the running turn
// (AgentLoopPanel.RedirectURL): the note in place of the work in progress,
// not added to it. Pressing it asks the server to stop the turn between its
// steps, and when the turn ends the waiting notes go on as the next message.
var fs = require('fs');
var panel = fs.readFileSync(__dirname + '/../30_agent_loop_panel.js', 'utf8');
var css = fs.readFileSync(__dirname + '/../../runtime.css', 'utf8');

var fail = 0;
function check(label, cond) {
  if (cond) console.log('ok   ' + label);
  else { fail++; console.log('FAIL ' + label); }
}

// The three functions and their shared state, lifted out and run alone.
var start = panel.indexOf('    function addRedirectAction(');
var end = panel.indexOf('    // announceSent tells a page script');
if (start < 0 || end < start) { console.log('FAIL the redirect functions were not found'); process.exit(1); }
var src = panel.slice(start, end);

function harness(redirectURL, fetchStatus, live) {
  var h = {posts: [], sent: [], toasts: [], unreadBubbles: []};
  var make = new Function('h', 'cfg', 'fetchStatus', 'live',
    'var activeSessionId = "s1", turnLive = live, unreadBubbles = [];' +
    'function el(tag, attrs, kids) { var n = {tag: tag, attrs: attrs || {}, kids: kids || [], disabled: false,' +
    '  firstChild: (kids && typeof kids[0] === "string") ? {nodeValue: kids[0]} : null, on: {},' +
    '  addEventListener: function(e, f) { this.on[e] = f; }, appendChild: function(k) { this.kids.push(k); return k; }};' +
    '  return n; }' +
    'function markUndeliveredInterjections(why) { h.why = why; unreadBubbles = ["bubble-a"]; return ["do the short version"]; }' +
    'function sendUnreadNotes(texts) { h.sent.push(texts); h.unreadBubbles = unreadBubbles.slice(); }' +
    'function showToast(m) { h.toasts.push(m); }' +
    'function fetch(url, opts) { h.posts.push({url: url, method: opts && opts.method});' +
    '  return Promise.resolve({status: fetchStatus, ok: fetchStatus < 300, text: function() { return Promise.resolve(""); }}); }' +
    src +
    'h.add = addRedirectAction; h.finish = finishRedirect; h.pending = function() { return redirectPending; };');
  make(h, {redirect_url: redirectURL}, fetchStatus, live);
  return h;
}

function press(h) {
  var bubble = {kids: [], appendChild: function(k) { this.kids.push(k); return k; }};
  h.add(bubble);
  var btn = bubble.kids.length ? bubble.kids[0].kids[0] : null;
  if (btn) btn.on.click();
  return {bubble: bubble, btn: btn};
}

var noURL = harness('', 204, true);
var pb = press(noURL);
check('without a RedirectURL a note carries no button', pb.bubble.kids.length === 0);

var h = harness('api/redirect', 204, true);
var p = press(h);
check('the button reads "Do this instead"', p.btn && p.btn.kids[0] === 'Do this instead');
check('pressing it stops the running turn for this conversation',
  h.posts.length === 1 && h.posts[0].url === 'api/redirect?id=s1' && h.posts[0].method === 'POST');
check('the button is disabled once pressed', p.btn.disabled === true);
check('the waiting note says what is happening', /instead/.test(h.why || ''));
check('nothing is sent while the turn is still stopping', h.sent.length === 0 && h.pending() !== null);
p.btn.on.click();
check('a second press asks nothing more', h.posts.length === 1);
h.finish();
check('when the turn ends the notes go on as the next message',
  h.sent.length === 1 && h.sent[0][0] === 'do the short version');
check('and the bubbles marked delivered are the ones the press found', h.unreadBubbles[0] === 'bubble-a');
check('once sent, nothing is left pending', h.pending() === null);
h.finish();
check('a second end sends nothing twice', h.sent.length === 1);

var ended = harness('api/redirect', 404, false);
press(ended);
setTimeout(function() {
  check('a turn that already ended (404) sends the notes at once', ended.sent.length === 1);

  var broke = harness('api/redirect', 500, true);
  press(broke);
  setTimeout(function() {
    check('a redirect the server refused says so, and is not left pending',
      broke.toasts.length === 1 && broke.pending() === null);

    // Where the turn's end hands over to it.
    var done = panel.slice(panel.indexOf("        case 'done':"));
    done = done.slice(0, done.indexOf("        case '", 10));
    check('a finished turn sends the redirect\'s notes', /if \(redirectPending\) finishRedirect\(\);/.test(done));
    var err = panel.slice(panel.indexOf("        case 'error':"));
    err = err.slice(0, err.indexOf('    function updateURLParam'));
    check('a turn stopped by the redirect is not shown as a failure',
      /redirectPending && ev\.text === 'cancelled'[\s\S]{0,400}?finishRedirect\(\);\s*break;/.test(err));
    check('Stop wins over a redirect pressed before it',
      /redirectPending = null;[^\n]*\n\s*markUndeliveredInterjections\('The agent was stopped/.test(panel));
    check('opening another conversation drops a pending redirect',
      /function openSession\(sid, keepLimit\) \{[\s\S]{0,500}?redirectPending = null;/.test(panel));
    check('the button is offered on a note sent mid-turn',
      /noteBubble\.bubble\.dataset\.injectUrl = cfg\.inject_url;\s*\n\s*addRedirectAction\(noteBubble\.bubble\);/.test(panel));
    check('it is hidden once the note is read or the turn is over',
      /\.ui-agent-interjection:is\(\.consumed, \.ui-agent-interjection-undelivered, \.ui-agent-interjection-failed\) > \.ui-agent-redirect \{ display: none; \}/.test(css));
    process.exit(fail ? 1 : 0);
  }, 20);
}, 20);
