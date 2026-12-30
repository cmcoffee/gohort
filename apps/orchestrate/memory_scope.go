package orchestrate

// Whose memory, which is not the same question as whose run.
//
// One identity answered both until now: t.user was the person who typed, the
// owner of the ledger row, and the namespace every memory layer read and wrote.
// That holds exactly as long as nobody runs an agent that is not theirs.
//
// A shared agent breaks it in one direction only. The RUN is the recipient's:
// their ledger row, their activity feed, their quota, their session. The MEMORY
// is two things stacked — what they have told this agent, over what the agent
// already knew. The second half must never take the first half's writes, or a
// colleague's afternoon ends up in the owner's memory and in every other
// recipient's prompt.
//
// So the two axes are named here and the three layers each ask one question:
// may this turn READ the owner's copy of this layer. Nothing here can widen
// what a turn WRITES, which is the property that makes the whole thing safe to
// default on.
//
// The defaults are what the framework already did, which is different per
// layer. See AgentRecord.ShareCortex and its neighbours.
//
// Resolved rather than read off a field: an agent that has answered wins, then
// a record written before these were tri-states, then the OWNER's default for
// all agents. The owner's, not the runtime user's - a shared agent runs for
// somebody else, and which of its layers travel is a decision its owner made
// about their own agent.

import (
	"context"
	"errors"
	"strings"

	. "github.com/cmcoffee/gohort/core"
)

// memoryScope is the two axes, separated.
type memoryScope struct {
	// Run is who is accountable for this turn: the ledger key, the activity
	// feed, the spend. Always the acting identity, never the owner, or a run
	// somebody triggered would vanish from their own feed and file under
	// somebody else's name.
	Run string
	// Write is whose memory receives what this turn learns. Same as Run today
	// and in every foreseeable case; it is a separate field because the two
	// being equal is a fact about the current design rather than a law, and
	// the servitor per-subject scope will make them differ.
	Write string
	// Under are read-only layers beneath Write, nearest first. Empty on an
	// ordinary run.
	Under []string
}

// memName is whose memory this turn reads and writes: the person an app's
// agent is running for (chatTurn.memUser) when that is not the turn's user,
// else the user. Every memory layer's namespace is named by this or by
// memStore, never by t.user or t.udb directly, so a turn that runs on one
// account and remembers in another's copy cannot write to the first.
func (t *chatTurn) memName() string {
	if t.memUser != "" {
		return t.memUser
	}
	return t.user
}

// memStore is the store memName's memory lives in.
func (t *chatTurn) memStore() Database {
	if t.memDB != nil {
		return t.memDB
	}
	return t.udb
}

// appMemoryPersonKey carries, on a run's context, the person an app's agent or
// pipeline is running for when that is not the app's owner (appRunAs).
type appMemoryPersonKey struct{}

// withAppMemoryPerson marks ctx as an app's run for person, who is not its
// owner: what its agents remember goes to person's own copy.
func withAppMemoryPerson(ctx context.Context, person string) context.Context {
	if person = strings.TrimSpace(person); person == "" {
		return ctx
	}
	return context.WithValue(ctx, appMemoryPersonKey{}, person)
}

// appMemoryPerson is the person ctx's app run remembers for, "" for none.
func appMemoryPerson(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	p, _ := ctx.Value(appMemoryPersonKey{}).(string)
	return p
}

// rememberFor points t's memory at the person ctx's app run is for, when the
// turn itself runs as someone else (the app's owner): their own copy of the
// agent's memory, the one the app's chat keeps for them, with the owner's
// layers underneath read-only as on a shared agent (memoryUnderlay). The run
// stays the owner's: credentials, workspace, tools and roster are untouched.
// Without this, everyone using a shared app pooled what they told its agent
// into the owner's memory, and each read back the others'.
func (t *chatTurn) rememberFor(ctx context.Context) {
	if t == nil || t.app == nil {
		return
	}
	p := appMemoryPerson(ctx)
	if p == "" || p == strings.TrimSpace(t.user) {
		return
	}
	if db := UserDB(t.app.DB, p); db != nil {
		t.memUser, t.memDB = p, db
	}
}

