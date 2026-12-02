// A live tool call hangs on the newest visible line the model wrote, not on
// the person's question. The turn's bubble is made early and stays empty
// through its tool rounds; its fallback host was found by walking back from
// that bubble and cached for the whole turn, so it was the question, and a
// mid-turn line ("Let me check...") further down never got the calls it went
// on to make. Each call remembers its own host so its result and the calls run
// beneath it land beside it. Checked against the shipped source.
var fs = require('fs');
var src = fs.readFileSync(__dirname + '/../30_agent_loop_panel.js', 'utf8');

var fail = 0;
function check(label, cond) {
  if (cond) console.log('ok   ' + label);
  else { fail++; console.log('FAIL ' + label); }
}

var fn = src.slice(src.indexOf('function liveToolHost(m) {'), src.indexOf('function callHostFor(m, callID) {'));
check('the search starts from the end of the conversation', fn.indexOf('var node = convoLog.lastElementChild;') > 0);
check('it skips the spinner, the empty bubble itself and other empties',
  fn.indexOf("node !== thinkingEl && node !== m.bubble && !node.classList.contains('ui-agent-msg-empty')") > 0);
check('a line that is not the model\'s is passed over', fn.indexOf('!notToolHost(node)') > 0);
var skip = src.slice(src.indexOf('function notToolHost(node) {'), src.indexOf('function callHostFor(m, callID) {'));
check('status lines, notes and approval cards are not hosts',
  skip.indexOf("c.contains('ui-agent-act')") > 0 && skip.indexOf("c.contains('ui-agent-interjection')") > 0 && skip.indexOf("c.contains('ui-agent-confirm')") > 0);
var cached = src.slice(src.indexOf('function toolHostFor(m) {'), src.indexOf('function liveToolHost(m) {'));
check('the reload fallback passes over them too', cached.indexOf('notToolHost(prev)') > 0);
check('a bubble with text hosts its own calls', fn.indexOf("if (!m.bubble.classList.contains('ui-agent-msg-empty')) return m.bubble;") > 0);

var call = src.slice(src.indexOf("case 'tool_call': {"), src.indexOf("case 'tool_progress':"));
check('a live call is placed by liveToolHost', call.indexOf(': liveToolHost(bm);') > 0);
check('and its host is remembered by call id', call.indexOf('bm.callHosts[ev.call_id] = host;') > 0);
check('a call beneath a running one finds its parent where the parent was drawn',
  call.indexOf('callHostFor(pm, ev.parent_call_id)') > 0);

check('a call beneath a running one is remembered by its own id, under its parent',
  call.indexOf('pm.callHosts[ev.call_id] = phost;') > 0);

var result = src.slice(src.indexOf("case 'tool_result': {"), src.indexOf("case 'event': {"));
check('a result lands where its call was drawn', result.indexOf('var host2 = callHostFor(bm2, ev.call_id);') > 0);
// A delegated agent's results were looked for in the bubble, not found, and
// either dropped or paired by position with the last running call there.
check('only a result with no call_id is paired by position', result.indexOf('if (!matched && !ev.call_id) {') > 0);
check('a result keeps the server\'s time for the call', result.indexOf('if (Number(ev.took_ms) > 0) hit.took = Number(ev.took_ms);') > 0);
var saved = src.slice(src.indexOf('function persistedToolEntries(mid, toolCalls) {'), src.indexOf('function renderObservation(m) {'));
check('a call drawn from history keeps the time it was saved with', saved.indexOf('took: Number(tc.ms || tc.Ms) || 0,') > 0);

process.exit(fail ? 1 : 0);
