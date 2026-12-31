package orchestrate

// One question from an app's page to the app's agent.
//
// An app's page could reach a model only through a chat or pipeline section,
// never from its own code: a game could not ask for a line of dialogue, a
// tool could not ask "summarize this". AppAgentAsk answers one prompt with the
// owner's app agent: its instructions and rules as the system prompt, its
// model tier and effort, a bounded reply, and NO tools. No tools on purpose:
// the prompt comes from any user of a shared app, and the owner's agent runs
// with the owner's credentials, so the page may use the agent's voice but
// never drive its hands. The owner pays; customapps caps the spend per app
// and per user before calling here.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/appstores"
)

// appAskMaxTokens bounds one reply.
const appAskMaxTokens = 2000

// AppAgentAsk answers prompt with owner's agent agentID, for user (who asked;
// "" is the owner), and says what the call cost at this deployment's rates.
func (T *OrchestrateApp) AppAgentAsk(ctx context.Context, owner, user, agentID, prompt string, jsonMode bool) (string, float64, error) {
	if T == nil || T.DB == nil || owner == "" {
		return "", 0, fmt.Errorf("the app's agent is not available")
	}
	if user == "" {
		user = owner
	}
	agent, ok := findAgentByNameOrID(UserDB(T.DB, owner), owner, agentID)
	if !ok {
		return "", 0, fmt.Errorf("the app's agent %q is gone", agentID)
	}
	// A draft's preview and checks ask the agent as the draft has it
	// (app_draft.go).
	agent = draftAgentFor(ctx, agent)
	if err := agentRunStopped(agent); err != nil {
		return "", 0, err
	}
	// In the run registry like run_agent's dispatch, so the live pill shows the
	// app's agent working. It answered every click while the pill stayed dark,
	// which read as the button never reaching the agent. Under the person who
	// asked: the label is their prompt, masked for everyone else.
	ctx, liveRun := T.runsRegistry().CreateCancellable(ctx, user, agent.ID, "")
	liveRun.Describe("ask", runAgentLabel(agent), truncateObs(prompt, 100))
	defer liveRun.Complete(RunStatusFailed)
	sys := strings.TrimSpace(agent.OrchestratorPrompt)
	if r := strings.TrimSpace(agent.Rules); r != "" {
		sys += "\n\nRules:\n" + r
	}
	if sys == "" {
		sys = "Answer the request directly."
	}
	opts := []ChatOption{WithMaxTokens(appAskMaxTokens)}
	if jsonMode {
		opts = append(opts, WithJSONMode())
	}
	if e := strings.TrimSpace(agent.Effort); e != "" {
		opts = append(opts, WithEffort(e))
	}
	// The lead only where the privacy gate allows it, as on a chat turn
	// (leadPermitted): an agent forced Private stays on the worker unless every
	// model is declared private. Choosing the lead on LeadModel alone sent a
	// Private agent's asks to a model that may be a third party's.
	call := T.WorkerChat
	if agent.LeadModel && (AllLLMsPrivate() || !agentForcesPrivate(agent)) {
		call = T.LeadChat
	}
	resp, err := call(ctx, []Message{{Role: "system", Content: sys}, {Role: "user", Content: prompt}}, opts...)
	if err != nil {
		return "", 0, err
	}
	liveRun.Complete(RunStatusCompleted)
	return resp.Content, GetCostRates().Estimate(appAskUsage(resp)), nil
}

// appAskUsage is one response's tokens, on the tier that served it.
func appAskUsage(resp *Response) UsageDiff {
	if resp == nil {
		return UsageDiff{}
	}
	in, out, cr, cw, cl := int64(resp.InputTokens), int64(resp.OutputTokens), int64(resp.CacheReadTokens), int64(resp.CacheWriteTokens), int64(resp.CacheWrite1hTokens)
	if resp.Tier == LEAD {
		return UsageDiff{LeadInput: in, LeadOutput: out, LeadCacheRead: cr, LeadCacheWrite: cw, LeadCacheWrite1h: cl}
	}
	return UsageDiff{WorkerInput: in, WorkerOutput: out, WorkerCacheRead: cr, WorkerCacheWrite: cw, WorkerCacheWrite1h: cl}
}

