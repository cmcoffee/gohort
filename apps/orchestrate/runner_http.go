package orchestrate

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/costledger"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/outbound"
	"github.com/cmcoffee/gohort/core/textutil"
)

// handleSend drives one user turn against an agent:
//
//  1. Append the user message to the session.
//  2. Orchestrator round 1: thinking LLM with the plan_set tool.
//     Returns a list of step titles.
//  3. Emit a plan block + one activity row per step.
//  4. For each step: call the worker LLM, stream its output to the
//     activity pane, flip the step status to done.
//  5. Orchestrator synthesis round: thinking LLM composes a final
//     user-facing reply given the original question + all worker
//     outputs. Stream as chunk events into the conversation pane.
//  6. Save the session (messages + plan snapshot) and emit done.
//
// Plans auto-confirm — no operator pause between steps in Phase 1.
func (T *OrchestrateApp) handleSend(w http.ResponseWriter, r *http.Request, udb Database, user string, agent AgentRecord) {
	T.handleSendWithAppTools(w, r, udb, user, agent, nil)
}

// handleSendWithAppTools is handleSend plus extra host-app tools injected into
// the agent's catalog for this run (see chatTurn.appTools). The plain handleSend
// passes nil.
// handleSendWithAppTools is the publisher-free spelling, for the apps whose
// tools only return text.
func (T *OrchestrateApp) handleSendWithAppTools(w http.ResponseWriter, r *http.Request, udb Database, user string, agent AgentRecord, appTools []AgentToolDef) {
	T.handleSendWithAppToolsPublishing(w, r, udb, user, agent, appTools, nil)
}

// handleSendWithAppToolsPublishing additionally binds a host app's block
// publisher to this turn, so an app tool can put a card in the conversation.
// See app_block_publisher.go for why the binding happens here rather than at
// tool-build time.
//
// The turn's state is sendRun and each phase is a method on it; a phase that
// ends the turn early returns false, which is what its `return` meant when this
// was one function. The defers stay here, registered in the order they always
// were, since their comments depend on that order.
func (T *OrchestrateApp) handleSendWithAppToolsPublishing(w http.ResponseWriter, r *http.Request, udb Database, user string, agent AgentRecord, appTools []AgentToolDef, appBlockPub *AppBlockPublisher) {
	// Before anything else: a clock started after the first phase cannot
	// measure it, and the phases that turned out to be slow are near the front.
	prep := startPrepClock()
	sr := &sendRun{T: T, w: w, r: r, udb: udb, user: user, agent: agent, appTools: appTools, appBlockPub: appBlockPub, prep: prep}
	if !timedOK(prep, "read request", sr.readRequest) {
		return
	}
	if !timedOK(prep, "open session", sr.openSession) {
		return
	}

	// The user is actively in this session for the whole turn, so clear its
	// unread once the turn (and its final reply-save) is done. Registered
	// early so it runs LAST (LIFO), after every other save; reads the freshest
	// persisted LastAt. Background wakes use RunAgentSyncContinuing instead —
	// they never mark seen, which is what leaves a wake unread.
	defer func() { markSessionSeen(udb, agent.ID, sr.sess.ID) }()

	timedDo(prep, "attachments", sr.attachmentPreamble)
	timedDo(prep, "detach context", sr.detachContext)
	// Bill this turn to the agent when it is done. The request tracker is
	// this turn's own (a dispatched sub-agent shadows it with its own), so
	// what it holds at return is exactly what this agent spent (agent_spend.go).
	defer bankScopedSpend(sr.ctx, spendOwner(agent, user), agent)
	timedDo(prep, "start run", sr.startRun)
	defer func() {
		sr.cancel()
		inflightCancels.Delete(runSessKey(user, sr.sess.ID))
		inflightRedirects.Delete(runSessKey(user, sr.sess.ID))
		// Mark the run done. Complete is idempotent; the panic
		// recovery defer below runs FIRST (LIFO) and gets to upgrade
		// to Failed if a panic occurred, so the unconditional
		// Completed here is the "no panic happened" path.
		sr.run.Complete(RunStatusCompleted)
	}()

	// Always carry the run ID alongside session so the chat panel can
	// open /api/runs/<id>/stream after a reconnect. session event
	// keeps its prior shape for backward compat.
	sr.sse.Send(map[string]any{"kind": "session", "id": sr.sess.ID})
	sr.sse.Send(map[string]any{"kind": "run", "id": sr.run.ID})
	// Surface any panic in the turn pipeline through the SSE stream
	// AND the gohort log. The http server has its own panic recovery
	// that just tears down the connection; without this, a silent
	// panic in runPlan / runWorkerStep / synthesis looks like "no
	// reply" to the user and shows no clue in the log.
	//
	// Runs first in LIFO order so it gets to mark the run Failed
	// before the outer defer marks it Completed (Run.Complete is
	// idempotent — first call wins).
	defer func() {
		if rec := recover(); rec != nil {
			Log("[orchestrate /api/send] PANIC recovered: %v", rec)
			sr.sse.Send(map[string]any{"kind": "error", "text": fmt.Sprintf("server panic: %v", rec)})
			sr.run.Complete(RunStatusFailed)
		}
	}()

	timedDo(prep, "record message", sr.recordUserMessage)
	if T.LLM == nil {
		sr.sse.Send(map[string]any{"kind": "error", "text": "worker LLM not configured"})
		return
	}

	// Register the per-session interjection queue so /api/inject can
	// find one. Released at the end of the turn so a subsequent
	// inject hits "session not interjectable" rather than landing
	// notes nobody will drain.
	//
	// Before release, drain any notes still queued — they arrived
	// after the last in-turn drain point (during synthesis, during
	// the directReply path, etc.) and would otherwise be destroyed.
	// Drained notes are appended as user messages on the session so
	// they survive into the NEXT turn as part of normal history.
	// Defers run LIFO, so this fires before release.
	sr.queue = registerInjectionQueue(sr.sess.ID, user, agent.ID)
	defer releaseInjectionQueue(sr.sess.ID)
	defer sr.keepLeftoverNotes()

	timedDo(prep, "network", sr.connectNetwork)
	defer inflightConnectors.Delete(sr.sess.ID)
	timedDo(prep, "build turn", sr.buildTurn)

	if !sr.plan() || !sr.runSteps() || !sr.gapCheck() || !sr.synthesize() {
		return
	}
	sr.saveReply()
	sr.flagFalseClaims()

	sr.turn.retitleIfDue()
	sr.turn.noteSessionMarker()

	sr.sse.Send(map[string]any{"kind": "done"})
}

// sendRequest is the body a chat panel POSTs to send one turn.
type sendRequest struct {
	Message          string        `json:"message"`
	SessionID        string        `json:"session_id,omitempty"`
	History          []ChatMessage `json:"history,omitempty"`
	PrivateMode      bool          `json:"private_mode,omitempty"`
	InferredDisabled bool          `json:"inferred_disabled,omitempty"`
	// Incognito (clean-room session) — honored only on the FIRST turn, when
	// the session is created; afterwards the stored session flag governs.
	Incognito bool `json:"incognito,omitempty"`
	// AppContext scopes the session to what the hosting app is working on
	// (see ChatSession.AppContext). Apps set it server-side on the way past,
	// where the open document is already known, so no client has to carry it.
	AppContext string `json:"app_context,omitempty"`
	// Hidden marks the user message as already-shown-in-prior-bubble
	// (e.g. an ask_user card's submitted state). LLM still sees the
	// content in history; the chat panel just skips rendering a
	// duplicate user bubble.
	Hidden    bool     `json:"hidden,omitempty"`
	// FromNotes marks a send of notes the person wrote while the last
	// turn ran and the agent never read: the panel sends them on as the
	// next input when that turn ends. The end of that turn already saved
	// them to the conversation, so they are the input, not added again.
	FromNotes bool `json:"from_notes,omitempty"`
	Images    []string `json:"images,omitempty"` // base64-encoded image data from the chat panel's paperclip
	Documents []struct {
		Name     string `json:"name"`
		MimeType string `json:"mime_type"`
		Data     string `json:"data"` // base64
	} `json:"documents,omitempty"` // pdf / docx / text attachments — server extracts and prepends to Message
	// IntakeValues, when set, marks this submission as the agent's
	// intake form. Persisted on the user message so re-edit on
	// replayed sessions can rehydrate the form with original values.
	IntakeValues map[string]string `json:"intake_values,omitempty"`
	// AskState, when set, marks this message as the answer to the ask card
	// the conversation ended on: what was picked and typed there, in the
	// card's own shape. See ChatMessage.AskState.
	AskState json.RawMessage `json:"ask_state,omitempty"`
	// SpokenReply marks a send whose reply the page will read aloud (a
	// dictated message with read-aloud on): the turn is told to answer the
	// way it would speak. See spokenReplyNote.
	SpokenReply bool `json:"spoken_reply,omitempty"`
	// Dictated marks a message the page's mic wrote out from speech: the
	// turn is told a word in it may be misheard. See dictatedNote.
	Dictated bool `json:"dictated,omitempty"`
}

