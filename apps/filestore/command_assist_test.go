package filestore

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// The ✨ helper on a command's forms is told which command it is on, and can
// read a program's help: this command's own when it names none. The add form,
// Uses and Show it how all open it rather than the plain helper, which sees
// only the form.
func TestTheCommandHelperKnowsTheCommandAndReadsItsHelp(t *testing.T) {
	app := &FileStoreApp{}
	app.DB = &DBase{Store: kvlite.MemStore()}
	if _, err := SaveStore(app.DB, Store{Name: "Bundles", Path: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	bin, _ := fakeCommand(t, t.TempDir())
	if _, err := SaveStoreCommand(app.DB, StoreCommand{Slug: "bundles", Name: "decrypt", Command: bin, TwoPhase: true, InputLabel: "Response key"}); err != nil {
		t.Fatal(err)
	}
	about, err := app.commandAbout(httptest.NewRequest("POST", commandAssistURL+"?id=bundles/decrypt", nil))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"name: decrypt", "store: Bundles", "program: " + bin, "asking for: Response key", "command_help"} {
		if !strings.Contains(about, want) {
			t.Errorf("the helper is not told %q:\n%s", want, about)
		}
	}
	if _, err := app.commandAbout(httptest.NewRequest("POST", commandAssistURL+"?id=bundles/nope", nil)); err == nil {
		t.Error("a command that is not there was helped with")
	}
	adding, err := app.commandAbout(httptest.NewRequest("POST", commandAssistURL, nil))
	if err != nil || !strings.Contains(adding, "registering a new command") {
		t.Errorf("the add form's helper is told %q (%v)", adding, err)
	}

	// Its one tool, which only reads.
	tools := app.commandAssistTools(httptest.NewRequest("POST", commandAssistURL+"?id=bundles/decrypt", nil))
	if len(tools) != 1 || tools[0].Tool.Name != "command_help" || !strings.Contains(tools[0].Tool.Description, "this command's own program") {
		t.Fatalf("tools = %+v", tools)
	}
	for _, c := range tools[0].Tool.Caps {
		if c == CapWrite {
			t.Error("the help tool declares a write, so the assist would drop it")
		}
	}
	// On the add form there is no program until the Command field has one.
	none := app.commandAssistTools(httptest.NewRequest("POST", commandAssistURL, nil))
	if _, err := none[0].Handler(context.Background(), map[string]any{}); err == nil || !strings.Contains(err.Error(), "Command field") {
		t.Errorf("no program named, err = %v", err)
	}
	if strings.Contains(none[0].Tool.Description, "this command's own program") {
		t.Error("the add form's tool offers a program it does not have")
	}

	page, _ := json.Marshal(app.adminSection())
	if n := strings.Count(string(page), commandAssistURL); n != 3 {
		t.Errorf("%d forms open the command helper, want 3 (add, Uses, Show it how)", n)
	}
}
