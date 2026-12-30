package orchestrate

// Builder's draft_api_credential answers to the administrator's policy for
// personal credentials (core/governance), as the Extensions page does.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/governance"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/netgate"
)

func TestBuilderDraftsFollowThePolicy(t *testing.T) {
	depStores(t, "dana")
	draft := func(name string) string {
		t.Helper()
		out, err := draftAPICredentialToolDef(&chatTurn{user: "dana"}).Handler(context.Background(), map[string]any{
			"name": name, "type": "bearer", "base_url": "https://" + name + ".test"})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if err := governance.Set(governance.Credentials, string(governance.AdminOnly)); err != nil {
		t.Fatal(err)
	}
	if out := draft("refused"); !strings.HasPrefix(out, "NOT drafted") {
		t.Errorf("admin only should refuse the draft: %s", out)
	}
	if _, ok := Secure().LoadUser("dana", "refused"); ok {
		t.Error("a refused draft was saved anyway")
	}
	if err := governance.Set(governance.Credentials, string(governance.NeedsApproval)); err != nil {
		t.Fatal(err)
	}
	out := draft("held")
	c, ok := Secure().LoadUser("dana", "held")
	if !ok || !c.AwaitingApproval || !strings.Contains(out, "approval") {
		t.Errorf("needs approval should draft it held and say so: %+v / %s", c, out)
	}
}

// An administrator's Builder drafts past the policy only on a turn that
// proved them one; on a turn by name alone it is held to the policy like
// anybody's (0.9.1349).
func TestBuilderDraftsPassThePolicyOnlyOnAProvedTurn(t *testing.T) {
	root := depStores(t, "boss")
	root.Set(AuthTable, "user:boss", AuthUser{Username: "boss", Admin: true})
	if err := governance.Set(governance.Credentials, string(governance.AdminOnly)); err != nil {
		t.Fatal(err)
	}
	draft := func(turn *chatTurn, name string) string {
		t.Helper()
		out, err := draftAPICredentialToolDef(turn).Handler(context.Background(), map[string]any{
			"name": name, "type": "bearer", "base_url": "https://" + name + ".test"})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := draft(&chatTurn{user: "boss"}, "unproved"); !strings.HasPrefix(out, "NOT drafted") {
		t.Errorf("an unproved administrator's turn drafted past Admin only: %s", out)
	}
	if out := draft(&chatTurn{user: "boss", adminProved: true}, "proved"); strings.HasPrefix(out, "NOT drafted") {
		t.Errorf("a proved administrator's turn was refused: %s", out)
	}
}

// provedRequest is a request signed in as user from 192.0.2.1, with the
// admin list set so that address is on it (listed) or off it.
func provedRequest(t *testing.T, user string, listed bool) *http.Request {
	t.Helper()
	prev := netgate.LoadAdminAllowedIPsFunc
	t.Cleanup(func() { netgate.LoadAdminAllowedIPsFunc = prev })
	if listed {
		netgate.LoadAdminAllowedIPsFunc = func() string { return "192.0.2.0/24" }
	} else {
		netgate.LoadAdminAllowedIPsFunc = func() string { return "10.0.0.0/8" }
	}
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(AuthDB(), user)})
	return r
}

// Builder may draft a credential for a box on this network, from any turn,
// and propose moving one there; the approval applies it from wherever the
// person signs in.
func TestBuilderDraftsAndProposesForThisNetwork(t *testing.T) {
	depStores(t, "boss")
	if _, err := draftAPICredentialToolDef(&chatTurn{user: "boss"}).Handler(context.Background(), map[string]any{
		"name": "fw", "type": "bearer", "base_url": "https://192.168.1.1"}); err != nil {
		t.Fatal(err)
	}
	if c, ok := Secure().LoadUser("boss", "fw"); !ok || c.BaseURL != "https://192.168.1.1" {
		t.Fatalf("Builder's draft for a box on this network was not taken: %+v", c)
	}
	out, _ := updateAPICredentialToolDef(&chatTurn{user: "boss"}).Handler(context.Background(), map[string]any{"name": "fw", "base_url": "https://10.0.0.7"})
	if strings.HasPrefix(out, "NOT proposed") {
		t.Errorf("a proposal could not point the credential at this network: %s", out)
	}
	_, err := orchRef.handleCredentialUpdateApply(&jsonapi.Call{W: httptest.NewRecorder(), R: provedRequest(t, "boss", false), User: "boss"}, struct {
		Name        string `json:"name"`
		BaseURL     string `json:"base_url"`
		ParamName   string `json:"param_name"`
		Description string `json:"description"`
	}{Name: "fw", BaseURL: "https://10.0.0.7"})
	if err != nil {
		t.Errorf("the approval, from an unlisted address: %v", err)
	}
	if c, _ := Secure().LoadUser("boss", "fw"); c.BaseURL != "https://10.0.0.7" {
		t.Errorf("the approved change did not apply: %q", c.BaseURL)
	}
}