// Extract attached documents (PDFs, DOCX, text files). Hold them
// in extractedAttachments for now — the preamble build runs LATER,
// after the chat session is resolved, so we have a workspace dir
// available for spill-on-large.
//
// Why split phases: a 200-page PDF text-extracts to ~500KB–2MB of
// plain text. Prepending that whole thing to req.Message blows the
// model's context in one round, even before any tool calls. Large
// attachments instead spill to <workspace>/.attachments/<name>.txt
// and inject a stub preamble (filename + size + sample + path +
// directive to use workspace stat/head/grep/read_lines) so the LLM
// pulls only the slices it needs.
type extractedAttachment struct {
	name     string
	mime     string
	text     string
	failNote string // non-empty when decode / extraction failed
}

const minIngestChars = 200

type ingestPair struct{ name, text string }

// sendRun is one chat send, from the request body to the saved reply. Each
// field is a local of the handler it was cut from; the handler is now the
// order of the phases and the defers between them.
// attended says whether the request that started this turn came from the
// person the turn is for, signed in: it carries their own session cookie. A
// send gohort makes itself (an install's measured run) or one made with the
// deployment key carries none, and is not attended.
func (sr *sendRun) attended() bool {
	who := AuthCurrentUser(sr.r)
	return who != "" && strings.EqualFold(who, sr.user)
}

// adminProved says whether the request that started this turn proves an
// admin: the person's own signed-in send (attended), an admin, from an
// address on admin_allowed_ips, as the admin pages require.
func (sr *sendRun) adminProved() bool {
	return sr.attended() && UserIsAdmin(sr.user) && IsAdminAllowed(sr.r)
}

type sendRun struct {
	T                    *OrchestrateApp
	w                    http.ResponseWriter
	r                    *http.Request
	udb                  Database
	user                 string
	agent                AgentRecord
	appTools             []AgentToolDef
	appBlockPub          *AppBlockPublisher
	prep                 *prepClock
	req                  sendRequest
	extractedAttachments []extractedAttachment
	ingestQueue          []ingestPair
	sess                 ChatSession
	isNewSession         bool
	ctx                  context.Context
	cancel               context.CancelFunc
	softStop             context.CancelFunc // stops the turn between steps (redirectTurn)
	redirected           atomic.Bool        // the person sent something to do instead
	run                  *Run
	sse                  *sseWriter
	planMsgs             []ChatMessage
	queue                *injectionQueue
	privateMode          bool
	// Build ONE connector per turn and share it across ctx,
	// sess.Network, and the inflight registry. Sharing one
	// instance is what makes the mid-turn cutoff work: when the
	// privacy endpoint flips this connector via SetAllowed, every
	// in-flight tool re-checking Allowed() sees the new state.
	// Both network facts at once (withAgentNetwork): the connector above, and
	// the agent's own ceiling on what its WORKSPACE may dial, which is
	// independent of privacy mode and leaves the agent's network TOOLS alone.
	turnConnector *NetworkConnector
	// A PUBLISHED agent can be chatted by someone who is not its author. The
	// record, and the custom-tool pool its AllowedTools names, live in the
	// AUTHOR's store; sessions, memory and knowledge stay with whoever is
	// typing. Without this the agent ran against the visitor's store, found none
	// of its own tools, and said nothing about it. Unset on an ordinary turn,
	// where the two identities are the same and ownerView falls back.
	//
	// NOT for a SEED agent. A seed's Owner is the framework marker "system",
	// which is not an author and has no store of its own: redirecting to it
	// pointed every seed agent at an empty fleet. Builder is the agent that
	// suffers most and the one that can least afford it — it is the only agent
	// with authoring access, its entire job is reading and changing the user's
	// agents, and it was being handed a store containing none of them.
	// Observed as agents(action="list") returning [] in the same turn that
	// survey listed thirty-eight, every lookup failing, and Builder telling
	// the user their agent must have been deleted.
	ownerUDB      Database
	turn          *chatTurn
	steps         []PlanStep
	question      string
	directReply   string
	planErr       error
	syntheticPlan bool
	blockID       string
	reply         string
	replyLabel    string // set when the reply is a revision the lead's review asked for
	synthErr      error
	turnToolCalls []PersistedToolCall
}

func (sr *sendRun) readRequest() bool {
	if sr.r.Method != http.MethodPost {
		http.Error(sr.w, "method not allowed", http.StatusMethodNotAllowed)
		return false
	}

	if err := json.NewDecoder(sr.r.Body).Decode(&sr.req); err != nil {
		http.Error(sr.w, "bad request", http.StatusBadRequest)
		return false
	}
	if sr.req.Dictated {
		Debug("[send] %s: a dictated message, the turn is told it was transcribed", sr.user)
	}
	if len(sr.req.Documents) > 0 {
		for _, d := range sr.req.Documents {
			raw, err := base64.StdEncoding.DecodeString(d.Data)
			if err != nil {
				sr.extractedAttachments = append(sr.extractedAttachments, extractedAttachment{
					name:     d.Name,
					failNote: fmt.Sprintf("[attached %s, decode failed: %v]\n\n", d.Name, err),
				})
				continue
			}
			text, err := ExtractDocument(sr.r.Context(), DocumentAttachment{
				Name:     d.Name,
				MimeType: d.MimeType,
				Data:     raw,
			})
			if err != nil {
				sr.extractedAttachments = append(sr.extractedAttachments, extractedAttachment{
					name:     d.Name,
					failNote: fmt.Sprintf("[attached %s, extraction failed: %v]\n\n", d.Name, err),
				})
				continue
			}
			sr.extractedAttachments = append(sr.extractedAttachments, extractedAttachment{
				name: d.Name,
				mime: d.MimeType,
				text: text,
			})
			if sr.agent.IngestAttachments && len(strings.TrimSpace(text)) >= minIngestChars {
				sr.ingestQueue = append(sr.ingestQueue, ingestPair{name: d.Name, text: text})
			}
		}
		// Provisionally satisfy the "message or attachment required"
		// check below: a non-empty marker stands in for the eventual
		// preamble we'll write after the session exists. Replaced
		// verbatim with the real preamble after session create.
		if strings.TrimSpace(sr.req.Message) == "" {
			for _, a := range sr.extractedAttachments {
				if a.failNote != "" || strings.TrimSpace(a.text) != "" {
					sr.req.Message = "[attachments-being-processed]"
					break
				}
			}
		}
		// Background ingest — runs outside the reply path so the user
		// doesn't wait on embedding latency. Each attachment gets its
		// own chunk (filename as subject) under the agent's knowledge
		// store, topic="attachments". Later turns retrieve them via
		// knowledge_search like any other ingested content.
		if len(sr.ingestQueue) > 0 {
			go func(items []ingestPair, user, agentID string) {
				// Recover — this runs off the reply path, so a panic in
				// the embedding backend or vector-store write would
				// otherwise crash the whole server. Match the title
				// goroutine's guard above.
				defer func() {
					if r := recover(); r != nil {
						Log("[orchestrate.attachments] ingest panicked for agent=%s: %v", agentID, r)
					}
				}()
				for _, it := range items {
					ctx, cancel := context.WithTimeout(context.Background(), knowledgeIngestTimeout())
					ingestAgentKnowledge(ctx, sr.T.DB, user, agentID, "attachments", it.name, it.text)
					cancel()
					Log("[orchestrate.attachments] ingested %q (%d chars) into agent=%s knowledge[attachments]", it.name, len(it.text), agentID)
				}
			}(sr.ingestQueue, sr.user, sr.agent.ID)
		}
	}
	// Validate AFTER extraction so attachment-only sends (e.g. "here's
	// a resume, analyze it" with only a PDF and no typed text) are
	// accepted as long as SOMETHING came in. The message can be empty
	// only when at least one image is attached (vision tier picks it
	// up via Message.Images) — pure documents already wrote their
	// preamble into req.Message above, so an empty message past this
	// point means nothing was attached at all.
	if strings.TrimSpace(sr.req.Message) == "" && len(sr.req.Images) == 0 {
		http.Error(sr.w, "message or attachment required", http.StatusBadRequest)
		return false
	}
	// Attachment-only turns get a synthetic message so the LLM has
	// something to react to. For image-only turns the vision LLM
	// sees the images directly; we just need a non-empty content
	// field for the message-role/Content contract.
	if strings.TrimSpace(sr.req.Message) == "" {
		if len(sr.req.Images) > 0 {
			sr.req.Message = "[attached image: please analyze]"
		}
	}

	sr.w.Header().Set("Content-Type", "text/event-stream")
	sr.w.Header().Set("Cache-Control", "no-cache")
	sr.w.Header().Set("Connection", "keep-alive")
	sr.w.Header().Set("X-Accel-Buffering", "no")
	if _, ok := sr.w.(http.Flusher); !ok {
		http.Error(sr.w, "streaming not supported", http.StatusInternalServerError)
		return false
	}
	return true
}

