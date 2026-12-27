// Sibling dispatch fan-out — whether the agents(action="run") calls a model
// batches into ONE response run one after another, or concurrently.
//
// The agent loop runs a round's tool calls in parallel; a tool opts out by
// declaring a batch lane, and calls sharing a lane run sequentially in
// submission order. Dispatch declared ONE lane for every call, so a batch of
// them was a strict sequence. That was the right default and is still the
// shipped one, but it is stronger than the actual constraint: what cannot
// overlap is two dispatches to the SAME target, not two dispatches.
//
// Same target is unsafe for a reason that has nothing to do with counters.
// A dispatch runs under a sub-session id derived from (parent session, target)
// — deterministic, because that is what re-threads the ephemeral continuity a
// follow-up dispatch reads. Two calls to one target therefore share it, and
// they:
//
//   - both load the same prior history, both append their exchange, both save.
//     The second write wins and the first exchange is gone from the thread.
//   - both hold `defer DeleteSessionTempTools(udb, subSessID)` and
//     `defer clearAuthoringInProgress(udb, subSessID)`. Whichever returns
//     first tears down session state the other is still running against.
//
// Neither is a race a mutex fixes; the id is genuinely shared. So the lane key
// is the target's identity: dispatches to different agents fan out, dispatches
// to one agent stay a sequence and keep their thread intact.
//
// Bounded, and OFF by default. Off because the win is backend-dependent — sub
// -agent runs go out on the worker route, and both the llama.cpp and Ollama
// schedulers serialize at MaxParallel=1 by default, so on a single-slot local
// backend this only moves the queue from the tool executor to the LLM
// serializer. Turn it up where the backend actually has slots (llama.cpp
// started with --parallel N, or a cloud provider).

package orchestrate

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/bgrun"
)

func init() {
	RegisterTunable(TunableSpec{App: "/orchestrate", Key: "tune_dispatch_fanout_lanes", Category: "Tools & background work",
		Label: "Parallel sibling dispatch lanes",
		Help:  "How many agents(run) calls from ONE model response may execute at once.",
		Detail: "1, the default, runs them strictly one after another. " +
			"Higher fans out across DISTINCT targets only: two dispatches to the same agent always stay sequential, because they share a sub-session id and would overwrite each other's continuity thread and tear down each other's session temp tools. " +
			"Raise this only when the worker LLM can actually serve concurrent requests (llama.cpp started with --parallel N and its max-parallel knob raised, Ollama likewise, or a cloud provider); against a single-slot backend the calls just queue at the LLM instead of at the tool executor.",
		Kind: KindInt, Default: 1, Min: 1, Max: 12})
}

// dispatchFanoutLanes is how many dispatches may run concurrently. 1 disables
// the fan-out.
func dispatchFanoutLanes() int { return TuneInt("tune_dispatch_fanout_lanes") }

// agentsBatchLane is the agents tool's core.AgentToolDef.BatchLane: it decides
// which batched calls this round are a sequence and which may overlap.
//
// Returning "" puts a call in the shared serial lane — the pre-fan-out
// behavior, and the answer for every case this cannot resolve to a definite
// target. Wrong-but-serial costs latency; wrong-but-parallel corrupts a
// session, so every uncertain branch resolves toward "".
//
// Only action=run is ever laned apart. list/get are cheap enough that ordering
// them costs nothing, and run_tool executes another agent's tool directly,
// which is not worth reasoning about concurrently for a Builder-only verify
// path.
func (t *chatTurn) agentsBatchLane(args map[string]any) string {
	lanes := dispatchFanoutLanes()
	if lanes <= 1 {
		return ""
	}
	if strings.TrimSpace(stringArg(args, "action")) != "run" {
		return ""
	}
	// The identity is resolved, not taken from the argument as written: an
	// agent can be named by name OR by id, and the two spellings of one target
	// must not land in different lanes — that is precisely the collision the
	// lane exists to prevent.
	var key string
	switch {
	case strings.TrimSpace(stringArg(args, "pipeline")) != "":
		def, err := t.dispatchablePipeline(stringArg(args, "pipeline"))
		if err != nil {
			return ""
		}
		key = dispatchPipelineCapKey(def.ID)
	case strings.TrimSpace(stringArg(args, "machine")) != "":
		def, err := t.dispatchableMachine(stringArg(args, "machine"))
		if err != nil {
			return ""
		}
		key = dispatchMachineCapKey(def.ID)
	default:
		fleetDB, fleetUser := t.fleetView()
		target, ok := findAgentByNameOrID(fleetDB, fleetUser, stringArg(args, "agent"))
		if !ok {
			return ""
		}
		key = "agent:" + target.ID
	}
	// Hashed into a fixed number of lanes rather than one lane per target, so
	// the operator's number is a real ceiling on concurrency: a 20-target batch
	// fans out to `lanes` goroutines, not 20. A collision only ever serializes
	// two targets that could have overlapped, which is the safe direction.
	h := fnv.New32a()
	h.Write([]byte(key))
	return "slot" + strconv.Itoa(int(h.Sum32()%uint32(lanes)))
}

