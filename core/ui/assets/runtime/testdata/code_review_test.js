// Code Review: a code view carries a button that opens a plain-words reading
// of its code. Drives the real markdown renderer, the button markup and the
// tool-call test for what reads as code.
var fs = require('fs');
var prelude = fs.readFileSync(__dirname + '/../00_prelude.js', 'utf8');
var assist = fs.readFileSync(__dirname + '/../06_assist_editor.js', 'utf8');
var basics = fs.readFileSync(__dirname + '/../10_basics.js', 'utf8');

var fail = 0;
function check(label, cond, got) {
  if (cond) console.log('ok   ' + label);
  else { fail++; console.log('FAIL ' + label + '\n  got ' + JSON.stringify(got)); }
}
function lift(src, start) {
  var i = src.indexOf(start);
  if (i < 0) { console.log('FAIL ' + start + ' is gone'); process.exit(1); }
  var depth = 0, j = src.indexOf('{', i);
  for (; j < src.length; j++) {
    if (src[j] === '{') depth++;
    else if (src[j] === '}' && --depth === 0) break;
  }
  return src.slice(i, j + 1);
}
var window = {};
eval(lift(assist, 'window.uiCodeReviewHTML = function('));
eval(lift(prelude, 'function mdToHTML('));
eval(lift(basics, 'function toolArgIsCode('));
eval(lift(basics, 'function toolArgStartsScript('));

var fence = '```';
var out = mdToHTML('Run this:\n\n' + fence + 'bash\nfind /var/log -name "*.gz" -mtime +30 -delete\nls\n' + fence);
check('a code fence carries Code Review', out.indexOf('class="ui-code-view"') >= 0 && out.indexOf('data-code-review') >= 0, out);
check('it names the language', out.indexOf('data-code-lang="bash"') >= 0, out);
check('the code itself is unchanged', out.indexOf('<pre><code>find /var/log') >= 0, out);
out = mdToHTML(fence + 'text\nline one\nline two\n' + fence);
check('plain text is not offered for review', out.indexOf('data-code-review') < 0, out);
out = mdToHTML(fence + 'output\nok\nok\n' + fence);
check('output is not offered for review', out.indexOf('data-code-review') < 0, out);
out = mdToHTML('Try ' + fence + 'npm test' + fence);
check('a one-word snippet is not offered for review', out.indexOf('data-code-review') < 0, out);

var html = window.uiCodeReviewHTML('a "quoted" <kind>', 'where & why');
check('the markup escapes what it carries',
  html.indexOf('data-code-lang="a &quot;quoted&quot; &lt;kind>"') >= 0 && html.indexOf('data-code-about="where &amp; why"') >= 0, html);

check('a command argument reads as code', toolArgIsCode('command', 'systemctl restart nginx'));
check('a script argument reads as code', toolArgIsCode('script_body', 'import os\nprint(os.getcwd())'));
check('several lines read as code', toolArgIsCode('notes', 'first step\nsecond step\nthird step'));
check('a search query does not', !toolArgIsCode('query', 'weather in lisbon tomorrow'));
check('a short value does not', !toolArgIsCode('command', 'ls'));
check('a number does not', !toolArgIsCode('command', 42));

var made = {command_template: 'python3 main.py {{city}}', script_body: 'import sys\nprint(sys.argv[1])\n'};
check('a command that starts the call\'s script offers no review', toolArgStartsScript('command_template', made));
check('the script itself still does', !toolArgStartsScript('script_body', made) && toolArgIsCode('script_body', made.script_body));
check('a command with no script beside it keeps its review',
  !toolArgStartsScript('command', {command: 'systemctl restart nginx'}));
check('a multi-line command beside a script keeps its review',
  !toolArgStartsScript('command', {command: 'cd /srv/app\ngit pull\nmake', script: 'echo one\necho two\necho three'}));
check('a body template beside a script keeps its review',
  !toolArgStartsScript('body_template', {body_template: '{"q": "{{query}}"}', script_body: 'import sys\nprint(1)\n'}));

// A display pair offers one review per record: a command line that only
// starts the script shown below it carries none while the script is there.
function lookup(obj, path) {
  return String(path).split('.').reduce(function(o, k) { return o == null ? undefined : o[k]; }, obj);
}
eval(lift(prelude, 'function uiPairCodeKind('));
var cmd = {field: 'tool.command_template', code: "a tool's command", code_unless: 'tool.script_body'};
check('a command beside a script offers no review',
  uiPairCodeKind(cmd, {tool: {command_template: 'python3 main.py', script_body: 'print(1)'}}) === '');
check('a command with no script offers one',
  uiPairCodeKind(cmd, {tool: {command_template: 'curl -s {{url}} | jq .', script_body: ''}}) === "a tool's command");
check('a pair with no condition offers its code',
  uiPairCodeKind({code: "a tool's script"}, {}) === "a tool's script");

function el(tag, attrs) {
  return {tag: tag, kids: [], html: '', appendChild: function(n) { this.kids.push(n); },
    insertAdjacentHTML: function(_, h) { this.html += h; }};
}
eval(lift(prelude, 'function uiCodeViewOf('));
var empty = {textContent: '  '};
check('an empty block offers no review', uiCodeViewOf(empty, 'a script', 'Script') === empty);
var full = {textContent: 'print(1)'};
var view = uiCodeViewOf(full, 'a script', 'Script');
check('a block with code offers a review', view !== full && view.html.indexOf('data-code-review') >= 0, view);

if (fail) { console.log(fail + ' FAILED'); process.exit(1); }