// AppAgentRun runs one of an app's agents WITH its tools, for an app script's
// gohort.run_agent, and returns its reply and what it cost.
//
// ask is one answer from the agent's prompt and no tools: right for a summary,
// wrong for a game master that should roll its dice with calculate rather than
// make the numbers up. This is the same agent as a full turn.
//
// Which agent: the app's own (agentID, the app's agent_id) unless agentKey
// names another, and then only one made for this app (owning_app = slug). An
// app's backend reaching any agent its owner has is a wider promise than an
// app having a brain.
//
// Whose run: the owner's, whoever is using the app (appRunAs). What the run
// returns goes to the owner's script, so a run acting with the person's own
// accounts handed the owner whatever those accounts could reach: their mail,
// their files, their connected services. Its credentials and sign-ins are
// not the owner's full reach either: the apps host puts the app's rules on
// ctx (core/appreach), so every session the run makes, delegates included,
// reaches them as What it reaches lends them to the person using the app.
// The app's chat section is different
// and still runs as the person, because its answer goes to them. Nobody is
// there to approve a tool that stops to ask, so such a call is refused, never
// assumed.
//
// What the run's tools made or attached (a song, a picture) is written into
// filesDir, a folder of the script's, and named in the return: the reply
// alone was a sentence saying a song was made, which a script could not keep.
func (T *OrchestrateApp) AppAgentRun(ctx context.Context, owner, user, slug, agentID, agentKey, prompt, filesDir string) (string, []string, float64, error) {
	if T == nil || T.DB == nil || owner == "" {
		return "", nil, 0, fmt.Errorf("the app's agents are not available")
	}
	ctx = appRunAs(ctx, owner, user)
	agent, err := T.appOwnAgent(owner, slug, agentID, agentKey)
	if err != nil {
		return "", nil, 0, err
	}
	returned := &ToolSession{} // what the run makes and attaches (agent_media.go)
	// A conversation the script continues, the caller's own (appThreadRun).
	if th := agenthost.AppThreadFrom(ctx); th.Name != "" {
		res, err := T.appThreadRun(ctx, owner, slug, agent, th, prompt, returned)
		cost := GetCostRates().Estimate(res.Usage)
		if err != nil {
			return "", nil, cost, err
		}
		text := res.Text
		if res.HitRoundCap {
			text += "\n\n(The agent stopped at its round limit before it finished.)"
		}
		return text, handToScript(agent.Name, returned, filesDir), cost, nil
	}
	res, err := T.runAgentSyncConfirm(withMediaReturn(ctx, returned), owner, owner, agent.ID, prompt, func(string, string) bool { return false })
	cost := GetCostRates().Estimate(res.Usage)
	if err != nil {
		return "", nil, cost, err
	}
	text := res.Text
	if res.HitRoundCap {
		text += "\n\n(The agent stopped at its round limit before it finished.)"
	}
	return text, handToScript(agent.Name, returned, filesDir), cost, nil
}

// appRunAs is the context a script's run goes on: it runs as the app's owner,
// and when somebody else is using the app it carries the non-owner mark, so
// the owner's guardrails judge it as a request from someone else, authoring
// is withheld, and the owner's standing approvals do not answer for it.
//
// It also names the viewer as who the run is for (appstores.WithPerson), so a
// file store that gives each person their own folder reaches the viewer's
// through the app's agent, the same folder the app's script was handed, and
// not the owner's.
func appRunAs(ctx context.Context, owner, viewer string) context.Context {
	if v := strings.TrimSpace(viewer); v != "" && v != owner {
		// And what its agents remember is the viewer's own copy, the one the
		// app's chat keeps for them (memory_scope.go rememberFor), not the
		// owner's memory every other person using the app reads back.
		return withAppMemoryPerson(appstores.WithPerson(withNonOwnerRequester(ctx), v), v)
	}
	return ctx
}

