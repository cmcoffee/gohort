// A wizard whose form the assistant stands in for (Draft with AI, opened in
// the form's place) keeps no Back or Next in the dialog's footer: they moved
// through steps nobody could see, so Next seemed to do nothing until Create
// turned up on the last step. With the steps hidden the footer offers only
// the submit; a submit with a required field empty puts the assistant away
// and shows the step that needs it; closing the assistant brings Back and
// Next back. Checked against the shipped source, and show() driven with
// stand-ins for what it draws.
var fs = require('fs');
var basics = fs.readFileSync(__dirname + '/../10_basics.js', 'utf8');
var assist = fs.readFileSync(__dirname + '/../06_assist_editor.js', 'utf8');

var fail = 0;
function check(label, cond) {
  if (cond) console.log('ok   ' + label);
  else { fail++; console.log('FAIL ' + label); }
}
function lift(src, start) {
  var i = src.indexOf(start), depth = 0, j = src.indexOf('{', i);
  if (i < 0) return '';
  for (; j < src.length; j++) {
    if (src[j] === '{') depth++;
    else if (src[j] === '}' && --depth === 0) break;
  }
  return src.slice(i, j + 1);
}

// show(i), driven: three steps, a footer, the steps shown or hidden.
var showSrc = lift(basics, 'function show(i) {');
check('the wizard draws its steps with show()', showSrc.length > 0);
function btn() { return {style: {}}; }
function footerAt(i, hidden) {
  var steps = [{fields: []}, {fields: []}, {fields: []}];
  var bodies = steps.map(function() { return {style: {}}; });
  var backBtn = btn(), nextBtn = btn(), footSubmit = btn(), finishWrap = btn(), note = btn();
  var foot = {}, idx = 0, wizardAt = 0, wizardStepsHidden = hidden, openFired = {}, suggestOnOpen = [];
  function refreshRail() {}
  function nextVisible(j, dir) { var n = j + dir; return (n >= 0 && n < steps.length) ? n : -1; }
  eval(showSrc);
  show(i);
  return {back: backBtn.style.display !== 'none', next: nextBtn.style.display !== 'none',
    submit: footSubmit.style.display !== 'none'};
}
var first = footerAt(0, false), mid = footerAt(1, false), last = footerAt(2, false);
check('by hand, the first step offers Next only', !first.back && first.next && !first.submit);
check('by hand, a middle step offers Back and Next', mid.back && mid.next && !mid.submit);
check('by hand, the last step offers Back and the submit', last.back && !last.next && last.submit);
[0, 1].forEach(function(i) {
  var f = footerAt(i, true);
  check('with the steps hidden, step ' + (i + 1) + ' offers only the submit', !f.back && !f.next && f.submit);
});

// The form handle lets the assistant hide the steps, and hear when a
// submit needs them back.
var handle = basics.slice(basics.indexOf('wrap.uiForm = {'), basics.indexOf('function markFilled()'));
check('hideSteps keeps the choice and redraws the footer',
  /hideSteps: function\(on\) \{\s*wizardStepsHidden = !!on;\s*if \(stepVisibilityHook\) stepVisibilityHook\(\);/.test(handle));
var guard = lift(basics, 'submitGuard = function() {');
check('a submit missing a field, steps hidden, asks for the form before jumping to the step',
  guard.indexOf('if (wizardStepsHidden && typeof wrap.uiForm.onNeedsForm === \'function\') wrap.uiForm.onNeedsForm();') > 0 &&
  guard.indexOf('onNeedsForm()') < guard.indexOf('show(j)'));

// The assistant, opened in the form's place, hides the steps; put away, it
// shows them again; beside the form, the steps stay.
var open = lift(assist, 'function open() {');
var openSwap = open.slice(open.indexOf('} else {'));
check('opening in the form\'s place hides the steps', openSwap.indexOf('f.hideSteps(true)') > 0);
check('opening beside the form leaves the steps', open.slice(0, open.indexOf('} else {')).indexOf('hideSteps') < 0);
check('closing shows the steps again', lift(assist, 'function close() {').indexOf('f.hideSteps(false)') > 0);
check('a submit needing the form closes the assistant', assist.indexOf('if (!beside) f.onNeedsForm = close;') > 0);
check('a submit that went through shows the steps again', lift(assist, 'f.onSaved = function() {').indexOf('f.hideSteps(false)') > 0);

if (fail) { console.log(fail + ' FAIL'); process.exit(1); }