func (sr *sendRun) openSession() bool {
	// Channel agents no longer force every send onto one thread — the client
	// sends the channel session id (cortexSessionID) when the Channel row is
	// open, and ordinary session ids otherwise. The channel thread is created
	// under its requested id on first turn just like any session.
	// Resolve session (create on first turn, otherwise load).
	sr.sess, _ = loadChatSession(sr.udb, sr.agent.ID, sr.req.SessionID)
	if sr.sess.Imported != nil {
		tmp := newSSEWriter(sr.w)
		tmp.Send(map[string]any{"kind": "error", "text": importedSessionRefusal})
		return false
	}
	if refusesWebWrite(sr.agent.ID, sr.req.SessionID, sr.sess) {
		tmp := newSSEWriter(sr.w)
		tmp.Send(map[string]any{"kind": "error", "text": cortexWriteRefusal})
		return false
	}
	if err := agentRunStopped(sr.agent); err != nil {
		tmp := newSSEWriter(sr.w)
		tmp.Send(map[string]any{"kind": "error", "text": err.Error()})
		return false
	}
	// A thread (threads.go) is the agent's own conversation with someone
	// else: written into from here, it would speak for them.
	if isThread(sr.req.SessionID) {
		tmp := newSSEWriter(sr.w)
		tmp.Send(map[string]any{"kind": "error", "text": threadWriteRefusal})
		return false
	}
	// A conversation belongs to what it started about (AppContext). A send
	// naming something else, from a page whose chat outlived a switch to
	// another document, starts a new conversation there: continued, this
	// one's history went with it, and "do what we discussed" landed on the
	// document now open. The page starts a new session itself on a switch;
	// this holds for a stale tab or any caller that does not.
	if sr.sess.ID != "" && sr.sess.AppContext != "" && sr.req.AppContext != "" && sr.sess.AppContext != sr.req.AppContext {
		Log("[orchestrate.session] session %s is about %q, the send is about %q: starting a new session there", sr.sess.ID, sr.sess.AppContext, sr.req.AppContext)
		sr.sess, sr.req.SessionID = ChatSession{}, ""
	}
	sr.isNewSession = sr.sess.ID == ""
	if sr.isNewSession {
		sr.sess = ChatSession{
			// Honor the requested id so a pinned session (the Operator's
			// "operator-thread") is actually CREATED under that id on its
			// first turn. Empty req.SessionID (a normal new chat) falls
			// through to saveChatSession minting a fresh UUID.
			ID:        sr.req.SessionID,
			AgentID:   sr.agent.ID,
			Title:     textutil.FirstMessageTitle(sr.req.Message, sessionTitleChars),
			AutoTitle: textutil.FirstMessageTitle(sr.req.Message, sessionTitleChars),
			Created:   time.Now(),
			Incognito: sr.req.Incognito, // clean-room session, set at creation
			// What this conversation is about, for an app that scopes its
			// sessions to a document.
			AppContext: sr.req.AppContext,
		}
		// A session handed to Builder opens with the brief; the triage staged
		// under that text makes it diagnose before it edits.
		if isBuilderAgent(sr.agent.ID) {
			sr.sess.Triage = claimBuilderTriage(sr.udb, sr.req.Message)
		}
		var err error
		sr.sess, err = saveChatSession(sr.udb, sr.sess)
		if err != nil {
			// Bare sseWriter for this one error; the run hasn't been
			// created yet so there's no buffer to tee into.
			tmp := newSSEWriter(sr.w)
			tmp.Send(map[string]any{"kind": "error", "text": "save session: " + err.Error()})
			return false
		}
	}

	// Back-fill the scope onto a session that has none — one that predates
	// AppContext, or was started somewhere that did not set it. Continuing a
	// conversation beside a document is a clear enough statement of what it is
	// about. Never OVERWRITES: a session belongs to where it started.
	if !sr.isNewSession && sr.sess.AppContext == "" && sr.req.AppContext != "" {
		sr.sess.AppContext = sr.req.AppContext
	}
	return true
}

func (sr *sendRun) attachmentPreamble() {
	// Build the attachment preamble now that the chat session (and a
	// resolvable workspace path) is available. Large extractions spill
	// to <workspace>/.attachments/<sanitized-name>.txt and inject a
	// stub; small ones inline as before via FormatAttachmentPreamble.
	//
	// Workspace dir: the agent's own folder, where the agent loop's later
	// ToolSession starts (turnWorkspace). A turn moves to a managed workspace
	// only by workspace(create/use) during the turn, after this. So a spilled
	// attachment is always readable via workspace(action="head"/"grep"/...) at
	// the path the stub prints. It went to the user root once, which every
	// agent could read; an upload is the conversation's, not every agent's.
	if len(sr.extractedAttachments) > 0 {
		attachSess := &ToolSession{
			Username:      sr.user,
			ChatSessionID: sr.sess.ID,
		}
		attachSess.WorkspaceDir = agentWorkspace(sr.udb, sr.user, sr.agent)
		var preamble strings.Builder
		for _, a := range sr.extractedAttachments {
			if a.failNote != "" {
				preamble.WriteString(a.failNote)
				continue
			}
			preamble.WriteString(buildAttachmentPreamble(attachSess, a.name, a.mime, a.text))
		}
		// Replace the provisional marker if it was used, else prepend.
		if sr.req.Message == "[attachments-being-processed]" {
			sr.req.Message = strings.TrimRight(preamble.String(), "\n")
		} else if preamble.Len() > 0 {
			sr.req.Message = preamble.String() + sr.req.Message
		}
	}
}

func (sr *sendRun) detachContext() {
	// Detach the agent loop's lifetime from the HTTP request. Earlier
	// the loop derived its ctx from r.Context(), so a client disconnect
	// (browser nav-away, network blip, desktop overlay opening) killed
	// every in-flight tool call mid-turn. Now ctx is rooted at
	// Background; cancellation is explicit — either /api/cancel from
	// the user, or the run-registry's auto-replace when a fresh turn
	// starts on the same session.
	//
	// The run tees every SSE frame into an in-memory buffer (see runs.go),
	// so a fresh /api/runs/<id>/stream subscriber after a reconnect
	// can replay the conversation from any sequence number.
	//
	// Detaching the LIFETIME must not detach the OWNERSHIP: the turn's
	// tokens are still this request's spend. Carry the request-scoped
	// usage tracker across (CarryRequestUsage) or the middleware's
	// end-of-request cost report sees a zero delta and prints nothing —
	// which is what silently took the per-turn "Worker/Lead tokens,
	// Searches, Est. cost" block out of the log in v0.6.159.
	sr.ctx, sr.cancel = context.WithCancel(CarryRequestUsage(context.Background(), sr.r.Context()))
	// Who pays: whoever the request was for (a key's owner, with the key),
	// else the person whose turn it is; by this agent.
	sr.ctx = costledger.WithSpender(sr.ctx, costledger.SpenderFrom(sr.r.Context()))
	sr.ctx = costledger.WithSpender(sr.ctx, costledger.Spender{Person: sr.user, Agent: sr.agent.ID})
	// So too what the app named as private to this work (WithPrivateTerms),
	// which every web search the turn makes is checked against.
	sr.ctx = outbound.CarryPrivateTerms(sr.ctx, sr.r.Context())
	// A person is waiting on this turn, so its calls, and every dispatch it
	// makes, go first on the model (core/run_lane.go).
	sr.ctx = WithRunLane(sr.ctx, LaneInteractive)
	// Last, so the soft stop ends the context the turn runs on while a tool
	// call it started runs on, out of its reach (redirectTurn).
	sr.ctx, sr.softStop = WithSoftStop(sr.ctx)
}