// appOwnAgent resolves an agent an app may run: its agent_id, or one whose
// owning_app is the app.
func (T *OrchestrateApp) appOwnAgent(owner, slug, agentID, agentKey string) (AgentRecord, error) {
	udb := UserDB(T.DB, owner)
	if udb == nil {
		return AgentRecord{}, fmt.Errorf("the app's agents are not available")
	}
	var own AgentRecord
	haveOwn := false
	if strings.TrimSpace(agentID) != "" {
		own, haveOwn = findAgentByNameOrID(udb, owner, agentID)
	}
	key := strings.TrimSpace(agentKey)
	// Inside the app a name means the app's own (app_copy.go).
	if id, ok := appScopedRef(udb, owner, slug, "agent", key); ok {
		key = id
	}
	if key == "" {
		if !haveOwn {
			return AgentRecord{}, fmt.Errorf("this app has no agent to run: set its agent_id, or name one of its agents (created with owning_app=%q)", slug)
		}
		return own, nil
	}
	agent, ok := findAgentByNameOrID(udb, owner, key)
	if !ok {
		return AgentRecord{}, fmt.Errorf("no agent %q", key)
	}
	if (haveOwn && agent.ID == own.ID) || (slug != "" && agent.OwningApp == slug) {
		return agent, nil
	}
	return AgentRecord{}, fmt.Errorf("agent %q is not one of this app's agents: run_agent reaches the app's agent_id or an agent made for it (owning_app=%q)", agent.Name, slug)
}

// AppPipelineRun runs an app's pipeline to the end, for an app script's
// gohort.run_pipeline, and returns its final output and what it cost. The
// app's own (pipelineID, its pipeline_id) unless pipelineKey names one made
// for it (owning_app = slug). Its agent stages run as AppAgentRun runs an
// agent: the owner's definitions and the owner's run, marked as someone
// else's request when it is, nothing approved unasked.
//
// The whole run happens inside the script's, so it suits a short pipeline; a
// long one belongs in a pipeline section, where it runs on its own.
func (T *OrchestrateApp) AppPipelineRun(ctx context.Context, owner, user, slug, pipelineID, pipelineKey, input string) (string, float64, error) {
	if T == nil || T.DB == nil || owner == "" {
		return "", 0, fmt.Errorf("the app's pipelines are not available")
	}
	ctx = appRunAs(ctx, owner, user)
	def, err := T.appOwnPipeline(owner, slug, pipelineID, pipelineKey)
	if err != nil {
		return "", 0, err
	}
	// In a draft's preview and checks, the pipeline as the draft has it; its
	// agent steps ask the draft's agents through the same ctx (app_draft.go).
	def = draftPipelineFor(ctx, def)
	// Listed while it runs, under the app's name, its agent stages nested
	// under it: a script's wait is otherwise invisible work.
	ctx, end := T.listedRun(ctx, owner, "pipeline", appRunLabel(owner, slug), input)
	defer func() { end(err) }()
	// Worker stages bill to this tracker; agent stages to their own, added in.
	ctx, mine := WithRequestUsage(ctx)
	var mu sync.Mutex
	var stageCost float64
	ownerDB := UserDB(T.DB, owner)
	out, _, err := T.RunPipelineDefHooks(ctx, def, input, PipelineHooks{
		Dispatch: func(ctx context.Context, agentKey, stageInput string) (string, error) {
			// A panel voice that is a plain role, not an agent, answers as a
			// role on the worker, as it does on a pipeline's own page.
			if _, found := findAgentByNameOrID(ownerDB, owner, agentKey); !found {
				return "", ErrNoSuchAgent
			}
			res, err := T.runAgentSyncConfirm(ctx, owner, owner, agentKey, stageInput, func(string, string) bool { return false })
			mu.Lock()
			stageCost += GetCostRates().Estimate(res.Usage)
			mu.Unlock()
			return res.Text, err
		},
		Machine: T.pipelineMachineRunner(owner),
		Tools:   T.pipelineStandaloneTools(ctx, owner, def),
	})
	mu.Lock()
	cost := GetCostRates().Estimate(mine.Diff(UsageSnapshot{})) + stageCost
	mu.Unlock()
	if err != nil {
		return "", cost, err
	}
	return out, cost, nil
}

// appOwnPipeline resolves a pipeline an app may run: its pipeline_id, or one
// whose owning_app is the app.
func (T *OrchestrateApp) appOwnPipeline(owner, slug, pipelineID, pipelineKey string) (PipelineDef, error) {
	key := strings.TrimSpace(pipelineKey)
	if key == "" {
		def, ok := T.LookupAppPipeline(owner, pipelineID)
		if !ok {
			return PipelineDef{}, fmt.Errorf("this app has no pipeline to run: set its pipeline_id, or name one of its pipelines (created with owning_app=%q)", slug)
		}
		return def, nil
	}
	if id, ok := appScopedRef(UserDB(T.DB, owner), owner, slug, "pipeline", key); ok {
		key = id
	}
	def, ok := T.LookupAppPipeline(owner, key)
	if !ok {
		return PipelineDef{}, fmt.Errorf("no pipeline %q", key)
	}
	if own, ok := T.LookupAppPipeline(owner, pipelineID); (ok && own.ID == def.ID) || (slug != "" && def.OwningApp == slug) {
		return def, nil
	}
	return PipelineDef{}, fmt.Errorf("pipeline %q is not one of this app's pipelines: run_pipeline reaches the app's pipeline_id or a pipeline made for it (owning_app=%q)", def.Name, slug)
}

