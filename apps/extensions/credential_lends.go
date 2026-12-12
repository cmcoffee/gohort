package extensions

// Who an API key is lent to, and taking a lend back.
//
// Lends are made when an agent, app or tool is shared (the per-API choice on
// the share), not by hand on the key: a lend tied to no share was a key the
// person could spend from anywhere, for a reason nobody wrote down. Security
// lists every lend the key has, the ones made through a share and any made by
// hand before that stopped being offered, and each can be taken back.

import (
	"net/http"
	"sort"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/shareledger"
)

// lendRow is one person a key is lent to.
type lendRow struct {
	Credential string `json:"credential"`
	User       string `json:"user"`
	Reach      string `json:"reach"`
	MadeFor    string `json:"made_for"`
}

// credentialLends lists who cred is lent to: what each may do through it, and
// which agents the lend was made for, or "By hand" for one tied to none.
func credentialLends(owner string, cred SecureCredential) []lendRow {
	names := map[string]string{}
	for _, o := range AgentNameOptions(owner) {
		names[o.Value] = o.Label
	}
	agents := func(ids []string) string {
		var out []string
		for _, id := range ids {
			if n := names[id]; n != "" {
				out = append(out, n)
			} else {
				out = append(out, "an agent no longer there")
			}
		}
		sort.Strings(out)
		return strings.Join(out, ", ")
	}
	rows := []lendRow{}
	add := func(user, reach string) {
		made := "By hand"
		if ids := cred.SharedForAgents[user]; len(ids) > 0 {
			made = agents(ids)
		}
		rows = append(rows, lendRow{Credential: cred.Name, User: user, Reach: reach, MadeFor: made})
	}
	for _, u := range cred.SharedReadWrite {
		add(u, "Read and write, as you")
	}
	for _, u := range cred.SharedReadOnly {
		add(u, "Read")
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].User < rows[j].User })
	return rows
}

// handleCredentialUnlend takes one person's lend of one of the caller's keys
// back: POST ?action=unlend&name=<key>&user=<person>. Taking back is always
// the owner's to do, so nothing about lending policy can refuse it.
func (T *Extensions) handleCredentialUnlend(c *jsonapi.Call, _ struct{}) (any, error) {
	q := c.R.URL.Query()
	name, who := strings.TrimSpace(q.Get("name")), strings.TrimSpace(q.Get("user"))
	if name == "" || who == "" {
		return nil, jsonapi.BadRequest("name and user are required")
	}
	if _, ok := Secure().LoadUser(c.User, name); !ok {
		return nil, jsonapi.NotFound("no such credential")
	}
	if err := shareledger.Revoke("credential", c.User, name, who); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	Log("[extensions] user=%q took back the lend of credential %q from %q", c.User, name, who)
	return jsonapi.Empty(http.StatusNoContent), nil
}
