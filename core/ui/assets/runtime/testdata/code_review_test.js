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

if (fail) { console.log(fail + ' FAILED'); process.exit(1); }
