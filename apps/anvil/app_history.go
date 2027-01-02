package anvil

// An app project works in the app's own history (docs/design/app-history.md,
// stage 1 step 4). The app's repository is gohort's (orchestrate's
// app_history.go), where every save of the app is written and Builder's
// finished work is committed; a project's checkout is a clone of it. Opening
// an app clones its history; before an install, what was saved to the app
// since (Builder's change) is fetched and merged into the work, and an
// overlap stops the install as a conflict, where it used to be refused as a
// folder gone stale; after an install, the checkout moves to the commit the
// install made in the app's history, so the two stay one.
//
// The checkout's git runs in the sandbox, which reaches only the checkout and
// what it is handed, so the history comes to it as a bundle the server writes
// (orchestrate.BundleAppHistory): the same way an uploaded bundle is
// unpacked. A project made before this has a history of its own; it keeps
// working as it did, its installs committed in its own history.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/cmcoffee/gohort/apps/orchestrate"
	. "github.com/cmcoffee/gohort/core"
)

// anvilVia is how the app's history names Anvil as what made a change
// (orchestrate's InstallAppFolder credits its installs so).
const anvilVia = "Anvil"

// appHistoryRef is where a checkout keeps what it fetched of the app's
// history.
const appHistoryRef = "refs/remotes/app/" + orchestrate.AppHistoryBranch

// appCheckout is a checkout of an app's history: the person working in it,
// the app's owner (the person, for an app of their own; its owner, for one
// they maintain), the app, and the checkout's folder.
type appCheckout struct {
	user, owner, slug, base string
}

// appCheckoutOf is p's checkout at base, worked in by user.
func appCheckoutOf(p Project, user, base string) appCheckout {
	return appCheckout{user: user, owner: p.appOwner(), slug: p.AppSlug, base: base}
}

// bundle writes the app's history to a bundle file the sandbox can be
// handed, and returns it with a function that removes it. Beside the
// person's uploads, not in /tmp, which the sandbox has its own of. keepOwn
// leaves the person's waiting saves from Anvil uncommitted: they are the
// checkout's own work, already in it.
func (a appCheckout) bundle(keepOwn bool) (string, func(), error) {
	user, slug := a.user, a.slug
	up, err := uploadsDir(user)
	if err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(up, 0o700); err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp(up, "app-history-")
	if err != nil {
		return "", nil, err
	}
	done := func() { os.RemoveAll(dir) }
	bundle := filepath.Join(dir, slug+".bundle")
	keepBy, keepVia := "", ""
	if keepOwn {
		keepBy, keepVia = user, anvilVia
	}
	if err := orchestrate.BundleAppHistory(a.owner, slug, bundle, keepBy, keepVia); err != nil {
		done()
		return "", nil, err
	}
	return bundle, done, nil
}

// clone makes the checkout's folder a clone of the app's history, holding
// the app as it is live. ErrNoAppHistory where there is none (no git).
func (a appCheckout) clone(ctx context.Context) error {
	base := a.base
	bundle, done, err := a.bundle(false)
	if err != nil {
		return err
	}
	defer done()
	if out, err := cloneBundle(ctx, base, bundle, orchestrate.AppHistoryBranch); err != nil {
		return fmt.Errorf("the app's history could not be taken: %s", gitFailure(out, err))
	}
	// The remote names the bundle, which is gone; fetches name the next one.
	runGit(base, "remote", "remove", "origin")
	return a.markLive()
}

// markLive records in the checkout that it holds the app as it is live now,
// kept out of git.
func (a appCheckout) markLive() error {
	base := a.base
	mark, err := orchestrate.AppLiveMarker(a.owner, a.slug)
	if err != nil {
		return err
	}
	if err := excludeFromGit(base, orchestrate.AppLiveMarkerFile); err != nil {
		return err
	}
	root := checkoutRoot(base)
	return root.writeFile(filepath.Join(string(root), orchestrate.AppLiveMarkerFile), []byte(mark), 0o644)
}

// fetch fetches the app's history into the checkout's appHistoryRef.
func (a appCheckout) fetch(ctx context.Context) error {
	base := a.base
	bundle, done, err := a.bundle(true)
	if err != nil {
		return err
	}
	defer done()
	out, err := runGitSandboxed(ctx, base, []string{bundle},
		[]string{"-c", "protocol.file.allow=always", "fetch", "-q", bundle, "+" + orchestrate.AppHistoryBranch + ":" + appHistoryRef})
	if err != nil {
		return fmt.Errorf("the app's history could not be fetched: %s", gitFailure(string(out), err))
	}
	return nil
}

// errAppHistoryConflict is an install stopped because what was saved to the
// app since and the work in the checkout change the same lines.
type errAppHistoryConflict struct{ files []string }

func (e errAppHistoryConflict) Error() string {
	return "the app was changed since you started (by Builder, or someone else), and those changes and yours overlap in " +
		strings.Join(e.files, ", ") + ". The files now hold both, between conflict markers (<<<<<<< and >>>>>>>): keep what each should, remove the markers, then install again"
}