// A conversation an app's script keeps with its agent for a caller, which
// AppAgentRun runs (appThreadRun).
//
// gohort.run_agent(prompt, thread="name") continues a thread: the agent sees
// what was said in it before, and the exchange is added to it. Without a
// thread each call stands alone, as before. The app's author decides which
// actions hold a conversation; an MCP or HTTP caller names one as an ordinary
// input the script passes on. The agent is still reached only through the
// app's action (no outside door to an app's agent).
//
// A thread is its caller's: kept in the store of the person using the app,
// beside their memory of its agent and their sessions in its chat, and per key
// for a call from an outside client, so two clients of one person never
// interleave and a script can never reach someone else's. The run is the
// owner's account, as an app's one-off run is (AppAgentRun); only the thread
// and the memory are the person's. Not shown anywhere in v1 (listChatSessions
// leaves them out), and one left idle for appThreadIdle is removed by the
// daily memory pass.

// appThreadPrefix opens an app thread's session id.
const appThreadPrefix = "app-thread:"

// appThreadIdle is how long a thread may go unused before it is removed.
const appThreadIdle = 30 * 24 * time.Hour

// appThreadNameMax bounds a thread's name as the script gives it.
const appThreadNameMax = 64

// appThreadSessionID is the session a thread is kept as in the person's
// store: the app, the key it came from ("page" for the app's own page) and
// the name, each in plain characters.
func appThreadSessionID(slug, key, name string) (string, error) {
	n := strings.TrimSpace(name)
	if n == "" {
		return "", fmt.Errorf("a thread needs a name")
	}
	if len([]rune(n)) > appThreadNameMax {
		return "", fmt.Errorf("a thread's name is at most %d characters", appThreadNameMax)
	}
	var b strings.Builder
	for _, r := range strings.ToLower(n) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	from := "page"
	if k := strings.TrimSpace(key); k != "" {
		from = "key-" + k
	}
	return appThreadPrefix + slug + ":" + from + ":" + b.String(), nil
}

// appThreadRun is AppAgentRun continuing th: the agent run on the owner's
// account, its thread and memory the person's (ctx already carries whom it is
// for, appRunAs), anything that stops to ask refused.
func (T *OrchestrateApp) appThreadRun(ctx context.Context, owner, slug string, agent AgentRecord, th agenthost.AppThread, prompt string, returned *ToolSession) (AgentSyncResult, error) {
	sid, err := appThreadSessionID(slug, th.Key, th.Name)
	if err != nil {
		return AgentSyncResult{}, err
	}
	return T.RunAgentSyncContinuingRich(withMediaReturn(ctx, returned), AgentSyncRun{
		AgentOwner:   owner,
		RuntimeUser:  owner,
		AgentKey:     agent.ID,
		SubSessionID: sid,
		Message:      prompt,
		FreshSession: th.Fresh,
		Kind:         "app-thread",
		Title:        th.Name,
	})
}

// sweepIdleAppThreads removes the app threads in udb that have gone unused
// for appThreadIdle, and says how many.
func sweepIdleAppThreads(udb Database, now time.Time) int {
	if udb == nil {
		return 0
	}
	gone := 0
	for _, tbl := range udb.Tables() {
		agentID, ok := strings.CutPrefix(tbl, "orchestrate_sessions:")
		if !ok {
			continue
		}
		for _, k := range udb.Keys(tbl) {
			if !strings.HasPrefix(k, appThreadPrefix) {
				continue
			}
			s, ok := loadChatSession(udb, agentID, k)
			if !ok {
				continue
			}
			last := s.LastAt
			if last.IsZero() {
				last = s.Created
			}
			if now.Sub(last) > appThreadIdle {
				deleteChatSession(udb, agentID, k)
				gone++
			}
		}
	}
	return gone
}
