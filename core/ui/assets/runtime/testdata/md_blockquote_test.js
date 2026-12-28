// A run of lines opening with ">" is a quote.
//
// The renderer had no rule for them, so a line an agent quoted with ">" was
// shown with the mark in front of it, in a paragraph with the prose around
// it. The quote check reads those lines as quotes; the page now shows them as
// one.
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

var out = mdToHTML('The log said:\n\n> **Error:** connection refused\n> by the upstream');
check('quoted lines are one quote, each on its own line, with their formatting',
  out.indexOf('<blockquote><p><strong>Error:</strong> connection refused<br>by the upstream</p></blockquote>') >= 0 && out.indexOf('&gt;') < 0, out);

out = mdToHTML('> first paragraph\n>\n> second paragraph');
check('a ">" with nothing after it starts a new paragraph in the quote',
  out.indexOf('<blockquote><p>first paragraph</p><p>second paragraph</p></blockquote>') >= 0, out);

out = mdToHTML('> > said inside a quote');
check('a quote inside a quote is shown as one', out.indexOf('<blockquote><p>said inside a quote</p></blockquote>') >= 0, out);

out = mdToHTML('> the quoted line\nthe answer goes on here');
check('a line without the mark ends the quote', out.indexOf('</blockquote><p>the answer goes on here</p>') >= 0, out);

out = mdToHTML('> run `a > b` and see [the guide](https://example.test/g)');
check('code and links in a quote are rendered as they are anywhere',
  out.indexOf('<code>a &gt; b</code>') >= 0 && out.indexOf('<a href="https://example.test/g"') >= 0 && out.indexOf('<blockquote>') === 0, out);

out = mdToHTML('```\n> not a quote in code\n```');
check('a ">" in a block of code is left as it is', out.indexOf('<blockquote>') < 0 && out.indexOf('&gt; not a quote in code') >= 0, out);

out = mdToHTML('when x > y the job stops');
check('a ">" inside a line is not a quote', out.indexOf('<blockquote>') < 0 && out.indexOf('x &gt; y') >= 0, out);

out = mdToHTML('> <img src=x onerror=alert(1)>');
check('a quote is escaped as any line is', out.indexOf('<img') < 0 && out.indexOf('&lt;img') >= 0, out);

if (fail) process.exit(1);
