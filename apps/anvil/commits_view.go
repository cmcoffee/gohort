package anvil

// A project's commits: the repository's history under the project's folder,
// newest first, each opening to what it changed. A checkout's work is
// committed in Anvil (commit.go), and there was no way to read back what had
// been: Changes shows only what differs from the last commit. An app's
// project has History, the versions it went live as (app_history_view.go),
// in its place.
//
//	GET api/project/<id>/commits                {commits: [...], shallow}
//	GET api/project/<id>/commits/show?commit=   {diff}

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/cmcoffee/gohort/core/jsonapi"
)

const (
	// commitsShown is how many commits the view lists.
	commitsShown = 200
	// commitDiffMax is how much of one commit's diff the view shows.
	commitDiffMax = 400 << 10
)

// projectCommit is one commit as the view lists it.
type projectCommit struct {
	Hash    string `json:"hash"`
	Short   string `json:"short"`
	Author  string `json:"author"`
	When    string `json:"when"`
	Subject string `json:"subject"`
	Body    string `json:"body,omitempty"`
}

// commitHashRe is a commit as the view names one: hex, abbreviated or whole.
var commitHashRe = regexp.MustCompile(`^[0-9a-f]{4,64}$`)

// commitsBase is the project the call names and its folder, when it is one
// under version control.
func (T *Anvil) commitsBase(c *jsonapi.Call) (string, error) {
	p, err := T.projectOf(c)
	if err != nil {
		return "", err
	}
	base, err := p.baseDir()
	if err != nil {
		return "", jsonapi.BadRequest(err.Error())
	}
	if !isGitRepo(base) {
		return "", jsonapi.BadRequest("this project is not under version control, so it has no commits")
	}
	return base, nil
}

// handleCommits lists the project's commits, newest first.
func (T *Anvil) handleCommits(c *jsonapi.Call) (any, error) {
	base, err := T.commitsBase(c)
	if err != nil {
		return nil, err
	}
	out, err := runGit(base, "log", "-n", strconv.Itoa(commitsShown), "--no-color", "--format=%H%x1f%h%x1f%an%x1f%aI%x1f%s%x1f%b%x1e", "--", ".")
	if err != nil {
		// A repository with no commits yet has no log, which is not a fault.
		if strings.Contains(err.Error(), "does not have any commits") || strings.Contains(err.Error(), "bad default revision") {
			return map[string]any{"commits": []projectCommit{}}, nil
		}
		return nil, jsonapi.BadRequest(err.Error())
	}
	commits := parseCommits(out)
	return map[string]any{"commits": commits, "shallow": isShallowRepo(base), "more": len(commits) >= commitsShown}, nil
}

// parseCommits reads git log in the view's format: fields split by 0x1f,
// commits by 0x1e.
func parseCommits(out string) []projectCommit {
	commits := []projectCommit{}
	for _, rec := range strings.Split(out, "\x1e") {
		f := strings.Split(strings.TrimLeft(rec, "\n"), "\x1f")
		if len(f) < 6 || !commitHashRe.MatchString(f[0]) {
			continue
		}
		when := f[3]
		if t, err := time.Parse(time.RFC3339, when); err == nil {
			when = t.UTC().Format(time.RFC3339)
		}
		commits = append(commits, projectCommit{Hash: f[0], Short: f[1], Author: f[2], When: when,
			Subject: f[4], Body: strings.TrimSpace(f[5])})
	}
	return commits
}

// handleCommitShow is what one commit changed under the project's folder.
func (T *Anvil) handleCommitShow(c *jsonapi.Call) (any, error) {
	base, err := T.commitsBase(c)
	if err != nil {
		return nil, err
	}
	commit := strings.TrimSpace(c.R.URL.Query().Get("commit"))
	if !commitHashRe.MatchString(commit) {
		return nil, jsonapi.BadRequest("name a commit by its hash")
	}
	diff, err := runGit(base, "show", "--format=", "--patch", "--no-color", "--no-ext-diff", commit, "--", ".")
	if err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	cut := false
	if len(diff) > commitDiffMax {
		diff, cut = diff[:commitDiffMax], true
	}
	return map[string]any{"diff": diff, "cut": cut}, nil
}

// anvilCommitsJS is the Commits modal: the project's commits, newest first,
// each opening to what it changed, painted as Changes paints a diff.
const anvilCommitsJS = `function(ctx) {
  var m = window.uiOpenModal({title: 'Commits', subtitle: window.anvilProjectName(), width: '820px'});
  var body = m.body;
  var pid = window.anvilRequireProject(body);
  if (!pid) return;
  var api = 'api/project/' + encodeURIComponent(pid) + '/commits';

  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text != null) e.textContent = text;
    return e;
  }
  function when(iso) {
    var d = new Date(iso);
    return isNaN(d.getTime()) ? iso : d.toLocaleString();
  }

  body.appendChild(window.anvilNote('Loading the commits...'));
  window.anvilFetchJSON(api).then(function(res) {
    body.innerHTML = '';
    var list = (res && res.commits) || [];
    if (!list.length) {
      body.appendChild(window.anvilNote('Nothing is committed yet. Commit records the work, and each commit shows here.'));
      return;
    }
    var note = 'The commits under this project, newest first. Open one to see what it changed.';
    if (res.shallow) note += ' The checkout is shallow, so the oldest of them is as far back as it has.';
    if (res.more) note += ' The newest ' + list.length + ' are listed.';
    body.appendChild(window.anvilNote(note));
    list.forEach(function(c) {
      var wrap = el('div', 'anvil-edit');
      var head = el('div', 'anvil-edit-head');
      var title = el('span', 'anvil-edit-path', c.subject || '(no message)');
      title.title = c.body || c.subject || '';
      head.appendChild(title);
      head.appendChild(el('span', 'anvil-edit-stat', c.short + '  -  ' + when(c.when) + '  -  ' + c.author));
      var bodyEl = el('div', 'anvil-edit-body');
      if (c.body) bodyEl.appendChild(el('div', 'anvil-note', c.body));
      var pre = document.createElement('pre');
      bodyEl.appendChild(pre);
      var loaded = false;
      head.addEventListener('click', function() {
        wrap.classList.toggle('open');
        if (loaded || !wrap.classList.contains('open')) return;
        loaded = true;
        pre.textContent = 'Loading...';
        window.anvilFetchJSON(api + '/show?commit=' + encodeURIComponent(c.hash))
          .then(function(d) {
            pre.innerHTML = '';
            window.anvilPaintDiff(pre, (d && d.diff) || '(no textual difference under this project)');
            if (d && d.cut) bodyEl.appendChild(window.anvilNote('The rest of this commit\'s changes are not shown: it is too large to show here.'));
          })
          .catch(function(err) { pre.textContent = String(err.message || err); });
      });
      wrap.appendChild(head);
      wrap.appendChild(bodyEl);
      body.appendChild(wrap);
    });
  }).catch(function(err) {
    body.innerHTML = '';
    body.appendChild(window.anvilNote('Could not read the commits: ' + (err.message || err)));
  });
}`
