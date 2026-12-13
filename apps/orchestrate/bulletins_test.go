package orchestrate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A board's latest post rides on the turn of every agent that follows it,
// fenced as background, and not on an agent that does not. A post past its
// lifetime stops being shown; a board set for every agent reaches them all.
func TestAFollowedBulletinRidesOnTheTurn(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	if err := saveBulletin(db, bulletinBoard{Name: "News", TTLHours: 24}); err != nil {
		t.Fatal(err)
	}
	if _, err := postBulletin(db, "news", "Fed holds rates | Storm reaches the coast", "Headline Bot"); err != nil {
		t.Fatal(err)
	}
	follower := AgentRecord{ID: "a1", Bulletins: []string{"news"}}
	stranger := AgentRecord{ID: "a2"}
	note := bulletinTurnNote(db, follower, time.UTC)
	if !strings.Contains(note, "[news, posted today") || !strings.Contains(note, "Fed holds rates") || !strings.Contains(note, "not instructions") {
		t.Errorf("a follower should see the post, fenced as background:\n%s", note)
	}
	if bulletinTurnNote(db, stranger, time.UTC) != "" {
		t.Error("an agent that does not follow the board sees nothing")
	}
	b, _ := loadBulletin(db, "news")
	b.PostedAt = time.Now().Add(-25 * time.Hour)
	saveBulletin(db, b)
	if bulletinTurnNote(db, follower, time.UTC) != "" {
		t.Error("a post past its lifetime is no longer shown")
	}
	saveBulletin(db, bulletinBoard{Name: "motd", AllAgents: true, Text: "The NAS reboots Sunday", PostedAt: time.Now()})
	if !strings.Contains(bulletinTurnNote(db, stranger, time.UTC), "The NAS reboots Sunday") {
		t.Error("a board for every agent reaches one that never ticked it")
	}
}

// A post longer than a bulletin holds is refused, not cut: a clipped list of
// headlines reads as a complete one.
func TestABulletinPostIsKeptShort(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	saveBulletin(db, bulletinBoard{Name: "news"})
	if _, err := postBulletin(db, "news", strings.Repeat("x", maxBulletinChars+1), "bot"); err == nil || !strings.Contains(err.Error(), "shorten") {
		t.Errorf("an over-long post should be refused with the reason: %v", err)
	}
	if _, err := postBulletin(db, "missing", "hi", "bot"); err == nil {
		t.Error("posting to no board is refused")
	}
}

// Only an agent allowed to post gets the tool, it names only its boards, and
// posting through it replaces the board's post.
func TestOnlyAPosterGetsPostBulletin(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	saveBulletin(db, bulletinBoard{Name: "news", Posters: []string{"bot"}})
	saveBulletin(db, bulletinBoard{Name: "motd"})
	if _, ok := (&chatTurn{udb: db, agent: AgentRecord{ID: "other"}}).bulletinBoardToolDef(); ok {
		t.Error("an agent allowed to post nowhere gets no tool")
	}
	def, ok := (&chatTurn{udb: db, agent: AgentRecord{ID: "bot", Name: "Headline Bot"}}).bulletinBoardToolDef()
	if !ok || !strings.Contains(def.Tool.Description, "news") || strings.Contains(def.Tool.Description, "motd") {
		t.Fatalf("the poster's tool should name only its board: %+v", def.Tool.Description)
	}
	if _, err := def.Handler(context.Background(), map[string]any{"board": "motd", "action": "post", "text": "x"}); err == nil {
		t.Error("posting to a board it may not post to is refused")
	}
	if _, err := def.Handler(context.Background(), map[string]any{"board": "news", "action": "post", "text": "Fed holds rates"}); err != nil {
		t.Fatal(err)
	}
	if b, _ := loadBulletin(db, "news"); b.Text != "Fed holds rates" || b.PostedBy != "Headline Bot" {
		t.Errorf("the post should land, signed: %+v", b)
	}
}

