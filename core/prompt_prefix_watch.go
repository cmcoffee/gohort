// Watching the cached prefix for the thing that quietly re-writes it.
//
// Prompt caching bills three ways: fresh input at full price, a cache
// READ at a tenth, and a cache WRITE at a premium. A long tool-using
// turn should therefore be mostly reads — the tools and system prefix
// are written once and read on every subsequent call, and only the new
// tool results are written.
//
// When that goes wrong it does not look like an error. It looks like a
// bill. One reported turn read 5.06M tokens (healthy, ~24 calls over a
// ~210k prefix) and WROTE 1.39M — 58k per call, when the delta should
// have been a fraction of that. Writes were 77% of the cost.
//
// The prefix is ordered tools → system → messages, with a cache
// breakpoint after the tools and after the system block, so ANY change
// to the tool catalog or the system prompt between two calls of one turn
// invalidates everything after it and re-writes it. Several things can
// do that legitimately-looking: a machine phase narrowing the catalog, a
// lazily-loaded tool schema arriving mid-turn, a compaction pass
// rewriting earlier messages.
//
// This does not fix any of that. It NAMES it: which of the two changed,
// at which byte, and how much followed that byte and therefore had to be
// paid for again. A hypothesis about cache invalidation is unfalsifiable
// without that, and the alternative is guessing at three suspects.
//
// Off unless a caller labels the turn (WithPromptTurn), so nothing here
// costs anything for the callers this was not written for.
//
// Across conversations too. A label names a family (an agent) as well as the
// turn, and the first call of a conversation is compared with the family's
// last call: on a local server a new conversation reuses the cache only when
// its system prompt and tools match an earlier one byte for byte, so a slow
// first token is either a prefix that moved (named here) or a cache that let
// it go (said here as "same as its last conversation").
//
// And from turn to turn. A loop's first call is compared with what the same
// caller's last call in the session's previous turn sent: a turn should send
// that conversation unchanged and add to it, and where it sends an earlier
// message differently the cache reads nothing past it (a read lands only where
// an earlier request put a breakpoint), so the whole rest is written again.
// The line names the message and what was there (docs/design/
// stable-prompt-prefix.md, step 0).

package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

type promptTurnKey struct{}

// promptLabel is what WithPromptTurn puts on a context.
type promptLabel struct {
	family, turn string
}

// WithPromptTurn labels every LLM call made under ctx as belonging to
// one turn, which is the unit the watch compares within, and to a family
// (an agent), whose conversations are compared with each other. Without a
// turn the watch does nothing; without a family it compares within turns
// only.
func WithPromptTurn(ctx context.Context, family, turn string) context.Context {
	if turn = strings.TrimSpace(turn); turn == "" || ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, promptTurnKey{}, promptLabel{strings.TrimSpace(family), turn})
}

type promptLoopKey struct{}

// promptLoops numbers agent loops for the watch.
var promptLoops atomic.Int64

// withPromptLoop marks the calls made under ctx as one agent loop's: each
// loop sends its own prefix and keeps its own cache, so the watch compares a
// call only with the same loop's last one. One turn runs several loops (the
// agent's own, a machine step, an agent it hands work to), and compared by
// turn alone each loop's prefix was reported as the other's changing: a step
// starting on its 31 tools read as the agent's 91 losing 60, and its system
// prompt as the agent's being rewritten. A loop run inside another gets its
// own number.
func withPromptLoop(ctx context.Context) context.Context {
	if ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, promptLoopKey{}, promptLoops.Add(1))
}

// promptWatchKey is the record a call is compared within: its caller's
// (route) in its loop; for a call made outside any loop, its caller's in the
// turn; else the turn's. A turn makes many one-off calls beside its loops (a
// guardrail check, a judge, a summary), each with a prompt of its own, and
// compared by turn they read as one prompt rewritten on every call. A
// caller's repeated calls share a prefix, and that is the comparison that
// means something.
//
// Inside a loop too: a tool the loop runs can make a call of its own on the
// loop's context (the notes tool's unnamed one, with no tools and no system
// prompt), and compared with the loop's calls it read as the loop's whole
// catalog and prompt going, then coming back on the next round. The lead and
// the worker of one loop are kept apart the same way, as each has its own
// cache.
func promptWatchKey(ctx context.Context, turn, route string) string {
	route = strings.TrimSpace(route)
	if n, ok := ctx.Value(promptLoopKey{}).(int64); ok {
		turn += " loop " + strconv.FormatInt(n, 10)
	}
	if route != "" {
		return turn + " route " + route
	}
	return turn
}

