package agenthost

import (
	"context"
	"testing"

	"github.com/cmcoffee/gohort/core"
)

// An agent's OwningApp is matched however it is cased or padded, and a nil
// builder takes the app's away.
func TestAnAppTurnIsFoundByItsAppAndCanBeRemoved(t *testing.T) {
	called := false
	RegisterAppTurn(" Turn Test ", func(ctx context.Context, turn AppTurn) []core.AgentToolDef {
		called = true
		return nil
	})
	t.Cleanup(func() { RegisterAppTurn("turn test", nil) })
	build := AppTurnFor("TURN TEST")
	if build == nil {
		t.Fatal("the app's turn was not found under its name in another case")
	}
	build(context.Background(), AppTurn{})
	if !called {
		t.Error("the builder found is not the one registered")
	}
	if AppTurnFor("other app") != nil {
		t.Error("an app that registered nothing has a turn")
	}
	RegisterAppTurn("Turn Test", nil)
	if AppTurnFor("turn test") != nil {
		t.Error("a nil builder did not take the app's turn away")
	}
}
