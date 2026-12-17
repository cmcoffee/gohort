package codewriter

import (
	"net/http"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// The same reference picked on the writer and again for the turn is one
// reference: built twice, every tool it contributes reached the model twice.
func TestAReferencePickedTwiceIsOneReference(t *testing.T) {
	refs := uniqueReferences(ReferenceSelections{
		{Kind: "servitor", ItemID: "host-a"},
		{Kind: "guides", ItemID: "g1"},
		{Kind: "servitor", ItemID: "host-a"},
	})
	if len(refs) != 2 || refs[0].ItemID != "host-a" || refs[1].ItemID != "g1" {
		t.Errorf("want [host-a g1] in order, got %+v", refs)
	}
}

// Other apps save into a person's library through the hooks: a new snippet,
// then code saved as that snippet's next version, keeping what was left out
// (its name, language and placeholders) and leaving other people's alone.
func TestSnippetHooksSaveAndRevise(t *testing.T) {
	prevSave := SaveSnippetFunc
	t.Cleanup(func() { SaveSnippetFunc = prevSave })
	T := &CodeWriterAgent{AppCore: AppCore{DB: &DBase{Store: kvlite.MemStore()}}}
	T.RegisterRoutes(http.NewServeMux(), "")
	id, _, err := SaveSnippetFunc("alice", "", "report", "bash", "df -h")
	if err != nil || id == "" {
		t.Fatalf("save: %q %v", id, err)
	}
	udb := UserDB(T.DB, "alice")
	var rec SnippetRecord
	if !udb.Get(snippetTable, id, &rec) {
		t.Fatal("the snippet is not in alice's library")
	}
	rec.Vars = map[string]string{"HOST": "web"}
	udb.Set(snippetTable, id, rec)

	again, name, err := SaveSnippetFunc("alice", id, "", "", "df -h /")
	if err != nil || name != "report" || again != id {
		t.Fatalf("update: %q %v", name, err)
	}
	udb.Get(snippetTable, id, &rec)
	if rec.Code != "df -h /" || rec.Lang != "bash" || rec.Vars["HOST"] != "web" {
		t.Errorf("the new version lost what was left out: %+v", rec)
	}
	revs := 0
	for _, r := range records[SnippetRevision](udb, cwRevisionTable) {
		if r.SnippetID == id {
			revs++
		}
	}
	if revs != 2 {
		t.Errorf("%d revisions, want the first save and the fix", revs)
	}
	if _, _, err := SaveSnippetFunc("bob", id, "", "", "rm -rf /"); err == nil {
		t.Error("bob revised alice's snippet")
	}
}
