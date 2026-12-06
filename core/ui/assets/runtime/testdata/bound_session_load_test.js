// A panel bound to one conversation (SessionID, no session list) opens it on
// mount and shows what was said. It once mounted empty: opening a session
// returned early whenever there was no list, though the panel had a load URL
// to read the conversation from, so the bound conversation, "Show earlier"
// and the reload after a run finished while away all came up blank.
// Checked against the shipped source.
var fs = require('fs');
var src = fs.readFileSync(__dirname + '/../30_agent_loop_panel.js', 'utf8');

var fail = 0;
function check(label, cond) {
  if (cond) console.log('ok   ' + label);
  else { fail++; console.log('FAIL ' + label); }
}

var start = src.indexOf('    function openSession(sid, keepLimit) {');
var fn = src.slice(start, src.indexOf('\n    }\n', start));
check('openSession is found', start >= 0 && fn.length > 0);
// The session-mode load: after the context-mode branch returns.
var sessionMode = fn.slice(fn.indexOf('if (!keepLimit) clearConvoPanes();'));
var guard = sessionMode.indexOf('if (!cfg.load_url) {');
var load = sessionMode.indexOf("var url = substituteExtras(cfg.load_url.replace('{id}'");
check('it stops only when there is nothing to load from', guard > 0 && load > guard);
check('not when there is merely no list', sessionMode.slice(0, load).indexOf('if (!hasList) {') < 0);
check('a bound conversation opens on mount',
  /if \(cfg\.session_id && !cfg\.list_is_context\) \{\s*activeSessionId = cfg\.session_id;\s*openSession\(cfg\.session_id\);/.test(src));

process.exit(fail ? 1 : 0);
