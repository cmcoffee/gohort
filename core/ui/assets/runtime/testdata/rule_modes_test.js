// Harness: the per-row mode helpers of a rules field (FormField.RowModes).
// A row's mode is the marker its line starts with; the picker owns it and the
// input shows the rest.
var fs = require('fs');
var src = fs.readFileSync(__dirname + '/../00_prelude.js', 'utf8');
var from = src.indexOf('function uiRuleModeOf');
var to = src.indexOf('// end rule modes');
if (from < 0 || to < 0) { console.log('FAIL: helpers not found'); process.exit(1); }
var mod = new Function(src.slice(from, to) + '\nreturn {of: uiRuleModeOf, line: uiRuleModeLine, parts: uiRuleParts, compose: uiRuleLine};')();

var modes = [{marker: '', label: 'Block'}, {marker: '?', label: 'Attempt recovery'}, {marker: '~', label: 'Allow appeal'}];
var fail = 0;
function eq(name, got, want) {
  if (JSON.stringify(got) !== JSON.stringify(want)) { fail++; console.log('FAIL ' + name + ': got ' + JSON.stringify(got) + ' want ' + JSON.stringify(want)); }
  else console.log('ok   ' + name);
}
eq('plain line is the default', mod.of('Do not quote prices', modes), {mode: 0, body: 'Do not quote prices'});
eq('marker read off', mod.of('? Keep it short', modes), {mode: 1, body: 'Keep it short'});
eq('marker without space', mod.of('~Never X', modes), {mode: 2, body: 'Never X'});
eq('one marker only, the rest stays visible', mod.of('? ~ Both', modes), {mode: 1, body: '~ Both'});
eq('compose default', mod.line(0, ' Do not quote prices ', modes), 'Do not quote prices');
eq('compose marker', mod.line(1, 'Keep it short', modes), '? Keep it short');
eq('empty body keeps the picked mode', mod.line(2, '', modes), '~');
eq('and reads back', mod.of('~', modes), {mode: 2, body: ''});
eq('round trip', mod.of(mod.line(2, 'Never X', modes), modes), {mode: 2, body: 'Never X'});
eq('switching mode rewrites the marker', mod.line(0, mod.of('? Keep it short', modes).body, modes), 'Keep it short');

// Per-row tags (FormField.RowTags): Prefix+name at the front of the line,
// any number, before or after the one mode marker.
eq('no tags', mod.parts('? Keep it short', modes, '#'), {mode: 1, tags: [], body: 'Keep it short'});
eq('tags after the marker', mod.parts('? #web_search #fetch_url Never X', modes, '#'), {mode: 1, tags: ['web_search', 'fetch_url'], body: 'Never X'});
eq('tags before the marker', mod.parts('#web_search ~ Never X', modes, '#'), {mode: 2, tags: ['web_search'], body: 'Never X'});
eq('a name is lower-cased, a repeat once', mod.parts('#Web_Search #web_search Never X', modes, '#'), {mode: 0, tags: ['web_search'], body: 'Never X'});
// As the server reads it: the hyphen is not part of the name, and what
// follows it is the rule's text.
eq('a trailing hyphen ends the name and stays in the text', mod.parts('#send_email- Never X', modes, '#'), {mode: 0, tags: ['send_email'], body: '- Never X'});
eq('hyphens inside a name are part of it', mod.parts('#ts3-client-status Never X', modes, '#'), {mode: 0, tags: ['ts3-client-status'], body: 'Never X'});
eq('one mode marker only, as without tags', mod.parts('? #a ~ Both', modes, '#'), {mode: 1, tags: ['a'], body: '~ Both'});
eq('a bare prefix is text', mod.parts('# heading', modes, '#'), {mode: 0, tags: [], body: '# heading'});
eq('compose', mod.compose(1, ['web_search', 'fetch_url'], ' Never X ', modes, '#'), '? #web_search #fetch_url Never X');
eq('compose with no body keeps the rest', mod.compose(2, ['a'], '', modes, '#'), '~ #a');
eq('compose with nothing', mod.compose(0, [], 'Never X', modes, '#'), 'Never X');
eq('round trip', mod.parts(mod.compose(2, ['outside_search'], 'Never X', modes, '#'), modes, '#'), {mode: 2, tags: ['outside_search'], body: 'Never X'});
eq('no modes, tags only', mod.parts('#a #b Never X', null, '#'), {mode: 0, tags: ['a', 'b'], body: 'Never X'});
console.log(fail === 0 ? '\nALL PASS' : '\n' + fail + ' FAILURES');