func (sr *sendRun) startRun() {
	sr.run = sr.T.runsRegistry().Create(sr.user, sr.agent.ID, sr.sess.ID, sr.cancel).
		Describe("chat", sr.agent.Name, truncateObs(sr.req.Message, 100))
		// Tag the ctx with this run's ID so any sub-agent dispatched during the turn
	// records it as parent — the chain the live surface renders as a tree. This
	// ctx flows into turn.ctx below, which the dispatch tools inherit.
	sr.ctx = withRun(sr.ctx, sr.run)
	sr.sse = newTeeSSEWriter(sr.w, sr.run)

	// SSE response headers — handleSend streams frames inline off this response.
	// text/event-stream + X-Accel-Buffering:no so neither a reverse proxy nor the
	// browser holds frames back (matches handleRunsStream, which set these; this
	// handler historically relied on content sniffing + flush alone). Set before
	// the first frame is written.
	sr.w.Header().Set("Content-Type", "text/event-stream")
	sr.w.Header().Set("Cache-Control", "no-cache")
	sr.w.Header().Set("X-Accel-Buffering", "no")

	// Disconnect watchdog: when the original request's context fires
	// (client navigated away, network blip, the desktop app quit),
	// drop the live HTTP-response writer from sse. The loop runs to
	// completion thanks to the detached ctx above; this prevents
	// sse.Send from wedging the entire turn on a write to a dead
	// TCP connection (the symptom: the loop hangs after a tool exit
	// because the post-tool activity-event Send blocks holding the
	// sseWriter mutex). Run-buffer subscribers (a fresh
	// /api/runs/<id>/stream after the client reconnects) keep
	// receiving events fine.
	go func() {
		<-sr.r.Context().Done()
		sr.sse.detachLive()
	}()

	// inflightCancels stays populated for /api/cancel backward compat
	// (the cancel endpoint key is sessionID, same shape as before).
	inflightCancels.Store(runSessKey(sr.user, sr.sess.ID), sr.cancel)
	inflightRedirects.Store(runSessKey(sr.user, sr.sess.ID), &turnRedirect{soft: sr.softStop, hard: sr.cancel, asked: &sr.redirected})
}

// fresh reports whether this message is sent Fresh: the composer's switch
// as the page sent it, or as it is saved for this agent (a page that has not
// loaded it yet, a client that does not send it), and always in an
// incognito session.
func (sr *sendRun) fresh() bool {
	return sr.req.InferredDisabled || sr.sess.Incognito || AuthGetInferredDisabledForAgent(AuthDB(), sr.user, sr.agent.ID)
}

func (sr *sendRun) recordUserMessage() {
	// Append the user message to the persisted thread now; failures
	// downstream still leave the user's input visible on reload.
	// Notes the last turn left unread: wait for that turn to save them, and
	// when they are what the conversation ends on, they are this turn's input.
	notesAreInput := false
	if sr.req.FromNotes {
		sr.sess = sr.T.awaitLeftoverNotes(sr.udb, sr.agent.ID, sr.sess)
		notesAreInput = trailingNotesMatch(sr.sess.Messages, sr.req.Message)
		if !notesAreInput {
			sr.req.Hidden = true // their bubbles are already on screen
		}
	}
	userMsg := ChatMessage{Role: "user", Content: sr.req.Message, Created: time.Now(), Hidden: sr.req.Hidden, Fresh: sr.fresh()}
	if len(sr.req.IntakeValues) > 0 {
		userMsg.IntakeValues = sr.req.IntakeValues
		// Which fields arrived, and the kind: never the person's answers.
		keys := make([]string, 0, len(sr.req.IntakeValues))
		for k := range sr.req.IntakeValues {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		Log("[orchestrate] intake on session %s: fields %v, kind %q", sr.sess.ID, keys, sr.req.IntakeValues["kind"])
	}
	userMsg.AskState = askStateOf(sr.req.AskState)
	if !notesAreInput {
		sr.sess.Messages = append(sr.sess.Messages, userMsg)
		if saved, err := saveChatSession(sr.udb, sr.sess); err == nil {
			sr.sess = saved
		}
	}
	// Ongoing-conversation compaction (channel home thread only): the RUN sees a
	// bounded view — a running summary + the ContextDepth tail — and STORAGE is
	// likewise bounded to the summary + a generous tail (trimStoredHistory), with
	// folded-out spans archived to the recall index rather than kept inline, so
	// this long-lived thread doesn't grow without limit. Folds aging turns into
	// the summary and evicts durable facts into memory. Gated to the channel
	// thread so a channel agent's ordinary ad-hoc sessions stay verbatim (they're
	// disposable; only the persistent home thread needs the running summary).
	//
	// CRITICAL: the bounded view is RUN-ONLY — it feeds runPlan below and
	// nothing else. It must NOT be written back to sess.Messages: the
	// CompactState.SummarizedThrough cursor indexes the FULL history, so
	// re-feeding an already-shortened list overshoots the cursor, clamps the
	// tail to empty, and silently drops the user's just-typed message from
	// BOTH the LLM payload and (via the end-of-turn save) storage — the model
	// then answers from the stale summary alone. Keep sess.Messages full; the
	// dispatch path (agent_dispatch.go) already uses this run-only pattern.
	sr.planMsgs = sr.sess.Messages
	// Bound any PERSISTENT thread — the Cortex home thread AND every channel
	// room. Both are keyed "channel:<id>" and both accumulate turn after turn
	// with no fresh-session reset, so both grow until they blow the context
	// window (observed: a channel room reached 299k tokens against a 262k
	// window, force-compact couldn't recover, and the turn died at round 0).
	// The gate used to require agent.Cortex, so a channel agent with the Cortex
	// FEATURE off ran this whole path unbounded — and context_depth read as
	// "default (12)" while never taking effect, because the code that applies
	// that default is exactly what the gate skipped. A normal chat session is
	// safe unbounded: it gets a fresh id per conversation and is short-lived.
	//
	// ALSO bound an ordinary session that has outgrown the assumption above.
	// "A normal chat session is short-lived" is a habit, not an invariant:
	// nothing makes anyone start a new one, and a dashboard thread somebody
	// keeps using for weeks grows without limit while this gate excludes it
	// from the only thing that would stop it. Observed live at ~1.4M tokens of
	// conversation against a 262k window, failing every turn and unrecoverable
	// downstream — the loop's own salvage can fold history, but a thread that
	// arrives that large has already cost the turn. Small sessions still skip
	// this entirely and stay verbatim, which is what the gate was protecting.
	window := sr.T.threadWindow(sr.agent)
	if strings.HasPrefix(sr.sess.ID, "channel:") || historyOutgrewItsSession(sr.sess.Messages, window) {
		sr.planMsgs = sr.T.compactOperatorHistory(sr.udb, sr.user, sr.agent, sr.sess.ID, sr.sess.Messages)
		// Bound STORAGE too (not just the run-view): drop leading messages already
		// folded into the summary AND archived to the recall index, keeping the
		// summary + a generous verbatim tail. Caps the per-turn (and 3s cortex-poll)
		// load of this long-lived thread instead of growing it forever; older
		// content stays recoverable via recall_history. Cursor stays consistent.
		sr.sess.Messages = sr.T.trimStoredHistory(sr.udb, sr.agent, sr.sess.ID, sr.sess.Messages)
	} else if sr.pickedUpCold(window) {
		// A conversation picked up after its prompt cache has gone would be
		// paid for whole on the first round: this turn runs on the folded
		// view (the cold budget's tail and a summary of the rest), as a
		// persistent thread's would. Storage is left as it is: this is a
		// conversation the person reads, and a warm turn after this one
		// reads it all again.
		sr.planMsgs = sr.T.compactOperatorHistory(sr.udb, sr.user, sr.agent, sr.sess.ID, sr.sess.Messages)
	}
	sr.planMsgs = withHostTurnContext(sr.planMsgs, agenthost.TurnContext(sr.r.Context()))
}

// pickedUpCold reports whether this conversation comes back after its cached
// prompt has gone, with more history than the cold budget (coldPastItsBudget).
// A turn its person sent from their browser is a person's turn, whose
// conversation the Auto prompt cache keeps an hour, not five minutes.
func (sr *sendRun) pickedUpCold(window int) bool {
	return coldPastItsBudget(sr.sess.Messages, window, time.Now(), sr.attended())
}

// withHostTurnContext is msgs with the host app's turn context
// (agenthost.WithTurnContext) added to the newest user message. A copy: the
// stored conversation shares msgs' array and never carries it.
func withHostTurnContext(msgs []ChatMessage, text string) []ChatMessage {
	if text == "" {
		return msgs
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			out := append([]ChatMessage(nil), msgs...)
			out[i].Content = strings.TrimRight(out[i].Content, "\n") + "\n\n" + text
			return out
		}
	}
	return msgs
}