// appMemorySessSuffix keeps an app's run for someone else in a dispatch
// session of its own, ":for:<person>", so what the session holds between
// calls (its commitments, its temp tools) is never shared with another
// person's run of the same agent. "" on every other run.
func appMemorySessSuffix(ctx context.Context, runtimeUser string) string {
	if p := appMemoryPerson(ctx); p != "" && p != strings.TrimSpace(runtimeUser) {
		return ":for:" + p
	}
	return ""
}

// memoryScope reports the two axes for this turn.
func (t *chatTurn) memoryScope() memoryScope {
	if t == nil {
		return memoryScope{}
	}
	ms := memoryScope{Run: strings.TrimSpace(t.user), Write: strings.TrimSpace(t.memName())}
	if owner := t.memoryUnderlay(); owner != "" {
		ms.Under = []string{owner}
	}
	return ms
}

// memoryUnderlay names the owner whose memory sits beneath this turn's own, or
// empty when there is none.
//
// Empty for the owner's own run, for a seed (the framework has no namespace to
// read), and in a clean room.
//
// Empty for a channel inbound too, which now runs AS the owner's account: its
// own namespace is the owner's. The three switches still govern a stranger on
// the channel, through ownLayerShared/searchOwnKnowledge below rather than
// through this underlay.
func (t *chatTurn) memoryUnderlay() string {
	if t == nil || t.incognitoSession() {
		return ""
	}
	owner := strings.TrimSpace(t.ownerUser)
	if owner == "" {
		owner = strings.TrimSpace(t.agent.Owner)
	}
	if owner == "" || owner == seedOwner || owner == strings.TrimSpace(t.memName()) {
		return ""
	}
	return owner
}

// strangerOnChannel reports a channel run whose sender the bridge did not
// recognize as the owner. Such a run executes AS the owner's account, so the
// underlay below is empty and the three share switches never applied to it:
// the owner's facts, cortex and derived memory reached whoever messaged.
func (t *chatTurn) strangerOnChannel() bool {
	return t != nil && t.requesterChannel != "" && !t.requesterOwnerHandle
}

// channelStrangerKey marks work that someone other than the owner started on
// a channel. The non-owner mark (authoring_requester.go) is wider: an app's
// user carries it too, with memory of their own. This one says the person on
// the other end is a stranger reaching the OWNER's account, so a turn handed
// the work (a delegation, a dispatch) is held to the same share switches as
// the turn that took the message. Before it, an agent messaged by a stranger
// could hand the question to another of the owner's agents, which answered
// as if the owner had asked, every memory layer open, and the reply went back
// to the stranger.
type channelStrangerKey struct{}

// channelStranger is who the stranger is, as the turn that took the message
// knew them.
type channelStranger struct{ channel, name, handle string }

// withChannelStranger marks ctx with t's stranger, when t is a stranger's
// turn. The first mark stays.
func (t *chatTurn) withChannelStranger(ctx context.Context) context.Context {
	if ctx == nil || !t.strangerOnChannel() {
		return ctx
	}
	// The stranger's reach goes with the work too: whatever it starts
	// reaches public addresses only, the owner's credentials included.
	ctx = WithOutsideParty(ctx)
	if _, ok := ctx.Value(channelStrangerKey{}).(channelStranger); ok {
		return ctx
	}
	return context.WithValue(ctx, channelStrangerKey{}, channelStranger{channel: t.requesterChannel, name: t.requesterName, handle: t.requesterHandle})
}

// adoptChannelStranger makes t a stranger's turn when the work it was handed
// was a stranger's, and reports whether it did. A turn that took its own
// message from a channel keeps its own reading of who sent it.
func (t *chatTurn) adoptChannelStranger(ctx context.Context) bool {
	if t == nil || ctx == nil || t.requesterChannel != "" {
		return false
	}
	s, ok := ctx.Value(channelStrangerKey{}).(channelStranger)
	if !ok {
		return false
	}
	t.requesterChannel = s.channel
	if t.requesterChannel == "" {
		t.requesterChannel = "channel"
	}
	t.requesterName, t.requesterHandle, t.requesterOwnerHandle = s.name, s.handle, false
	return true
}

