package orchestrate

import (
	"context"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appstores"
	"github.com/cmcoffee/gohort/core/promotion"
)

type fakeStoreCatalog struct{}

func (fakeStoreCatalog) GrantsFor(appstores.App) []appstores.Grant { return nil }
func (fakeStoreCatalog) RunCommand(ctx context.Context, app appstores.App, store, folder, command, input string) (string, error) {
	return "", nil
}
func (fakeStoreCatalog) RunAction(ctx context.Context, app appstores.App, store, command, action string, values map[string]any) (string, error) {
	return "", nil
}
func (fakeStoreCatalog) Pull(ctx context.Context, app appstores.App, store, item string, replace bool) (string, error) {
	return "", nil
}
func (fakeStoreCatalog) Stores(owner, slug string) []appstores.StoreInfo {
	return []appstores.StoreInfo{
		{Store: "intake", Name: "Intake", About: "Raw logs per case.", Temporary: true, PerPerson: true, FolderCount: 3,
			Commands: []appstores.CommandInfo{{Name: "extract", Label: "Extract", TwoPhase: true, InputLabel: "Response", Guide: "Support answers the signature.\nA response works once."},
				{Name: "kb", Actions: []appstores.ActionInfo{{Name: "download", Description: "Download a case's files.", Line: "download --id={id} --dst={folder}",
					Values: []appstores.ValueInfo{{Name: "folder", Type: "string", Required: true, Folder: true}, {Name: "id", Type: "number", Description: "The case id.", Required: true}}}}},
				{Name: "sync", Mapped: true}}},
		{Store: "analysis", Name: "Analysis", PullsFrom: "intake", PullPart: "prepared"},
	}
}

