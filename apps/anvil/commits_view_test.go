package anvil

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// A project's commits are listed newest first, each opening to what it
// changed, for whoever may open the project and nobody else: work committed
// in Anvil had no way to be read back.
func TestAProjectListsItsCommits(t *testing.T) {
	T, serve := bundleRoutes(t)
	udb := UserDB(T.DB, "alice")
	p := Project{ID: UUIDv4(), Name: "kite", Kind: KindClone, Owner: "alice", Source: sourceNew}
	base, err := p.baseDir()
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(base, 0o700)
	T.saveProject(udb, p)
	get := func(user, path string) (int, map[string]any) {
		w := serve(user, "GET", "/api/project/"+p.ID+path, nil, "")
		var out map[string]any
		json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}

	if code, _ := get("alice", "/commits"); code != 400 {
		t.Errorf("a project not under version control: %d", code)
	}
	runGit(base, "init", "-q")
	if code, out := get("alice", "/commits"); code != 200 || len(out["commits"].([]any)) != 0 {
		t.Errorf("a repository with nothing committed: %d %v", code, out)
	}
	os.WriteFile(filepath.Join(base, "a.txt"), []byte("one\n"), 0o644)
	if err := commitCheckout(base, "alice", "Start the kite"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(base, "a.txt"), []byte("two\n"), 0o644)
	if err := commitCheckout(base, "alice", "Change the line\n\nWhy it changed."); err != nil {
		t.Fatal(err)
	}

	code, out := get("alice", "/commits")
	list, _ := out["commits"].([]any)
	if code != 200 || len(list) != 2 {
		t.Fatalf("the commits: %d %v", code, out)
	}
	newest := list[0].(map[string]any)
	if newest["subject"] != "Change the line" || newest["body"] != "Why it changed." || newest["author"] == "" || newest["short"] == "" {
		t.Errorf("the newest commit: %v", newest)
	}
	code, shown := get("alice", "/commits/show?commit="+newest["hash"].(string))
	if diff, _ := shown["diff"].(string); code != 200 || !strings.Contains(diff, "-one") || !strings.Contains(diff, "+two") {
		t.Errorf("what the newest commit changed: %d %v", code, shown)
	}
	if code, _ := get("alice", "/commits/show?commit=HEAD;rm"); code != 400 {
		t.Errorf("a commit that is not a hash: %d", code)
	}
	if code, _ := get("bob", "/commits"); code == 200 {
		t.Error("someone who may not open the project read its commits")
	}
}