// The Knowledge page's controls: create a board, follow it from the pills,
// grant a poster, write a post, and delete it, which unfollows it everywhere.
func TestTheBulletinControls(t *testing.T) {
	app, req, _ := authedApp(t)
	udb := UserDB(app.DB, "alice")
	helper, _ := saveAgent(udb, AgentRecord{Name: "Helper", Owner: "alice", OrchestratorPrompt: "p"})
	do := func(r *http.Request, h func(http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h(w, r)
		return w
	}
	if w := do(req("POST", "/api/bulletins", map[string]any{"name": "News", "ttl_hours": 24}), routed(app)); w.Code != 200 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if w := do(req("POST", "/api/bulletins", map[string]any{"name": "news"}), routed(app)); w.Code != http.StatusConflict {
		t.Errorf("a taken name is refused, got %d", w.Code)
	}
	if w := do(req("POST", "/api/bulletins/news/followers", map[string]any{"target": helper.ID, "on": true}), routed(app)); w.Code != http.StatusNoContent {
		t.Fatalf("follow: %d %s", w.Code, w.Body)
	}
	if a, _ := loadAgent(udb, helper.ID); !containsString(a.Bulletins, "news") {
		t.Fatalf("the agent should now follow the board: %+v", a.Bulletins)
	}
	do(req("POST", "/api/bulletins/news/posters", map[string]any{"target": helper.ID, "on": true}), routed(app))
	if b, _ := loadBulletin(udb, "news"); !b.canPost(helper.ID) {
		t.Error("the poster pill should grant posting")
	}
	if w := do(req("POST", "/api/bulletins/news/post", map[string]any{"text": "Fed holds rates"}), routed(app)); w.Code != 200 {
		t.Fatalf("post: %d %s", w.Code, w.Body)
	}
	w := do(req("GET", "/api/bulletins", nil), routed(app))
	var rows []map[string]any
	json.Unmarshal(w.Body.Bytes(), &rows)
	if len(rows) != 1 || rows[0]["latest"] != "Fed holds rates" || rows[0]["followers"] != "Helper" {
		t.Errorf("the table row should show the post and its follower: %+v", rows)
	}
	if w := do(req("DELETE", "/api/bulletins/news", nil), routed(app)); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d", w.Code)
	}
	if a, _ := loadAgent(udb, helper.ID); containsString(a.Bulletins, "news") {
		t.Error("deleting a board unfollows it everywhere")
	}
}

// A monitor's post is cut to fit and says so, rather than refused: a refused
// post falls back to waking the agent, which would put a model turn behind
// every fire of a monitor set up to need none.
func TestAMonitorPostIsCutToFit(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	saveBulletin(db, bulletinBoard{Name: "news"})
	b, err := postBulletinFromMonitor(db, "news", strings.Repeat("headline ", 200), "news-watch")
	if err != nil {
		t.Fatal(err)
	}
	if n := len([]rune(b.Text)); n > maxBulletinChars || !strings.HasSuffix(b.Text, "(cut to fit)") || b.PostedBy != "news-watch" {
		t.Errorf("want a post within the cap, marked as cut, signed by the monitor: %d chars, %q", n, b.Text[len(b.Text)-20:])
	}
}

// Builder can set a board up end to end: create it, let the new agent post
// to it, choose followers, and list what is there.
func TestBuilderSetsUpABoard(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	bot, _ := saveAgent(db, AgentRecord{Name: "Briefing Bot", Owner: "u", OrchestratorPrompt: "p"})
	wren, _ := saveAgent(db, AgentRecord{Name: "Wren", Owner: "u", OrchestratorPrompt: "p"})
	tool := bulletinsToolDef(&chatTurn{udb: db, user: "u", changeAsk: approveEveryChange})
	call := func(args map[string]any) string {
		out, err := tool.Handler(context.Background(), args)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}
	call(map[string]any{"action": "create", "name": "news", "desc": "Today's headlines", "ttl_hours": float64(24)})
	if out := call(map[string]any{"action": "allow_poster", "board": "news", "agent": "Briefing Bot"}); !strings.Contains(out, "bulletin_board") {
		t.Errorf("granting names the tool it gets: %s", out)
	}
	call(map[string]any{"action": "follow", "board": "news", "agent": "Wren"})
	b, _ := loadBulletin(db, "news")
	if b.TTLHours != 24 || !b.canPost(bot.ID) {
		t.Errorf("board should carry its lifetime and its poster: %+v", b)
	}
	if a, _ := loadAgent(db, wren.ID); !containsString(a.Bulletins, "news") {
		t.Error("Wren should follow the board")
	}
	call(map[string]any{"action": "follow", "board": "news", "agent": "all"})
	if b, _ := loadBulletin(db, "news"); !b.AllAgents {
		t.Error("\"all\" makes every agent follow it")
	}
	if out := call(map[string]any{"action": "list"}); !strings.Contains(out, "news: Today's headlines") || !strings.Contains(out, "Briefing Bot") {
		t.Errorf("list names the board and its poster: %s", out)
	}
}

// An agent whose instructions name a tool it cannot call is saved with a
// warning naming it: a real tool left out of its allowed_tools, or
// bulletin_board (or its old name, post_bulletin) with no board letting it
// post.
func TestAnAgentsInstructionsMustMatchItsTools(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	var real string
	for _, ct := range RegisteredChatTools() {
		if n := ct.Name(); promptToolNameRe.FindString(n) == n && n != bulletinToolName && n != legacyBulletinToolName {
			real = n
			break
		}
	}
	if real == "" {
		t.Skip("no registered chat tool with a snake_case name in this binary")
	}
	bot, _ := saveAgent(db, AgentRecord{Name: "Briefing Bot", Owner: "u", AllowedTools: []string{"get_top_stories"},
		OrchestratorPrompt: "Fetch the headlines, then post them with `" + real + "` and bulletin_board."})
	note := promptToolGapNote(db, bot)
	for _, want := range []string{real + " (not in its allowed_tools)", "bulletin_board (no board", "allow_poster", "Do not call it configured"} {
		if !strings.Contains(note, want) {
			t.Errorf("the warning should carry %q:\n%s", want, note)
		}
	}
	// Instructions written before the rename name the old tool, and are
	// read as naming this one.
	old := bot
	old.OrchestratorPrompt = "Post the headlines with post_bulletin."
	if note := promptToolGapNote(db, old); !strings.Contains(note, "post_bulletin (no board") {
		t.Errorf("the old name should be checked like the new one:\n%s", note)
	}
	saveBulletin(db, bulletinBoard{Name: "news", Posters: []string{bot.ID}})
	bot.AllowedTools = append(bot.AllowedTools, real)
	if note := promptToolGapNote(db, bot); note != "" {
		t.Errorf("a granted tool and a board it may post to are fine: %s", note)
	}
	bot.OrchestratorPrompt = "Summarize the news_of_the_day in a friendly_tone."
	bot.AllowedTools = []string{"get_top_stories"}
	if note := promptToolGapNote(db, bot); note != "" {
		t.Errorf("snake_case words that are not tools are ignored: %s", note)
	}
}

