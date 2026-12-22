// A workbench's full view (full_view): a button at the end of the viewer's
// toolbar hides the chat. Escape brings it back, unless a dialog, a menu or a
// text field is what Escape is for, and the browser remembers it per page.
// Also the viewer's pictures: only one standing on its own line is marked to
// spread past the text on a wide screen.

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

check('the viewer marks its pictures once the record is painted',
  src.indexOf("else { uiRenderMarkdown(md, bodyVal); }\n        markFigures(md);") >= 0);

// markFigures against a small stand-in for the DOM.
var start = src.indexOf('    var BLOCK_TAG =');
var end = src.indexOf('    // renderRecord paints');
var markFigures = new Function(src.slice(start, end) + '\nreturn markFigures;')();
function txt(t) { return {nodeType: 3, textContent: t}; }
function elm(tag, kids) {
  var n = {nodeType: 1, tagName: tag, childNodes: kids || [], marked: false};
  n.classList = {add: function(c) { if (c === 'ui-wb-fig') n.marked = true; }};
  n.childNodes.forEach(function(k) { k.parentNode = n; k.parentElement = n; });
  Object.defineProperty(n, 'textContent', {get: function() {
    return n.childNodes.map(function(k) { return k.textContent || ''; }).join('');
  }});
  return n;
}
function imgs(n, out) {
  out = out || [];
  (n.childNodes || []).forEach(function(k) { if (k.tagName === 'IMG') out.push(k); imgs(k, out); });
  return out;
}
var linkInSentence = elm('IMG'), linkWithText = elm('IMG');
var alone = elm('IMG'), linked = elm('IMG'), inSentence = elm('IMG'), direct = elm('IMG'), besideCode = elm('IMG'), twoUp = elm('IMG'), twoUp2 = elm('IMG');
var box = elm('DIV', [
  elm('P', [txt('\n'), alone, txt(' ')]),
  elm('P', [elm('A', [linked])]),
  elm('P', [txt('Click '), inSentence, txt(' to save.')]),
  direct,
  elm('H2', [txt('Heading')]),
  elm('P', [besideCode, elm('CODE', [txt('x')])]),
  elm('P', [twoUp, twoUp2]),
  elm('P', [txt('See '), elm('A', [linkInSentence]), txt(' for the map.')]),
  elm('P', [elm('A', [txt('The map '), linkWithText])]),
]);
box.querySelectorAll = function() { return imgs(box); };
markFigures(box);
check('a picture alone in its paragraph is marked', alone.marked);
check('a picture inside a link alone in its paragraph is marked', linked.marked);
check('a picture placed among blocks is marked', direct.marked);
check('a picture inside a sentence is not', !inSentence.marked);
check('a picture beside inline code is not', !besideCode.marked);
check('two pictures side by side are not', !twoUp.marked && !twoUp2.marked);
check('a linked picture inside a sentence is not', !linkInSentence.marked);
check('a picture sharing its link with words is not', !linkWithText.marked);

process.exit(fail ? 1 : 0);
