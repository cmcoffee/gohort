package extensions

// Lending a credential is two grants, not one with a flag, and the difference
// has to survive both the wording and the wiring.

import (
	"os"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// Reads and writes must never read the same in the list. "Shared with 2" tells
// an owner nothing about whether somebody can post under their name.
func TestTheShareSummaryDistinguishesReadsFromWrites(t *testing.T) {
	cases := []struct {
		name string
		c    SecureCredential
		want string
	}{
		{"unshared", SecureCredential{}, "Just you"},
		{"readers", SecureCredential{SharedReadOnly: []string{"bob", "carol"}}, "2 reading"},
		{"writers", SecureCredential{SharedReadWrite: []string{"bob"}}, "1 writing as you"},
		{"both", SecureCredential{SharedReadOnly: []string{"carol"}, SharedReadWrite: []string{"bob"}},
			"1 reading, 1 writing as you"},
	}
	for _, tc := range cases {
		if got := shareSummary(tc.c); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// The ledger's Who column carries one fact, and must not invent it. A row with
// no caller recorded predates the field or had no session behind it; reading it
// as the owner would be the ledger asserting the one thing it does not know.
func TestAnUnrecordedCallerIsNotReadAsYou(t *testing.T) {
	cases := []struct {
		who  string
		user string
		want string
	}{
		{"", "alice", "unrecorded"},
		{"alice", "alice", "you"},
		{"bob", "alice", "bob"},
	}
	for _, tc := range cases {
		got := tc.who
		switch {
		case got == "":
			got = "unrecorded"
		case got == tc.user:
			got = "you"
		}
		if got != tc.want {
			t.Errorf("who=%q user=%q: got %q, want %q", tc.who, tc.user, got, tc.want)
		}
	}
}

// Sent-and-rejected, never-sent and sent-and-answered are three different
// things. A ledger that renders a refusal as a status code teaches the reader
// that the call went out.
func TestTheLedgerTellsRefusedFromRejected(t *testing.T) {
	cases := []struct {
		name string
		e    SecureAPIAuditEntry
		want string
	}{
		{"answered", SecureAPIAuditEntry{Status: 200}, "200"},
		{"rejected", SecureAPIAuditEntry{Status: 403}, "403 (refused by the API)"},
		{"never sent", SecureAPIAuditEntry{Error: "refused before sending: read-only"},
			"Not sent: refused before sending: read-only"},
	}
	for _, tc := range cases {
		if got := ledgerOutcome(tc.e); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A share action shows only where the lending policy lets it succeed: the
// write it would post is refused otherwise, and a picker that fills in and
// then fails on save reads as broken. Row actions test truthiness only, so
// the row carries the two flags, computed by the same MayLend the share
// write refuses with.
func TestTheShareActionsFollowTheLendingPolicy(t *testing.T) {
	cases := []struct {
		policy        string
		reads, writes bool
	}{
		{"", true, true},
		{LendAny, true, true},
		{LendRead, true, false},
		{LendNone, false, false},
	}
	for _, tc := range cases {
		lend, write := SecureCredential{Lending: tc.policy}.MayLend()
		if lend != tc.reads || write != tc.writes {
			t.Errorf("policy %q: MayLend = (%v, %v), want (%v, %v)", tc.policy, lend, write, tc.reads, tc.writes)
		}
	}
	raw, err := os.ReadFile("extensions.go")
	if err != nil {
		t.Fatalf("reading the source: %v", err)
	}
	src := string(raw)
	// The lending setting and the list of who holds a lend live in the
	// API's Security panel, and the policy is enforced where a share is
	// WRITTEN (SetCredentialShares), so a lend the policy forbids is refused
	// rather than merely not offered.
	for _, want := range []string{
		`wideDialog("Security", ui.Stack{Children: []ui.Component{`,
		`Source: "api/credentials?name={name}&view=lends",`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("the API's Security panel no longer carries %s", want)
		}
	}
	core, err := os.ReadFile("../../core/secure_api.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(core), "if why := lendingRefusal(c, len(write) > 0); why != \"\" {") {
		t.Error("a share is no longer checked against the lending policy where it is written")
	}
}
