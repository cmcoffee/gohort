// An answer on a confirm card can carry text the person checks before it is
// sent (action.input): choosing it swaps the buttons for the field, prefilled,
// with its label and help, a send button named for the answer, and Back. The
// text goes out as `input` beside the value; answers without one post as they
// did. A refusal re-enables the field rather than settling the card. Checked
// against the shipped source and styles.
var fs = require('fs');
var src = fs.readFileSync(__dirname + '/../30_agent_loop_panel.js', 'utf8');
var css = fs.readFileSync(__dirname + '/../../runtime.css', 'utf8');

var fail = 0;
function check(label, cond) {
  if (cond) console.log('ok   ' + label);
  else { fail++; console.log('FAIL ' + label); }
}

var add = src.slice(src.indexOf('function addConfirm(d) {'), src.indexOf('function settleConfirmCard('));
check('an answer with input opens the field instead of sending',
  add.indexOf('if (a.input) { editConfirmInput(id, a, card, btns); return; }') > 0);

var edit = src.slice(src.indexOf('function editConfirmInput('), src.indexOf('function submitConfirm('));
check('the field starts with the suggested text', edit.indexOf("value: spec.value || ''") > 0);
check('the label and help are shown', edit.indexOf('spec.label') > 0 && edit.indexOf('spec.help') > 0);
check('sending carries what is in the field', edit.indexOf('submitConfirm(id, action, card, send, field.value)') > 0);
check('Back puts the buttons back', edit.indexOf('row.replaceWith(btns)') > 0);
check('the field row is replaced when the card settles', edit.indexOf("class: 'ui-agent-confirm-btns ui-agent-confirm-edit'") > 0);

var submit = src.slice(src.indexOf('function submitConfirm('), src.indexOf('window.uiResolveBlock'));
check('input rides with the value', submit.indexOf('var body = {id: id, value: value};') > 0 &&
  submit.indexOf('if (input !== undefined) body.input = input;') > 0 && submit.indexOf('body: JSON.stringify(body)') > 0);
check('a refusal re-enables to fix it', /catch\(function\(err\) \{[\s\S]{0,200}b\.disabled = false/.test(submit));

check('the field is styled', css.indexOf('.ui-agent-confirm-input {') >= 0 && css.indexOf('.ui-agent-confirm-edit {') >= 0);

// Answering a card moves the thinking dots below it: the turn goes on, and
// what comes next appears there, not above every card it asked.
function lift(start) {
  var i = src.indexOf(start), depth = 0, j = src.indexOf('{', i);
  for (; j < src.length; j++) {
    if (src[j] === '{') depth++;
    else if (src[j] === '}' && --depth === 0) break;
  }
  return src.slice(i, j + 1);
}
function node(cls) {
  var n = {cls: cls, kids: [], parentNode: null, classList: {list: [], add: function() { this.list.push.apply(this.list, arguments); }, contains: function(c) { return this.list.indexOf(c) >= 0; }},
    querySelectorAll: function() { return []; }, querySelector: function() { return null; }, appendChild: function(k) { this.kids.push(k); }};
  return n;
}
var convoLog = {kids: [], appendChild: function(n) { var i = this.kids.indexOf(n); if (i >= 0) this.kids.splice(i, 1); this.kids.push(n); n.parentNode = this; }};
var thinkingEl = node('thinking'), card = node('card'), scrolled = 0, kept = 0;
convoLog.appendChild(thinkingEl);
convoLog.appendChild(card);
var document = {getElementById: function(id) { return id === 'confirm-c1' ? card : null; }};
var ended = [];
var window = {uiWaitingEnd: function(key) { ended.push(key); }};
function el(tag, attrs, kids) { return node(attrs && attrs['class']); }
function keepPendingInterjectionsLast() { kept++; }
function scrollConvo() { scrolled++; }
eval(lift('function settleConfirmCard(id, value, label, picked)'));
settleConfirmCard('c1', 'allow', 'Allow');
check('answered, the card is followed by the thinking dots', convoLog.kids[0] === card && convoLog.kids[1] === thinkingEl);
check('answered, the card stops waiting on the person', ended.length === 1 && ended[0] === 'confirm-c1');
check('with notes still last and the view following', kept === 1 && scrolled === 1);
var over = node('card2');
convoLog.kids = [over]; thinkingEl.parentNode = null;
document.getElementById = function() { return over; };
settleConfirmCard('c2', 'deny', 'Deny');
check('a turn that has finished grows no dots', convoLog.kids.length === 1);

// A note for a card already shown (confirm_note) goes above its buttons,
// or above the stamp once answered; a second replaces the first, and a note
// for no card on the page, or with nothing in it, changes nothing.
check('the stream hands a note to its card',
  /case 'confirm_note':\s*noteConfirmCard\(ev\.id, ev\.text \|\| ''\);/.test(src));
eval(lift('function noteConfirmCard(id, text)'));
function noted(rowCls) {
  var c = {kids: [], placed: null, querySelector: function(sel) {
      if (sel === '.ui-agent-confirm-note') return this.kids.filter(function(k) { return k.cls === 'ui-agent-confirm-note'; })[0] || null;
      return sel.indexOf(rowCls) >= 0 ? this.row : null;
    },
    insertBefore: function(n, at) { this.placed = at; this.kids.push(n); }};
  c.row = {cls: rowCls};
  return c;
}
var withBtns = noted('ui-agent-confirm-btns');
document.getElementById = function(id) { return id === 'confirm-n1' ? withBtns : null; };
noteConfirmCard('n1', 'In plain words: restarts the web service.');
check('the note goes above the buttons', withBtns.kids.length === 1 && withBtns.placed === withBtns.row &&
  withBtns.kids[0].textContent === 'In plain words: restarts the web service.');
noteConfirmCard('n1', 'In plain words: restarts web.');
check('a second note replaces the first', withBtns.kids.length === 1 && withBtns.kids[0].textContent === 'In plain words: restarts web.');
noteConfirmCard('n1', '   ');
check('an empty note changes nothing', withBtns.kids[0].textContent === 'In plain words: restarts web.');
noteConfirmCard('gone', 'In plain words: anything.');
check('a note for no card is dropped', withBtns.kids.length === 1);
var answered = noted('ui-agent-confirm-status');
document.getElementById = function() { return answered; };
noteConfirmCard('n2', 'In plain words: lists files.');
check('on an answered card it goes above the stamp', answered.placed === answered.row && answered.kids.length === 1);
check('the note is styled', css.indexOf('.ui-agent-confirm-note {') >= 0);

process.exit(fail ? 1 : 0);