// agents(action=fan_out): the same brief sent to one agent once per item,
// each item its own fresh run, a few at a time, with one combined answer in
// item order. Without it a model that has a list to work through hands it off
// one run call at a time over many rounds, or trickles hand-offs into the
// background and loses track of which came back.
func init() {
	RegisterTunable(TunableSpec{App: "/orchestrate", Key: "tune_fan_out_max_items", Category: "Tools & background work",
		Label: "Fan-out: most items",
		Help:  "The most items one agents(fan_out) call may send an agent, each as its own run.",
		Detail: "A call with more is refused whole and told to split it, rather than run in part. " +
			"Each item is a full run of the agent, with its own rounds and model calls, held to the same limits and spending caps as any hand-off.",
		Kind: KindInt, Default: 50, Min: 1, Max: 500})
	RegisterTunable(TunableSpec{App: "/orchestrate", Key: "tune_fan_out_at_once", Category: "Tools & background work",
		Label:  "Fan-out: runs at once",
		Help:   "How many of one fan-out's items run at the same time.",
		Detail: "A call may ask for fewer, never more. Raise it only when the models the agent uses can serve several requests at once; against a single-slot backend the runs just queue at the model.",
		Kind:   KindInt, Default: 3, Min: 1, Max: 12})
}

// fanOutAskAbove is the item count past which a watched chat is asked once
// before a fan-out starts. Unattended, it goes ahead within its limits.
const fanOutAskAbove = 10

// fanOutAnswerRoom is the characters of answers one fan-out hands back,
// shared across its items; an answer past its share is trimmed and names the
// run that holds the whole of it.
const fanOutAnswerRoom = 24000

// fanOutTick is how often a running fan-out says how far it has got.
var fanOutTick = 2 * time.Second

// A fan-out's items run marked, so an item cannot start a fan-out of its own.
type fanItemKey struct{}

func withFanItem(ctx context.Context) context.Context {
	return context.WithValue(ctx, fanItemKey{}, true)
}

func inFanItem(ctx context.Context) bool { return ctx != nil && ctx.Value(fanItemKey{}) != nil }

// fanThreadID is the thread one item runs in: its own, beside the thread a
// run of the same agent from this conversation keeps, so an item starts with
// nothing threaded in from another and leaves nothing behind for the next.
func fanThreadID(base, item string) string { return base + "~fan-" + item }

type fanOut struct {
	t       *chatTurn
	args    map[string]any
	target  AgentRecord
	brief   string
	items   []string
	atOnce  int
	id      string
	label   string // its items' task name in the run ledger
	started time.Time

	mu      sync.Mutex
	results []fanResult
	done    int
	failed  int
	empty   int // ran without error and said nothing
}

type fanResult struct {
	ran    bool
	answer string
	err    string
	runID  string
}