func promptTurn(ctx context.Context) promptLabel {
	if ctx == nil {
		return promptLabel{}
	}
	if l, ok := ctx.Value(promptTurnKey{}).(promptLabel); ok {
		return l
	}
	return promptLabel{}
}

// prefixSnapshot is what one call sent, kept only long enough to compare
// the next call against it.
type prefixSnapshot struct {
	calls     int
	system    string
	toolNames []string
	toolSums  map[string]string // name -> hash of what the model reads of it
}

var (
	prefixWatchMu sync.Mutex
	prefixWatch   = map[string]*prefixSnapshot{}
	// prefixTurns is the turns seen, so a new conversation is compared with
	// its family's last once, at its first call, and not again for every loop
	// run inside it.
	prefixTurns = map[string]bool{}
	// prefixFamilies is the first call of each family's latest conversation,
	// for the next one. The first call, not the last: a tool loaded partway
	// through a conversation belongs to it alone, and comparing the next
	// conversation with that reported a catalog change that was not one.
	prefixFamilies = map[string]*prefixSnapshot{}
)

// maxWatchedTurns bounds the map. A turn ends without telling anyone, so
// entries are evicted by pressure rather than by lifetime — the map is a
// diagnostic, not a ledger, and losing the oldest costs one comparison.
const maxWatchedTurns = 64

// WatchPromptPrefix compares this call's cached prefix against the
// previous call of the same turn and logs what moved.
//
// Called at the shared option-application point, so it sees what every
// provider is about to send rather than one provider's rendering of it.
func WatchPromptPrefix(ctx context.Context, system string, tools []Tool) {
	watchPrompt(ctx, "", system, tools, nil)
}

// watchPromptCall is the watch for one call about to go out, its caller
// (route) read from the call's own options.
func watchPromptCall(ctx context.Context, cfg ChatConfig, messages []Message) {
	watchPrompt(ctx, cfg.RouteKey, cfg.SystemPrompt, cfg.Tools, messages)
}

// sentConversation is the conversation a caller's last call in a labelled
// session sent, as one sum per message, and the loop that sent it: what the
// next turn's first call is compared with.
type sentConversation struct {
	loop   int64
	msgs   []sentMessage
	system string
}

// sentMessage stands for one message sent: enough to tell whether the next
// turn sent it the same, and to show where it did not.
type sentMessage struct {
	role  string
	sum   string
	bytes int
	head  string // the start of the message as rendered
}

// sentHeadLen is how much of each message is kept to show at a divergence.
// The usual culprit (a stamp or a note put on the front of the person's
// message, a rebuilt tool round) shows in the first bytes.
const sentHeadLen = 160

// prefixConversations is the last call's conversation per session and caller.
var prefixConversations = map[string]*sentConversation{}

func sumMessages(messages []Message) []sentMessage {
	out := make([]sentMessage, 0, len(messages))
	for _, m := range messages {
		b, _ := json.Marshal(m)
		head := string(b)
		if len(head) > sentHeadLen {
			head = head[:sentHeadLen]
		}
		out = append(out, sentMessage{role: m.Role, sum: hashOf(string(b)), bytes: len(b), head: head})
	}
	return out
}

