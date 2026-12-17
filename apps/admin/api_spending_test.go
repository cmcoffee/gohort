package admin

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/costledger"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/snugforge/kvlite"
)

// Spending by person lists every account with this month's spending and the
// limit that holds for them and who set it; the default is the
// administrator's for everyone, an override replaces it for one person, and
// a person's own lower limit is shown when it is what holds.
func TestSpendingByPersonListsEveryoneAndTheirLimit(t *testing.T) {
	prevAuth, prevRoot := AuthDB, RootDB
	db := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(db, "alice", "pw", false)
	AuthSetUser(db, "bob", "pw", false)
	AuthDB = func() Database { return db }
	RootDB = db
	costledger.SetCostLedgerDB(db)
	t.Cleanup(func() { AuthDB, RootDB = prevAuth, prevRoot; costledger.SetCostLedgerDB(nil) })
	a := &AdminApp{db: db}
	c := &jsonapi.Call{User: "root", R: httptest.NewRequest("POST", "/admin/api/spending/default", nil)}
	costledger.Charge(costledger.WithSpender(context.Background(), costledger.Spender{Person: "alice"}), "model:lead", 4)

	people := func() string { v, _ := a.handleSpendingPeople(c); b, _ := json.Marshal(v); return string(b) }
	if s := people(); !strings.Contains(s, `{"person":"alice","spent":"$4.00","limit":"none","override":null,"default":""}`) || !strings.Contains(s, `"person":"bob","spent":"$0.00"`) || strings.Index(s, "alice") > strings.Index(s, "bob") {
		t.Errorf("no limits, the most spent first: %s", s)
	}
	if _, err := a.handleSpendingDefaultSave(c, struct {
		DefaultCap float64 `json:"default_cap"`
	}{25}); err != nil {
		t.Fatal(err)
	}
	if v, _ := a.handleSpendingDefault(c); v.(map[string]float64)["default_cap"] != 25 {
		t.Errorf("the default reads back as %v", v)
	}
	if s := people(); !strings.Contains(s, `"limit":"$25.00 (default)"`) || !strings.Contains(s, `"default":"25.00"`) {
		t.Errorf("the default for everyone: %s", s)
	}
	forty := 40.0
	if _, err := a.handleSpendingOverride(c, struct {
		Person   string   `json:"person"`
		Override *float64 `json:"override"`
	}{"bob", &forty}); err != nil {
		t.Fatal(err)
	}
	costledger.SetOwnCap("alice", 10)
	s := people()
	if !strings.Contains(s, `"person":"bob","spent":"$0.00","limit":"$40.00 (set for them)","override":40`) || !strings.Contains(s, `"limit":"$10.00 (their own)"`) {
		t.Errorf("an override and a person's own limit: %s", s)
	}
	if _, err := a.handleSpendingOverride(c, struct {
		Person   string   `json:"person"`
		Override *float64 `json:"override"`
	}{"bob", nil}); err != nil || costledger.PersonOverride("bob") != 0 {
		t.Errorf("clearing an override: %v", err)
	}
	neg := -1.0
	if _, err := a.handleSpendingOverride(c, struct {
		Person   string   `json:"person"`
		Override *float64 `json:"override"`
	}{"bob", &neg}); err == nil {
		t.Error("a limit below 0 was saved")
	}
}

