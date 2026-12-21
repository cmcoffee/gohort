// A workbench's Edit toggle, while its editor is open, and the times in its
// History dialog.
//
// The toggle keeps its own name while editing (it read Cancel, beside the
// editor's own Cancel) and asks before closing over a draft. A version's time
// is shown as a person reads it, not as the stored timestamp.

var fs = require('fs');
var src = fs.readFileSync(__dirname + '/../70_misc.js', 'utf8');

var fail = 0;
function check(name, cond) {
  if (cond) { console.log('ok   ' + name); return; }
  fail++;
  console.log('FAIL ' + name);
}

check('the toggle is never renamed Cancel', src.indexOf("editBtn.textContent = 'Cancel'") < 0);
check('an open draft is asked about before the toggle closes it',
  /var unsaved = editorTA && editorTA\.value !== \(editableText\(lastRec\) \|\| ''\);\s*\(unsaved \? window\.uiConfirm\(/.test(src));
check('the History row shows the readable time, the stored one on hover',
  src.indexOf("el('span', {class: 'ui-wb-hist-at', text: histWhen(it.at), title: it.at || ''})") >= 0);

var m = src.match(/function histWhen\(at\) \{[\s\S]*?\n      \}/);
check('histWhen is defined', !!m);
if (m) {
  var histWhen = new Function('relTime', m[0] + '\nreturn histWhen;')(function() { return '3h ago'; });
  var got = histWhen('2026-12-21T15:31:09Z');
  check('a timestamp reads as how long ago and when: ' + got, /^3h ago, \S+ \d+/.test(got) && got.indexOf('T15:31') < 0);
  check('a value that is not a time is shown as given', histWhen('yesterday') === 'yesterday');
  check('no value shows nothing', histWhen('') === '');
}

process.exit(fail ? 1 : 0);