// newFanOut reads a fan_out call and refuses one that cannot run at all,
// before anything is asked or started.
func (t *chatTurn) newFanOut(args map[string]any) (*fanOut, error) {
	if inFanItem(t.ctx) {
		return nil, errors.New("agents(fan_out): this run is itself one item of a fan-out, and an item cannot start another. Do this item's work yourself")
	}
	if strings.TrimSpace(stringArg(args, "pipeline")) != "" || strings.TrimSpace(stringArg(args, "machine")) != "" {
		return nil, errors.New("agents(fan_out) sends work to an agent only: name it with agent. A pipeline or a machine runs with action=run")
	}
	items := stringSliceFromArgs(args, "items")
	if len(items) == 0 {
		return nil, errors.New("agents(fan_out): items is required: a list of what to send the agent, one run each")
	}
	if most := TuneInt("tune_fan_out_max_items"); len(items) > most {
		return nil, fmt.Errorf("agents(fan_out): %d items is more than the %d one fan-out may run. Nothing was run: split them into calls of %d or fewer", len(items), most, most)
	}
	fo := &fanOut{t: t, args: args, brief: strings.TrimSpace(stringArg(args, "message")), items: items,
		results: make([]fanResult, len(items)), started: time.Now(), id: strings.SplitN(UUIDv4(), "-", 2)[0]}
	target, _, err := t.agentsRunGate(fo.itemArgs(0))
	if err != nil {
		return nil, errors.New(strings.Replace(err.Error(), "action=run", "action=fan_out", 1))
	}
	fo.target = target
	fo.atOnce = TuneInt("tune_fan_out_at_once")
	if n := intArg(args, "at_once"); n > 0 && n < fo.atOnce {
		fo.atOnce = n
	}
	fo.label = "Fan-out to " + target.Name
	if fo.brief != "" {
		fo.label += ": " + truncateObs(firstLineLabel(fo.brief), 60)
	}
	return fo, nil
}

// message is what item i sends: the brief with {item} replaced, the item
// after the brief when it names no {item}, the item alone without one.
func (fo *fanOut) message(i int) string {
	item := fo.items[i]
	switch {
	case fo.brief == "":
		return item
	case strings.Contains(fo.brief, "{item}"):
		return strings.ReplaceAll(fo.brief, "{item}", item)
	}
	return fo.brief + "\n\nItem: " + item
}

// itemArgs is item i as the run it is.
func (fo *fanOut) itemArgs(i int) map[string]any {
	return map[string]any{"action": "run", "agent": stringArg(fo.args, "agent"), "message": fo.message(i), "await": true}
}

// itemThread is what names item i's thread (fanThreadID).
func (fo *fanOut) itemThread(i int) string { return fo.id + "-" + strconv.Itoa(i+1) }

// check is what a fan-out settles while somebody could still answer. A target
// that would wait on the owner is refused rather than queued once per item; a
// watched chat is asked once, for the hand-off when this agent needs approval
// to reach the target, else when the items are many.
func (fo *fanOut) check() error {
	t := fo.t
	// Counted once, keyed on the brief AND the items: the same brief over
	// other items is new work, and the same list sent again is the repeat.
	if block := t.dispatchCap(fo.target.ID, fo.target.Name, "fan_out:"+fo.brief+"\n"+strings.Join(fo.items, "\n")); block != "" {
		return errors.New(block)
	}
	_, owner := t.fleetView()
	if policy, decided := delegationDecisionFor(owner, t.agent.ID, fo.target, stringArg(fo.args, "agent")); decided && policy == PolicyAsk && !ownSubAgent(t.agent, fo.target) {
		return fmt.Errorf("agents(fan_out): the user set %q to Ask before it runs, so it is not fanned out: every item would wait for their approval. Nothing was run. Send one item with action=run, which queues it for them", fo.target.Name)
	}
	if !t.dispatchEdgeApproved(fo.target) {
		if !t.watched() {
			return fmt.Errorf("agents(fan_out): handing work to %q needs the user's approval the first time, and nobody is here to give it. Nothing was run. Send one item with action=run, which queues it for them", fo.target.Name)
		}
		return t.confirmDispatchEdge(fo.target)
	}
	if len(fo.items) > fanOutAskAbove && t.watched() {
		ok := t.escalateToolConfirm(toolConfirmRequest{tool: "agents",
			prompt:  fmt.Sprintf("Let %s run %s %d times, once for each item?", t.agent.Name, fo.target.Name, len(fo.items)),
			detail:  fo.preview(),
			because: fmt.Sprintf("a fan-out of %d items to %s", len(fo.items), fo.target.Name)})
		if !ok {
			return fmt.Errorf("agents(fan_out): the user did not allow %d runs of %q. Nothing was run", len(fo.items), fo.target.Name)
		}
	}
	return nil
}

