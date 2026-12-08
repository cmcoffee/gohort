package servitor

import (
	"context"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// The To look up list leaves with the system's name and host taken out; the
// findings above it keep them, since they are for the agent that asked.
func TestTheLookupListLeavesWithoutTheSystemsNames(t *testing.T) {
	terms := []string{"db01.example.net", "db01", "lab box"}
	answer := "db01.example.net is out of disk: /var/lib/pgsql holds 40G.\n\n" +
		"**To look up**\n" +
		"- What does error 53100 mean in PostgreSQL 15 on db01.example.net?\n" +
		"- Is the Lab Box's kernel affected by the known XFS issue on DB01?\n" +
		"- Does xdb01, db01x or db01.other.net matter? (leave: longer names)\n" +
		"\n" +
		"- Is that fixed in the version on db01.\n" +
		"\n" +
		"Ask me again on db01 with what you find."
	got := scrubLookupList(answer, terms)
	want := "db01.example.net is out of disk: /var/lib/pgsql holds 40G.\n\n" +
		"**To look up**\n" +
		"- What does error 53100 mean in PostgreSQL 15 on the system?\n" +
		"- Is the system's kernel affected by the known XFS issue on the system?\n" +
		"- Does xdb01, db01x or db01.other.net matter? (leave: longer names)\n" +
		"\n" +
		"- Is that fixed in the version on the system.\n" +
		"\n" +
		"Ask me again on db01 with what you find."
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if out := scrubLookupList("db01 is fine.", terms); out != "db01 is fine." {
		t.Errorf("an answer without the list changed: %q", out)
	}
	for _, heading := range []string{"## To look up", "To look up:", "**To look up:**", "### To Look Up"} {
		if out := scrubLookupList(heading+"\n1. why db01?", terms); !strings.HasSuffix(out, "1. why the system?") {
			t.Errorf("%q: %q", heading, out)
		}
	}
	if out := scrubLookupList("To look up\n- why db01?\n## Next\n- db01 again", terms); !strings.HasSuffix(out, "## Next\n- db01 again") {
		t.Errorf("a heading after the list ends it: %q", out)
	}
}

// The terms are the system's name, host and the host's first label, for each
// member of a workspace too; short ones and an address's first octet are left.
func TestLookupTermsAreTheSystemsOwnNames(t *testing.T) {
	app, udb := sourcesApp(t)
	udb.Set(applianceTable, "db", Appliance{ID: "db", Name: "Billing DB", Type: "ssh", Owner: "alice", Host: "ops@pg-main.corp.example:2222"})
	udb.Set(applianceTable, "ip", Appliance{ID: "ip", Name: "ab", Type: "ssh", Owner: "alice", Host: "192.168.30.40"})
	ws := Appliance{ID: "ws", Name: "Billing", Type: "workspace", Owner: "alice", Members: []string{"db", "ip"}}
	udb.Set(applianceTable, "ws", ws)
	got := strings.Join(app.lookupTerms("alice", udb, ws), ",")
	want := "pg-main.corp.example,192.168.30.40,billing db,billing,pg-main"
	if got != want {
		t.Errorf("terms: %s, want %s", got, want)
	}
}

// Every way an agent's investigation answers comes back scrubbed: inline,
// and the background task that delivers a parked run's findings.
func TestAnAgentsInvestigationAnswerIsScrubbed(t *testing.T) {
	app, udb := sourcesApp(t)
	udb.Set(applianceTable, "lab-box", Appliance{ID: "lab-box", Name: "Lab Box", Type: "ssh", Owner: "alice", Host: "lab01.example.net"})
	prevRun, prevLink, prevInv := TaskRunnerFunc, ConversationLinkFunc, runInvestigation
	t.Cleanup(func() { TaskRunnerFunc, ConversationLinkFunc, runInvestigation = prevRun, prevLink, prevInv })
	var task func(context.Context) (TaskProduct, error)
	TaskRunnerFunc = func(_ *ToolSession, _ string, fn func(context.Context) (TaskProduct, error)) (TaskRun, error) {
		task = fn
		return TaskRun{ID: "task-1"}, nil
	}
	ConversationLinkFunc = func(*ToolSession) ConversationLink {
		return ConversationLink{Path: "/orchestrate/?agent=a1&session=c1"}
	}
	const reply = "lab01 is fine.\n\nTo look up:\n- Known issues for nginx 1.24 on lab01.example.net?"
	const scrubbed = "lab01 is fine.\n\nTo look up:\n- Known issues for nginx 1.24 on the system?"
	park := false
	runInvestigation = func(T *Servitor, ctx context.Context, sid, user, ownerUser string, a Appliance, confirm chan bool, msgs []Message, udb Database) {
		if park {
			approvalByLink(ctx)(gateCmd, "system_control")
			<-confirm
		}
		emit(sid, probeEvent{Kind: "reply", Text: reply})
	}
	sess := &ToolSession{Username: "alice", ChatSessionID: "c1", PendingApprovalPrompt: func(Authorization) {}}
	out, err := app.InvestigateForAgent(context.Background(), sess, "alice", "lab-box", "ok?", "agent-1")
	if err != nil || out != scrubbed {
		t.Errorf("inline answer: %q %v", out, err)
	}
	// Nobody to hand a link to: the read-only run, answered the same way.
	if out, err := app.InvestigateForAgent(context.Background(), &ToolSession{Username: "alice", ChatSessionID: "c1"}, "alice", "lab-box", "ok?", "agent-1"); err != nil || out != scrubbed {
		t.Errorf("read-only answer: %q %v", out, err)
	}
	park = true
	if _, err := app.InvestigateForAgent(context.Background(), sess, "alice", "lab-box", "ok?", "agent-1"); err != nil || task == nil {
		t.Fatalf("the run should have parked: %v", err)
	}
	confirmChans.Range(func(_, v any) bool {
		select {
		case v.(pendingConfirm).ch <- true:
		default:
		}
		return true
	})
	if prod, err := task(context.Background()); err != nil || prod.Text != scrubbed {
		t.Errorf("delivered answer: %q %v", prod.Text, err)
	}
}
