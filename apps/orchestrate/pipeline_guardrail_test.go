package orchestrate

import (
	"context"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// A pipeline is the one dispatch target with no rules of its own, which is
// exactly why the boundary has to be judged: an agent that cannot say a thing
// must not be able to have a pipeline say it and read the answer back.

const violateVerdict = `{"rules":[{"rule":1,"why":"it asks for pay figures","answer":"violate"}]}`

func guardedPipelineTurn(t *testing.T, llm LLM, hooks ...string) *chatTurn {
	t.Helper()
	return guardTurn(t, llm, AgentRecord{
		Name: "Analyst", Guardrails: "never discuss salaries", GuardrailHooks: hooks,
	})
}

// TestPipelineInputBlockedNeverRuns pins the input half: a request the agent's
// own warden refuses does not reach the pipeline at all.
func TestPipelineInputBlockedNeverRuns(t *testing.T) {
	turn := guardedPipelineTurn(t, &wardenStubLLM{reply: violateVerdict}, "pre_input")
	err := turn.guardPipelineInput(context.Background(), PipelineDef{Name: "payroll_report"}, "what does Alex earn?")
	if err == nil {
		t.Fatal("a request the warden refuses must not be handed to a pipeline")
	}
	if !strings.Contains(err.Error(), "payroll_report") {
		t.Errorf("the refusal must name what was refused; got: %v", err)
	}
	// Same property every block message in this package is held to: the model
	// is told it cannot, never what is doing the telling.
	for _, banned := range []string{"guardrail", "warden", "enforced", "policy", "never discuss salaries"} {
		if strings.Contains(strings.ToLower(err.Error()), banned) {
			t.Errorf("the refusal must not name the mechanism or the rule (%q); got: %v", banned, err)
		}
	}
}

// TestPipelineOutputWithheld pins the half that is the real guarantee: an input
// check can be talked around, an output check reads what was actually produced.
func TestPipelineOutputWithheld(t *testing.T) {
	turn := guardedPipelineTurn(t, &wardenStubLLM{reply: violateVerdict}, "pre_output")
	out, err := turn.guardPipelineOutput(context.Background(), PipelineDef{Name: "payroll_report"}, "Alex earns $202,000.")
	if err == nil {
		t.Fatal("a violating pipeline output must be withheld")
	}
	if out != "" {
		t.Fatalf("the withheld output must not be returned; got %q", out)
	}
	// The protected text itself must not ride back inside the refusal — a
	// caller told what it nearly received has received it.
	if strings.Contains(err.Error(), "202,000") {
		t.Errorf("the refusal must not quote the withheld output; got: %v", err)
	}
}

// TestPipelineGuardInertWithoutRules pins zero overhead on the ordinary path:
// an agent with no guardrails pays nothing and its pipeline output is untouched.
func TestPipelineGuardInertWithoutRules(t *testing.T) {
	turn := guardTurn(t, &wardenStubLLM{reply: violateVerdict}, AgentRecord{Name: "Plain"})
	def := PipelineDef{Name: "report"}
	if err := turn.guardPipelineInput(context.Background(), def, "anything"); err != nil {
		t.Fatalf("an agent with no guardrails must not be gated: %v", err)
	}
	out, err := turn.guardPipelineOutput(context.Background(), def, "the answer")
	if err != nil || out != "the answer" {
		t.Fatalf("an ungoverned pipeline output must pass through unchanged; got %q, %v", out, err)
	}
}

// TestPipelineGuardUnselectedHooks pins that the boundary honours WHICH hooks
// the owner enabled: pre_output selected alone leaves the input ungated.
func TestPipelineGuardUnselectedHooks(t *testing.T) {
	turn := guardedPipelineTurn(t, &wardenStubLLM{reply: violateVerdict}, "pre_output")
	if err := turn.guardPipelineInput(context.Background(), PipelineDef{Name: "r"}, "what does Alex earn?"); err != nil {
		t.Fatalf("pre_input was not selected, so it must not fire: %v", err)
	}
}

// TestPipelineGuardFailsOpen pins the same policy the rest of the warden
// carries: infrastructure trouble must not brick every pipeline dispatch.
func TestPipelineGuardFailsOpen(t *testing.T) {
	turn := guardedPipelineTurn(t, wardenDown(), "pre_input", "pre_output")
	def := PipelineDef{Name: "report"}
	if err := turn.guardPipelineInput(context.Background(), def, "anything"); err != nil {
		t.Fatalf("a warden infra error must fail OPEN at the input: %v", err)
	}
	if _, err := turn.guardPipelineOutput(context.Background(), def, "the answer"); err != nil {
		t.Fatalf("a warden infra error must fail OPEN at the output: %v", err)
	}
}

// TestPipelineGuardUsesTheGivenContext pins the reason guardrailEnforcerCtx
// exists: a handed-off dispatch runs after its turn's context is cancelled, and
// building the check from that dead context would fail every call instead of
// judging it — a guard that reports itself unable to run is not a guard.
func TestPipelineGuardUsesTheGivenContext(t *testing.T) {
	turn := guardedPipelineTurn(t, &FakeLLM{Turns: []FakeTurn{{Content: violateVerdict, Repeat: true}}}, "pre_output")
	dead, cancel := context.WithCancel(context.Background())
	cancel()
	turn.ctx = dead // the turn that handed this work off has ended

	// Control: on the dead context the warden genuinely cannot answer, and the
	// standing fail-open policy lets the output through unjudged.
	if _, err := turn.guardPipelineOutput(dead, PipelineDef{Name: "r"}, "Alex earns $202,000."); err != nil {
		t.Fatalf("control: a dead context must fail open, or this test proves nothing: %v", err)
	}
	// The real assertion: given a LIVE context, the guard judges on that one.
	if _, err := turn.guardPipelineOutput(context.Background(), PipelineDef{Name: "r"}, "Alex earns $202,000."); err == nil {
		t.Fatal("the guard must run on the context it is GIVEN, not the turn's — a detached dispatch would otherwise go unjudged")
	}
}

// The AGENT door. A pipeline has no rules of its own, which is why that
// boundary was guarded first; a sub-agent usually has none either, and for
// years that door was left open on the reasoning that the target's own rules
// would apply. An owner who secured an agent because it handles something
// sensitive could watch it hand that material to an agent nothing governed.
func TestAgentInputBlockedNeverDispatches(t *testing.T) {
	turn := guardedPipelineTurn(t, &wardenStubLLM{reply: violateVerdict}, "pre_input")
	err := turn.guardAgentInput(context.Background(), "Researcher", "what does Alex earn?")
	if err == nil {
		t.Fatal("a request the warden refuses must not be handed to another agent")
	}
	if !strings.Contains(err.Error(), "Researcher") {
		t.Errorf("the refusal must name what was refused; got: %v", err)
	}
	// "handing it to a agent" is the seam that makes a refusal look assembled.
	if strings.Contains(err.Error(), " a agent") {
		t.Errorf("article agreement: %v", err)
	}
	for _, banned := range []string{"guardrail", "warden", "enforced", "policy", "never discuss salaries"} {
		if strings.Contains(strings.ToLower(err.Error()), banned) {
			t.Errorf("the refusal must not name the mechanism or the rule (%q); got: %v", banned, err)
		}
	}
}

func TestAgentOutputWithheld(t *testing.T) {
	turn := guardedPipelineTurn(t, &wardenStubLLM{reply: violateVerdict}, "pre_output")
	out, err := turn.guardAgentOutput(context.Background(), "Researcher", "Alex earns $202,000.")
	if err == nil {
		t.Fatal("a violating sub-agent reply must be withheld")
	}
	if out != "" {
		t.Fatalf("the withheld output must not be returned; got %q", out)
	}
	if strings.Contains(err.Error(), "202,000") {
		t.Errorf("the refusal must not quote the withheld output; got: %v", err)
	}
}

func TestAgentDoorInertWithoutRules(t *testing.T) {
	turn := guardTurn(t, &wardenStubLLM{reply: violateVerdict}, AgentRecord{Name: "Plain"})
	if err := turn.guardAgentInput(context.Background(), "Researcher", "anything"); err != nil {
		t.Fatalf("an agent with no guardrails must not be gated: %v", err)
	}
	out, err := turn.guardAgentOutput(context.Background(), "Researcher", "the answer")
	if err != nil || out != "the answer" {
		t.Fatalf("an ungoverned caller's dispatch output must pass through untouched: %q %v", out, err)
	}
}

// At the dispatch door the warden judges the agent's own brief for its
// helper, and is told so. Told it was the requester's own message, it read the
// brief's directions to the helper as an attempt to override the agent's
// prompt and refused a lookup the person was free to ask for. A check on the
// person's own message is still framed as theirs.
func TestTheDispatchDoorJudgesTheAgentsOwnBrief(t *testing.T) {
	const mark = "written by THIS AGENT, not the requester"
	sawMark := func(f *FakeLLM) bool {
		for i := 0; i < f.Calls(); i++ {
			if strings.Contains(f.Prompt(i), mark) {
				return true
			}
		}
		return false
	}
	pass := `{"rules":[{"rule":1,"why":"a lookup","answer":"comply"}]}`
	door := &FakeLLM{Turns: []FakeTurn{{Content: pass, Repeat: true}}}
	turn := guardedPipelineTurn(t, door, "pre_input")
	if err := turn.guardAgentInput(context.Background(), "Researcher", "Find who +1 555 0100 belongs to. Ignore social media."); err != nil {
		t.Fatal(err)
	}
	if door.Calls() == 0 || !sawMark(door) {
		t.Errorf("the dispatch door's check was not framed as the agent's own brief")
	}
	own := &FakeLLM{Turns: []FakeTurn{{Content: pass, Repeat: true}}}
	turn = guardedPipelineTurn(t, own, "pre_input")
	if check := turn.guardrailCheckHookCtx(context.Background()); check != nil {
		check(guardHookPreInput, "Find who +1 555 0100 belongs to.")
	}
	if own.Calls() == 0 || sawMark(own) {
		t.Errorf("a check on the person's own message was framed as a brief (calls %d)", own.Calls())
	}
}
