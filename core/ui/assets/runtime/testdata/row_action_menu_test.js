// RowAction.Group: a row's grouped actions sit under one "<group> ▾" button,
// not beside the others. The menu is a uiDropdown, built when the button is
// pressed and removed when it closes, so rows rebuilt on every refresh leave
// none behind on the page.
var fs = require('fs');
var src = fs.readFileSync(__dirname + '/../10_basics.js', 'utf8');

var fail = 0;
function check(label, cond) {
  if (cond) console.log('ok   ' + label);
  else { fail++; console.log('FAIL ' + label); }
}

check("a grouped action is held back from the row's buttons",
  /if \(act\.group\) \{[\s\S]{0,200}actionGroups\[act\.group\]\.push\(\{act: act, ai: ai\}\);\s*\n\s*return;/.test(src));
check("each group becomes a menu after the row's buttons",
  src.indexOf("actionGroupOrder.forEach(function(g) { actionItems.push({group: g, items: actionGroups[g]}); });") >= 0 &&
  src.indexOf("if (it.group) appendActionMenu(actionsWrap, it.group, it.items, rec, rowKey, row);") >= 0);
var i = src.indexOf('function appendActionMenu(');
var body = i >= 0 ? src.slice(i, i + 2600) : '';
check('the menu respects only_if and hide_if, and an empty one is not shown',
  body.indexOf('it.act.only_if') >= 0 && body.indexOf('it.act.hide_if') >= 0 && body.indexOf('if (!shown.length) return;') >= 0);
var fn = body.slice(0, body.indexOf('\n    }\n'));
check('the menu is a uiDropdown, which builds it on open and removes it on close',
  /window\.uiDropdown\(toggle, \{[^\n]*className: 'ui-row-menu', fill: function\(box\) \{/.test(fn));
check("the menu holds every shown action's own button",
  fn.indexOf('shown.forEach(function(it) { appendAction(box, it.act, it.ai, rec, rowKey, rowEl); });') >= 0);
check("pressing the button does not also open the row", /toggle\.addEventListener\('click', function\(ev\) \{ ev\.stopPropagation\(\); \}\);/.test(fn));
check('nothing in it opens or closes a menu by hand', fn.indexOf('uiAnchorMenu') < 0 && fn.indexOf("document.addEventListener") < 0);

if (fail) { console.log(fail + ' failed'); process.exit(1); }
console.log('all passed');