func (sr *sendRun) keepLeftoverNotes() {
	if sr.queue == nil {
		return
	}
	leftover := sr.queue.Drain()
	// A background result no round read is delivered the way one that
	// arrives between turns is: a turn of its own, its note kept hidden.
	// Saved as a plain message it read as something the person wrote, and
	// nothing acted on it until they spoke again.
	var mine []injectionNote
	for _, n := range leftover {
		if !n.Framework {
			mine = append(mine, n)
			continue
		}
		note := wakeNote{prompt: n.Text, history: n.Kept()}
		origin := taskOrigin{SessionID: sr.sess.ID, User: sr.user, AgentID: sr.agent.ID}
		go func() {
			// After this turn's queue is released, or the wake would only
			// land in it again (and that release would remove the queue
			// the wake turn registers under the same session).
			deadline := time.Now().Add(leftoverNotesWait)
			for lookupInjectionQueue(origin.SessionID) != nil && time.Now().Before(deadline) {
				time.Sleep(50 * time.Millisecond)
			}
			if err := sr.T.startWakeTurn(origin, note); err != nil {
				Warn("[orchestrate.inject] could not deliver a background result left unread in session %s: %v", origin.SessionID, err)
			}
		}()
	}
	leftover = mine
	if len(leftover) == 0 {
		return
	}
	udb := UserDB(sr.T.DB, sr.user)
	if udb == nil {
		return
	}
	// Reload session so we don't clobber any other writes that
	// landed during the turn (the turn struct's snapshot may be
	// stale by this defer's firing time).
	latest, ok := loadChatSession(udb, sr.agent.ID, sr.sess.ID)
	if !ok {
		return
	}
	now := time.Now()
	for _, n := range leftover {
		latest.Messages = append(latest.Messages, ChatMessage{
			Role: "user", Content: n.Text, Created: now,
		})
	}
	_, _ = saveChatSession(udb, latest)
	Log("[orchestrate.inject] preserved %d leftover note(s) into session %s for next turn", len(leftover), sr.sess.ID)
}

func (sr *sendRun) connectNetwork() {
	// ForcePrivate on the agent record locks Private mode ON
	// regardless of what the user toggled. Composes with the
	// per-turn user toggle via OR — either source can force the
	// network connector to refuse.
	// And the person's saved Private for this agent, so a message sent before
	// the page loaded it, or by a client that does not send it, is Private too.
	sr.privateMode = sr.req.PrivateMode || agentForcesPrivate(sr.agent) || AuthGetPrivateModeForAgent(AuthDB(), sr.user, sr.agent.ID)
	sr.ctx, sr.turnConnector = withAgentNetwork(sr.ctx, sr.user, sr.agent, sr.privateMode)
	inflightConnectors.Store(sr.sess.ID, sr.turnConnector)
}

func (sr *sendRun) buildTurn() {
	// Also lock ForcePrivate agents so the privacy endpoint can't
	// flip them OFF — the agent-level lock is the source of truth.
	if agentForcesPrivate(sr.agent) {
		// no-op marker; SetAllowed(true) from the endpoint will be
		// reverted by the next Allowed() check if we add an
		// auto-revert guard. Simpler for now: trust the endpoint
		// to refuse turning private OFF when ForcePrivate is set
		// (endpoint reads the agent record).
		_ = sr.agent.ForcePrivate
	}

	// Label every LLM call this turn makes, so the prefix watch can tell
	// consecutive calls of ONE turn apart from two turns that happen to
	// overlap, and its agent, so a new conversation is compared with the
	// agent's last one. See core/prompt_prefix_watch.go.
	sr.ctx = WithPromptTurn(sr.ctx, "agent="+sr.agent.ID, "agent="+sr.agent.ID+" session="+sr.sess.ID)
	// This conversation is where a dispatched sub-agent's breadcrumbs are
	// mirrored (session_diag.go, diagParentKey): the trail a person can open.
	sr.ctx = withDiagParent(sr.ctx, sr.agent.ID, sr.sess.ID)
	// ...and this is the pane those breadcrumbs are ALSO told to, live. A
	// dispatched sub-turn builds its own chatTurn with no sse; the stamp is
	// how a guard that stopped it reaches the conversation being watched.
	sr.ctx = withDiagNotices(sr.ctx, sr.sse)

	ownerUser := ""
	if sr.agent.Owner != "" && sr.agent.Owner != sr.user && sr.agent.Owner != seedOwner {
		ownerUser, sr.ownerUDB = sr.agent.Owner, UserDB(sr.T.DB, sr.agent.Owner)
	}
	// A Fresh turn's sub-agents run Fresh (freshFor).
	fresh := sr.fresh()
	sr.ctx = withFresh(sr.ctx, fresh)
	sr.turn = &chatTurn{
		app:         sr.T,
		attended:    sr.attended(),
		adminProved: sr.adminProved(),
		prep:        sr.prep,
		ctx:         sr.ctx,
		sse:         sr.sse,
		udb:         sr.udb,
		user:        sr.user,
		agent:       sr.agent,
		ownerUser:   ownerUser,
		ownerDB:     sr.ownerUDB,
		queue:       sr.queue,
		session:     &sr.sess,
		privateMode: sr.privateMode,
		network:     sr.turnConnector,
		// Incognito (clean-room) sessions also suppress the inferred memory layer
		// (write side) — nothing accumulates back, matching "no baggage out".
		inferredDisabled: fresh,
		spokenReply:      sr.req.SpokenReply,
		dictated:         sr.req.Dictated,
		userImages:       decodeUserImages(sr.req.Images),
		// from_client_* tools are exposed only when the request came from the
		// gohort-desktop viewer (its proxy stamps the bridge key) — never a
		// remote browser/phone on the same account.
		fromDesktopClient: sr.user != "" && DesktopClientUser(sr.r) == sr.user,
		chatPageSend:      true,
		// Flag the turn as having fresh external content if the user
		// attached any document. The consolidation loop-break gate
		// reads this to decide whether to ingest the synthesis.
		userDocsThisTurn: len(sr.req.Documents) > 0,
		deliveredSkills:  map[string]bool{},
		appTools:         sr.appTools,
		recordKind:       recordLightFrom(sr.r.Context()),
	}
	// Bound before anything can run, so a card emitted by the very first
	// tool call still has somewhere to go.
	bindPublisher(sr.appBlockPub, sr.turn)
	for _, d := range sr.req.Documents {
		if n := strings.TrimSpace(d.Name); n != "" {
			sr.turn.docNames = append(sr.turn.docNames, n)
		}
	}
	// (Skills are per-turn now: turn.skillsActive starts empty and is
	// populated only by activate_skill calls THIS turn. Nothing is
	// rehydrated from the session — activation is not sticky across turns.)
	// Reset the session's "awaiting user confirm" flag — the two-turn
	// gate that read this is removed. Kept here to clear stale state
	// from older sessions that may have set it; if THIS turn ends with
	// ask_user again the dispatch path re-sets it as needed.
	sr.sess.AwaitingUserConfirm = false
	// Lift the authoring-in-progress slot from its side-table onto the
	// in-memory ChatSession so chatTurn-bound tool handlers (notably
	// create_pipeline_tool) can read it without their own DB lookup.
	// Side-table because the global create_agent handler can write
	// without knowing the per-agent session-storage shape.
	if a := loadAuthoringInProgress(sr.udb, sr.sess.ID); a != "" {
		sr.sess.AuthoringAgentID = a
	}
}

