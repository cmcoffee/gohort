// Emphasis written with underscores is emphasis.
//
// Notes the framework adds to a reply are saved as _(...)_: "This reply didn't
// finish" on a turn the person stopped. The renderer knew only *x*, so going
// back to the conversation showed the underscores. Underscores also sit inside
// names and addresses, so they count only at a word's edge.
var fs = require('fs');
var src = fs.readFileSync(__dirname + '/../00_prelude.js', 'utf8');

var fail = 0;
function check(label, cond, got) {
  if (cond) console.log('ok   ' + label);
  else { fail++; console.log('FAIL ' + label + '\n  got ' + JSON.stringify(got)); }
}
function lift(start) {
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
eval(lift('function mdToHTML('));

var out = mdToHTML('Partial answer.\n\n_(This reply didn\'t finish: you stopped it.)_');
check('the stopped-reply note is in italics', out.indexOf('<em>(This reply didn') >= 0 && out.indexOf('_(') < 0 && out.indexOf(')_') < 0, out);

out = mdToHTML('That is _really_ it.');
check('a word in underscores is in italics', out.indexOf('That is <em>really</em> it.') >= 0, out);

out = mdToHTML('Set max_tokens and top_k_value in the call.');
check('a snake_case name is left as written', out.indexOf('<em>') < 0 && out.indexOf('max_tokens') >= 0 && out.indexOf('top_k_value') >= 0, out);

out = mdToHTML('Save it as report_final_.pdf or cfg_old_ for now.');
check('underscores that open inside a word are left as written', out.indexOf('<em>') < 0 && out.indexOf('report_final_.pdf') >= 0, out);

out = mdToHTML('Sort by the _id_field column.');
check('underscores that close inside a word are left as written', out.indexOf('<em>') < 0 && out.indexOf('_id_field') >= 0, out);

out = mdToHTML('See https://example.com/a/_draft_/b for it.');
check('underscores in an address are left as written', out.indexOf('<em>') < 0 && out.indexOf('/_draft_/') >= 0, out);

out = mdToHTML('The `_private_` field.');
check('underscores in code are left as written', out.indexOf('<code>_private_</code>') >= 0 && out.indexOf('<em>') < 0, out);

out = mdToHTML('A lone _ underscore and another _ here.');
check('spaced underscores are not emphasis', out.indexOf('<em>') < 0, out);

out = mdToHTML('Still *star* emphasis.');
check('star emphasis still works', out.indexOf('<em>star</em>') >= 0, out);

if (fail) { console.log(fail + ' FAIL'); process.exit(1); }