// A person's Billing tag is set on their row of Spending by person, and the
// row shows it, only while a Bedrock tier bills each person separately: with
// no such tier, the line and its button would be about nothing.
func TestTheBillingTagShowsOnlyWhileATierBillsEachPerson(t *testing.T) {
	prevAuth, prevRoot := AuthDB, RootDB
	db := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(db, "alice", "pw", false)
	AuthSetUser(db, "bob", "pw", false)
	AuthDB = func() Database { return db }
	RootDB = db
	costledger.SetCostLedgerDB(db)
	t.Cleanup(func() { AuthDB, RootDB = prevAuth, prevRoot; costledger.SetCostLedgerDB(nil) })
	a := &AdminApp{db: db}
	people := func() string {
		c := &jsonapi.Call{User: "root", R: httptest.NewRequest("GET", "/admin/api/spending/people", nil)}
		v, _ := a.handleSpendingPeople(c)
		b, _ := json.Marshal(v)
		return string(b)
	}
	if s := people(); strings.Contains(s, "billing") {
		t.Errorf("no tier bills by person, yet the rows speak of it: %s", s)
	}

	db.Set(LeadLLMTable, "provider", "bedrock")
	db.Set(LeadLLMTable, "bill_role", "arn:aws:iam::123456789012:role/gohort-bedrock")
	save := func(person, tag string) error {
		c := &jsonapi.Call{User: "root", R: httptest.NewRequest("POST", "/admin/api/spending/billing-tag?person="+person, nil)}
		_, err := a.handleBillingTagSave(c, struct {
			BillingTag string `json:"billing_tag"`
		}{tag})
		return err
	}
	if err := save("bob", " dept-42 "); err != nil {
		t.Fatal(err)
	}
	s := people()
	if !strings.Contains(s, `"person":"alice"`) || !strings.Contains(s, `"billing":"Billing tag: alice (their username)","billing_on":true`) {
		t.Errorf("alice has no tag of her own, so her username is it: %s", s)
	}
	if !strings.Contains(s, `"billing":"Billing tag: dept-42","billing_on":true`) || costledger.BillingTag("bob") != "dept-42" {
		t.Errorf("bob's tag, trimmed: %s", s)
	}
	c := &jsonapi.Call{User: "root", R: httptest.NewRequest("GET", "/admin/api/spending/billing-tag?person=bob", nil)}
	if v, _ := a.handleBillingTag(c); v.(map[string]string)["billing_tag"] != "dept-42" {
		t.Errorf("the dialog reads back %v", v)
	}
	if err := save("bob", ""); err != nil || costledger.BillingTag("bob") != "" {
		t.Errorf("clearing the tag goes back to the username: %v", err)
	}
	if err := save("bob", strings.Repeat("x", 300)); err == nil {
		t.Error("a tag longer than AWS takes was saved")
	}
	if err := save("", "x"); err == nil {
		t.Error("a tag was saved for nobody")
	}
}

// The role is checked as it is typed: an inference profile's ARN, the thing
// most easily pasted by mistake, is named as such.
func TestTheBillingRoleMustBeAnIAMRole(t *testing.T) {
	for _, ok := range []string{"", "arn:aws:iam::123456789012:role/gohort-bedrock", " arn:aws-us-gov:iam::123456789012:role/path/to/r ",
		"arn:aws-cn:iam::123456789012:role/a+b=c,d.e@f-g"} {
		if err := billRoleOK(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	if err := billRoleOK("arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/abc"); err == nil || !strings.Contains(err.Error(), "inference profile") {
		t.Errorf("an inference profile: %v", err)
	}
	for _, bad := range []string{"gohort-bedrock", "arn:aws:iam::12345:role/x", "arn:aws:iam::123456789012:user/x"} {
		if err := billRoleOK(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// A person whose calls went out untagged this month has it on their row,
// after their Billing tag: how many, and the last reason.
func TestARowSaysHowManyCallsWentOutUntagged(t *testing.T) {
	prevAuth, prevRoot := AuthDB, RootDB
	db := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(db, "alice", "pw", false)
	AuthDB = func() Database { return db }
	RootDB = db
	costledger.SetCostLedgerDB(db)
	prevTell := costledger.OnUntagged
	costledger.OnUntagged = nil
	t.Cleanup(func() {
		AuthDB, RootDB = prevAuth, prevRoot
		costledger.SetCostLedgerDB(nil)
		costledger.OnUntagged = prevTell
	})
	db.Set(LLMTable, "provider", "bedrock")
	db.Set(LLMTable, "bill_role", "arn:aws:iam::123456789012:role/gohort-bedrock")
	a := &AdminApp{db: db}
	costledger.NoteUntagged("alice", "AccessDenied: no sts:TagSession")
	costledger.NoteUntagged("alice", "AccessDenied: no sts:TagSession")
	c := &jsonapi.Call{User: "root", R: httptest.NewRequest("GET", "/admin/api/spending/people", nil)}
	v, _ := a.handleSpendingPeople(c)
	b, _ := json.Marshal(v)
	if s := string(b); !strings.Contains(s, "Billing tag: alice (their username); 2 calls untagged this month, last ") ||
		!strings.Contains(s, ": AccessDenied: no sts:TagSession") {
		t.Errorf("alice's row: %s", s)
	}
}
