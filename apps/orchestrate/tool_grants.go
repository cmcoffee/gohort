// Standing answers to a confirmation: what the user allowed, and how narrowly.
//
// A grant is created by one click on an approval card ("Always allow ...") and
// consulted before every later escalation. It lives in the granting user's own
// store, so one person's standing yes is never another's.
//
// The shape is deliberately small. A grant names a scope, a tool, and — where
// the tool has a varying argument — a prefix of it. There is no wildcard
// syntax, no allow-everything entry, and no way to write one by hand from the
// browser: the only thing that mints a grant is a user answering a card that
// showed them the actual call. That is what keeps "what did I agree to" a
// question with a readable answer.
//
// See core.ToolConfirmation and core.CommandIsGrantable for the matching rules
// and, in particular, for why a chained shell command can never match one.
package orchestrate

import (
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

// toolGrantTable holds ToolGrant records in the granting user's own store.
const toolGrantTable = "tool_grants"

// ToolGrant is one standing approval.
type ToolGrant struct {
	ID string `json:"id"`
	// Scope is the app-supplied namespace the grant applies within (a
	// project id, a workspace). A grant never applies outside it.
	Scope string `json:"scope"`
	// Tool is the tool name the grant covers.
	Tool string `json:"tool"`
	// Prefix, when set, narrows the grant to calls whose granted argument
	// starts with it. Empty covers the tool outright within the scope.
	Prefix string `json:"prefix,omitempty"`
	// Label is what the card said the user was allowing, kept verbatim so
	// the manager screen can show them the sentence they agreed to rather
	// than a reconstruction of it.
	Label string    `json:"label,omitempty"`
	At    time.Time `json:"at"`
}

// covers reports whether this grant answers a call.
func (g ToolGrant) covers(scope, tool, argValue string) bool {
	if g.Scope != scope || g.Tool != tool {
		return false
	}
	if g.Prefix == "" {
		return true
	}
	return CommandMatchesPrefix(argValue, g.Prefix)
}

// listToolGrants returns a user's grants, newest first. A blank scope lists
// every scope, for the manager screen.
func listToolGrants(udb Database, scope string) []ToolGrant {
	out := []ToolGrant{}
	if udb == nil {
		return out
	}
	for _, id := range udb.Keys(toolGrantTable) {
		var g ToolGrant
		if !udb.Get(toolGrantTable, id, &g) {
			continue
		}
		if scope != "" && g.Scope != scope {
			continue
		}
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return out
}

// findToolGrant returns the grant covering this call, if the user has one.
func findToolGrant(udb Database, scope, tool, argValue string) (ToolGrant, bool) {
	for _, g := range listToolGrants(udb, scope) {
		if g.covers(scope, tool, argValue) {
			return g, true
		}
	}
	return ToolGrant{}, false
}

// commandParts splits a command line chained with &&, ||, ; or | into the
// simple commands it runs, so each can be checked against a grant the way
// Claude Code checks a compound command: the line runs unasked only when every
// part is allowed. False when the line cannot be split with certainty, and
// then it is asked about whole, as before:
//
//   - command or process substitution, variables, subshells or grouping
//     ($, backticks, parentheses), a line continued with a backslash, a
//     newline, or a lone & sending a command to the background (a backslash
//     before anything else makes it text, as the shell reads it);
//   - a redirect, except 2>&1 (and its kin) and one to /dev/null, which only
//     move or drop output;
//   - an unclosed quote.
//
// Quoted text is passed through with its quotes, so a part with a separator
// inside quotes ("a|b") is a part no grant matches (CommandIsGrantable) and is
// asked about. A single command comes back as one part.
func commandParts(cmd string) ([]string, bool) {
	var parts []string
	var cur strings.Builder
	end := func() bool {
		p := strings.Join(strings.Fields(cur.String()), " ")
		cur.Reset()
		if p == "" {
			return false
		}
		parts = append(parts, p)
		return true
	}
	rs := []rune(strings.TrimSpace(cmd))
	quote := rune(0)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		if quote != 0 {
			// In double quotes a backslash and what follows are text, as
			// the shell reads them ("API\.\|apiFetch" in a grep); only
			// one before a newline continues the line. An unescaped $ or
			// backtick still expands, and is refused.
			if quote == '"' && r == '\\' {
				if i+1 >= len(rs) || rs[i+1] == '\n' || rs[i+1] == '\r' {
					return nil, false
				}
				cur.WriteRune(r)
				cur.WriteRune(rs[i+1])
				i++
				continue
			}
			if r == quote {
				quote = 0
			} else if quote == '"' && (r == '$' || r == '`') {
				return nil, false
			}
			cur.WriteRune(r)
			continue
		}
		// Outside quotes a backslash makes the next character text (grep
		// foo\|bar), so it cannot chain, redirect or expand; one before a
		// newline continues the line, which is refused.
		if r == '\\' {
			if i+1 >= len(rs) || rs[i+1] == '\n' || rs[i+1] == '\r' {
				return nil, false
			}
			cur.WriteRune(r)
			cur.WriteRune(rs[i+1])
			i++
			continue
		}
		next := rune(0)
		if i+1 < len(rs) {
			next = rs[i+1]
		}
		switch {
		case r == '\'' || r == '"':
			quote = r
			cur.WriteRune(r)
		case r == '$' || r == '`' || r == '(' || r == ')' || r == '\n' || r == '\r' || r == '{' || r == '}':
			return nil, false
		case r == ';':
			if !end() {
				return nil, false
			}
		case (r == '&' && next == '&') || (r == '|' && next == '|'):
			if !end() {
				return nil, false
			}
			i++
		case r == '|':
			if !end() {
				return nil, false
			}
		case r == '&' && next == '>', r == '>', r == '<', r >= '0' && r <= '9' && (next == '>' || next == '<') && (i == 0 || rs[i-1] == ' '):
			n := harmlessRedirect(rs[i:])
			if n == 0 {
				return nil, false
			}
			i += n - 1
			cur.WriteRune(' ')
		case r == '&':
			return nil, false
		default:
			cur.WriteRune(r)
		}
	}
	if quote != 0 || !end() {
		return nil, false
	}
	return parts, true
}

// harmlessRedirect is how many runes at the start of rs make a redirect that
// only moves or drops output (2>&1, >&2, >/dev/null, 2>/dev/null,
// &>/dev/null, </dev/null), or 0 for any other.
func harmlessRedirect(rs []rune) int {
	s := string(rs)
	for _, p := range []string{"&>", "2>>", "1>>", "2>", "1>", ">>", ">", "<"} {
		if !strings.HasPrefix(s, p) {
			continue
		}
		rest := s[len(p):]
		if strings.HasPrefix(p, "2") || strings.HasPrefix(p, "1") || p == ">" {
			if strings.HasPrefix(rest, "&1") || strings.HasPrefix(rest, "&2") {
				return len([]rune(p)) + 2
			}
		}
		trimmed := strings.TrimLeft(rest, " ")
		if strings.HasPrefix(trimmed, "/dev/null") {
			after := trimmed[len("/dev/null"):]
			if after == "" || strings.HasPrefix(after, " ") || strings.HasPrefix(after, ";") || strings.HasPrefix(after, "|") || strings.HasPrefix(after, "&") {
				return len([]rune(p)) + (len(rest) - len(trimmed)) + len("/dev/null")
			}
		}
		return 0
	}
	return 0
}

// readOnlyLine reports whether a command line only reads: it splits with
// certainty (commandParts), and every part is a cd or a command that reads
// (readOnlyCommand). Such a line runs unasked where the tool allows it
// (ToolConfirmation.ReadsRunUnasked).
func readOnlyLine(cmd string) bool {
	parts, ok := commandParts(cmd)
	if !ok {
		return false
	}
	read := false
	for _, p := range parts {
		if isDirChange(p) {
			continue
		}
		if !readOnlyCommand(p) {
			return false
		}
		read = true
	}
	return read
}

// readCommands are programs that only read or print, whatever they are given,
// apart from the flags in readCommandWrites. Not sed, awk, tee, uniq or xargs:
// each can write a file or run a command.
var readCommands = map[string]bool{
	"ls": true, "cat": true, "head": true, "tail": true, "wc": true, "grep": true,
	"egrep": true, "fgrep": true, "rg": true, "find": true, "which": true, "file": true,
	"stat": true, "du": true, "df": true, "tree": true, "pwd": true, "echo": true,
	"diff": true, "cmp": true, "cut": true, "tr": true, "sort": true, "basename": true,
	"dirname": true, "realpath": true, "readlink": true, "date": true, "jq": true,
	"od": true, "xxd": true, "hexdump": true, "nl": true, "column": true, "true": true,
	"printf": true, "test": true, "[": true, "tac": true, "rev": true, "fold": true,
	"expand": true, "md5sum": true, "sha1sum": true, "sha256sum": true, "shasum": true,
	"uniq": true, "sed": true,
}

// readCommandWrites are the flags that make a reading program write or run
// something: find's actions, sort's output file, ripgrep's preprocessor.
var readCommandWrites = map[string][]string{
	"find": {"-exec", "-execdir", "-ok", "-okdir", "-delete", "-fprint", "-fprint0", "-fprintf", "-fls"},
	"sort": {"-o", "--output"},
	"rg":   {"--pre", "--pre-glob"},
	"git":  {"--output", "--ext-diff"},
}

// readSubcommands are the verbs of a program with subcommands that only read.
// git's include status and diff, which a project's own git config can make
// run a program, as Claude Code allows them: in a sandbox that writes only in
// the project, that program can do no more than a command already allowed
// there.
var readSubcommands = map[string]map[string]bool{
	"git": {"status": true, "log": true, "diff": true, "show": true, "ls-files": true, "rev-parse": true, "blame": true},
	"npm": {"ls": true, "list": true, "view": true, "outdated": true},
	"pip": {"list": true, "show": true, "freeze": true}, "pip3": {"list": true, "show": true, "freeze": true},
}

// versionPrograms answer a version flag and nothing more.
var versionPrograms = map[string]bool{
	"node": true, "npm": true, "npx": true, "pnpm": true, "yarn": true, "bun": true,
	"deno": true, "python": true, "python3": true, "pip": true, "pip3": true, "go": true,
	"git": true, "cargo": true, "rustc": true, "java": true, "javac": true, "ruby": true,
	"php": true, "tsc": true, "esbuild": true, "make": true, "gcc": true, "cc": true,
}

// readOnlyCommand reports whether one simple command only reads, and only
// inside the folder it runs in: no argument names an absolute path, a home
// path or a parent folder. Quotes are taken off as the shell would (the
// split refused anything they could hide), so a quoted flag is still seen.
func readOnlyCommand(part string) bool {
	f := shellWords(part)
	if len(f) == 0 {
		return false
	}
	prog := f[0]
	// sed's script is text, not a path: checked as a script, and only its
	// files held to the folder.
	if prog == "sed" {
		files, ok := sedReadOnly(f[1:])
		return ok && insideFolder(files)
	}
	if !insideFolder(f[1:]) {
		return false
	}
	// uniq writes its second file name; with one or none it only prints.
	if prog == "uniq" {
		n := 0
		for _, a := range f[1:] {
			if !strings.HasPrefix(a, "-") {
				n++
			}
		}
		if n > 1 {
			return false
		}
	}
	if len(f) == 2 && versionPrograms[prog] {
		switch f[1] {
		case "--version", "-v", "-V", "version":
			return true
		}
	}
	if verbs, ok := readSubcommands[prog]; ok {
		if len(f) < 2 || !verbs[f[1]] {
			return false
		}
		for _, a := range f[2:] {
			for _, w := range readCommandWrites[prog] {
				if a == w || strings.HasPrefix(a, w+"=") {
					return false
				}
			}
		}
		return true
	}
	if !readCommands[prog] {
		return false
	}
	for _, a := range f[1:] {
		for _, w := range readCommandWrites[prog] {
			if a == w || strings.HasPrefix(a, w+"=") || (w == "-o" && strings.HasPrefix(a, "-o")) {
				return false
			}
		}
	}
	return true
}

// insideFolder reports whether no argument names an absolute path, a home
// path or a parent folder.
func insideFolder(args []string) bool {
	for _, a := range args {
		if strings.HasPrefix(a, "/") || strings.HasPrefix(a, "~") || strings.Contains(a, "..") ||
			strings.Contains(a, "=/") || strings.Contains(a, "=~") {
			return false
		}
	}
	return true
}

// shellWords splits one simple command into its words as the shell would,
// quotes taken off and quoted spaces kept, so a quoted flag is still seen and
// a quoted sed script is one word. Nil when a quote is left open. (The split
// into parts has already refused what quotes could hide: $, backticks and
// backslashes outside single quotes.)
func shellWords(part string) []string {
	var out []string
	var cur strings.Builder
	in, quote := false, rune(0)
	rs := []rune(part)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case r == '\\' && quote != '\'' && i+1 < len(rs):
			// The shell's escape: outside quotes the next character is
			// text; in double quotes only $ ` " and \ lose the backslash.
			next := rs[i+1]
			if quote == '"' && !strings.ContainsRune("$`\"\\", next) {
				cur.WriteRune(r)
			}
			cur.WriteRune(next)
			in = true
			i++
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, in = r, true
		case r == ' ' || r == '\t':
			if in {
				out = append(out, cur.String())
				cur.Reset()
				in = false
			}
		default:
			cur.WriteRune(r)
			in = true
		}
	}
	if quote != 0 {
		return nil
	}
	if in {
		out = append(out, cur.String())
	}
	return out
}