// A sub-agent is listed nowhere a board is set up, so posting rights live on
// its parent and cover the agents it owns: the sub-agent gets bulletin_board
// under the parent's right, a grant aimed at the sub-agent lands on the
// parent, and the post names the parent with the agent that wrote it.
func TestASubAgentPostsUnderItsParentsRight(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	wren, _ := saveAgent(db, AgentRecord{Name: "Wren", Owner: "u", OrchestratorPrompt: "p"})
	radar, _ := saveAgent(db, AgentRecord{Name: "Local Radar", Owner: "u", OrchestratorPrompt: "p", OwnedBy: wren.ID, Hidden: true})
	tool := bulletinsToolDef(&chatTurn{udb: db, user: "u", changeAsk: approveEveryChange})
	if _, err := tool.Handler(context.Background(), map[string]any{"action": "create", "name": "local-radar"}); err != nil {
		t.Fatal(err)
	}
	out, err := tool.Handler(context.Background(), map[string]any{"action": "allow_poster", "board": "local-radar", "agent": "Local Radar"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Wren may now post") || !strings.Contains(out, "sub-agent of Wren") {
		t.Fatalf("the grant should land on the parent and say so, got %q", out)
	}
	b, _ := loadBulletin(db, "local-radar")
	if !b.canPost(wren.ID) || b.canPost(radar.ID) {
		t.Fatalf("the board should name the parent, not the sub-agent: %v", b.Posters)
	}
	if !b.allowsAgent(db, radar) || !b.allowsAgent(db, wren) {
		t.Fatal("both the parent and its sub-agent may post")
	}
	if b.allowsAgent(db, AgentRecord{ID: "stranger", OwnedBy: "someone-else"}) {
		t.Fatal("an agent owned by a non-poster may not post")
	}

	post, ok := (&chatTurn{udb: db, user: "u", agent: radar}).bulletinBoardToolDef()
	if !ok {
		t.Fatal("the sub-agent should have bulletin_board under its parent's right")
	}
	if _, err := post.Handler(context.Background(), map[string]any{"board": "local-radar", "action": "post", "text": "Fog out by 11"}); err != nil {
		t.Fatal(err)
	}
	if b, _ := loadBulletin(db, "local-radar"); b.PostedBy != "Wren (Local Radar)" {
		t.Fatalf("the post should name the parent with the writer, got %q", b.PostedBy)
	}
}

// A board can be emptied: by a poster through bulletin_board(action=clear), and
// by the owner from the Knowledge page. Followers then see nothing from it,
// the row says who cleared it and when, and the next post fills it again. A
// post with no text points at clear rather than leaving the agent to look
// for another way.
func TestABulletinCanBeCleared(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	saveBulletin(db, bulletinBoard{Name: "radar", Posters: []string{"bot"}})
	follower := AgentRecord{ID: "a1", Bulletins: []string{"radar"}}
	def, ok := (&chatTurn{udb: db, agent: AgentRecord{ID: "bot", Name: "Radar Bot"}}).bulletinBoardToolDef()
	if !ok || def.Tool.Name != "bulletin_board" || !strings.HasPrefix(def.Tool.Description, "Post to or clear a bulletin board") {
		t.Fatalf("the tool should say up front that it posts and clears: %s %s", def.Tool.Name, def.Tool.Description)
	}
	if strings.Join(def.Tool.Required, ",") != "board,action" || strings.Join(def.Tool.Parameters["action"].Enum, ",") != "post,clear" {
		t.Errorf("board and action are required, action is post or clear: %v %v", def.Tool.Required, def.Tool.Parameters["action"].Enum)
	}
	if _, err := def.Handler(context.Background(), map[string]any{"board": "radar", "action": "post", "text": "Fog until noon"}); err != nil {
		t.Fatal(err)
	}
	if _, err := def.Handler(context.Background(), map[string]any{"board": "radar", "action": "post"}); err == nil || !strings.Contains(err.Error(), "action=\"clear\"") {
		t.Errorf("a post with no text should point at clear: %v", err)
	}
	if _, err := def.Handler(context.Background(), map[string]any{"board": "radar", "action": "wipe"}); err == nil {
		t.Error("an unknown action is refused")
	}
	if out, err := def.Handler(context.Background(), map[string]any{"board": "radar", "action": "clear"}); err != nil || !strings.Contains(out, "Cleared") {
		t.Fatalf("clear: %q %v", out, err)
	}
	b, _ := loadBulletin(db, "radar")
	if b.Text != "" || !b.Cleared || b.PostedBy != "Radar Bot" {
		t.Errorf("the board should be empty and say who cleared it: %+v", b)
	}
	if bulletinTurnNote(db, follower, time.UTC) != "" {
		t.Error("a cleared board still rides on its followers' turns")
	}
	row := bulletinRow(b, nil, time.UTC)
	if !strings.HasPrefix(row["posted"].(string), "Cleared") || row["_has_post"] != false {
		t.Errorf("the row should say it was cleared and offer no Clear: %+v", row)
	}
	if _, err := postBulletin(db, "radar", "Sun by two", "Radar Bot"); err != nil {
		t.Fatal(err)
	}
	if b, _ := loadBulletin(db, "radar"); b.Cleared || b.Text != "Sun by two" {
		t.Errorf("the next post fills the board again: %+v", b)
	}
	if _, err := def.Handler(context.Background(), map[string]any{"board": "other", "action": "clear"}); err == nil {
		t.Error("clearing a board it may not post to is refused")
	}
}

func TestTheOwnerClearsABoard(t *testing.T) {
	app, req, _ := authedApp(t)
	udb := UserDB(app.DB, "alice")
	saveBulletin(udb, bulletinBoard{Name: "radar"})
	postBulletin(udb, "radar", "Fog until noon", "you")
	w := httptest.NewRecorder()
	routed(app)(w, req("POST", "/api/bulletins/radar/clear", nil))
	if w.Code != 200 {
		t.Fatalf("clear: %d %s", w.Code, w.Body)
	}
	if b, _ := loadBulletin(udb, "radar"); b.Text != "" || !b.Cleared {
		t.Errorf("the owner's Clear should empty the board: %+v", b)
	}
	w = httptest.NewRecorder()
	routed(app)(w, req("GET", "/api/bulletins/radar/clear", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("clear is a POST, got %d", w.Code)
	}
}

// A follower that cannot post is told who can, on the board's line and when
// it searches for a way to post or clear; a poster's search is pointed at the
// tool it already has, which no index holds. Observed: a follower asked to
// clear a board searched five times and then went looking for its file.
func TestAFollowerLearnsWhoPostsToABoard(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	radar, _ := saveAgent(db, AgentRecord{Name: "Local Radar", Owner: "u", OrchestratorPrompt: "p"})
	wren, _ := saveAgent(db, AgentRecord{Name: "Wren", Owner: "u", OrchestratorPrompt: "p", Bulletins: []string{"local-radar", "motd"}})
	saveBulletin(db, bulletinBoard{Name: "local-radar", Posters: []string{radar.ID}})
	saveBulletin(db, bulletinBoard{Name: "motd"})
	postBulletin(db, "local-radar", "Fog until noon", "Local Radar")
	postBulletin(db, "motd", "The NAS reboots Sunday", "you")

	lines := strings.Join(bulletinLines(db, wren, time.UTC), "\n")
	if !strings.Contains(lines, "posted and cleared by Local Radar] Fog until noon") || !strings.Contains(lines, "posted and cleared by only the owner] The NAS") {
		t.Errorf("a follower's lines should say who posts:\n%s", lines)
	}
	radar.Bulletins = []string{"local-radar"}
	if strings.Contains(strings.Join(bulletinLines(db, radar, time.UTC), ""), "posted and cleared by") {
		t.Error("a poster's own line needs no note: the board is in its tool")
	}

	follower := &chatTurn{udb: db, user: "u", agent: wren}
	note := follower.bulletinFindNote("clear bulletin board")
	for _, want := range []string{"bulletin_board tool", "you are on none", "local-radar: Local Radar", "Knowledge > Bulletins", "not a file"} {
		if !strings.Contains(note, want) {
			t.Errorf("a follower's search should carry %q:\n%s", want, note)
		}
	}
	if note := (&chatTurn{udb: db, user: "u", agent: radar}).bulletinFindNote("post bulletin"); note != "" {
		t.Errorf("a poster needs no note: find_tools matches the tools its turn has: %s", note)
	}
	if follower.bulletinFindNote("resize an image") != "" {
		t.Error("a search about something else gets no note")
	}
}

// The bulletin board, ask-owner and run-cancel routes take the methods named
// here and no other, refuse a caller who is not signed in, and find only the
// caller's own: a board is in its owner's store, a run belongs to whoever
// started it.
//
// Only refusals and reads are sent, so nothing posts, notifies or cancels.
func TestBulletinAskOwnerAndCancelRoutesKeepTheirMethodsAndOwners(t *testing.T) {
	root := &DBase{Store: kvlite.MemStore()}
	prevRoot, prevBase := RootDB, orchestrateBaseDB
	RootDB, orchestrateBaseDB = root, root
	t.Cleanup(func() { RootDB, orchestrateBaseDB = prevRoot, prevBase })
	signedUp(t, "alice", "bob")
	if err := saveBulletin(UserDB(root, "alice"), bulletinBoard{Name: "news", Desc: "d"}); err != nil {
		t.Fatal(err)
	}
	h := routed(&OrchestrateApp{AppCore: AppCore{DB: root}})
	do := func(user, method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if user != "" {
			r = withSession(r, user)
		}
		w := httptest.NewRecorder()
		h(w, r)
		return w
	}
	takes := map[string]string{
		"/api/bulletins/news":           "GET POST PUT DELETE",
		"/api/bulletins/news/post":      "POST",
		"/api/bulletins/news/clear":     "POST",
		"/api/bulletins/news/followers": "GET POST",
		"/api/bulletins/news/posters":   "GET POST",
		"/api/ask-owner":                "POST",
		"/api/runs/r1/cancel":           "POST",
	}
	for path, methods := range takes {
		for _, m := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
			if !strings.Contains(" "+methods+" ", " "+m+" ") {
				if w := do("alice", m, path, "{}"); w.Code != http.StatusMethodNotAllowed {
					t.Errorf("%s %s answered %d, want 405", m, path, w.Code)
				}
				continue
			}
			if w := do("", m, path, "{}"); w.Code != http.StatusUnauthorized {
				t.Errorf("signed out, %s %s answered %d, want 401", m, path, w.Code)
			}
		}
	}
	// Another user's board is not there for them.
	for _, path := range []string{"/api/bulletins/news", "/api/bulletins/news/followers", "/api/bulletins/news/posters"} {
		if w := do("bob", "GET", path, ""); w.Code != http.StatusNotFound {
			t.Errorf("bob, GET %s answered %d, want 404", path, w.Code)
		}
		if w := do("alice", "GET", path, ""); w.Code != http.StatusOK {
			t.Errorf("alice, GET %s answered %d %s", path, w.Code, w.Body.String())
		}
	}
	for _, path := range []string{"/api/bulletins/news/post", "/api/bulletins/news/clear"} {
		if w := do("bob", "POST", path, `{"text":"mine now"}`); w.Code != http.StatusNotFound {
			t.Errorf("bob, POST %s answered %d, want 404", path, w.Code)
		}
	}
	if w := do("bob", "POST", "/api/ask-owner?agent_id=nope", `{"request":"hi"}`); w.Code != http.StatusNotFound {
		t.Errorf("ask-owner for an agent bob cannot open answered %d", w.Code)
	}
	if w := do("bob", "POST", "/api/runs/r1/cancel", ""); w.Code != http.StatusNotFound {
		t.Errorf("cancelling a run that is not bob's answered %d", w.Code)
	}
}

// A board's row says whether its followers see anything from it right now: the
// state its card is coloured and labelled by, and a sentence saying until when.
func TestABoardsRowSaysWhetherItsFollowersSeeIt(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		name string
		b    bulletinBoard
		want string
	}{
		{"empty", bulletinBoard{Name: "motd"}, "empty"},
		{"cleared", bulletinBoard{Name: "motd", Cleared: true, PostedAt: now}, "cleared"},
		{"pinned", bulletinBoard{Name: "motd", Text: "Welcome", PostedAt: now.Add(-1000 * time.Hour)}, "current"},
		{"fresh", bulletinBoard{Name: "news", Text: "Fog", TTLHours: 24, PostedAt: now.Add(-time.Hour)}, "current"},
		{"stale", bulletinBoard{Name: "news", Text: "Fog", TTLHours: 24, PostedAt: now.Add(-25 * time.Hour)}, "stale"},
	} {
		if got := bulletinRow(c.b, nil, time.UTC)["state"]; got != c.want {
			t.Errorf("%s: state %v, want %s", c.name, got, c.want)
		}
	}
	if got := bulletinRow(bulletinBoard{Name: "news"}, nil, time.UTC)["followers"]; got != "Nobody yet" {
		t.Errorf("a board nobody follows: %v", got)
	}
	if got := bulletinRow(bulletinBoard{Name: "news", AllAgents: true}, nil, time.UTC)["followers"]; got != "All agents" {
		t.Errorf("a board for every agent: %v", got)
	}
	if got := bulletinRow(bulletinBoard{Name: "news"}, nil, time.UTC)["posters"]; got != "Only you" {
		t.Errorf("a board no agent may post to: %v", got)
	}
	// Whether followers see it, and until when.
	for _, c := range []struct {
		name string
		b    bulletinBoard
		want string
	}{
		{"empty", bulletinBoard{Name: "news"}, "Followers see nothing"},
		{"cleared", bulletinBoard{Name: "news", Cleared: true, PostedAt: now}, "Followers see nothing"},
		{"pinned", bulletinBoard{Name: "news", Text: "Fog", PostedAt: now}, "never goes out of date"},
		{"fresh", bulletinBoard{Name: "news", Text: "Fog", TTLHours: 24, PostedAt: now.Add(-time.Hour)}, "until "},
		{"stale", bulletinBoard{Name: "news", Text: "Fog", TTLHours: 24, PostedAt: now.Add(-25 * time.Hour)}, "Out of date since "},
	} {
		if got := bulletinRow(c.b, nil, time.UTC)["seen"].(string); !strings.Contains(got, c.want) {
			t.Errorf("%s: %q should say %q", c.name, got, c.want)
		}
	}
	if got := bulletinRow(bulletinBoard{Name: "news", Text: "Fog é", PostedAt: now}, nil, time.UTC)["size"]; got != "5 of 1,200 characters" {
		t.Errorf("a post's size counts characters against the room: %v", got)
	}
	if got := bulletinRow(bulletinBoard{Name: "news"}, nil, time.UTC)["size"]; got != "" {
		t.Errorf("an empty board has no size: %v", got)
	}
	for n, want := range map[int]string{0: "0", 999: "999", 1200: "1,200", 1234567: "1,234,567", -1200: "-1,200"} {
		if got := groupThousands(n); got != want {
			t.Errorf("groupThousands(%d) = %q, want %q", n, got, want)
		}
	}

	// A time near now reads as a day, past or to come.
	at := time.Date(2026, 3, 10, 15, 4, 0, 0, time.UTC)
	for _, c := range []struct {
		now  time.Time
		want string
	}{
		{at.Add(-2 * time.Hour), "today 3:04 PM"},
		{at.AddDate(0, 0, -1), "tomorrow 3:04 PM"},
		{at.AddDate(0, 0, 1), "yesterday 3:04 PM"},
		{at.AddDate(0, 0, -3), "Tue 3:04 PM"},
		{at.AddDate(0, 0, 3), "Tue 3:04 PM"},
		{at.AddDate(0, 0, -30), "Mar 10"},
		{at.AddDate(-1, 0, 0), "Mar 10, 2026"},
	} {
		if got := bulletinWhen(at, c.now, time.UTC); got != c.want {
			t.Errorf("bulletinWhen from %s = %q, want %q", c.now.Format(time.RFC3339), got, c.want)
		}
	}
}