// A cancelled turn keeps what it did. A cancel reaches here as no error
// and no content, so it went on to a stand-in "Respond directly" step
// whose loop saw the cancel and returned, saving nothing: eleven rounds
// and ten tool calls, tool edits among them, vanished, and the next turn
// could neither see nor explain work it had done.
func (sr *sendRun) cancelled() {
	persistIncompleteTurnTrace(&sr.sess, sr.udb, sr.turn, sr.stopReason())
	sr.sse.Send(map[string]any{"kind": "error", "text": "cancelled"})
}

// stopReason is why a stopped turn stopped, as its saved record says: the
// person redirected it (redirectTurn), or it was cancelled. The next turn
// reads it, and it is what keeps that turn from taking up the old plan again.
func (sr *sendRun) stopReason() string {
	if sr.redirected.Load() {
		return "you sent something to do instead"
	}
	return "it was cancelled"
}

func (sr *sendRun) plan() bool {
	// Note: orchestrate does NOT auto-promote follow-ups into a prior
	// sub-agent. Dispatch (agents(run)) is synchronous and one-shot —
	// its reply is a tool result the orchestrator synthesizes from.
	// Continued conversation with a sub-agent happens the normal way:
	// the user keeps chatting (unlimited turns, full session history)
	// and the LLM re-calls agents(run) when it wants to delegate again
	// — which re-threads the same sub-session by its deterministic ID.
	// Auto-promotion was removed: it routed worker-mode dispatches as
	// conversational replies (producing empty bubbles) and was
	// redundant with just chatting. Injection/promotion remain a
	// phantom concern, where async dispatch makes them meaningful.

	// (Per-turn topic auto-classifier removed. The LLM picks the
	// topic slug when it calls memory_save / memory_search via the
	// topic= arg — the system prompt's "Known topics" block shows
	// existing slugs to nudge reuse. Without the classifier, this
	// turn starts unscoped; tools fall back to generalTopic when
	// the LLM doesn't pass one.)

	// --- Orchestrator round 1: respond directly, plan, or ask ---
	sr.turn.emitStatus("Thinking...")
	sr.steps, sr.question, sr.directReply, sr.planErr = sr.turn.runPlan(sr.planMsgs)
	if sr.planErr != nil {
		persistIncompleteTurnTrace(&sr.sess, sr.udb, sr.turn, sr.planErr.Error())
		sr.sse.Send(map[string]any{"kind": "error", "text": "plan: " + sr.planErr.Error()})
		return false
	}
	if sr.ctx.Err() != nil && sr.directReply == "" && sr.question == "" {
		sr.cancelled()
		return false
	}
	// The model chose to say nothing (stay_silent). The turn ended as it asked,
	// so it is saved as a turn that stayed quiet, with why, rather than going
	// on to a stand-in step or reading as one that failed.
	if sr.turn.turnClosed && sr.directReply == "" && sr.question == "" {
		persistQuietTurn(&sr.sess, sr.udb, sr.turn)
		sr.turn.noteSessionMarker()
		sr.sse.Send(map[string]any{"kind": "done"})
		return false
	}
	if sr.directReply != "" {
		// runPlan already emitted the bubble live — either streamed inline during
		// the agent loop, or promoted post-loop via emitCapturedAsBubble (which
		// suppresses only a true near-duplicate of the last streamed bubble). Just
		// persist + run background consolidation + title generation.
		sr.turn.emitStatus("Direct response.")
		orphanCalls := appendMidTurnBubbles(&sr.sess, sr.turn.drainMidTurnBubbles(), sr.directReply)
		finalCalls := sr.turn.withMachineTrace(append(orphanCalls, sr.turn.persistedToolCalls()...))
		sr.sess.Messages = append(sr.sess.Messages, sr.turn.withDelivered(ChatMessage{
			Role: "assistant", Content: sr.directReply,
			Created: time.Now(), Usage: sr.turn.drainLastUsage(),
			// A labelled reply ("Correction") keeps its label when its
			// captured bubble was folded into this final message.
			Label: sr.turn.finalReplyLabel(sr.directReply),
			// ToolCalls: the orchestrator's tool log this turn — same
			// data the plan_set path persists at the bottom of this
			// function. orphanCalls picks up any tool records from
			// mid-turn bubbles that got dedup'd as near-duplicates of
			// directReply — without that merge, short turns lose the
			// only carrier of their tool record.
			ToolCalls: finalCalls,
		}))
		// A stopped turn leaves by HERE, not by the planned path below: the
		// rejection writer produces one sentence and no plan.
		sr.turn.markBlockedReply(&sr.sess)
		_, _ = saveChatSession(sr.udb, sr.sess)
		sr.turn.retitleIfDue()
		sr.turn.noteSessionMarker()
		sr.sse.Send(map[string]any{"kind": "done"})
		return false
	}
	if sr.question != "" {
		// runPlan already emitted the question bubble. Just persist
		// + end the turn — the user's next message will re-enter the
		// plan round with the answer in context.
		sr.turn.emitStatus("Orchestrator asked for clarification.")
		orphanCalls := appendMidTurnBubbles(&sr.sess, sr.turn.drainMidTurnBubbles(), sr.question)
		finalCalls := sr.turn.withMachineTrace(append(orphanCalls, sr.turn.persistedToolCalls()...))
		sr.sess.Messages = append(sr.sess.Messages, sr.turn.withDelivered(ChatMessage{
			Role: "assistant", Content: sr.question,
			Created: time.Now(), Usage: sr.turn.drainLastUsage(),
			Label: sr.turn.finalReplyLabel(sr.question),
			// The card it was asked as, so a reload draws the form or the
			// choices again rather than the placeholder text.
			Block: sr.turn.askBlock,
			// ToolCalls: ask_user / ask_user_form are themselves tool
			// calls; record everything that fired this turn (including
			// the ask itself) so the export shows what led to the
			// question. orphanCalls preserves tool records from
			// dedup'd mid-turn bubbles — symmetric with directReply.
			ToolCalls: finalCalls,
		}))
		sr.turn.markBlockedReply(&sr.sess)
		_, _ = saveChatSession(sr.udb, sr.sess)
		sr.turn.retitleIfDue()
		sr.turn.noteSessionMarker()
		sr.sse.Send(map[string]any{"kind": "done"})
		return false
	}
	// syntheticPlan marks the degenerate case: there IS no plan, and the step
	// below exists only so the pipeline still produces a worker output. It must
	// not RENDER as a plan — a turn that decided "no plan needed" and then
	// displays "Plan: 1. Respond directly" is pure ceremony, and it is the
	// first thing a user sees on a turn that was meant to be a direct answer.
	sr.syntheticPlan = false
	if len(sr.steps) == 0 {
		// Degenerate: orchestrator chose neither to plan nor to ask.
		// Run a single pseudo-step "Respond" so the flow still
		// produces a worker output and a synthesis reply.
		sr.syntheticPlan = true
		sr.turn.emitStatus("No plan needed: direct response.")
		sr.steps = []PlanStep{{ID: 1, Title: "Respond directly", Status: StepPending}}
	} else {
		sr.turn.emitStatus(fmt.Sprintf("Plan committed: %d step%s.", len(sr.steps), plural(len(sr.steps))))
	}

	// Plan and per-step status all render as a single in-chat block;
	// the runner re-emits the same block id on each transition and the
	// dispatcher routes the repeat into the renderer's onUpdate.
	roundIdx := len(sr.sess.Plans)
	sr.blockID = planBlockID(sr.sess.ID, roundIdx)
	if sr.syntheticPlan {
		// Empty id = every emitPlanBlock call this round is a no-op, including
		// the per-step transition re-emits further down.
		sr.blockID = ""
	}
	emitPlanBlock(sr.sse, sr.blockID, sr.steps)
	return true
}