// Builder can see the stores an app could be built on, with their commands
// and the admin's guide to each, before the app exists.
func TestBuilderSeesTheStoresAnAppCanUse(t *testing.T) {
	prev := appstores.Provider
	appstores.Provider = fakeStoreCatalog{}
	t.Cleanup(func() { appstores.Provider = prev })
	turn := &chatTurn{user: "alice"}
	out, err := turn.appDefStores(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"## Intake (store \"intake\")", "Raw logs per case.", "3 folder(s)", "Temporary", "Each person has their own folder: store_path is the folder of whoever is using the app",
		"- \"extract\" (Extract): two phases, the second takes Response", "Support answers the signature.",
		"Pulls from \"intake\" (a folder's prepared/ part)", "store_command", "A new app has no grants yet",
		`Mapped actions: run each with store_action("intake", "kb", "<action>", {<value>: ...}), never store_command:`,
		`- "download": Download a case's files. Runs: download --id={id} --dst={folder}`,
		"values: folder (string, required, a folder or file in this store, by its name there); id (number, required): The case id",
		"- \"sync\"\n  Mapped, but an admin has not approved the mapping yet"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if !strings.Contains(builderAppModeShipped, `app_def(action="stores")`) {
		t.Error("Builder's app instructions do not send it to the stores")
	}
}

// Builder asks for a store with app_def request_store. With nobody to ask on
// the spot (not an admin, or nobody watching) the request waits in the
// approvals queue, and the reply says where.
func TestBuilderRequestsAStoreForAnApp(t *testing.T) {
	prev := appstores.Provider
	appstores.Provider = fakeStoreCatalog{}
	t.Cleanup(func() { appstores.Provider = prev })
	_, _, user := newTestOrchestrate(t)
	pinRootDB(t)
	SaveAppSpec(AppSpec{Owner: user, Slug: "prep", Name: "Case prep", RecordKey: "id"})
	turn := &chatTurn{user: user}
	out, err := turn.appDefRequestStore(map[string]any{"id": "prep", "store": "intake", "write": true, "commands": true, "why": "downloads and extracts"})
	if err != nil || !strings.Contains(out, "waiting for an admin under Admin, Sharing, Requests to share") {
		t.Fatalf("%q %v", out, err)
	}
	name := appstores.GrantRequestName("intake", "prep", true, true, false)
	if !PendingPromotion(AuthDB(), user, appstores.GrantRequestKind, name) {
		t.Error("no pending request was filed")
	}
	if _, err := turn.appDefRequestStore(map[string]any{"id": "prep", "store": "nowhere"}); err == nil || !strings.Contains(err.Error(), "intake") {
		t.Errorf("an unknown store should name the real ones: %v", err)
	}
	if _, err := turn.appDefRequestStore(map[string]any{"id": "missing", "store": "intake"}); err == nil {
		t.Error("a request for an app that does not exist was filed")
	}
}

// An admin building the app is asked on the spot, and Approve applies the
// grant through the same approver the queue uses; anything else leaves the
// request waiting.
func TestAnAdminApprovesAStoreRequestOnTheCard(t *testing.T) {
	prev := appstores.Provider
	appstores.Provider = fakeStoreCatalog{}
	t.Cleanup(func() { appstores.Provider = prev })
	_, _, user := newTestOrchestrate(t)
	pinRootDB(t)
	AuthDB().Set(AuthTable, "user:"+user, AuthUser{Username: user, Admin: true})
	SaveAppSpec(AppSpec{Owner: user, Slug: "prep", Name: "Case prep", RecordKey: "id"})
	var applied string
	promotion.RegisterApprover(appstores.GrantRequestKind, func(owner, name string) error {
		applied = owner + " " + name
		return nil
	})
	var asked string
	answer := "Approve"
	// An admin's turn their send did not prove (an address off the list, a
	// schedule) files the request and asks nothing (0.9.1344).
	unproved := &chatTurn{user: user, askVia: func(prompt, detail string, yes []string) string { asked = prompt; return answer }}
	if out, err := unproved.appDefRequestStore(map[string]any{"id": "prep", "store": "intake", "commands": true}); err != nil || asked != "" || applied != "" || !strings.Contains(out, "waiting for an admin") {
		t.Fatalf("an unproved admin's turn: asked %q, applied %q, %q %v", asked, applied, out, err)
	}
	turn := &chatTurn{user: user, adminProved: true, askVia: func(prompt, detail string, yes []string) string { asked = prompt; return answer }}
	out, err := turn.appDefRequestStore(map[string]any{"id": "prep", "store": "intake", "commands": true, "why": "extracts"})
	if err != nil || !strings.Contains(out, "Granted") {
		t.Fatalf("%q %v", out, err)
	}
	if !strings.Contains(asked, "Grant Case prep read, run commands on the file store Intake?") || applied != user+" intake/prep: read, run commands" {
		t.Errorf("asked %q, applied %q", asked, applied)
	}
	answer, applied = "", ""
	out, _ = turn.appDefRequestStore(map[string]any{"id": "prep", "store": "intake", "write": true})
	if applied != "" || !strings.Contains(out, "Not granted now") {
		t.Errorf("a card not approved: applied %q, %q", applied, out)
	}
}

type emptyStoreCatalog struct{ fakeStoreCatalog }

func (emptyStoreCatalog) Stores(owner, slug string) []appstores.StoreInfo { return nil }

// With no store to build on, Builder is told what to build meanwhile and the
// steps to hand back, by the names the admin page uses. It was told only that
// an admin registers one, and passed that on as all there was to do.
func TestNoStoreHandsBackTheSteps(t *testing.T) {
	prev := appstores.Provider
	appstores.Provider = emptyStoreCatalog{}
	t.Cleanup(func() { appstores.Provider = prev })
	out, err := (&chatTurn{user: "alice"}).appDefStores(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Build the rest now", "Admin, Files, Add file store", "Add command", "Map with Builder", "turn Agents on", "request_store", "Name the folder and the command"} {
		if !strings.Contains(out, want) {
			t.Errorf("handback lacks %q:\n%s", want, out)
		}
	}
}