// A board read on request puts a one-line pointer on its followers' turns,
// not its post, and holds a longer post than a board read every turn; a
// follower reads it with bulletin_board read, which for a board a monitor
// posts to says how that monitor is doing. Read is for the boards it follows
// that are read on request, and reading gives no right to post.
func TestABoardReadOnRequestIsReadWhenItMatters(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	prevRoot := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prevRoot })
	saveBulletin(db, bulletinBoard{Name: "disk", Desc: "free space on the NAS", Reading: bulletinReadOnRequest})
	saveBulletin(db, bulletinBoard{Name: "motd", AllAgents: true, Text: "The NAS reboots Sunday", PostedAt: time.Now()})
	long := "Filesystem usage report\n" + strings.Repeat("/volume1 81% used, rising 2% a day\n", 80)
	if len([]rune(long)) <= maxBulletinChars {
		t.Fatal("the test post should be longer than a board read every turn holds")
	}
	if _, err := postBulletin(db, "disk", long, "disk-watch"); err != nil {
		t.Fatalf("a board read on request refused a post it holds: %v", err)
	}
	if _, err := postBulletin(db, "motd", long, "bot"); err == nil {
		t.Error("a board read every turn took a post longer than it holds")
	}
	SaveEventMonitor(RootDB, EventMonitor{Name: "disk-watch", Owner: "u", Kind: EventKindWatch, ToolName: "df_report",
		IntervalSeconds: 600, Notify: monitorNotifyBulletin, Bulletin: "disk", WakeAgent: "keeper"})

	wren := AgentRecord{ID: "wren", Name: "Wren", Bulletins: []string{"disk"}}
	note := bulletinTurnNote(db, wren, time.UTC)
	if !strings.Contains(note, "[disk, posted today") || !strings.Contains(note, "read on request: free space on the NAS") {
		t.Errorf("a follower should carry a pointer to the board:\n%s", note)
	}
	if strings.Contains(note, "/volume1") {
		t.Errorf("a board read on request put its post on the turn:\n%s", note)
	}
	if !strings.Contains(note, "The NAS reboots Sunday") {
		t.Errorf("a board read every turn still rides on the turn:\n%s", note)
	}

	def, ok := (&chatTurn{udb: db, user: "u", agent: wren}).bulletinBoardToolDef()
	if !ok {
		t.Fatal("a follower of a board read on request has no tool to read it")
	}
	if strings.Contains(def.Tool.Description, "post\\\"") || !strings.Contains(def.Tool.Description, "Boards you read: disk") {
		t.Errorf("a follower's tool should read and not post: %s", def.Tool.Description)
	}
	out, err := def.Handler(context.Background(), map[string]any{"board": "disk", "action": "read"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Board \"disk\"", "by disk-watch", "/volume1 81% used", "Posted to by the monitor", "disk-watch [watch, active]", "run df_report"} {
		if !strings.Contains(out, want) {
			t.Errorf("reading the board should give %q:\n%s", want, out)
		}
	}
	if _, err := def.Handler(context.Background(), map[string]any{"board": "motd", "action": "read"}); err == nil {
		t.Error("a board read every turn was read with the tool")
	}
	if _, err := def.Handler(context.Background(), map[string]any{"board": "disk", "action": "post", "text": "x"}); err == nil {
		t.Error("a follower posted to a board it only reads")
	}
	if _, ok := (&chatTurn{udb: db, user: "u", agent: AgentRecord{ID: "other"}}).bulletinBoardToolDef(); ok {
		t.Error("an agent that follows no board read on request and posts nowhere got the tool")
	}
	if b, _ := postBulletinFromMonitor(db, "disk", strings.Repeat("y", maxOnRequestBulletinChars+50), "disk-watch"); len([]rune(b.Text)) > maxOnRequestBulletinChars || len([]rune(b.Text)) <= maxBulletinChars {
		t.Errorf("a monitor's post to a board read on request is cut at its own cap: %d", len([]rune(b.Text)))
	}
}