// sedReadOnly reports whether a sed command's arguments only read: no edit
// in place, no script from a file, and every script one sedScriptReadOnly
// passes. It returns the files sed reads, for the folder check.
func sedReadOnly(args []string) (files []string, ok bool) {
	var scripts []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-e" || a == "--expression":
			if i+1 >= len(args) {
				return nil, false
			}
			scripts = append(scripts, args[i+1])
			i++
		case strings.HasPrefix(a, "--expression="):
			scripts = append(scripts, strings.TrimPrefix(a, "--expression="))
		case a == "-n" || a == "-E" || a == "-r" || a == "-s" || a == "-u" || a == "-z" ||
			a == "--quiet" || a == "--silent" || a == "--regexp-extended" || a == "--separate" ||
			a == "--unbuffered" || a == "--null-data" || a == "--posix" || a == "--debug" ||
			a == "-nE" || a == "-En" || a == "-nr" || a == "-rn":
		case strings.HasPrefix(a, "-"):
			// -i edits in place, -f reads a script from a file, and an
			// option not known here is not guessed at.
			return nil, false
		case len(scripts) == 0:
			scripts = append(scripts, a)
		default:
			files = append(files, a)
		}
	}
	if len(scripts) == 0 {
		return nil, false
	}
	for _, sc := range scripts {
		if !sedScriptReadOnly(sc) {
			return nil, false
		}
	}
	return files, true
}