// preview is the brief and the first items, for the question.
func (fo *fanOut) preview() string {
	shown := fo.items
	if len(shown) > 5 {
		shown = shown[:5]
	}
	var parts []string
	for _, it := range shown {
		parts = append(parts, truncateObs(it, 60))
	}
	line := "Items: " + strings.Join(parts, "; ")
	if more := len(fo.items) - len(shown); more > 0 {
		line += fmt.Sprintf("; and %d more", more)
	}
	if fo.brief != "" {
		line = "Each gets: " + truncateObs(fo.brief, 200) + "\n" + line
	}
	return line
}

// run sends every item, atOnce at a time, each through one. A failure is
// kept for its item and the rest go on; once ctx ends no further item starts,
// and those left are reported as not run. report is told how far it has got
// on fanOutTick and once more at the end, so the last word is the outcome.
func (fo *fanOut) run(ctx context.Context, report func(string), one func(i int, msg string) (string, error)) {
	stop := make(chan struct{})
	ticked := make(chan struct{})
	go func() {
		defer close(ticked)
		tick := time.NewTicker(fanOutTick)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				report(fo.progress())
			}
		}
	}()
	report(fo.progress())
	lg := NewLimitGroup(fo.atOnce)
	for i := range fo.items {
		lg.Add(1) // waits for a free slot
		if ctx.Err() != nil {
			lg.Done()
			break
		}
		go func(i int) {
			defer lg.Done()
			start, msg := time.Now(), fo.message(i)
			out, err := one(i, msg)
			fo.finishItem(i, msg, start, out, err)
		}(i)
	}
	lg.Wait()
	close(stop)
	<-ticked
	report(fo.progress())
}

// finishItem keeps item i's outcome and files it in the run ledger as the
// caller's run, named after the fan-out, so an answer trimmed from the
// combined one can be read whole with inspect_run.
func (fo *fanOut) finishItem(i int, msg string, start time.Time, out string, err error) {
	status, errStr := RunOK, ""
	if err != nil {
		status, errStr = RunFailed, err.Error()
	}
	rec := RecordRun(RootDB, RunRecord{Owner: fo.t.user, Agent: fo.t.agent.Name, Task: fo.label, Trigger: "fan_out", Brief: msg,
		Status: status, Summary: truncateObs(firstNonBlank(out, errStr), 200), Raw: out, Err: errStr,
		Started: start, Ended: time.Now()}.AboutAgent(fo.t.agent.ID))
	fo.mu.Lock()
	defer fo.mu.Unlock()
	fo.results[i] = fanResult{ran: true, answer: out, err: errStr, runID: rec.ID}
	switch {
	case err != nil:
		fo.failed++
	case strings.TrimSpace(out) == "":
		fo.empty++
	default:
		fo.done++
	}
}

// progress is how far the fan-out has got: "4 of 12 done - 1 failed - 41s".
func (fo *fanOut) progress() string {
	fo.mu.Lock()
	defer fo.mu.Unlock()
	line := fmt.Sprintf("%d of %d done", fo.done+fo.failed+fo.empty, len(fo.items))
	if fo.failed > 0 {
		line += fmt.Sprintf(" - %d failed", fo.failed)
	}
	return line + fmt.Sprintf(" - %ds", int(time.Since(fo.started).Seconds()))
}