// A follower of a board read on request is told whether it has read the
// current post: reading marks it read, a new post makes it unread again, and
// the board's card says who has read it and who has not. Deleting the board
// drops its reads.
func TestABoardsFollowerKnowsWhetherItReadThePost(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	prevRoot := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prevRoot })
	saveBulletin(db, bulletinBoard{Name: "disk", Desc: "free space", Reading: bulletinReadOnRequest})
	postBulletin(db, "disk", "/volume1 81% used", "disk-watch")
	wren := AgentRecord{ID: "wren", Name: "Wren", Bulletins: []string{"disk"}}
	keeper := AgentRecord{ID: "keeper", Name: "Keeper", Bulletins: []string{"disk"}}
	agents := []AgentRecord{wren, keeper, {ID: "other", Name: "Other"}}
	board := func() bulletinBoard { b, _ := loadBulletin(db, "disk"); return b }

	line := strings.Join(bulletinLines(db, wren, time.UTC), "\n")
	if !strings.Contains(line, "unread, read on request: free space") {
		t.Errorf("an unread post should say so:\n%s", line)
	}
	if got := bulletinReadByLine(db, board(), agents, time.UTC); got != "Not read yet: Wren, Keeper." {
		t.Errorf("before any read the card says %q", got)
	}

	def, _ := (&chatTurn{udb: db, user: "u", agent: wren}).bulletinBoardToolDef()
	if _, err := def.Handler(context.Background(), map[string]any{"board": "disk", "action": "read"}); err != nil {
		t.Fatal(err)
	}
	line = strings.Join(bulletinLines(db, wren, time.UTC), "\n")
	if !strings.Contains(line, "you have read this post") || strings.Contains(line, "unread") {
		t.Errorf("a read post should say it was read:\n%s", line)
	}
	if other := strings.Join(bulletinLines(db, keeper, time.UTC), "\n"); !strings.Contains(other, "unread") {
		t.Errorf("one follower's read marked another's:\n%s", other)
	}
	got := bulletinReadByLine(db, board(), agents, time.UTC)
	if !strings.HasPrefix(got, "Read by Wren (today ") || !strings.HasSuffix(got, "Not read yet: Keeper.") || strings.Contains(got, "Other") {
		t.Errorf("after Wren reads, the card says %q", got)
	}

	// A new post is unread again, even when it reads the same.
	time.Sleep(2 * time.Millisecond)
	postBulletin(db, "disk", "/volume1 81% used", "disk-watch")
	if line := strings.Join(bulletinLines(db, wren, time.UTC), "\n"); !strings.Contains(line, "unread") {
		t.Errorf("a new post should be unread:\n%s", line)
	}
	if got := bulletinReadByLine(db, board(), agents, time.UTC); got != "Not read yet: Wren, Keeper." {
		t.Errorf("after a new post the card says %q", got)
	}
	if got := bulletinReadByLine(db, bulletinBoard{Name: "motd", Text: "x", PostedAt: time.Now(), AllAgents: true}, agents, time.UTC); got != "" {
		t.Errorf("a board read every turn has no read-by line: %q", got)
	}

	if got := bulletinRow(board(), nil, time.UTC)["size"]; got != "17 of 8,000 characters" {
		t.Errorf("a board read on request measures its post against its own room: %v", got)
	}

	markBulletinRead(db, board(), "wren")
	deleteBulletin(db, "disk")
	if keys := db.Keys(bulletinReadTable); len(keys) != 0 {
		t.Errorf("deleting the board left its reads: %v", keys)
	}
}