// sedScriptReadOnly reports whether a sed script only prints or changes the
// text going by: addresses (a line, $, a range, a /regex/, with !) before
// commands that print, delete, quit, number, move between the pattern and
// hold space, substitute (s, its flags only g, p, i, I, m, M and a count) or
// transliterate (y), grouped in braces and separated by ; or newlines. Not w,
// W, r, R or e, not s///w or s///e, and nothing else: a command not known
// here is not guessed at.
func sedScriptReadOnly(sc string) bool {
	rs := []rune(sc)
	i := 0
	skip := func() {
		for i < len(rs) && (rs[i] == ' ' || rs[i] == '\t') {
			i++
		}
	}
	// delimited reads up to the next unescaped d, reporting whether it found it.
	delimited := func(d rune) bool {
		for i < len(rs) {
			switch rs[i] {
			case '\\':
				i += 2
				continue
			case '\n':
				return false
			case d:
				i++
				return true
			}
			i++
		}
		return false
	}
	address := func() bool {
		switch {
		case i < len(rs) && rs[i] >= '0' && rs[i] <= '9':
			for i < len(rs) && ((rs[i] >= '0' && rs[i] <= '9') || rs[i] == '~') {
				i++
			}
		case i < len(rs) && rs[i] == '$':
			i++
		case i < len(rs) && rs[i] == '/':
			i++
			if !delimited('/') {
				return false
			}
			for i < len(rs) && (rs[i] == 'I' || rs[i] == 'M') {
				i++
			}
		}
		return true
	}
	for {
		for i < len(rs) && (rs[i] == ' ' || rs[i] == '\t' || rs[i] == ';' || rs[i] == '\n' || rs[i] == '{' || rs[i] == '}') {
			i++
		}
		if i >= len(rs) {
			return true
		}
		if !address() {
			return false
		}
		if i < len(rs) && rs[i] == ',' {
			i++
			if i < len(rs) && rs[i] == '+' {
				i++
			}
			if !address() {
				return false
			}
		}
		skip()
		if i < len(rs) && rs[i] == '!' {
			i++
			skip()
		}
		if i >= len(rs) {
			return false
		}
		c := rs[i]
		i++
		switch c {
		case 'p', 'P', 'd', 'D', '=', 'q', 'Q', 'n', 'N', 'g', 'G', 'h', 'H', 'x', 'l', 'z', 'F':
		case '{', '}':
		case 's', 'y':
			if i >= len(rs) || rs[i] == '\n' || rs[i] == '\\' {
				return false
			}
			d := rs[i]
			i++
			if !delimited(d) || !delimited(d) {
				return false
			}
			if c == 's' {
				for i < len(rs) && strings.ContainsRune("gpiImM0123456789", rs[i]) {
					i++
				}
			}
		default:
			return false
		}
		skip()
		if i < len(rs) && !strings.ContainsRune(";\n}", rs[i]) {
			return false
		}
	}
}

