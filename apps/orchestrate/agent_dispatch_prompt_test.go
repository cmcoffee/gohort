package orchestrate

import (
	"context"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A dispatched run (a channel message, a scheduled fire) ends its system
// prompt with the standing-activity block, the one part that changes from
// run to run, so the cached prefix runs up to it.
func TestADispatchedRunEndsWithItsStandingActivity(t *testing.T) {
	pinRootDB(t)
	udb := UserDB(&DBase{Store: kvlite.MemStore()}, "u")
	target := AgentRecord{ID: "a1", Name: "Watcher", Owner: "u", OrchestratorPrompt: "You watch.", Cortex: true}
	report := ChatMessage{Role: "assistant", ReportFrom: "check feed", ReportKind: cortexKindScheduled, Content: "3 new items on the board"}
	if _, err := saveChatSession(udb, ChatSession{ID: cortexSessionID("a1"), AgentID: "a1", Messages: []ChatMessage{report}}); err != nil {
		t.Fatal(err)
	}
	block := cortexContextBlock(udb, "a1")
	if block == "" {
		t.Fatal("fixture: the agent should have standing activity")
	}
	sys := dispatchSystemPrompt(context.Background(), target, nil, "", "", "chan:1", udb, "u", surfaceUnattended)
	if n := strings.Count(sys, block); n != 1 {
		t.Fatalf("the standing-activity block should be in the prompt once, found %d", n)
	}
	if !strings.HasSuffix(sys, block) {
		t.Errorf("the standing-activity block is not last; what follows it:\n%s", sys[strings.Index(sys, block)+len(block):])
	}
}