// strangerMayNotForget refuses a deletion from the owner's memory on the word
// of someone else on a channel, or returns nil. Their own notes are attributed
// to them; the owner's are not theirs to remove.
func (t *chatTurn) strangerMayNotForget() error {
	if !t.strangerOnChannel() {
		return nil
	}
	return errors.New("nothing deleted: this request came from someone other than the owner on a channel, and only the owner removes what is remembered")
}

// attributedToSpeaker prefixes a finding saved on a stranger's word with who
// said it, so a later recall reads it as that person's claim rather than the
// owner's or the agent's own (a pinned note carries the same as Speaker
// fields). Unchanged for the owner.
func (t *chatTurn) attributedToSpeaker(content string) string {
	if !t.strangerOnChannel() {
		return content
	}
	who := strings.TrimSpace(t.requesterName)
	if h := strings.TrimSpace(t.requesterHandle); h != "" && h != who {
		if who == "" {
			who = h
		} else {
			who += " (" + h + ")"
		}
	}
	if who == "" {
		who = "someone on " + t.requesterChannel
	}
	return "Said by " + who + ", not the owner: " + content
}

// ownLayerShared reports whether one of the owner's own memory layers reaches
// this turn: always for the owner, and for a stranger on a channel only when
// the owner turned that layer's sharing on, the same switches somebody using
// a shared copy of the agent meets.
func (t *chatTurn) ownLayerShared(key string) bool {
	return !t.strangerOnChannel() || settingIsOn(RootDB, t.agent, key)
}

// memoryDocument is the document this turn's Reference Memory belongs to, for
// an agent whose memory follows the document (MemoryPerDocument): what its
// conversation is about. Empty otherwise, and when no document is open, where
// what it saves is shared as before.
func (t *chatTurn) memoryDocument() string {
	if t == nil || !t.agent.MemoryPerDocument || t.session == nil {
		return ""
	}
	return strings.TrimSpace(t.session.AppContext)
}

// docTopicPrefix opens the topic of a finding saved about one document.
const docTopicPrefix = "doc."

// docTopic is the topic findings about doc are saved under, normalizeTopic's
// alphabet so the topic survives it.
func docTopic(doc string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(strings.TrimSpace(doc)) {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteRune(c)
		} else {
			b.WriteByte('_')
		}
	}
	return docTopicPrefix + b.String()
}

// seesFinding reports whether this turn may read a chunk of the agent's own
// corpus: everything, for an agent whose memory is not per document; and for
// one whose is, everything but what was saved about another document. With
// no document open it sees none of them.
func (t *chatTurn) seesFinding(source string) bool {
	if t == nil || !t.agent.MemoryPerDocument {
		return true
	}
	mine := ""
	if doc := t.memoryDocument(); doc != "" {
		mine = docTopic(doc)
	}
	for _, prefix := range []string{t.agentCorpusPrefix(), t.ownerCorpusPrefix(ChunkScopeAll)} {
		if prefix == "" || !strings.HasPrefix(source, prefix+":") {
			continue
		}
		topic := strings.TrimPrefix(source, prefix+":")
		if !strings.HasPrefix(topic, docTopicPrefix) {
			return true
		}
		return mine != "" && (topic == mine || strings.HasPrefix(topic, mine+"."))
	}
	return true
}

// visibleTopics is the agent's topic slugs as this turn may see them. For an
// agent whose memory follows the document: the open document's topics with
// their prefix taken off, since memorySave puts it back, and no other
// document's at all, which would name documents this conversation is not about.
func (t *chatTurn) visibleTopics(topics []string) []string {
	if t == nil || !t.agent.MemoryPerDocument {
		return topics
	}
	mine := ""
	if doc := t.memoryDocument(); doc != "" {
		mine = docTopic(doc) + "."
	}
	var out []string
	seen := map[string]bool{}
	for _, tp := range topics {
		switch {
		case mine != "" && strings.HasPrefix(tp, mine):
			tp = strings.TrimPrefix(tp, mine)
		case strings.HasPrefix(tp, docTopicPrefix):
			continue
		}
		if tp != "" && !seen[tp] {
			seen[tp] = true
			out = append(out, tp)
		}
	}
	return out
}