// watchConversation compares the conversation a new turn opens with against
// what the same caller's last call in the previous turn sent. A turn should
// send everything the last one did and add to it; where it sends something
// else instead, the cache can read nothing past that point, and every byte
// after it is written again. Called at a loop's first call for its caller,
// with the lock held.
//
// The system prompt is compared the same way: it sits before the
// conversation, so a turn whose system prompt changed writes it again from
// the change, and the whole conversation after it.
func watchConversation(turn, convKey string, loop int64, now []sentMessage, system string) {
	last, ok := prefixConversations[convKey]
	if !ok || last.loop == loop {
		return
	}
	if last.system != system {
		at := firstDiff(last.system, system)
		Log("[prefix-watch] %s: this turn's system prompt differs from the last turn's at byte %d of %d, so the cache reads nothing past it: about %d bytes of it and the whole conversation are written again. Was %q, now %q",
			turn, at, len(system), maxInt(len(system)-at, 0), snippet(last.system, at), snippet(system, at))
	}
	if len(last.msgs) == 0 || len(now) == 0 {
		return
	}
	i := 0
	for i < len(last.msgs) && i < len(now) && last.msgs[i].sum == now[i].sum {
		i++
	}
	if i == len(last.msgs) {
		Debug("[prefix-watch] %s: this turn sends the last turn's %d messages unchanged and adds %d", turn, len(last.msgs), len(now)-len(last.msgs))
		return
	}
	after := 0
	for _, m := range now[i:] {
		after += m.bytes
	}
	was := last.msgs[i]
	var is sentMessage
	if i < len(now) {
		is = now[i]
	}
	at := firstDiff(was.head, is.head)
	Log("[prefix-watch] %s: this turn's conversation differs from the last turn's at message %d of %d (%s), so the cache reads nothing past it and about %d bytes after it are written again. Was %q, now %q",
		turn, i+1, len(last.msgs), was.role, after, snippet(was.head, at), snippet(is.head, at))
}

func watchPrompt(ctx context.Context, route, system string, tools []Tool, messages []Message) {
	label := promptTurn(ctx)
	if label.turn == "" {
		return
	}
	turn := promptWatchKey(ctx, label.turn, route)
	names := make([]string, 0, len(tools))
	sums := make(map[string]string, len(tools))
	for _, t := range tools {
		names = append(names, t.Name)
		sums[t.Name] = toolSum(t)
	}
	// Only a loop's calls are compared turn to turn: a one-off call starts its
	// own conversation every time. A conversation is a caller in a session with
	// its tools: an agent sent on its own task in the same session runs on
	// tools of its own, and its conversation is not a turn of this one. Not by
	// the first message: the first turn's goes out stamped and is saved plain,
	// so the second turn differs there in every session, and that is the most
	// common case this is for.
	loop, inLoop := ctx.Value(promptLoopKey{}).(int64)
	var sent []sentMessage
	sorted := append([]string(nil), names...)
	sort.Strings(sorted)
	convKey := label.turn + " route " + strings.TrimSpace(route) + " tools " + hashOf(strings.Join(sorted, ","))
	if inLoop && messages != nil {
		sent = sumMessages(messages)
	}

	prefixWatchMu.Lock()
	defer prefixWatchMu.Unlock()
	if sent != nil {
		defer func() {
			if _, ok := prefixConversations[convKey]; !ok && len(prefixConversations) >= maxWatchedTurns {
				for k := range prefixConversations {
					delete(prefixConversations, k)
					break
				}
			}
			prefixConversations[convKey] = &sentConversation{loop: loop, msgs: sent, system: system}
		}()
	}
	prev, seen := prefixWatch[turn]
	if !seen && sent != nil {
		watchConversation(turn, convKey, loop, sent, system)
	}
	if !seen {
		if len(prefixWatch) >= maxWatchedTurns {
			for k := range prefixWatch {
				delete(prefixWatch, k)
				break
			}
		}
		prefixWatch[turn] = &prefixSnapshot{calls: 1, system: system, toolNames: names, toolSums: sums}
		Debug("[prefix-watch] %s call 1: %d tools, %d bytes of system prompt, this is the write everything else should read",
			turn, len(names), len(system))
		if label.family == "" || prefixTurns[label.turn] {
			return
		}
		if len(prefixTurns) >= maxWatchedTurns {
			prefixTurns = map[string]bool{}
		}
		prefixTurns[label.turn] = true
		if last, ok := prefixFamilies[label.family]; ok {
			Log("[prefix-watch] %s: a new conversation, against its family's last one: %s", turn, prefixAgainst(last, system, names, sums))
		} else if len(prefixFamilies) >= maxWatchedTurns {
			prefixFamilies = map[string]*prefixSnapshot{}
		}
		prefixFamilies[label.family] = &prefixSnapshot{system: system, toolNames: names, toolSums: sums}
		return
	}
	prev.calls++

	if added, removed := diffNames(prev.toolNames, names); len(added) > 0 || len(removed) > 0 {
		// Tools render FIRST, so a change here re-writes the system
		// prompt and the whole conversation behind it. This is the
		// expensive one.
		Log("[prefix-watch] %s call %d: TOOL CATALOG CHANGED (%d → %d%s%s), tools sit before everything, so the system prompt and the entire conversation are re-written this call",
			turn, prev.calls, len(prev.toolNames), len(names),
			listPart(" +", added), listPart(" -", removed))
		prev.toolNames = names
	} else if strings.Join(prev.toolNames, ",") != strings.Join(names, ",") {
		// The same tools in another order are other bytes, and re-write
		// as much as a changed catalog does.
		Log("[prefix-watch] %s call %d: TOOL ORDER CHANGED (%d tools, same set), tools sit before everything, so the system prompt and the entire conversation are re-written this call",
			turn, prev.calls, len(names))
		prev.toolNames = names
	}

	if prev.system != system {
		at := firstDiff(prev.system, system)
		Log("[prefix-watch] %s call %d: SYSTEM PROMPT CHANGED at byte %d of %d, %d bytes after it are re-written this call. Was %q, now %q",
			turn, prev.calls, at, len(system), maxInt(len(system)-at, 0),
			snippet(prev.system, at), snippet(system, at))
		prev.system = system
	}
}

