// section_frames draws each "_section" of a cards layout as a frame, the
// .ui-section a page's sections use, titled with its row count. A page whose
// sections are different states (running, stopped, done) read as one long
// list under small grey labels.
var fs = require('fs');
var src = fs.readFileSync(__dirname + '/../30_agent_loop_panel.js', 'utf8');

var fail = 0;
function check(label, cond) {
  if (cond) console.log('ok   ' + label);
  else { fail++; console.log('FAIL ' + label); }
}

check('the option is read off the item', /item\.section_frames/.test(src));
check('a frame is the page section style, with its title bar',
  /el\('section', \{class: 'ui-section ui-card-section'\}\)/.test(src) && /class: 'ui-section-h'\}, \[row\._section \+ ' \(' \+/.test(src));
// The count is of the section's own rows; a link group's header row is the
// group, not one of its members.
check('the count leaves out group header rows', /row\._section && !row\._group_head\) sectionCounts/.test(src));
// Cards and link groups land inside the section's frame, not after it.
check('cards go into the frame', /var target = groupBox \|\| sectionHost;/.test(src));
check('link groups go into the frame', /sectionHost\.appendChild\(groupBox\)/.test(src));
// Without the option a page draws exactly what it did before.
check('the plain heading stays for every other page',
  /\} else \{\s*host\.appendChild\(el\('div', \{style: 'margin:0\.9rem 0 0\.35rem;/.test(src));

process.exit(fail ? 1 : 0);