// answer is every item's outcome in item order, the answers sharing
// fanOutAnswerRoom.
func (fo *fanOut) answer() string {
	fo.mu.Lock()
	defer fo.mu.Unlock()
	notRun := 0
	for _, r := range fo.results {
		if !r.ran {
			notRun++
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Fan-out to %s: %d items, %d answered, %d failed", fo.target.Name, len(fo.items), fo.done, fo.failed)
	if fo.empty > 0 {
		fmt.Fprintf(&b, ", %d with no answer", fo.empty)
	}
	if notRun > 0 {
		fmt.Fprintf(&b, ", %d not run (stopped first)", notRun)
	}
	b.WriteString(".\n")
	room := fanOutAnswerRoom / len(fo.items)
	for i, r := range fo.results {
		fmt.Fprintf(&b, "\n## Item %d: %s\n", i+1, truncateObs(fo.items[i], 100))
		switch {
		case !r.ran:
			b.WriteString("Not run: the fan-out was stopped before it started.\n")
		case r.err != "":
			fmt.Fprintf(&b, "Failed: %s\n", truncateObs(r.err, 300))
		case strings.TrimSpace(r.answer) == "":
			b.WriteString("No answer: it ended without replying.\n")
		default:
			a := strings.TrimSpace(r.answer)
			if len([]rune(a)) > room {
				a = truncateObs(a, room) + fmt.Sprintf("\n(Trimmed to fit: the whole answer is run %s, readable with inspect_run.)", r.runID)
			}
			b.WriteString(a + "\n")
		}
	}
	return b.String()
}

// runInline runs the items in this turn, each as the inline run path runs a
// hand-off, the progress on the call's card.
func (fo *fanOut) runInline(ctx context.Context, card toolCard, caller *ToolSession) string {
	t := fo.t
	prog := t.newDispatchProgress(card, fo.target.Name)
	base := t.dispatchThreadID(fo.target.ID)
	fo.run(ctx, func(line string) {
		prog.say(line)
		if act := bgrun.RunActivityFrom(ctx); act != nil {
			act.Working(fo.target.Name + " fan-out: " + line)
		}
	}, func(i int, msg string) (string, error) {
		ar := &agentsRun{t: t, caller: caller, args: fo.itemArgs(i), fanOf: fo.itemThread(i)}
		defer deleteChatSession(t.udb, fo.target.ID, fanThreadID(base, ar.fanOf))
		return ar.run()
	})
	return fo.answer()
}

// runDetached runs the items after the turn that handed the fan-out off has
// ended, each as the detached hand-off runs one, the progress on the job.
func (fo *fanOut) runDetached(d *ToolSession) string {
	t := fo.t
	ctx := d.Context()
	base := t.dispatchThreadID(fo.target.ID)
	fo.run(ctx, func(line string) {
		if act := bgrun.RunActivityFrom(ctx); act != nil {
			act.Working(fo.target.Name + " fan-out: " + line)
		}
	}, func(i int, msg string) (string, error) {
		if err := t.guardAgentInput(ctx, fo.target.Name, msg); err != nil {
			return "", err
		}
		thread := fanThreadID(base, fo.itemThread(i))
		defer deleteChatSession(t.udb, fo.target.ID, thread)
		res, err := t.app.RunAgentSyncContinuingRich(withFanItem(carryHandOff(t.handOffCtx(t.ctx), ctx)), AgentSyncRun{
			AgentOwner: t.user, RuntimeUser: t.user, AgentKey: fo.target.ID,
			SubSessionID: thread, MessageSender: t.agent.Name,
			DeliverySessionID: d.DeliverySession(),
			ChannelChatID:     subAgentChannel(d).ChannelChatID,
			ChannelHandle:     subAgentChannel(d).ChannelHandle,
			SpokenReply:       subAgentChannel(d).SpokenReply,
			Message:           msg, DelegatorAgentID: t.agent.ID,
		})
		if err != nil {
			return "", err
		}
		out, gerr := t.guardAgentOutput(ctx, fo.target.Name, res.Text)
		if gerr != nil {
			return "", gerr
		}
		carried := &ToolSession{}
		for _, b := range res.Images {
			carried.AppendImage(b)
		}
		for _, b := range res.Videos {
			carried.AppendVideo(b)
		}
		carried.AddStagedFiles(res.Made)
		return out + handBack(fo.target.Name, carried, d), nil
	})
	return fo.answer()
}
