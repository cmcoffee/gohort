// Runs the consent page's script (argv[2]) against a small stand-in DOM,
// in three cases, and prints PASS or FAIL lines.
'use strict';
var fs = require('fs');
var src = fs.readFileSync(process.argv[2], 'utf8');

function makeDOM() {
  function Node(tag) {
    this.tag = tag; this.attrs = {}; this.children = []; this.parentNode = null;
    this.listeners = {}; this.style = { setProperty: function () {} };
    this._text = ''; this.checked = false; this.disabled = false; this.selected = false;
  }
  Node.prototype.setAttribute = function (k, v) { this.attrs[k] = String(v); };
  Node.prototype.getAttribute = function (k) { return k in this.attrs ? this.attrs[k] : null; };
  Node.prototype.appendChild = function (c) { c.parentNode = this; this.children.push(c); return c; };
  Node.prototype.insertBefore = function (c, ref) {
    c.parentNode = this; var i = this.children.indexOf(ref);
    this.children.splice(i < 0 ? this.children.length : i, 0, c); return c;
  };
  Node.prototype.addEventListener = function (t, fn) { (this.listeners[t] = this.listeners[t] || []).push(fn); };
  Object.defineProperty(Node.prototype, 'textContent', {
    get: function () { return this.tag === '#text' ? this._text : this._text + this.children.map(function (c) { return c.textContent; }).join(''); },
    set: function (v) { this._text = String(v); this.children = []; }
  });
  Object.defineProperty(Node.prototype, 'value', {
    get: function () {
      if (this.tag !== 'select') return this.attrs.value;
      var opts = this.children, pick = opts.filter(function (o) { return o.selected; })[0] || opts[0];
      return pick ? pick.attrs.value : '';
    }
  });
  function fire(node, type) {
    for (var n = node; n; n = n.parentNode) (n.listeners[type] || []).forEach(function (fn) { fn({ target: node }); });
  }
  function all(node, out) { out = out || []; out.push(node); node.children.forEach(function (c) { all(c, out); }); return out; }
  var root = new Node('div');
  var doc = {
    getElementById: function (id) { return id === 'cs-root' ? root : null; },
    createElement: function (tag) { return new Node(tag); },
    createTextNode: function (t) { var n = new Node('#text'); n._text = String(t); return n; }
  };
  return { root: root, doc: doc, fire: fire, all: all };
}

function run(info, cat, check) {
  var dom = makeDOM(), posts = [], win = { location: {} };
  dom.root.setAttribute('data-info', JSON.stringify(info));
  var fetch = function (url, opts) {
    if (url === 'api/token-targets') return Promise.resolve({ json: function () { return cat; } });
    posts.push({ url: url, body: JSON.parse(opts.body) });
    return Promise.resolve({ ok: true, json: function () { return { redirect: 'https://client.example/cb?code=c1' }; } });
  };
  new Function('document', 'fetch', 'window', src)(dom.doc, fetch, win);
  return new Promise(function (r) { setTimeout(r, 10); }).then(function () {
    var nodes = dom.all(dom.root);
    var button = function (label) { return nodes.filter(function (n) { return n.tag === 'button' && n.textContent === label; })[0]; };
    var summary = nodes.filter(function (n) { return n.attrs.class === 'cs-summary'; })[0];
    return check({ nodes: nodes, button: button, summary: summary, posts: posts, win: win, fire: dom.fire });
  });
}

var failures = 0;
function expect(name, ok, detail) { if (!ok) failures++; console.log((ok ? 'PASS ' : 'FAIL ') + name + (ok ? '' : ': ' + detail)); }
var CAT = { features: [], targets: [{ value: 'agent:a1', label: 'Helper', group: 'Agents' }, { value: 'apptools:reading', label: 'Reading List', group: 'Apps' }],
  tools: [{ name: 'ask_agent', label: 'ask_agent' }], max_days: 90 };
var base = { req: 'r1', client: 'Desk Assistant', host: 'client.example', this_device: false, mcp_open: true };

run(base, CAT, function (p) {
  var s = p.summary && p.summary.textContent;
  expect('a new key starts where the key editor does', s === 'Approve lets Desk Assistant use: no agents; every app you can use; all tools. It stops working after 90 days without use. You can revoke it any time under API keys on your Account page.', s);
  var box = p.nodes.filter(function (n) { return n.tag === 'input' && n.attrs['data-v'] === 'agent:a1'; })[0];
  box.checked = true; p.fire(box, 'change');
  expect('ticking an agent names it in the summary', p.summary.textContent.indexOf('use: Helper; every app you can use; all tools.') > 0, p.summary.textContent);
  p.fire(p.button('Approve'), 'click');
  return Promise.resolve().then(function () { return new Promise(function (r) { setTimeout(r, 10); }); }).then(function () {
    var b = p.posts[0] && p.posts[0].body;
    expect('approve sends what was chosen', b && b.req === 'r1' && b.approve === true && b.expires_days === 90 &&
      JSON.stringify(b.scope) === '{"features":[],"targets":["agent:a1"]}', JSON.stringify(p.posts));
    expect('approve goes back to the client', p.win.location.href === 'https://client.example/cb?code=c1', p.win.location.href);
  });
}).then(function () {
  return run(Object.assign({}, base, { app: { value: 'apptools:reading', label: 'Reading List' } }), CAT, function (p) {
    expect('an app sign-in names the app alone', p.summary && p.summary.textContent.indexOf('use: Reading List, and nothing else.') > 0, p.summary && p.summary.textContent);
    expect('an app sign-in shows no picker', !p.nodes.some(function (n) { return n.tag === 'input'; }), 'found checkboxes');
    p.fire(p.button('Approve'), 'click');
    return new Promise(function (r) { setTimeout(r, 10); }).then(function () {
      var b = p.posts[0] && p.posts[0].body;
      expect('an app approval sends no scope', b && b.approve === true && !('scope' in b), JSON.stringify(b));
    });
  });
}).then(function () {
  return run(Object.assign({}, base, { mcp_open: false }), CAT, function (p) {
    expect('no MCP keys: nothing to approve', !p.button('Approve') && !!p.button('Deny'), 'buttons wrong');
    p.fire(p.button('Deny'), 'click');
    return new Promise(function (r) { setTimeout(r, 10); }).then(function () {
      var b = p.posts[0] && p.posts[0].body;
      expect('deny sends a refusal', b && b.approve === false && !('scope' in b), JSON.stringify(b));
    });
  });
}).then(function () {
  return run(Object.assign({}, base, { described_at: 'client.example' }), CAT, function (p) {
    var text = p.nodes.map(function (n) { return n.tag === '#text' ? n.textContent : ''; }).join('');
    expect('a document client says where it is published', text.indexOf('published at client.example') >= 0 || p.nodes.some(function (n) {
      return n.attrs.class === 'cs-dest' && n.textContent === 'client.example' && n.parentNode && n.parentNode.textContent.indexOf('published at') >= 0;
    }), 'not shown');
  });
}).then(function () {
  return run(base, CAT, function (p) {
    expect('a registered client says nothing of a document', !p.nodes.some(function (n) { return n.tag === '#text' && n.textContent.indexOf('published at') >= 0; }), 'shown');
  });
}).then(function () {
  if (failures) process.exitCode = 1;
}).catch(function (e) { console.log('FAIL harness: ' + (e && e.stack || e)); process.exitCode = 1; });