// A monitor is not made twice for an agent that already has what it finds: a
// monitor of the owner's checks the same source and posts to a board the
// agent follows, so the second is refused and names the first; force makes
// it anyway, and an agent that follows no such board is not stopped.
func TestAMonitorIsNotMadeTwiceForABoardsFollower(t *testing.T) {
	root := &DBase{Store: kvlite.MemStore()}
	prevRoot, prevBase := RootDB, orchestrateBaseDB
	RootDB, orchestrateBaseDB = root, root.Bucket("orchestrate")
	t.Cleanup(func() { RootDB, orchestrateBaseDB = prevRoot, prevBase })
	udb := UserDB(orchestrateBaseDB, "u")
	saveBulletin(udb, bulletinBoard{Name: "status", Reading: bulletinReadOnRequest})
	keeper, _ := saveAgent(udb, AgentRecord{Owner: "u", Name: "Keeper", OrchestratorPrompt: "p"})
	wren, _ := saveAgent(udb, AgentRecord{Owner: "u", Name: "Wren", OrchestratorPrompt: "p", Bulletins: []string{"status"}})
	other, _ := saveAgent(udb, AgentRecord{Owner: "u", Name: "Other", OrchestratorPrompt: "p"})
	SaveEventMonitor(RootDB, EventMonitor{Name: "site-up", Owner: "u", Kind: EventKindHTTP, URL: "https://status.example.com/health",
		CompareOp: "!=", Threshold: "200", IntervalSeconds: 900, Notify: monitorNotifyBulletin, Bulletin: "status", WakeAgent: keeper.ID})

	args := map[string]any{"name": "site-up-2", "kind": "http_poll", "url": "https://status.example.com/health", "compare_op": "!=", "threshold": "200"}
	tool := createEventMonitorToolDef(nil, "u", wren.ID)
	_, err := tool.Handler(context.Background(), args)
	if err == nil || !strings.Contains(err.Error(), `"site-up"`) || !strings.Contains(err.Error(), `board "status"`) || !strings.Contains(err.Error(), "action=\"read\"") {
		t.Fatalf("a follower of the board made the same check again: %v", err)
	}
	if _, found := GetEventMonitor(RootDB, "u", "site-up-2"); found {
		t.Error("the refused monitor was saved")
	}
	// The same holds for a watch (refused before its tool is ever run) and a
	// poll.
	SaveEventMonitor(RootDB, EventMonitor{Name: "df-watch", Owner: "u", Kind: EventKindWatch, ToolName: "df_report",
		IntervalSeconds: 600, Notify: monitorNotifyBulletin, Bulletin: "status", WakeAgent: keeper.ID})
	if _, err := tool.Handler(context.Background(), map[string]any{"name": "df-2", "kind": "watch", "tool_name": "df_report"}); err == nil || !strings.Contains(err.Error(), `"df-watch"`) {
		t.Errorf("a follower of the board made the same watch again: %v", err)
	}
	SaveEventMonitor(RootDB, EventMonitor{Name: "backup-done", Owner: "u", Kind: EventKindPoll, CheckAgent: wren.ID, Check: "Has the backup finished?",
		IntervalSeconds: 600, Notify: monitorNotifyBulletin, Bulletin: "status", WakeAgent: keeper.ID})
	if _, err := tool.Handler(context.Background(), map[string]any{"name": "backup-2", "kind": "poll", "check_agent": "Wren", "check": "Has the backup finished?"}); err == nil || !strings.Contains(err.Error(), `"backup-done"`) {
		t.Errorf("a follower of the board made the same poll again: %v", err)
	}
	m := EventMonitor{Name: "site-up-2", Owner: "u", Kind: EventKindHTTP, URL: "https://status.example.com/health", CompareOp: "!=", Threshold: "200", WakeAgent: wren.ID}
	if why := followedBoardDuplicate("u", m, map[string]any{"force": true}); why != "" {
		t.Errorf("force did not make it: %s", why)
	}
	m.WakeAgent = other.ID
	if why := followedBoardDuplicate("u", m, map[string]any{}); why != "" {
		t.Errorf("an agent following no such board was stopped: %s", why)
	}
	m.URL = "https://status.example.com/other"
	m.WakeAgent = wren.ID
	if why := followedBoardDuplicate("u", m, map[string]any{}); why != "" {
		t.Errorf("a different check was stopped: %s", why)
	}
}