func (sr *sendRun) runSteps() bool {
	// --- Per-step worker execution ---
	for i := range sr.steps {
		select {
		case <-sr.ctx.Done():
			sr.cancelled()
			return false
		default:
		}
		// A control tool closed the turn. Steps are driven HERE, outside the
		// orchestrator's RunAgentLoop, so a tool that ends that loop never
		// reached this queue: the model called stay_silent, read "this turn is
		// now closed", and then watched the plan keep executing with no way to
		// intervene. Closing a turn abandons the pending plan — which is what
		// the tool already tells the model it does.
		if sr.turn.turnClosed {
			Log("[orchestrate.orch] turn closed by a control tool: abandoning %d remaining step(s)", len(sr.steps)-i)
			sr.turn.emitStatus(fmt.Sprintf("Turn closed: %d remaining step%s skipped.", len(sr.steps)-i, plural(len(sr.steps)-i)))
			for j := i; j < len(sr.steps); j++ {
				sr.steps[j].Status = StepBlocked
				sr.steps[j].BlockedReason = "turn closed before this step ran"
			}
			emitPlanBlock(sr.sse, sr.blockID, sr.steps)
			break
		}
		sr.steps[i].Status = StepInProgress
		emitPlanBlock(sr.sse, sr.blockID, sr.steps)
		// Servitor-style intent narration block lands in the
		// conversation pane before the worker fires so the user
		// sees "▸ Investigating: Step N: <title> — <intent>"
		// inline. Activity-pane status row stays too for the
		// right-pane audit trail.
		emitIntentBlock(sr.sse, fmt.Sprintf("%s-intent-%d", sr.blockID, sr.steps[i].ID), sr.steps[i])
		sr.turn.emitStatus(fmt.Sprintf("▸ Step %d/%d: %s", sr.steps[i].ID, len(sr.steps), sr.steps[i].Title))

		// Pull anything the user has queued since the prior step (or
		// since the plan was set). drainNotes persists them as user
		// ChatMessages and emits notes_consumed so client bubbles
		// re-style as "agent saw your note".
		stepNotes := sr.turn.drainNotes()
		if n := len(stepNotes); n > 0 {
			sr.turn.emitStatus(fmt.Sprintf("Picked up %d user note%s mid-flight.", n, plural(n)))
		}
		out, err := sr.turn.runWorkerStep(sr.steps[:i], sr.steps[i], sr.req.Message, stepNotes)
		if err != nil {
			sr.steps[i].Status = StepBlocked
			sr.steps[i].BlockedReason = err.Error()
			sr.steps[i].Output = "error: " + err.Error()
			emitPlanBlock(sr.sse, sr.blockID, sr.steps)
			sr.turn.emitStatus(fmt.Sprintf("✗ Step %d/%d failed: %s", sr.steps[i].ID, len(sr.steps), truncate(err.Error(), 120)))
			continue
		}
		sr.steps[i].Status = StepDone
		sr.steps[i].Output = out
		sr.steps[i].Findings = deriveFindings(out)
		emitPlanBlock(sr.sse, sr.blockID, sr.steps)
		// Completion status — show what was actually accomplished
		// instead of leaving the user with the pre-step "▸ Step N:
		// <title>" line. Uses the same derived findings the plan
		// card shows; if findings are empty (worker returned
		// nothing meaningful), fall back to the title.
		summary := sr.steps[i].Findings
		if summary == "" {
			summary = sr.steps[i].Title
		}
		sr.turn.emitStatus(fmt.Sprintf("✓ Step %d/%d: %s", sr.steps[i].ID, len(sr.steps), truncate(summary, 160)))
	}
	return true
}

func (sr *sendRun) gapCheck() bool {
	// --- Post-plan gap detection (opt-in) ---
	// Research-flavored agents set GapCheck=true so the runner scans
	// the worker outputs for structural failure modes (abstract
	// claims, evidence asymmetry, mechanism gaps) and runs targeted
	// fills before synthesis. Chat-flavored agents leave it off —
	// gap detection is a cost the conversational surface doesn't
	// need to pay every turn.
	if sr.agent.GapCheck && len(sr.steps) > 0 {
		sr.turn.emitStatus("Checking for gaps...")
		gaps := sr.turn.runGapCheck(sr.req.Message, sr.steps, len(sr.steps)+1)
		if len(gaps) > 0 {
			sr.turn.emitStatus(fmt.Sprintf("Found %d gap%s: filling...", len(gaps), plural(len(gaps))))
			// Append the new steps onto the plan and re-emit the
			// block so the user sees them join the existing card.
			sr.steps = append(sr.steps, gaps...)
			emitPlanBlock(sr.sse, sr.blockID, sr.steps)
			for i := len(sr.steps) - len(gaps); i < len(sr.steps); i++ {
				select {
				case <-sr.ctx.Done():
					sr.cancelled()
					return false
				default:
				}
				sr.steps[i].Status = StepInProgress
				emitPlanBlock(sr.sse, sr.blockID, sr.steps)
				emitIntentBlock(sr.sse, fmt.Sprintf("%s-intent-%d", sr.blockID, sr.steps[i].ID), sr.steps[i])
				sr.turn.emitStatus(fmt.Sprintf("▸ Gap %d/%d: %s", i-(len(sr.steps)-len(gaps))+1, len(gaps), sr.steps[i].Title))
				stepNotes := sr.turn.drainNotes()
				out, err := sr.turn.runWorkerStep(sr.steps[:i], sr.steps[i], sr.req.Message, stepNotes)
				gapPos := i - (len(sr.steps) - len(gaps)) + 1
				if err != nil {
					sr.steps[i].Status = StepBlocked
					sr.steps[i].BlockedReason = err.Error()
					sr.steps[i].Output = "error: " + err.Error()
					emitPlanBlock(sr.sse, sr.blockID, sr.steps)
					sr.turn.emitStatus(fmt.Sprintf("✗ Gap %d/%d failed: %s", gapPos, len(gaps), truncate(err.Error(), 120)))
					continue
				}
				sr.steps[i].Status = StepDone
				sr.steps[i].Output = out
				sr.steps[i].Findings = deriveFindings(out)
				emitPlanBlock(sr.sse, sr.blockID, sr.steps)
				summary := sr.steps[i].Findings
				if summary == "" {
					summary = sr.steps[i].Title
				}
				sr.turn.emitStatus(fmt.Sprintf("✓ Gap %d/%d: %s", gapPos, len(gaps), truncate(summary, 160)))
			}
		} else {
			sr.turn.emitStatus("No gaps detected.")
		}
	}
	return true
}

func (sr *sendRun) synthesize() bool {
	// --- Orchestrator synthesis round ---
	synthNotes := sr.turn.drainNotes()
	if n := len(synthNotes); n > 0 {
		sr.turn.emitStatus(fmt.Sprintf("Picked up %d user note%s before synthesis.", n, plural(n)))
	}
	sr.turn.emitStatus("Composing reply...")
	// Hybrid: the write-up is held unseen until the lead has read it
	// (reviewPlannedReply shows it, or the revision it asked for).
	sr.turn.holdSynth = sr.turn.reviewsReplies()
	sr.reply, sr.synthErr = sr.turn.runSynthesis(sr.req.Message, sr.steps, synthNotes, nil)
	sr.turn.holdSynth = false
	if sr.synthErr != nil {
		persistIncompleteTurnTrace(&sr.sess, sr.udb, sr.turn, sr.synthErr.Error())
		sr.sse.Send(map[string]any{"kind": "error", "text": "synthesis: " + sr.synthErr.Error()})
		return false
	}
	sr.reviewPlannedReply()
	return true
}

// reviewPlannedReply is the lead's review of a planned turn's reply, on
// Hybrid. The direct path's review sits in the agent loop, which a planned
// turn leaves at plan_set, so the reply of every planned turn (the bigger
// ones) went out unread. Sent back, the reply is written once more with the
// changes; the first version stays in the conversation, as on the direct
// path, and the revision is shown as one. Once: the write-up has no tools,
// so a second send-back would get the same findings again.
func (sr *sendRun) reviewPlannedReply() {
	// A write-up held for the review is shown however the review goes,
	// except when the lead sends it back and the revision takes its place.
	defer sr.turn.releaseHeldSynth()
	review := sr.turn.leadReviewer(sr.ctx)
	if review == nil || strings.TrimSpace(sr.reply) == "" {
		return
	}
	ev := sr.turn.plannedTurnEvidence(sr.req.Message, sr.reply, sr.steps)
	if !ev.TurnDidWork() {
		return
	}
	sendBack, changes, ok := review(ev)
	if !ok || !sendBack || strings.TrimSpace(changes) == "" {
		return
	}
	held := sr.turn.heldSynth
	if held != nil {
		// Never shown: dropped, and the revision is the reply.
		sr.turn.heldSynth = nil
	} else {
		sr.turn.emitStatus("The lead sent the reply back; revising it.")
		// The first reply is folded behind a line rather than left open: the
		// revision says much the same, and the two read as one answer twice.
		// runSynthesis made its bubble the turn's current one.
		fold := MessageFold{Line: reviewedDraftLine, Detail: strings.TrimSpace(changes)}
		if id := sr.turn.getCurrentMsgID(); id != "" {
			sr.turn.foldBubble(id, sr.reply, fold)
		} else {
			sr.turn.captureFoldedBubble(sr.reply, fold)
		}
	}
	revised, err := sr.turn.runSynthesis(sr.req.Message, sr.steps, nil, &synthRevision{previous: sr.reply, changes: changes, unseen: held != nil})
	if err != nil || strings.TrimSpace(revised) == "" {
		Log("[lead-review] agent=%s: the revision could not be written (%v); the first reply stands", sr.turn.agent.ID, err)
		// The held first reply is what there is: shown (by the deferred
		// release).
		sr.turn.heldSynth = held
		return
	}
	sr.reply = revised
	if held == nil {
		sr.replyLabel = reviewedReplyLabel
	}
}

