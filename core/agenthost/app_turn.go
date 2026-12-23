package agenthost

import (
	"context"
	"strings"
	"sync"

	"github.com/cmcoffee/gohort/core"
)

// An app's turn that no request started.
//
// An app runs its agent through the host with tools and changes of its own
// (PublicHandleSendWithAppTools), built while it answers the send. A turn
// nobody's request started, such as the wake that brings a background job's
// result back to the conversation, runs in the host alone, and had only the
// agent's stored tools: a Scribe turn's guide tools were gone from it, so a
// picture drawn on the turn before, which only arrives on the wake, could
// never be placed in the guide. So an app registers how it builds its turn,
// and the host asks it for one.

// AppTurn is what the host knows of such a turn when it asks the app.
type AppTurn struct {
	// User is who the turn runs for.
	User string
	// AppContext is what the conversation is about, as the app stamped it on
	// the send that started it ("app_context").
	AppContext string
	// Agent is the agent for this turn. The builder may change it as it does
	// on a send (a prompt section, a dispatch policy, a tool on its list,
	// private); the change goes no further than this turn.
	Agent *Agent
	// Publisher carries the cards the app's tools publish on this turn.
	Publisher *Publisher
}

// AppTurnBuilder builds an app's turn: it changes turn.Agent and returns the
// tools the app adds, built on ctx, which ends with the turn. It returns no
// tools when it has none for this turn (what the conversation was about is
// gone, or the user can no longer open it).
type AppTurnBuilder func(ctx context.Context, turn AppTurn) []core.AgentToolDef

var (
	appTurnMu sync.RWMutex
	appTurns  = map[string]AppTurnBuilder{}
)

// RegisterAppTurn records how app (an agent's OwningApp) builds its turn.
// A nil builder removes it.
func RegisterAppTurn(app string, build AppTurnBuilder) {
	key := strings.ToLower(strings.TrimSpace(app))
	if key == "" {
		return
	}
	appTurnMu.Lock()
	defer appTurnMu.Unlock()
	if build == nil {
		delete(appTurns, key)
		return
	}
	appTurns[key] = build
}

// AppTurnFor is how app builds its turn, or nil when it registered none.
func AppTurnFor(app string) AppTurnBuilder {
	appTurnMu.RLock()
	defer appTurnMu.RUnlock()
	return appTurns[strings.ToLower(strings.TrimSpace(app))]
}