// take brings what was saved to the app since the checkout took it into its
// work, before an install: fetched, fast-forwarded, and the work in progress
// put back on top. It reports whether the checkout works in the app's
// history at all (false for a project made before, which has its own). An
// overlap is errAppHistoryConflict, with the markers left in the files.
func (a appCheckout) take(ctx context.Context) (bool, error) {
	user, base := a.user, a.base
	if err := a.fetch(ctx); err != nil {
		if errors.Is(err, orchestrate.ErrNoAppHistory) {
			return false, nil
		}
		return false, err
	}
	head, _ := runGit(base, "rev-parse", "HEAD")
	app, _ := runGit(base, "rev-parse", appHistoryRef)
	head, app = strings.TrimSpace(head), strings.TrimSpace(app)
	if head == "" || app == "" {
		return false, nil
	}
	if head == app {
		return true, a.markLive()
	}
	if _, err := runGit(base, "merge-base", "--is-ancestor", "HEAD", appHistoryRef); err != nil {
		// Not a clone of the app's history: a project made before it.
		return false, nil
	}
	st, _ := runGit(base, "status", "--porcelain", "--untracked-files=all")
	stashed := strings.TrimSpace(st) != ""
	if stashed {
		if _, err := runGit(base, "-c", "user.name="+user, "-c", "user.email="+user+"@users.gohort.invalid",
			"stash", "push", "-q", "--include-untracked", "-m", "work before taking the app's changes"); err != nil {
			return true, err
		}
	}
	if _, err := runGit(base, "merge", "-q", "--ff-only", appHistoryRef); err != nil {
		if stashed {
			runGit(base, "stash", "pop", "-q")
		}
		return true, err
	}
	if stashed {
		if _, err := runGit(base, "stash", "pop", "-q"); err != nil {
			out, _ := runGit(base, "diff", "--name-only", "--diff-filter=U")
			files := strings.Fields(out)
			if len(files) == 0 {
				return true, fmt.Errorf("your work could not be put back on the app's changes: %v", err)
			}
			return true, errAppHistoryConflict{files: files}
		}
	}
	return true, a.markLive()
}

// settle moves the checkout onto the commit an install just made in the
// app's history: the files are already what it holds, so only what the
// checkout calls its last commit changes.
func (a appCheckout) settle(ctx context.Context) error {
	base := a.base
	if err := a.fetch(ctx); err != nil {
		return err
	}
	if _, err := runGit(base, "reset", "-q", appHistoryRef); err != nil {
		return err
	}
	takeCommittedForm(ctx, base)
	return a.markLive()
}

// takeCommittedForm gives each file in base that differs from its last
// commit only in form the commit's version. The app's history writes the
// files from the app as installed, in its own form: checks.json as the app
// holds its checks (its keys, no empty fields, < > & escaped), NOTES.md
// trimmed. So a checkout that installed cleanly still showed them changed,
// and the next commit carried a change that was not one. A file that says
// more than the commit (a field the app does not keep) is left, and shows.
func takeCommittedForm(ctx context.Context, base string) {
	names, err := gitOut(ctx, base, "", "diff", "--name-only", "-z", "HEAD", "--")
	if err != nil {
		return
	}
	for _, rel := range strings.Split(string(names), "\x00") {
		if rel == "" {
			continue
		}
		committed, err := gitOut(ctx, base, "", "show", "HEAD:"+rel)
		if err != nil {
			continue
		}
		now, err := os.ReadFile(filepath.Join(base, filepath.FromSlash(rel)))
		if err != nil || !sameInForm(committed, now) {
			continue
		}
		if _, err := runGit(base, "checkout", "HEAD", "--", rel); err != nil {
			Log("[anvil] %s: %s could not take the installed form: %v", base, rel, err)
		}
	}
}

// sameInForm reports whether a and b say the same thing: as JSON, the same
// values once empty ones are dropped on both sides (what a field left out
// when empty loses); as anything else, the same text but for the space
// around it.
func sameInForm(a, b []byte) bool {
	var ja, jb any
	if json.Unmarshal(a, &ja) == nil && json.Unmarshal(b, &jb) == nil {
		return reflect.DeepEqual(pruneEmpty(ja), pruneEmpty(jb))
	}
	return strings.TrimSpace(string(a)) == strings.TrimSpace(string(b))
}

// pruneEmpty is v without the values a JSON field left out when empty drops:
// null, false, 0, "", [] and {}, at any depth. An empty list inside a list
// keeps its place.
func pruneEmpty(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			if e = pruneEmpty(e); !isEmptyJSON(e) {
				out[k] = e
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = pruneEmpty(e)
		}
		return out
	}
	return v
}

func isEmptyJSON(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case bool:
		return !x
	case float64:
		return x == 0
	case string:
		return x == ""
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	}
	return false
}