func (sr *sendRun) saveReply() {
	// Persist the orchestrator's final reply + the plan snapshot +
	// the full tool-call trace for this turn (orchestrator rounds +
	// worker steps). The trace makes session export useful for
	// debugging and dataset capture without needing live SSE.
	// orphanCalls picks up tool records carried by mid-turn bubbles
	// that got dedup'd as near-duplicates of the synthesis reply.
	sr.turnToolCalls = sr.turn.persistedToolCalls()
	orphanCalls := appendMidTurnBubbles(&sr.sess, sr.turn.drainMidTurnBubbles(), sr.reply)
	finalCalls := append(orphanCalls, sr.turnToolCalls...)
	// The model did the work (tools fired) but wrote no summary — a blank bubble
	// renders as nothing, so the turn looks like it vanished. Mark it so the tool
	// trace stays reachable in history.
	if strings.TrimSpace(sr.reply) == "" && len(finalCalls) > 0 {
		sr.reply = "_(No written reply this turn: see the tool actions above.)_"
	}
	// What the machine did before the model saw the message, shown with the
	// turn's own tool runs (Framework records, never replayed to the model).
	finalCalls = sr.turn.withMachineTrace(finalCalls)
	// Delivery backstop: the reply SAYS it sent a picture and nothing was
	// attached. The channel path has had this for a while; chat never did, so
	// "here's your image" with no image was a dead end here — the file sat in
	// the workspace, correctly produced, and the model simply never made the
	// second call that ships it.
	//
	// Gated on the model's own delivery CLAIM, which is what keeps it honest:
	// it only ever ships a file the model said it was sending, not whatever
	// happens to be lying in the workspace.
	sr.turn.recoverClaimedDelivery(sr.reply)
	// The live stream already painted what the turn delivered; carrying it on
	// the message is what makes it survive a reload.
	sr.sess.Messages = append(sr.sess.Messages, sr.turn.withDelivered(ChatMessage{
		Role: "assistant", Content: sr.reply,
		Created: time.Now(), Usage: sr.turn.drainLastUsage(),
		ToolCalls: finalCalls,
		Label:     cmp.Or(sr.replyLabel, sr.turn.finalReplyLabel(sr.reply)),
	}))
	sr.sess.Plans = append(sr.sess.Plans, PlanSnapshot{
		RoundIndex: len(sr.sess.Plans),
		Steps:      sr.steps,
		Synthetic:  sr.syntheticPlan,
	})
	// One of the owner's rules stopped this turn, and the person it stopped is
	// not its owner. Before the save, so the stored reply carries it too.
	sr.turn.markBlockedReply(&sr.sess)
	_, _ = saveChatSession(sr.udb, sr.sess)
}

func (sr *sendRun) flagFalseClaims() {
	// Hallucinated-authoring detection. The pattern we keep seeing
	// on smaller models: the assistant replies "I've created the
	// agent with tools X, Y, Z..." without ever firing add_tool /
	// create_agent this turn. Catch it by cross-checking three
	// signals — (1) build plan exists with pending steps, (2) zero
	// authoring tools fired this turn, (3) the reply has non-empty
	// text. If all three: surface a visible warning AND inject a
	// corrective note into the session so the next turn's history
	// shows the LLM exactly what it claimed vs what actually fired.
	mismatchFired := injectAuthoringMismatchWarning(&sr.sess, sr.turnToolCalls, sr.reply)
	if mismatchFired {
		_, _ = saveChatSession(sr.udb, sr.sess)
		sr.sse.Send(map[string]any{
			"kind": "activity",
			"type": "error",
			"id":   activityCheapID(),
			"text": "Build plan still has pending steps but no authoring tool fired this turn, so the reply may be describing work that didn't actually happen. Next turn will be re-prompted.",
		})
	}
	// The third quadrant: no build plan at all, nothing errored because nothing
	// fired, and the reply is a forward-looking PROMISE to author rather than a
	// claim it's done. Suppressed when the mismatch check already fired so a
	// planless promise gets exactly one notice.
	if !mismatchFired && injectPromisedAuthoringWarning(&sr.sess, sr.turnToolCalls, sr.reply) {
		_, _ = saveChatSession(sr.udb, sr.sess)
		sr.sse.Send(map[string]any{
			"kind": "activity",
			"type": "error",
			"id":   activityCheapID(),
			"text": "The reply promised to create or update a tool or agent but no authoring call fired this turn, so nothing was saved. Next turn is re-prompted to actually make the call.",
		})
	}
	// A fourth shape: the reply claims a tool is UNAVAILABLE when that tool
	// is sitting in the agent's own catalog. Builder did this with tool_def
	// — narrated "I cannot access tool_def, this is a framework issue,
	// report it to the administrators" across three turns without ever
	// emitting the call. A real refusal produces an ERROR tool result the
	// user can see; a hallucinated one produces confident prose blaming the
	// platform, which is worse than a plain failure because it sends the
	// user off to debug something that isn't broken.
	if injectFalseUnavailabilityWarning(&sr.sess, sr.turnToolCalls, sr.reply, sr.agent) {
		_, _ = saveChatSession(sr.udb, sr.sess)
		sr.sse.Send(map[string]any{
			"kind": "activity",
			"type": "error",
			"id":   activityCheapID(),
			"text": "The reply claimed a tool is unavailable, but that tool is in this agent's catalog and was never called. Next turn is re-prompted to actually call it.",
		})
	}
	// The other half of hallucinated authoring: an authoring tool DID fire but
	// every call errored, yet the reply claims success (the live moltbook case —
	// no BuildPlan, so the check above misses it).
	if injectFailedAuthoringWarning(&sr.sess, sr.turnToolCalls, sr.reply) {
		_, _ = saveChatSession(sr.udb, sr.sess)
		sr.sse.Send(map[string]any{
			"kind": "activity",
			"type": "error",
			"id":   activityCheapID(),
			"text": "Every authoring call this turn failed, but the reply claims it's done. The tool/agent was NOT saved, and the next turn is re-prompted to actually fix it.",
		})
	}
	// The build closed out without ever running the gap check, so nothing
	// surfaced blocked steps or unverified tools. Same post-hoc shape as the two
	// checks above rather than a mid-turn block: the reply has already streamed
	// to the client, and discarding it to force another round re-renders the
	// content (see the correction/re-render rule).
	if injectSkippedGapReportWarning(&sr.sess, sr.udb, sr.reply) {
		_, _ = saveChatSession(sr.udb, sr.sess)
		sr.sse.Send(map[string]any{
			"kind": "activity",
			"type": "error",
			"id":   activityCheapID(),
			"text": "The build plan was closed out without calling report_build_gaps, so blocked steps and unverified tools went unchecked. Next turn is re-prompted to verify before claiming done.",
		})
	}
}

// cancelTarget names the turn to stop. The Agency chat panel POSTs the
// session id as the ?id= query param (no body); older callers send
// {session_id} in the JSON body.
type cancelTarget struct {
	SessionID string `json:"session_id"`
	AgentID   string `json:"agent_id"`
}

// cancelTurn aborts an in-flight runner by session ID. The runner
// goroutine cleans up on ctx.Done. Only the caller's own turn: the id comes
// from the request, so the cancel is looked up under (user, id), never the id
// alone.
func (T *OrchestrateApp) cancelTurn(c *jsonapi.Call, in *cancelTarget) (any, error) {
	if in == nil {
		in = &cancelTarget{}
	}
	sid := strings.TrimSpace(c.R.URL.Query().Get("id"))
	if sid == "" {
		sid = strings.TrimSpace(in.SessionID)
	}
	if sid != "" {
		if v, ok := inflightCancels.Load(runSessKey(c.User, sid)); ok {
			if cancel, ok := v.(context.CancelFunc); ok {
				cancel()
			}
		}
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}