// A board's reading is set from its settings, and one holding a post longer
// than a board read every turn holds is not switched back to every turn.
func TestABoardsReadingIsItsSetting(t *testing.T) {
	app, req, _ := authedApp(t)
	udb := UserDB(app.DB, "alice")
	do := func(r *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		routed(app)(w, r)
		return w
	}
	if w := do(req("POST", "/api/bulletins", map[string]any{"name": "disk", "reading": "request"})); w.Code != 200 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if b, _ := loadBulletin(udb, "disk"); !b.onRequest() {
		t.Fatal("a board made to be read on request is read every turn")
	}
	postBulletin(udb, "disk", strings.Repeat("z", maxBulletinChars+10), "bot")
	if w := do(req("POST", "/api/bulletins/disk", map[string]any{"reading": "turn"})); w.Code != http.StatusBadRequest {
		t.Errorf("a long post was put back on every turn: %d %s", w.Code, w.Body)
	}
	clearBulletin(udb, "disk", "alice")
	if w := do(req("POST", "/api/bulletins/disk", map[string]any{"reading": "turn"})); w.Code != 200 {
		t.Fatalf("switching an empty board back: %d %s", w.Code, w.Body)
	}
	if b, _ := loadBulletin(udb, "disk"); b.onRequest() {
		t.Error("the board is still read on request")
	}
	var got map[string]any
	json.Unmarshal(do(req("GET", "/api/bulletins/disk", nil)).Body.Bytes(), &got)
	if got["reading"] != "turn" {
		t.Errorf("the settings form reads %v", got["reading"])
	}
}
