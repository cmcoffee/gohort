// ExpandField on a chip picker: an option's list (a team's members) behind a
// toggle, on its row in the list and on its pill once chosen.
//
// A team named only by its count left the person sharing with it guessing who
// it reaches. These pin the pieces that answer it.

var fs = require('fs');
var src = fs.readFileSync(__dirname + '/../10_basics.js', 'utf8');

var fail = 0;
function check(name, cond, extra) {
  if (cond) { console.log('ok   ' + name); return; }
  fail++;
  console.log('FAIL ' + name + (extra === undefined ? '' : '  ' + extra));
}

// Only a list is shown: anything else on the key is nothing to expand.
check('the list is read from the configured key, lists only',
  src.indexOf('var l = cfg.expand_field && opt ? opt[cfg.expand_field] : null;') >= 0 &&
  src.indexOf('return Array.isArray(l) ? l : [];') >= 0);

// Search reaches the names: typing a person finds the teams they are on.
check('search matches inside the list',
  src.indexOf("(o[descField] || '') + ' ' + expandList(o).join(' ')") >= 0);

// The row's toggle edits its label in place: WebKit drops a click on a
// button whose text node is swapped under it.
var i = src.indexOf('rbtn.addEventListener');
var block = i >= 0 ? src.slice(i, i + 420) : '';
check('the row toggle edits its label in place',
  block.indexOf("rbtn.firstChild.nodeValue = (open ? 'Hide ' : 'Show ') + expandNoun;") >= 0, JSON.stringify(block.slice(0, 120)));
check('the row toggle says whether it is open', block.indexOf("rbtn.setAttribute('aria-expanded'") >= 0);

// A chosen option keeps it: its pill opens a line under the pills.
check('a pill with a list gets a toggle', src.indexOf('pillOpen[v] = !pillOpen[v]; renderPills();') >= 0);
check('an open pill shows its list on a line under the pills',
  src.indexOf("if (!pillOpen[v] || !list.length) return;") >= 0 && src.indexOf("class: 'ui-cp-expand-line'") >= 0);

process.exit(fail ? 1 : 0);
