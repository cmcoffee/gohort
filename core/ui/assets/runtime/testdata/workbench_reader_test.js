// A workbench can be a place to read (reader) and can open the record its
// address names (open_param).
//
// reader: documents to read, not write. The chat column is neither mounted
// nor drawn, a row gets no delete (which otherwise falls back to the record
// URL, so a reader would have offered to delete every document), and there
// is no co-author button.
//
// open_param: the address names the open record, so a guide can be linked
// to and a reload comes back to it; and a link in a document to this page
// naming another record opens it in place instead of loading the page again.

var fs = require('fs');
var src = fs.readFileSync(__dirname + '/../70_misc.js', 'utf8');

var fail = 0;
function check(name, cond) {
  if (cond) { console.log('ok   ' + name); return; }
  fail++;
  console.log('FAIL ' + name);
}

check('a reader mounts no chat', src.indexOf('if (!cfg.reader) mountComponent(chatMount, right);') >= 0);
check('a reader draws no chat column', src.indexOf('if (!cfg.reader) root.appendChild(right);') >= 0);
check('a reader has no pane switch to a chat', /var panes = \{show: function\(\) \{\}\};\s*if \(!cfg\.reader\) \{\s*panes = makePaneSwitch/.test(src));
check("a reader's titles wrap", src.indexOf("class: 'ui-wb' + (cfg.reader ? ' ui-wb-reader' : '')") >= 0 &&
  /\.ui-wb-reader \.ui-wb-item-label \{ white-space: normal;/.test(fs.readFileSync(__dirname + '/../../runtime.css', 'utf8')));
check("a reader's row with rows under it opens to them when picked",
  src.indexOf("if (cfg.reader && hasKids && !openRows[id]) { openRows[id] = true; loadList(); return; }") >= 0);
check("the phone's title bar names the open record however it was opened",
  src.indexOf("if (switched && rec && rec[itemLabel]) drawer.mobileTitle.textContent = rec[itemLabel];") >= 0);
check("a reader's rows have no delete", src.indexOf("var delURL = cfg.reader ? '' : (cfg.delete_url || cfg.record_url || '');") >= 0);
check('a reader has no co-author button', src.indexOf("(cfg.coauthor !== false) && !cfg.reader &&") >= 0);

check('the address follows the open record',
  /function loadViewer\(id\) \{\s*selectedId = id;[\s\S]{0,400}here\.searchParams\.set\(cfg\.open_param, id\);[\s\S]{0,200}history\.replaceState/.test(src));
check('the page opens the record its address names, before the list loads (so the way to it is folded open)',
  /wanted = new URLSearchParams\(location\.search\)\.get\(cfg\.open_param\);[\s\S]{0,80}if \(wanted\) loadViewer\(wanted\);\s*\}\s*loadList\(\);/.test(src));
check('a link to this page naming a record opens it in place',
  /var id = to\.searchParams\.get\(cfg\.open_param\);\s*if \(!id \|\| to\.origin !== location\.origin \|\| to\.pathname !== location\.pathname\) return;\s*ev\.preventDefault\(\);\s*loadViewer\(id\);/.test(src));
check('a modified click is left to the browser (a new tab)',
  src.indexOf('ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey) return;') >= 0);

process.exit(fail ? 1 : 0);
