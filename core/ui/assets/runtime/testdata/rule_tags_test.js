// Harness: the per-row tags of a rules field (FormField.RowTags), as drawn.
// A chip per tag removes it, the picker adds one of the choices not on the
// row yet, a tag not among the choices is kept and flagged, and the row's
// mode marker and text survive every change.
var fs = require('fs');
var dir = __dirname + '/..';
var fail = 0;
function check(label, cond) {
  if (cond) console.log('ok   ' + label);
  else { fail++; console.log('FAIL ' + label); }
}
function lift(src, start, end, label) {
  var i = src.indexOf(start), j = src.indexOf(end, i);
  if (i < 0 || j < 0) { console.log('FAIL ' + label + ' is gone'); process.exit(1); }
  return src.slice(i, j);
}
var prelude = fs.readFileSync(dir + '/00_prelude.js', 'utf8');
eval(lift(prelude, 'function uiRuleModeOf', '// end rule modes', 'the rule helpers'));
var basics = fs.readFileSync(dir + '/10_basics.js', 'utf8');

// A DOM just big enough for the box: elements with children, listeners, a value.
function el(tag, attrs, kids) {
  var n = {tag: tag, attrs: attrs || {}, kids: [], on: {}, title: ''};
  n.className = n.attrs.class || '';
  n.value = n.attrs.value || '';
  n.text = (kids || []).map(function(k) { return typeof k === 'string' ? k : ''; }).join('');
  n.appendChild = function(c) { n.kids.push(c); };
  n.addEventListener = function(k, fn) { n.on[k] = fn; };
  return n;
}
var modes = [{marker: '', label: 'Block'}, {marker: '?', label: 'Attempt recovery'}];
var rowModes = modes;
var rowTags = {prefix: '#', none: 'any action', add: '+ tool', help: 'pick a tool',
  choices: [{value: 'outside_search', label: 'outside_search: every search that leaves the network'}, {value: 'web_search', label: 'web_search'}]};
var rules = ['? #web_search #gone_tool Never search for X'];
var saved = 0, drawn = 0;
function persist() { saved++; }
function renderRules() { drawn++; }
eval(lift(basics, '        function ruleParts(line) {', '        function ruleBody(line)', 'ruleParts and ruleLine'));
eval(lift(basics, '        function setRuleMode(idx, mi, body) {', '        function renderRules() {', 'setRuleMode and ruleTagsBox'));

var ti = {value: 'Never search for X'};
var box = ruleTagsBox(0, ti);
var chips = box.kids.filter(function(k) { return k.tag === 'button'; });
var sel = box.kids.filter(function(k) { return k.tag === 'select'; })[0];
check('a chip per tag', chips.length === 2 && chips[0].text.indexOf('#web_search') === 0);
check('a tag not among the choices is flagged, not dropped', /not available/.test(chips[1].text) && /ui-rules-tag-gone/.test(chips[1].className));
var offered = sel.kids.map(function(o) { return o.value; });
check('the picker offers what is not on the row yet', JSON.stringify(offered) === JSON.stringify(['', 'outside_search']));
check('with tags its prompt is Add', sel.kids[0].text === '+ tool');

sel.value = 'outside_search'; sel.on.change();
check('picking adds the tag and keeps the mode and text', rules[0] === '? #web_search #gone_tool #outside_search Never search for X' && saved === 1 && drawn === 1);

// The field draws the row again after every change.
box = ruleTagsBox(0, ti);
box.kids[1].on.click();
check('a chip removes its tag and only that', rules[0] === '? #web_search #outside_search Never search for X');

ti.value = 'Never search for Y';
box = ruleTagsBox(0, ti);
box.kids[0].on.click();
box = ruleTagsBox(0, ti);
box.kids[0].on.click();
check('the text being typed is kept with a tag change', rules[0] === '? Never search for Y');

box = ruleTagsBox(0, ti);
sel = box.kids[0];
check('no tags: the prompt says it applies to any action, with help', sel.tag === 'select' && sel.kids[0].text === 'any action' && sel.title === 'pick a tool' && sel.kids.length === 3);
rules[0] = '#web_search Never X';
setRuleMode(0, 1, 'Never X');
check('a mode picked keeps the tags', rules[0] === '? #web_search Never X');
console.log(fail === 0 ? '\nALL PASS' : '\n' + fail + ' FAILURES');
process.exit(fail ? 1 : 0);
