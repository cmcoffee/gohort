package orchestrate

import (
	"sort"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

func grantDB(t *testing.T) Database {
	t.Helper()
	return UserDB(&DBase{Store: kvlite.MemStore()}, "u")
}

// The reason the whole mechanism exists: the second build in an
// edit-build-fix loop must not ask the question the first one already
// answered.
func TestAGrantAnswersTheNextCallSilently(t *testing.T) {
	udb := grantDB(t)
	saveToolGrant(udb, ToolGrant{Scope: "proj-1", Tool: "run", Prefix: "go build"})

	if _, ok := findToolGrant(udb, "proj-1", "run", "go build ./..."); !ok {
		t.Fatal("the command the grant was made for still asks")
	}
	// The point of a prefix over an exact match: the next iteration is
	// rarely the identical command.
	if _, ok := findToolGrant(udb, "proj-1", "run", "go build ./apps/anvil/"); !ok {
		t.Fatal("a sibling command under the same verb still asks")
	}
	if _, ok := findToolGrant(udb, "proj-1", "run", "go test ./..."); ok {
		t.Fatal("a grant for one verb covered a different one")
	}
}

// A grant is scoped, and a scope is the app's way of saying "these are not the
// same situation". Allowing a build in a throwaway checkout must not allow one
// in the tree the server runs from.
func TestGrantsDoNotCrossScopes(t *testing.T) {
	udb := grantDB(t)
	saveToolGrant(udb, ToolGrant{Scope: "sandbox", Tool: "run", Prefix: "go build"})

	if _, ok := findToolGrant(udb, "sandbox", "run", "go build ./..."); !ok {
		t.Fatal("the granting scope does not honor its own grant")
	}
	if _, ok := findToolGrant(udb, "the-real-tree", "run", "go build ./..."); ok {
		t.Fatal("a grant leaked into another scope")
	}
}

// A chained command must not be answered by a grant made for its first
// clause. This is the same property core pins, checked here through the
// STORE, because that is the path a real call takes.
func TestChainedCommandIsNotCoveredByAGrant(t *testing.T) {
	udb := grantDB(t)
	saveToolGrant(udb, ToolGrant{Scope: "proj-1", Tool: "run", Prefix: "go build"})

	if _, ok := findToolGrant(udb, "proj-1", "run", "go build ./... ; rm -rf /"); ok {
		t.Fatal("a chained command rode in on a grant for its first clause")
	}
}

// A tool-wide grant (no prefix) covers the tool within its scope — correct
// only for a tool with no varying argument, which is why the prefix-less form
// exists at all.
func TestToolWideGrantCoversTheTool(t *testing.T) {
	udb := grantDB(t)
	saveToolGrant(udb, ToolGrant{Scope: "proj-1", Tool: "build"})

	if _, ok := findToolGrant(udb, "proj-1", "build", ""); !ok {
		t.Fatal("a tool-wide grant does not cover its own tool")
	}
	if _, ok := findToolGrant(udb, "proj-1", "deploy", ""); ok {
		t.Fatal("a tool-wide grant covered a different tool")
	}
}

// Clicking "always" twice on the same command should leave ONE entry saying
// what you allowed. A list that repeats itself is one nobody audits.
func TestSavingAbsorbsRedundantGrants(t *testing.T) {
	udb := grantDB(t)
	saveToolGrant(udb, ToolGrant{Scope: "p", Tool: "run", Prefix: "go build"})
	saveToolGrant(udb, ToolGrant{Scope: "p", Tool: "run", Prefix: "go build"})
	if got := len(listToolGrants(udb, "p")); got != 1 {
		t.Fatalf("the same grant twice left %d entries, want 1", got)
	}

	// A BROADER grant absorbs the narrower ones it makes unreachable —
	// otherwise the manager shows entries that can never be the reason a
	// call went through.
	saveToolGrant(udb, ToolGrant{Scope: "p", Tool: "run", Prefix: "go build extra"})
	saveToolGrant(udb, ToolGrant{Scope: "p", Tool: "run", Prefix: "go"})
	got := listToolGrants(udb, "p")
	if len(got) != 1 || got[0].Prefix != "go" {
		t.Fatalf("a broader grant did not absorb its narrower ones: %+v", got)
	}

	// A tool-wide grant absorbs every prefix under it.
	saveToolGrant(udb, ToolGrant{Scope: "p", Tool: "run"})
	if got := listToolGrants(udb, "p"); len(got) != 1 || got[0].Prefix != "" {
		t.Fatalf("a tool-wide grant did not absorb its prefixes: %+v", got)
	}
}

// Revoking has to actually stop answering calls — a Permissions screen whose
// Revoke button leaves the grant in force is worse than no screen.
func TestRevokeStopsAnsweringCalls(t *testing.T) {
	udb := grantDB(t)
	g := saveToolGrant(udb, ToolGrant{Scope: "p", Tool: "run", Prefix: "go build"})
	if _, ok := findToolGrant(udb, "p", "run", "go build ./..."); !ok {
		t.Fatal("the grant never took effect")
	}
	if !deleteToolGrant(udb, g.ID) {
		t.Fatal("revoke reported failure")
	}
	if _, ok := findToolGrant(udb, "p", "run", "go build ./..."); ok {
		t.Fatal("a revoked grant still answers calls")
	}
}

// The confirm hook reads its grant argument back out of the rendered argument
// preview, so a value it cannot find must yield "" — which makes the call
// ungrantable and therefore asked about, the safe direction for a failed parse.
func TestArgFromPreview(t *testing.T) {
	preview := "command: go build ./...\npath: main.go"
	if got := argFromPreview(preview, "command"); got != "go build ./..." {
		t.Errorf("command = %q", got)
	}
	if got := argFromPreview(preview, "path"); got != "main.go" {
		t.Errorf("path = %q", got)
	}
	if got := argFromPreview(preview, "absent"); got != "" {
		t.Errorf("a missing argument yielded %q, want empty", got)
	}
	if got := argFromPreview(preview, ""); got != "" {
		t.Errorf("an unnamed argument yielded %q, want empty", got)
	}
}

// A chained line runs unasked when every command in it is covered, as Claude
// Code checks one; a cd needs no grant of its own. One part not covered, a
// part only the first clause's grant reaches, or a line that cannot be split
// with certainty, and it is asked about.
func TestAChainedLineIsAnsweredWhenEveryPartIs(t *testing.T) {
	udb := grantDB(t)
	saveToolGrant(udb, ToolGrant{Scope: "p", Tool: "run", Prefix: "go test"})
	saveToolGrant(udb, ToolGrant{Scope: "p", Tool: "run", Prefix: "tail"})

	g, ok := compoundGrant(udb, "p", "run", "cd sub && go test ./... 2>&1 | tail -20")
	if !ok || g.Prefix != "go test, tail" {
		t.Fatalf("a line of granted commands asked: %+v %v", g, ok)
	}
	for _, cmd := range []string{
		"go test ./... ; rm -rf /",
		"go test ./... | grep FAIL",
		"go test $(ls) | tail",
		"cd sub",
		"cd sub && cd other",
		"go test ./... | tail > out.txt",
	} {
		if g, ok := compoundGrant(udb, "p", "run", cmd); ok {
			t.Errorf("%q ran on %q", cmd, g.Prefix)
		}
	}
	if _, ok := compoundGrant(udb, "elsewhere", "run", "go test ./... | tail"); ok {
		t.Error("a chained line crossed scopes")
	}
}

// "Always" on a chained line's card remembers each command in it, so the next
// line built of them runs unasked, as Claude Code's does.
func TestAlwaysOnAChainedLineRemembersEachPart(t *testing.T) {
	udb := grantDB(t)
	turn := &chatTurn{user: "chainer", udb: udb, sse: &sseWriter{live: &syncBuf{}}}
	spec := &ToolConfirmation{Prompt: "Run a command?", Scope: "p", GrantArg: "command"}
	done := answerNextCard("chainer", "always")
	if !turn.confirmAppToolCall("run", spec, "command: cd sub && go build ./... 2>&1 | head -40") {
		t.Fatal("the card was not allowed")
	}
	<-done
	var prefixes []string
	for _, g := range listToolGrants(udb, "p") {
		prefixes = append(prefixes, g.Prefix)
	}
	sort.Strings(prefixes)
	if strings.Join(prefixes, ",") != "go build,head" {
		t.Fatalf("remembered %q", prefixes)
	}
	// The next line of the same commands asks nothing: no card is answered,
	// and it is allowed.
	if !turn.confirmAppToolCall("run", spec, "command: go build ./cmd/... | head -5") {
		t.Error("a line of remembered commands asked again")
	}
}

// A chained line splits into the commands it runs, so each can be checked
// against a grant; anything that cannot be split with certainty is not split
// at all, and is asked about whole.
func TestACompoundCommandSplitsIntoWhatItRuns(t *testing.T) {
	for cmd, want := range map[string][]string{
		"go build ./...":                               {"go build ./..."},
		"cd sub && go test ./...":                      {"cd sub", "go test ./..."},
		"go build ./... 2>&1 | head -50":               {"go build ./...", "head -50"},
		"go vet ./... ; go test ./... >/dev/null 2>&1": {"go vet ./...", "go test ./..."},
		"ls 2> /dev/null || echo none":                 {"ls", "echo none"},
		"grep -rn 'a|b' .":                             {"grep -rn 'a|b' ."},
		"ls > /dev/null; rm -rf /":                     {"ls", "rm -rf /"},
		// A backslash makes the next character text, as the shell reads it.
		"echo a\\;b": {"echo a\\;b"},
		`grep -n "API\.\|apiFetch" src/App.js | head`: {`grep -n "API\.\|apiFetch" src/App.js`, "head"},
		"grep foo\\|bar x.txt":                        {"grep foo\\|bar x.txt"},
	} {
		got, ok := commandParts(cmd)
		if !ok || strings.Join(got, "\x00") != strings.Join(want, "\x00") {
			t.Errorf("%q: %q %v, want %q", cmd, got, ok, want)
		}
	}
	for _, cmd := range []string{
		"go build $(cat x)", "echo `id`", "echo \"$HOME\"", "go build > out.txt", "cat < secrets",
		"sleep 5 &", "(cd x; make)", "{ ls; }", "go build;", "&& ls", "a 'unclosed", "ls\nrm -rf x",
		"ls >/dev/nullx", "ls >> log.txt", "", "rm -rf $HOME", "go test ./... | tail -n $N",
		// A line continued with a backslash, and $ or a backtick a backslash
		// in double quotes does not reach.
		"ls \\\nrm -rf x", "ls a\\", `echo "\\$(id)"`, `echo "a\" $(id)"`,
	} {
		if got, ok := commandParts(cmd); ok {
			t.Errorf("%q split as %q; it should be asked about whole", cmd, got)
		}
	}
}

// A card for a chained line offers to remember each part's verb, once each,
// with a cd needing none; a part no grant can describe offers nothing.
func TestACompoundCommandOffersEachPartsPrefix(t *testing.T) {
	if got := grantPrefixesFor("cd sub && go test ./... 2>&1 | tail -20"); strings.Join(got, ",") != "go test,tail" {
		t.Errorf("prefixes: %q", got)
	}
	if got := grantPrefixesFor("go build ./... && go build ./cmd/..."); strings.Join(got, ",") != "go build" {
		t.Errorf("a verb named twice: %q", got)
	}
	if got := grantPrefixesFor("grep -rn 'a|b' . | head"); got != nil {
		t.Errorf("a part with a quoted separator was offered: %q", got)
	}
	if got := grantPrefixesFor("go build $(x)"); got != nil {
		t.Errorf("a substitution was offered: %q", got)
	}
	if !isDirChange("cd sub") || !isDirChange("cd") || isDirChange("cd a b") || isDirChange("cdx") {
		t.Error("isDirChange")
	}
}

// A line that only looks around runs unasked where the tool allows it, as
// Claude Code's does: Anvil asked about every ls and cat. Anything that can
// write, run a program, or read outside the folder is still asked about.
func TestALineThatOnlyReadsRunsUnasked(t *testing.T) {
	// sed reads when its script only prints or edits the stream (not w, r,
	// e, -i or -f), uniq with one file, and git's status, log, diff and
	// show, which Claude Code also runs unasked.
	for cmd, want := range map[string]bool{
		"ls node_modules":                              true,
		"ls -la build | head -20":                      true,
		"cd bundler && cat package.json":               true,
		"grep -rn 'useState' src 2>&1 | wc -l":         true,
		"find . -name '*.js' | sort":                   true,
		"node -v":                                      true,
		"npm ls react":                                 true,
		"which esbuild":                                true,
		"rg foo src 2>/dev/null":                       true,
		"cd sub":                                       false, // nothing read: the cd alone
		"npm i esbuild":                                false,
		"ls > out.txt":                                 false,
		"cat package.json | tee copy.json":             false,
		"find . -name x -delete":                       false,
		"find . '-delete'":                             false,
		"find . -exec rm":                              false,
		"sort -o out.txt in.txt":                       false,
		"sort -oout.txt in.txt":                        false,
		"rg --pre ./x foo":                             false,
		"cat /etc/passwd":                              false,
		"cat ~/.ssh/id_rsa":                            false,
		"cat ../other/secret":                          false,
		"grep --file=/etc/x foo":                       false,
		"ls $(echo x)":                                 false,
		"git status":                                   true,
		"git diff --stat HEAD~1":                       true,
		"git diff --output=x.patch":                    false,
		"git commit -m x":                              false,
		"git -c core.pager=x log":                      false,
		"sed -n 1,5p a.js":                             true,
		"sed -n '1546,1606p' src/App.js | cut -c1-400": true,
		"sed -n '/useEffect/,/^}/p' src/App.js":        true,
		"sed 's/foo/bar/g' a.js":                       true,
		"sed -n '$p;1p' a.js":                          true,
		"sed -i 's/a/b/' a.js":                         false,
		"sed -n 'w out.txt' a.js":                      false,
		"sed 's/a/b/w out.txt' a.js":                   false,
		"sed 's/a/id/e' a.js":                          false,
		"sed -n 'r /etc/passwd' a.js":                  false,
		"sed -f script.sed a.js":                       false,
		"sed -n 1p /etc/passwd":                        false,
		"grep -o 'fetch(x' src/App.js | sort | uniq -c | head": true,
		"uniq a.txt":       true,
		"uniq a.txt b.txt": false,
		`grep -n "API\\.\\|apiFetch" src/App.js | head`: true,
		"node build.js": false,
		"./ls":          false,
		"ls & rm -rf x": false,
	} {
		if got := readOnlyLine(cmd); got != want {
			t.Errorf("readOnlyLine(%q) = %v, want %v", cmd, got, want)
		}
	}

	udb := grantDB(t)
	turn := &chatTurn{user: "looker", udb: udb, sse: &sseWriter{live: &syncBuf{}}}
	spec := &ToolConfirmation{Prompt: "Run a command?", Scope: "p", GrantArg: "command", ReadsRunUnasked: true}
	ran := make(chan bool, 1)
	go func() { ran <- turn.confirmAppToolCall("run", spec, "command: ls node_modules | head") }()
	select {
	case ok := <-ran:
		if !ok {
			t.Error("a look around was refused")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a look around asked")
	}
	// Without the tool's leave, the same line is asked about.
	done := answerNextCard("looker", "deny")
	if turn.confirmAppToolCall("run", &ToolConfirmation{Prompt: "Run a command?", Scope: "p", GrantArg: "command"}, "command: ls node_modules") {
		t.Error("a tool that did not allow it ran a read unasked")
	}
	<-done
}

// A value's later lines are read with it, and one the summary cut short is
// not read at all: a gate that read only the first line ran "ls" with a
// command on its next line as a look around.
func TestArgFromPreviewReadsTheWholeValue(t *testing.T) {
	preview := "command: ls\n  rm -rf x\n  path: a\npath: main.go"
	if got := argFromPreview(preview, "command"); got != "ls\nrm -rf x\npath: a" {
		t.Errorf("command = %q", got)
	}
	if got := argFromPreview(preview, "path"); got != "main.go" {
		t.Errorf("a value's line was read as an argument: path = %q", got)
	}
	if got := argFromPreview("command: go build ./...\n  "+ConfirmArgCut, "command"); got != "" {
		t.Errorf("a cut value was read: %q", got)
	}

	udb := grantDB(t)
	turn := &chatTurn{user: "twoliner", udb: udb, sse: &sseWriter{live: &syncBuf{}}}
	spec := &ToolConfirmation{Prompt: "Run a command?", Scope: "p", GrantArg: "command", ReadsRunUnasked: true}
	done := answerNextCard("twoliner", "deny")
	if turn.confirmAppToolCall("run", spec, "command: ls\n  rm -rf x") {
		t.Error("a look around with a command on its next line ran unasked")
	}
	<-done
}

// A command reading a quoted heredoc is checked as its first line, the
// heredoc being text it reads; anything the shell would read otherwise is
// left whole, and asked about.
func TestAHeredocIsCheckedAsItsCommand(t *testing.T) {
	for cmd, want := range map[string]string{
		"python3 - <<'EOF'\nimport x\nprint(1)\nEOF":       "python3 -",
		"cd sub && python3 - <<\"PY\"\nprint($HOME)\nPY\n": "cd sub && python3 -",
		"cat <<-'END' | head\n\tline\n\tEND":               "cat | head",
	} {
		if got, ok := heredocHead(cmd); !ok || got != want {
			t.Errorf("heredocHead(%q) = %q %v, want %q", cmd, got, ok, want)
		}
	}
	for _, cmd := range []string{
		"python3 - <<EOF\n$(rm -rf x)\nEOF",          // unquoted: its lines expand
		"python3 - <<'EOF'\nprint(1)\nEOF\nrm -rf x", // a line after the end runs
		"echo \"<<'X'\"\nrm -rf x\nX",                // the marker is in quotes
		"python3 - <<'EOF'\nprint(1)\nEOF2",          // never ended
		"python3 - <<'A' <<'B'\nA\nB",                // two
		"cat <<<'EOF'\nEOF",                          // a here-string
		"python3 x.py",                               // one line
	} {
		if _, ok := heredocHead(cmd); ok {
			t.Errorf("%q was read as a heredoc", cmd)
		}
	}

	udb := grantDB(t)
	turn := &chatTurn{user: "porter", udb: udb, sse: &sseWriter{live: &syncBuf{}}}
	spec := &ToolConfirmation{Prompt: "Run a command?", Scope: "p", GrantArg: "command", ReadsRunUnasked: true}
	done := answerNextCard("porter", "always")
	if !turn.confirmAppToolCall("run", spec, "command: python3 - <<'EOF'\n  print(1)\n  EOF") {
		t.Fatal("the card was not allowed")
	}
	<-done
	if gs := listToolGrants(udb, "p"); len(gs) != 1 || gs[0].Prefix != "python3" {
		t.Fatalf("remembered %+v", gs)
	}
	ran := make(chan bool, 1)
	go func() { ran <- turn.confirmAppToolCall("run", spec, "command: python3 - <<'EOF'\n  print(2)\n  EOF") }()
	select {
	case ok := <-ran:
		if !ok {
			t.Error("a granted heredoc was refused")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a heredoc to a granted command asked")
	}
	// Never a look around: its text may be the script the command runs.
	done = answerNextCard("porter", "deny")
	if turn.confirmAppToolCall("run", spec, "command: sed -n -f /dev/stdin a.txt <<'EOF'\n  w out.txt\n  EOF") {
		t.Error("a heredoc ran unasked as a look around")
	}
	<-done
}

// An app tool's card offers Allow for this session, which covers its later
// calls in the conversation, a line no grant could cover included; another
// conversation asks again.
func TestAnAppToolCardAllowsForTheSession(t *testing.T) {
	udb := grantDB(t)
	turn := func(conv string) *chatTurn {
		return &chatTurn{user: "sessioner", udb: udb, sse: &sseWriter{live: &syncBuf{}}, askConversation: conv}
	}
	spec := &ToolConfirmation{Prompt: "Run a command?", Scope: "p", GrantArg: "command"}
	done := answerNextCard("sessioner", "session")
	if !turn("c1").confirmAppToolCall("run", spec, "command: find . -name __pycache__ -exec rm -rf {} +") {
		t.Fatal("the card was not allowed")
	}
	<-done
	ran := make(chan bool, 1)
	go func() { ran <- turn("c1").confirmAppToolCall("run", spec, "command: rm -rf $(ls)") }()
	select {
	case ok := <-ran:
		if !ok {
			t.Error("a call allowed for the session was refused")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a call allowed for the session asked again")
	}
	done = answerNextCard("sessioner", "deny")
	if turn("c2").confirmAppToolCall("run", spec, "command: ls") {
		t.Error("another conversation was covered")
	}
	<-done
	never := &ToolConfirmation{Prompt: "Wipe it?", Scope: "p", NeverRemember: true}
	done = answerNextCard("sessioner", "session")
	turn("c1").confirmAppToolCall("wipe", never, "")
	<-done
	done = answerNextCard("sessioner", "deny")
	if turn("c1").confirmAppToolCall("wipe", never, "") {
		t.Error("a tool that never lets a yes be remembered was allowed for the session")
	}
	<-done
}
