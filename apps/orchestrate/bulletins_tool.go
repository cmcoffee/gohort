// The bulletins tool: how Builder sets up a board (bulletins.go) as part of
// building an agent that keeps others informed. Without it, asked for "an
// agent that updates the bulletin board with today's news", Builder could make
// the agent but not the board, the permission to post to it, or the followers,
// and fell back to questions it had no way to act on.
package orchestrate

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

func bulletinsToolDef(t *chatTurn) AgentToolDef {
	return AgentToolDef{
		Tool: Tool{
			Name: "bulletins",
			Description: "Set up bulletin boards: notices following agents see on each turn (headlines, a status), or on a board read on request, a pointer to read it when it matters (a monitor's output). " +
				"Filled by an agent allowed to post (it gets a bulletin_board tool; give it a schedule or job that calls it), or by a monitor made with bulletin=<board>, no model. " +
				"Actions: list; create {name, desc, ttl_hours (0 = always current), reading}; allow_poster {board, agent, on}; follow {board, agent or \"all\", on}.",
			Parameters: map[string]ToolParam{
				"action":    {Type: "string", Enum: []string{"list", "create", "allow_poster", "follow"}, Description: "What to do."},
				"name":      {Type: "string", Description: "(create) The board's name: letters, digits, - or _, e.g. news."},
				"desc":      {Type: "string", Description: "(create) What it carries."},
				"ttl_hours": {Type: "number", Description: "(create) Hours a post stays current; 0 means it never goes out of date."},
				"reading":   {Type: "string", Enum: []string{"turn", "request"}, Description: "(create) turn (default) or request."},
				"board":     {Type: "string", Description: "(allow_poster, follow) The board."},
				"agent":     {Type: "string", Description: "(allow_poster, follow) The agent, by name or id; for follow, \"all\" means every agent."},
				"on":        {Type: "boolean", Description: "(allow_poster, follow) true to grant or follow (default), false to take it away."},
			},
			Required: []string{"action"},
			Caps:     []Capability{CapRead, CapWrite},
		},
		Handler: func(_ context.Context, args map[string]any) (string, error) {
			on := true
			if v, ok := args["on"].(bool); ok {
				on = v
			}
			switch strings.ToLower(strings.TrimSpace(stringArg(args, "action"))) {
			case "list":
				boards := listBulletins(t.udb)
				if len(boards) == 0 {
					return "No bulletin boards yet. Create one with action=\"create\".", nil
				}
				agents := bulletinTargets(t.udb, t.user)
				var b strings.Builder
				for _, bb := range boards {
					row := bulletinRow(bb, agents, UserLocation(t.user))
					fmt.Fprintf(&b, "- %s: %s. Followed by %s; posted to by %s; %s; %s; read %s",
						bb.Name, chFirst(bb.Desc, "no description"), row["followers"], row["posters"], row["posted"], row["ttl"], strings.ToLower(row["reading"].(string)))
					if rb := bulletinReadByLine(t.udb, bb, agents, UserLocation(t.user)); rb != "" {
						b.WriteString(". " + rb)
					}
					b.WriteString("\n")
				}
				return b.String(), nil
			case "create":
				name := bulletinName(stringArg(args, "name"))
				if name == "" {
					return "", fmt.Errorf("name the board: letters, digits, - or _")
				}
				if _, exists := loadBulletin(t.udb, name); exists {
					return fmt.Sprintf("A board named %q already exists; use it.", name), nil
				}
				ttl := 0
				if f, ok := args["ttl_hours"].(float64); ok && f > 0 {
					ttl = int(f)
				}
				if err := saveBulletin(t.udb, bulletinBoard{Name: name, Desc: strings.TrimSpace(stringArg(args, "desc")), TTLHours: ttl, Reading: bulletinReadingSetting(stringArg(args, "reading")), Created: time.Now()}); err != nil {
					return "", err
				}
				return fmt.Sprintf("Created board %q. Nobody follows it or may post to it yet: set both with allow_poster and follow.", name), nil
			case "allow_poster", "follow":
				board, found := loadBulletin(t.udb, stringArg(args, "board"))
				if !found {
					return "", fmt.Errorf("no board named %q: list shows what exists", stringArg(args, "board"))
				}
				key := strings.TrimSpace(stringArg(args, "agent"))
				if strings.EqualFold(stringArg(args, "action"), "follow") && strings.EqualFold(key, "all") {
					board.AllAgents = on
					_ = saveBulletin(t.udb, board)
					return fmt.Sprintf("Every agent %s board %q.", chIf(on, "now follows", "no longer follows by default"), board.Name), nil
				}
				ag, why := t.ownAgentByNameOrID(key)
				if ag.ID == "" {
					return "", fmt.Errorf("%s", chFirst(why, "no agent named "+key))
				}
				// Posting rights live on a top-level agent and cover every agent
				// under it, so a grant aimed at a sub-agent lands on its
				// top-level parent: the sub-agent is listed nowhere a board is
				// set up.
				var under string
				if strings.EqualFold(stringArg(args, "action"), "allow_poster") && ag.OwnedBy != "" {
					top := topAgentOf(t.udb, ag.ID)
					parent, ok := loadAgent(t.udb, top)
					if !ok || top == ag.ID {
						return "", fmt.Errorf("%s is a sub-agent of %s, which no longer exists; posting rights live on a top-level agent", chFirst(ag.Name, ag.ID), ag.OwnedBy)
					}
					under = fmt.Sprintf(" %s is a sub-agent of %s, so the right is %s's and covers every agent it owns.", chFirst(ag.Name, ag.ID), chFirst(parent.Name, parent.ID), chFirst(parent.Name, parent.ID))
					ag = parent
				}
				// Both actions change the agent: follow rewrites what arrives on
				// its turns, allow_poster hands it a bulletin_board tool.
				change := fmt.Sprintf("%s bulletin board %q", chIf(on, "follow", "stop following"), board.Name)
				if strings.EqualFold(stringArg(args, "action"), "allow_poster") {
					change = fmt.Sprintf("%s post to bulletin board %q", chIf(on, "let it", "stop it being able to"), board.Name)
				}
				if msg := agentChangeGate(t.approveChange, &ag, t.user, change); msg != "" {
					return "", errors.New(msg)
				}
				if strings.EqualFold(stringArg(args, "action"), "allow_poster") {
					board.Posters = removeString(board.Posters, ag.ID)
					if on {
						board.Posters = append(board.Posters, ag.ID)
					}
					_ = saveBulletin(t.udb, board)
					return fmt.Sprintf("%s %s post to %q%s.%s", chFirst(ag.Name, ag.ID), chIf(on, "may now", "may no longer"), board.Name,
						chIf(on, " (it has a bulletin_board tool naming this board, to post and clear)", ""), under), nil
				}
				ag.Bulletins = removeString(ag.Bulletins, board.Name)
				if on {
					ag.Bulletins = append(ag.Bulletins, board.Name)
				}
				if _, err := saveAgent(t.udb, ag); err != nil {
					return "", err
				}
				return fmt.Sprintf("%s %s %q.", chFirst(ag.Name, ag.ID), chIf(on, "now follows", "no longer follows"), board.Name), nil
			}
			return "", fmt.Errorf("action must be list, create, allow_poster or follow")
		},
	}
}
