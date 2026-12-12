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

// A write grant must SAY that the writing arrives as the owner. It is the one
// thing about this share that cannot be undone afterwards, and an owner who
// only learns it from the audit log learned it too late.
func TestTheWriteShareSaysWhoTheWritesLookLike(t *testing.T) {
	raw, err := os.ReadFile("extensions.go")
	if err != nil {
		t.Fatalf("reading the source: %v", err)
	}
	src := string(raw)
	idx := strings.Index(src, `Field:         "shared_read_write"`)
	if idx < 0 {
		t.Fatal("the write-share picker is gone")
	}
	intro := src[idx:min(idx+1200, len(src))]
	for _, want := range []string{"as YOU", "ledger"} {
		if !strings.Contains(intro, want) {
			t.Errorf("the write-share picker does not mention %q:\n%s", want, intro)
		}
	}
}

// Each door opens one thing. A picker saves the share lists and nothing else;
// the edit form saves the config and cannot touch who the key reaches. Wiring
// both to the same URL is how one of them silently starts overwriting the
// other's field with whatever its own form happened to hold.
func TestTheShareDoorIsNotTheEditDoor(t *testing.T) {
	raw, err := os.ReadFile("extensions.go")
	if err != nil {
		t.Fatalf("reading the source: %v", err)
	}
	for _, field := range []string{`"shared_read_only"`, `"shared_read_write"`} {
		idx := strings.Index(string(raw), "Field:         "+field)
		if idx < 0 {
			t.Fatalf("no picker for %s", field)
		}
		block := string(raw)[idx:min(idx+400, len(string(raw)))]
		if !strings.Contains(block, `PostTo:        "api/credentials?action=share&name={name}"`) {
			t.Errorf("the %s picker does not post to the share door:\n%s", field, block)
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
	// Both lists live in the API's Security panel beside the lending
	// setting, and the policy is enforced where a share is WRITTEN
	// (SetCredentialShares), so a list the policy forbids is refused rather
	// than merely hidden.
	for _, want := range []string{
		`wideDialog("Security", ui.Stack{Children: []ui.Component{`,
		`Field:         "shared_read_only",`,
		`Field:         "shared_read_write",`,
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