// isDirChange reports whether a command part only changes directory (cd, or
// cd to one place). It needs no grant: it decides where the next part runs,
// and that part is checked.
func isDirChange(part string) bool {
	f := strings.Fields(part)
	return len(f) >= 1 && len(f) <= 2 && f[0] == "cd"
}

// heredocMarker is a quoted heredoc's start: <<'EOF', <<"EOF", <<-'EOF'.
var heredocMarker = regexp.MustCompile(`^<<(-?)[ \t]*(?:'([A-Za-z_][A-Za-z0-9_]*)'|"([A-Za-z_][A-Za-z0-9_]*)")`)

// heredocHead reads a command line whose first line hands a quoted heredoc
// to its command (python3 - <<'EOF', its lines, then EOF): its first line
// with the marker taken out, and true. A quoted delimiter keeps the shell
// from expanding anything in the lines, so they are text the command reads,
// as an argument would be: python3 with a heredoc does what python3 -c does.
// Anything else comes back as it was, with false: no marker outside quotes,
// an unquoted delimiter (its lines expand $(...)), more than one marker, or
// a line after the closing one, which the shell would run.
//
// The lines are only text to the command, not to the check: a command that
// reads its stdin as a script (sed -f -) does what they say, so a heredoc
// line is never a look around that runs unasked; it runs on a grant for
// its command, or is asked about.
func heredocHead(cmd string) (string, bool) {
	cmd = strings.TrimSpace(strings.ReplaceAll(cmd, "\r\n", "\n"))
	first, body, ok := strings.Cut(cmd, "\n")
	if !ok {
		return cmd, false
	}
	rs := []rune(first)
	quote, at := rune(0), -1
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case quote != 0:
			if quote == '"' && r == '\\' {
				i++
			} else if r == quote {
				quote = 0
			}
		case r == '\\':
			i++
		case r == '\'' || r == '"':
			quote = r
		case r == '<' && i+1 < len(rs) && rs[i+1] == '<':
			if at >= 0 || (i+2 < len(rs) && rs[i+2] == '<') {
				return cmd, false
			}
			at = i
			i++
		}
	}
	if at < 0 || quote != 0 {
		return cmd, false
	}
	from := string(rs[at:])
	m := heredocMarker.FindStringSubmatch(from)
	if m == nil {
		return cmd, false
	}
	tag := m[2] + m[3]
	lines := strings.Split(body, "\n")
	end := -1
	for i, l := range lines {
		if m[1] == "-" {
			l = strings.TrimLeft(l, "\t")
		}
		if l == tag {
			end = i
			break
		}
	}
	if end < 0 {
		return cmd, false
	}
	for _, l := range lines[end+1:] {
		if strings.TrimSpace(l) != "" {
			return cmd, false
		}
	}
	return strings.Join(strings.Fields(string(rs[:at])+" "+from[len(m[0]):]), " "), true
}