// prefixAgainst says how a prefix compares with an earlier one: the same, or
// what moved first.
func prefixAgainst(last *prefixSnapshot, system string, names []string, sums map[string]string) string {
	var moved []string
	if added, removed := diffNames(last.toolNames, names); len(added) > 0 || len(removed) > 0 {
		moved = append(moved, "TOOLS CHANGED ("+itoa(len(last.toolNames))+" → "+itoa(len(names))+listPart(" +", added)+listPart(" -", removed)+")")
	} else if strings.Join(last.toolNames, ",") != strings.Join(names, ",") {
		moved = append(moved, "TOOLS REORDERED")
	}
	var reworded []string
	for _, n := range names {
		if was, ok := last.toolSums[n]; ok && was != sums[n] {
			reworded = append(reworded, n)
		}
	}
	if len(reworded) > 0 {
		moved = append(moved, "TOOL SCHEMAS CHANGED"+listPart(" ", reworded))
	}
	if last.system != system {
		at := firstDiff(last.system, system)
		moved = append(moved, "SYSTEM PROMPT CHANGED at byte "+itoa(at)+" of "+itoa(len(system))+": was "+quote(snippet(last.system, at))+", now "+quote(snippet(system, at)))
	}
	if len(moved) == 0 {
		return "same system prompt and tools, so a cold start here is the server's cache letting the prefix go, not the prompt"
	}
	return strings.Join(moved, "; ")
}

// toolSum identifies what the model reads of a tool, so a reworded
// description shows up and not only an added or removed tool.
func toolSum(t Tool) string {
	b, _ := json.Marshal(struct {
		D string
		P map[string]ToolParam
		R []string
	}{t.Description, t.Parameters, t.Required})
	return hashOf(string(b))
}

func quote(s string) string { return strconv.Quote(s) }

// diffNames reports catalog membership changes. Order is deliberately
// ignored: a reordered catalog also breaks the cache, but reporting it as
// "everything changed" buries the case somebody can act on.
func diffNames(before, after []string) (added, removed []string) {
	had := make(map[string]bool, len(before))
	for _, n := range before {
		had[n] = true
	}
	has := make(map[string]bool, len(after))
	for _, n := range after {
		has[n] = true
		if !had[n] {
			added = append(added, n)
		}
	}
	for _, n := range before {
		if !has[n] {
			removed = append(removed, n)
		}
	}
	return added, removed
}

func listPart(label string, names []string) string {
	if len(names) == 0 {
		return ""
	}
	if len(names) > 6 {
		names = append(names[:6:6], "...")
	}
	return label + strings.Join(names, ",")
}

// firstDiff returns the byte offset where two strings diverge. Bytes,
// not runes: the cache keys on bytes and so should the number a person
// uses to find the culprit.
func firstDiff(a, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

// snippet shows a little of what sits at the divergence, which is
// usually enough to recognize the block that moved.
func snippet(s string, at int) string {
	if at > len(s) {
		at = len(s)
	}
	end := at + 60
	if end > len(s) {
		end = len(s)
	}
	out := strings.ReplaceAll(s[at:end], "\n", "⏎")
	if end < len(s) {
		out += "..."
	}
	return out
}

// hashOf is used by tests and by callers that want a stable identity for
// a prefix without holding the whole string.
func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}
