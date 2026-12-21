// A workbench's full view (full_view): a button at the end of the viewer's
// toolbar hides the list and the chat. Escape leaves it, unless a dialog, a
// menu or a text field is what Escape is for, and the browser remembers it
// per page.

var fs = require('fs');
var src = fs.readFileSync(__dirname + '/../70_misc.js', 'utf8');

var fail = 0;
function check(name, cond) {
  if (cond) { console.log('ok   ' + name); return; }
  fail++;
  console.log('FAIL ' + name);
}

check('the toolbar is built when only the full view asks for one',
  src.indexOf("if ((cfg.viewer_actions && cfg.viewer_actions.length) || editToggle || cfg.full_view) {") >= 0);
check('the button goes at the end of the toolbar, only when asked for',
  src.indexOf("if (cfg.full_view) actionBar.appendChild(fullViewButton());") >= 0);
check('on and off is a class on the workbench',
  src.indexOf("root.classList.toggle('ui-wb-full', on);") >= 0);
check('remembered per page',
  src.indexOf("var key = 'ui-wb-full:' + location.pathname;") >= 0);
check('Escape in a text field or a dialog is left to it',
  src.indexOf("t.closest('textarea, input, select, [contenteditable=\"true\"], .ui-modal, [role=\"dialog\"], [role=\"menu\"]')") >= 0);
check('a visible dialog or menu keeps the view; a hidden one left in the page does not',
  /for \(var i = 0; i < over\.length; i\+\+\) \{ if \(over\[i\]\.getClientRects\(\)\.length\) return; \}/.test(src));

process.exit(fail ? 1 : 0);
