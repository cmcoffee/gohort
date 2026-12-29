package scribe

import (
	"context"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
)

// owningApp is the OwningApp Scribe's agents are registered under.
const owningApp = "Scribe"

// registerWakeTurn has the host build a Guide Author turn that no request
// started as the chat send builds one (guideTurn).
func (T *Scribe) registerWakeTurn() {
	agenthost.RegisterAppTurn(owningApp, T.wakeTurn)
}

// wakeTurn is the Guide Author's turn in a guide's conversation that no
// request started: the wake that brings a background job's result back,
// most often a picture generate_image drew on the turn before. It ran with
// the agent's stored tools only, so the picture arrived on a turn with no
// add_image to place it with, and the agent said its guide tools were not
// loaded. turn.AppContext is the guide the conversation is filed under
// (stampAppContext). Other agents of Scribe's build their turns themselves.
func (T *Scribe) wakeTurn(ctx context.Context, turn agenthost.AppTurn) []AgentToolDef {
	if T.DB == nil || turn.Agent == nil || turn.Agent.ID != guideAgentID || turn.User == "" || turn.AppContext == "" {
		return nil
	}
	udb := UserDB(T.DB, turn.User)
	if udb == nil {
		return nil
	}
	// A wake has no person's send behind it, so it is never an
	// administrator's: by the name alone an admin's Guide Author got edit
	// tools on guides only shared with them (0.9.1344).
	return T.guideTurn(ctx, udb, turn.User, false, turn.Agent, turn.AppContext, turn.Publisher)
}