// grantPrefixesFor is what a card for cmd offers to remember: the prefix of
// each part a grant would have to cover, once each, in order. Nil when the
// line cannot be split with certainty, or a part cannot be granted.
func grantPrefixesFor(cmd string) []string {
	parts, ok := commandParts(cmd)
	if !ok {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, p := range parts {
		if isDirChange(p) {
			continue
		}
		prefix := GrantPrefixFor(p)
		if prefix == "" {
			return nil
		}
		if !seen[prefix] {
			seen[prefix] = true
			out = append(out, prefix)
		}
	}
	return out
}

// compoundGrant answers a chained command line when every command in it is
// covered by a grant the user gave: the grants used, as one for the note in
// the conversation. A line of only cd, or one that cannot be split with
// certainty, is not answered.
func compoundGrant(udb Database, scope, tool, argValue string) (ToolGrant, bool) {
	parts, ok := commandParts(argValue)
	if !ok || len(parts) < 2 {
		return ToolGrant{}, false
	}
	var used []string
	seen := map[string]bool{}
	for _, p := range parts {
		if isDirChange(p) {
			continue
		}
		g, ok := findToolGrant(udb, scope, tool, p)
		if !ok {
			return ToolGrant{}, false
		}
		if label := firstNonBlank(g.Prefix, tool); !seen[label] {
			seen[label] = true
			used = append(used, label)
		}
	}
	if len(used) == 0 {
		return ToolGrant{}, false
	}
	return ToolGrant{Scope: scope, Tool: tool, Prefix: strings.Join(used, ", ")}, true
}

// saveToolGrant records a standing approval, replacing any existing grant that
// would already have covered the same ground.
//
// Replacing rather than appending keeps the list readable: clicking "always"
// twice on the same command should leave one entry saying what you allowed,
// not two saying it twice. A BROADER new grant also absorbs the narrower ones
// it makes redundant, so the manager screen never shows an entry that can
// never be the reason a call went through.
func saveToolGrant(udb Database, g ToolGrant) ToolGrant {
	if udb == nil {
		return g
	}
	g.ID = UUIDv4()
	g.At = time.Now().UTC()
	for _, old := range listToolGrants(udb, g.Scope) {
		if old.Tool != g.Tool {
			continue
		}
		// The new grant makes the old one redundant when it covers at least
		// as much: a tool-wide grant absorbs every prefix, and a shorter
		// prefix absorbs the longer ones under it.
		if g.Prefix == "" || (old.Prefix != "" && CommandMatchesPrefix(old.Prefix, g.Prefix)) {
			udb.Unset(toolGrantTable, old.ID)
		}
	}
	udb.Set(toolGrantTable, g.ID, g)
	return g
}

// deleteToolGrant revokes one grant.
func deleteToolGrant(udb Database, id string) bool {
	if udb == nil {
		return false
	}
	id = strings.TrimSpace(id)
	var g ToolGrant
	if !udb.Get(toolGrantTable, id, &g) {
		return false
	}
	udb.Unset(toolGrantTable, id)
	return true
}

// --- the manager surface -----------------------------------------------------

// PublicHandleGrants serves a host app's Permissions screen: GET lists the
// caller's standing approvals, DELETE revokes one.
//
// A grant is only ever created by answering a card, but it has to be
// REVOCABLE somewhere that isn't mid-conversation — otherwise "always allow"
// is a decision you can make in one click and never take back, which is not a
// bargain anyone should be offered.
//
// scope narrows the listing to one app-supplied namespace; the app passes
// whatever it scoped its grants under, so one project's Permissions screen
// never shows (or revokes) another's.
func (T *OrchestrateApp) PublicHandleGrants(w http.ResponseWriter, r *http.Request, scope, grantID string) {
	jsonapi.Methods{
		"GET": jsonapi.Get(T.DB, func(c *jsonapi.Call) (any, error) {
			return listToolGrants(c.UDB, scope), nil
		}),
		"DELETE": jsonapi.Delete(T.DB, func(c *jsonapi.Call, _ struct{}) (any, error) {
			// Revoking is scoped the same way listing is: an id the caller
			// cannot see in this scope is one they cannot delete through it.
			for _, g := range listToolGrants(c.UDB, scope) {
				if g.ID == grantID {
					deleteToolGrant(c.UDB, grantID)
					return map[string]any{"ok": true}, nil
				}
			}
			return nil, errNotFound
		}),
	}.Serve(w, r)
}