// searchOwnKnowledge searches the agent's knowledge for this turn, narrowed for
// a stranger on a channel when the owner did not share the derived (reference)
// layer: a search of derived memory finds nothing, and a search of everything
// finds only curated documents.
func (t *chatTurn) searchOwnKnowledge(ctx context.Context, topic, query string, qVec []float32, k int, skills []SkillRecord, scope ChunkScope) []SearchHit {
	if !t.ownLayerShared(defaultShareReference) {
		switch scope {
		case ChunkScopeDerivedOnly:
			return nil
		case ChunkScopeAll:
			scope = ChunkScopeCuratedOnly
		}
	}
	hits := searchAgentKnowledgeVec(ctx, t.app.DB, t.memName(), t.ownerUser, t.readsOwnerCorpus(scope), t.agent.ID, topic, query, qVec, k, skills, agentReadsCollections(t.agent, t.agent.AttachedCollections), !t.agent.KnowledgeAttachedOnly, scope)
	hits = t.labelPoolHits(hits)
	if !t.agent.MemoryPerDocument {
		return hits
	}
	kept := hits[:0]
	for _, h := range hits {
		if t.seesFinding(h.Source) {
			kept = append(kept, h)
		}
	}
	return kept
}

// readsOwnerCortex reports whether this turn's prompt carries the owner's
// standing-activity feed.
//
// Default ON, because it already was: a granted user's own cortex namespace is
// blank, so seeding from their own store gave them nothing and the agent that
// "knows the things" did not. The switch exists so an owner whose cortex has
// become a record of their own week can stop it, not because sharing it was
// wrong.
func (t *chatTurn) readsOwnerCortex() bool {
	if t.outsideAudience() {
		return false // the owner's own activity (outside_audience.go)
	}
	return t.memoryUnderlay() != "" &&
		settingIsOn(RootDB, t.agent, defaultShareCortex)
}

// readsOwnerReference reports whether retrieval also searches the owner's copy
// of this agent's corpus.
//
// Default ON for the same reason, and with the sharper edge of the three: this
// layer is the least deliberate thing the agent holds. It is what the agent
// inferred across the owner's conversations without being asked to. An owner
// who reads what is in it and decides it should not travel turns this on.
func (t *chatTurn) readsOwnerReference() bool {
	if t.outsideAudience() {
		return false // worked out across the owner's conversations
	}
	// On a pooled agent the owner's copy IS the pool, and a pool nobody
	// reads is not one, so the switch reads as on while pooling is.
	return t.memoryUnderlay() != "" &&
		(t.agent.poolsMemory() || settingIsOn(RootDB, t.agent, defaultShareReference))
}

// readsOwnerFacts reports whether the owner's saved notes join this turn's
// always-in-prompt block.
//
// Default OFF, because this layer has never travelled and turning it on by
// default would disclose, on every existing share, whatever came up while the
// owner was talking to the agent alone.
//
// A person outside gohort goes by the same switch. They read the notes
// regardless at first, "so the agent knows its job", but notes are written in
// the owner's own chats and hold whatever came up there, and an agent serving
// customers would hand that to every one of them. The owner who wants the
// notes to travel turns the switch on, knowing who it reaches.
func (t *chatTurn) readsOwnerFacts() bool {
	return t.memoryUnderlay() != "" &&
		settingIsOn(RootDB, t.agent, defaultShareNotes)
}

// readsOwnerCorpus reports whether a retrieval at this scope also searches the
// owner's own accumulated corpus for this agent.
//
// Scope-aware, because the curated/derived split IS the knowledge/memory line
// and the two answers differ. Curated chunks are documents somebody put there
// on purpose: knowledge, which travels with the agent the way its collections
// do, and is not what the memory switch is about. Derived chunks are what the
// agent worked out for itself, which is memory and is gated.
func (t *chatTurn) readsOwnerCorpus(scope ChunkScope) bool {
	if t.memoryUnderlay() == "" {
		return false
	}
	return scope == ChunkScopeCuratedOnly || t.readsOwnerReference()
}
