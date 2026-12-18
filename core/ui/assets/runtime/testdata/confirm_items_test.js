// A confirm card may carry a checklist (d.items): one row per item, ticked
// unless the item says otherwise. An answer marked with_items sends the ticked
// ids as `picked` and cannot be pressed while none is ticked; other answers
// post as before. A settled card (the click, or a confirm_resolved frame with
// picked) shows what was kept and stops changing. Driven against the shipped
// source with a small DOM stand-in.
var fs = require('fs');
var src = fs.readFileSync(__dirname + '/../30_agent_loop_panel.js', 'utf8');
var css = fs.readFileSync(__dirname + '/../../runtime.css', 'utf8');

var fail = 0;
function check(label, cond) {
  if (cond) console.log('ok   ' + label);
  else { fail++; console.log('FAIL ' + label); }
}
function lift(start) {
  var i = src.indexOf(start), depth = 0, j = src.indexOf('{', i);
  for (; j < src.length; j++) {
    if (src[j] === '{') depth++;
    else if (src[j] === '}' && --depth === 0) break;
  }
  return src.slice(i, j + 1);
}

// The DOM stand-in: enough of an element for the card's code.
function node(tag) {
  var n = {tag: tag, kids: [], attrs: {}, listeners: {}, className: '', checked: false, disabled: false, textContent: '', parentNode: null,
    appendChild: function(k) { k.parentNode = this; this.kids.push(k); return k; },
    addEventListener: function(ev, fn) { this.listeners[ev] = fn; },
    setAttribute: function(k, v) { this.attrs[k] = v; if (k === 'type') this.type = v; },
    all: function() { var out = []; this.kids.forEach(function(k) { if (k.tag) { out.push(k); out = out.concat(k.all()); } }); return out; },
    querySelectorAll: function(sel) { var tags = sel.split(',').map(function(s) { return s.trim(); });
      return this.all().filter(function(k) { return tags.indexOf(k.tag) >= 0; }); },
    querySelector: function(sel) { var c = sel.replace(/^\./, ''); return this.all().filter(function(k) { return (' ' + k.className + ' ').indexOf(' ' + c + ' ') >= 0; })[0] || null; },
    replaceWith: function(o) { var p = this.parentNode, i = p.kids.indexOf(this); p.kids[i] = o; o.parentNode = p; },
    classList: null};
  n.classList = {add: function() { for (var i = 0; i < arguments.length; i++) n.className += ' ' + arguments[i]; },
    remove: function() {}, contains: function(c) { return (' ' + n.className + ' ').indexOf(' ' + c + ' ') >= 0; }};
  return n;
}
var cards = {};
var document = {getElementById: function(id) { return cards[id] || null; }};
function el(tag, opts, children) {
  var n = node(tag);
  for (var k in (opts || {})) {
    if (k === 'class') n.className = opts[k];
    else if (k.indexOf('on') === 0) n.addEventListener(k.slice(2), opts[k]);
    else n.setAttribute(k, opts[k]);
  }
  (children || []).forEach(function(c) {
    if (c == null) return;
    if (typeof c === 'string') { var t = node(''); t.textContent = c; n.kids.push(t); } else n.appendChild(c);
  });
  if (n.attrs.id) cards[n.attrs.id] = n;
  return n;
}
function text(n) { return n.textContent + n.kids.map(text).join(''); }
var window = {};
var convoLog = node('div'), activityLog = null, thinkingEl = null;
function scrollConvo() {}
function keepPendingInterjectionsLast() {}
function showToast() {}
var posted = [];
var cfg = {confirm_url: 'api/confirm'};
function fetchJSON(url, opts) { posted.push(JSON.parse(opts.body)); return {then: function(f) { f(); return {catch: function() {}}; }}; }
function editConfirmInput() {}

eval(lift('function confirmChecklist(items, onCount)'));
eval(lift('function settleConfirmCard(id, value, label, picked)'));
eval(lift('function submitConfirm(id, action, card, btn, input)'));
eval(lift('function addConfirm(d)'));

function card(id) {
  addConfirm({id: id, prompt: 'Delete these?', items: [
    {id: 'm1', fields: ['Invoice', 'billing@example.com'], ticked: true},
    {id: 'm2', fields: ['Lunch?'], ticked: true},
    {id: 'm3', note: 'not found', ticked: false}],
    actions: [{label: 'Allow once', value: 'allow', with_items: true}, {label: 'Deny', value: 'deny', variant: 'danger'}]});
  var c = cards['confirm-' + id];
  var boxes = c.all().filter(function(n) { return n.tag === 'input' && n.type === 'checkbox'; });
  var buttons = c.all().filter(function(n) { return n.tag === 'button'; });
  var by = function(label) { return buttons.filter(function(b) { return text(b) === label; })[0]; };
  return {c: c, boxes: boxes, allow: by('Allow once'), deny: by('Deny'), all: by('All'), none: by('None')};
}

var k = card('a');
check('one row per item', k.boxes.length === 3);
check('ticked unless the item says not', k.boxes[0].checked && k.boxes[1].checked && !k.boxes[2].checked);
check('an item with no fields shows its id, and its note', text(k.c).indexOf('m3') >= 0 && text(k.c).indexOf('not found') >= 0);
check('the fields are shown', text(k.c).indexOf('billing@example.com') >= 0);
check('says how many are ticked', text(k.c).indexOf('2 of 3 ticked') >= 0);

k.boxes[0].checked = false; k.boxes[0].listeners.change();
k.allow.listeners.click();
check('Allow sends what is ticked', posted.length === 1 && JSON.stringify(posted[0]) === '{"id":"a","value":"allow","picked":["m2"]}');
check('the settled card is stamped', text(k.c).indexOf('Allow once') >= 0 && k.c.className.indexOf('ui-agent-confirm-resolved') >= 0);
check('and its ticks stop changing', k.boxes.every(function(b) { return b.disabled; }));
check('and it says what was kept', text(k.c).indexOf('1 of 3 kept ticked') >= 0);

k = card('b');
k.none.listeners.click();
check('None unticks every row', k.boxes.every(function(b) { return !b.checked; }));
check('Allow cannot be pressed with nothing ticked', k.allow.disabled === true);
check('Deny still can', k.deny.disabled === false);
k.all.listeners.click();
check('All ticks every row, the unticked one too', k.boxes.every(function(b) { return b.checked; }) && k.allow.disabled === false);
k.deny.listeners.click();
check('Deny posts as before, with no ticks', JSON.stringify(posted[1]) === '{"id":"b","value":"deny"}');

// A replayed card settled by the server's frame shows what the answer kept.
k = card('c');
settleConfirmCard('c', 'allow', 'Allowed: 1 of 3', ['m1']);
check('a confirm_resolved frame sets the ticks to what was kept', k.boxes[0].checked && !k.boxes[1].checked && !k.boxes[2].checked);
check('and locks them', k.boxes.every(function(b) { return b.disabled; }));
check('the frame passes picked through', src.indexOf('settleConfirmCard(ev.id, ev.value, ev.label, ev.picked)') > 0);

// A card without items is the card it always was.
addConfirm({id: 'd', prompt: 'Run?', actions: [{label: 'Allow', value: 'allow'}]});
check('no checklist without items', !cards['confirm-d']._uiChecklist && cards['confirm-d'].querySelector('.ui-agent-confirm-items') === null);

check('the checklist is styled', css.indexOf('.ui-agent-confirm-items-list {') >= 0 && css.indexOf('.ui-agent-confirm-item {') >= 0);

if (fail) { console.log(fail + ' failed'); process.exit(1); }
