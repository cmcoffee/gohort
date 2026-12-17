// A markdown table in a reply is drawn as a table.
//
// The chat renderer had no table rule at all: a model's table came out as one
// paragraph of "| a | b |" lines joined by <br>. This drives the prelude's
// real mdToHTML with the shapes models write.
var fs = require('fs');
var src = fs.readFileSync(__dirname + '/../00_prelude.js', 'utf8');

var fail = 0;
function check(label, cond, got) {
  if (cond) console.log('ok   ' + label);
  else { fail++; console.log('FAIL ' + label + '\n  got ' + JSON.stringify(got)); }
}
function lift(start) {
  var i = src.indexOf(start);
  if (i < 0) { console.log('FAIL ' + start + ' is gone'); process.exit(1); }
  var depth = 0, j = src.indexOf('{', i);
  for (; j < src.length; j++) {
    if (src[j] === '{') depth++;
    else if (src[j] === '}' && --depth === 0) break;
  }
  return src.slice(i, j + 1);
}
var window = {};
eval(lift('function mdToHTML('));

var out = mdToHTML('| Name | Size |\n|------|------|\n| a | 1 |\n| b | 2 |');
check('a plain table is a table', out.indexOf('<table><thead><tr><th>Name</th><th>Size</th></tr></thead><tbody><tr><td>a</td><td>1</td></tr><tr><td>b</td><td>2</td></tr></tbody></table>') >= 0, out);
check('no pipe text is left behind', out.indexOf('|') < 0, out);

out = mdToHTML('Here are the results:\n| A | B |\n| --- | --- |\n| 1 | 2 |\nThat is all.');
check('no blank line is needed before or after', out.indexOf('<p>Here are the results:</p><table>') >= 0 && out.indexOf('</table><p>That is all.</p>') >= 0, out);

out = mdToHTML('A | B\n--|--\n1 | 2');
check('outer pipes are optional', out.indexOf('<th>A</th><th>B</th>') >= 0 && out.indexOf('<td>1</td><td>2</td>') >= 0, out);

out = mdToHTML('| L | C | R |\n|:--|:-:|--:|\n| a | b | c |');
check('colons set the alignment', out.indexOf('<th style="text-align:left">L</th><th style="text-align:center">C</th><th style="text-align:right">R</th>') >= 0 &&
  out.indexOf('<td style="text-align:right">c</td>') >= 0, out);

out = mdToHTML('| A | B |\n|-|-|\n| only one |\n| 1 | 2 | 3 |');
check('a short row is padded, a long one cut', out.indexOf('<tr><td>only one</td><td></td></tr>') >= 0 && out.indexOf('<td>3</td>') < 0, out);

out = mdToHTML('| Cmd | Note |\n|---|---|\n| `a | b` | x \\| y |');
check('a pipe in code or escaped stays in its cell', out.indexOf('<td><code>a | b</code></td><td>x | y</td>') >= 0, out);

out = mdToHTML('| A | B |\n|---|---|\n| **bold** | [site](https://example.com) |');
check('bold and links are drawn inside a cell', out.indexOf('<td><strong>bold</strong></td>') >= 0 &&
  out.indexOf('<td><a href="https://example.com" target="_blank" rel="noopener">site</a></td>') >= 0, out);

out = mdToHTML('| A | B |\n|---|---|\n| *x | y* |');
check('emphasis does not run across a cell edge', out.indexOf('<em>') < 0, out);

out = mdToHTML('| A | B |\n|---|---|\n| https://example.com/x | 2 |');
check('a bare address in a cell is a link', out.indexOf('<td><a href="https://example.com/x"') >= 0, out);

out = mdToHTML('| A | B |\r\n|---|---|\r\n| 1 | 2 |\r\n\r\nNext paragraph.');
check('Windows line ends', out.indexOf('<td>1</td><td>2</td>') >= 0 && out.indexOf('<p>Next paragraph.</p>') >= 0, out);

out = mdToHTML('a | b is prose\nand so is this');
check('a pipe without a separator row is prose', out.indexOf('<table') < 0 && out.indexOf('<p>a | b is prose<br>and so is this</p>') >= 0, out);

out = mdToHTML('| just one |\n|---|\n| x |');
check('a one-column "table" stays prose', out.indexOf('<table') < 0, out);

out = mdToHTML('```\n| A | B |\n|---|---|\n```');
check('a table inside a code fence is code', out.indexOf('<table') < 0 && out.indexOf('<pre><code>| A | B |') >= 0, out);

out = mdToHTML('- one\n- two\n\n| A | B |\n|---|---|\n| 1 | 2 |');
check('a table after a list', out.indexOf('<ul><li>one</li><li>two</li></ul>') >= 0 && out.indexOf('<td>1</td>') >= 0, out);

out = mdToHTML('| A | B |\n|---|---|\n| <b>x</b> | 2 |');
check('cell text is escaped', out.indexOf('&lt;b&gt;x&lt;/b&gt;') >= 0 && out.indexOf('<b>x') < 0, out);

out = mdToHTML('[`code` link](https://example.com)');
check('a link around code is drawn whole', out.indexOf('<a href="https://example.com" target="_blank" rel="noopener"><code>code</code> link</a>') >= 0 && !//.test(out), out);

out = mdToHTML('### See https://example.com');
check('an address in a heading is a link', out.indexOf('<h3>See <a href="https://example.com"') >= 0, out);

if (fail) { console.log(fail + ' failed'); process.exit(1); }
