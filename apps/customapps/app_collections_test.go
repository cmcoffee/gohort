package customapps

import (
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// The collections an app opens to its users reach the people who can open
// the app: someone it is shared with who may use apps here, not someone it
// is not shared with or who may not use apps, and nobody once it is switched
// off.
func TestAppsOpenableByAreTheAppsAPersonOpens(t *testing.T) {
	T, _, everyone := groupShareFixture(t)
	has := func(user string) bool { return T.appsOpenableBy(user)["tally"] == "alice" }
	if has("carol") {
		t.Fatal("carol reaches the app before it is shared with her")
	}
	if err := T.setPersonShare("alice", "tally", "carol", true); err != nil {
		t.Fatal(err)
	}
	if has("carol") {
		t.Error("carol, named but granted no apps here, reaches the app")
	}
	AuthSetUserGroups(AuthDB(), "carol", []string{everyone.ID})
	if !has("carol") {
		t.Error("carol, named and granted apps, does not reach the app")
	}
	if has("bob") {
		t.Error("bob, not named, reaches the app")
	}
	if has("alice") {
		t.Error("the owner's own app is listed as another person's")
	}
	spec, _ := loadSpec("alice", "tally")
	spec.Disabled = true
	SaveAppSpec(spec)
	if has("carol") {
		t.Error("carol reaches the app after it is switched off")
	}
}
