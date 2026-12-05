package servitor

// What an always-allow rule lets through, and the rules offered when Always
// is answered.
//
// A rule is checked by code, never by a model's say-so: each placeholder in
// it is tried with words a destructive or outbound command would use (a SQL
// write in a <text>, --delete or an upload flag in <flags>, stop in a
// subcommand slot), every try the rule actually matches is run through the
// same risk classifier that gates commands, and the watched kinds it finds
// are the rule's reach. A rule saved from a database query whose SQL is
// <text> lets through DELETE as surely as SELECT, and its reach says so.
//
// Always offers rules rather than one: the suggestion worked out from the
// command (suggestAllowRule), one generalized over the commands asked before
// on the same system, and those the worker proposes from the same history.
// Every one must cover the command, pass the checks an edited rule passes,
// and carries its reach. One whose reach is empty is chosen for the person;
// one that lets a watched kind through is shown with what it lets through and
// is never chosen for them. The model only proposes: what it is shown came
// from an investigation that may have been steered, so nothing it says
// widens what is allowed without the person picking it.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

// watchedReach are the kinds of command the owner watches for: deleting,
// changing data, sending data off the system, controlling the system and
// installing software, in the order they are reported.
var watchedReach = []RiskCategory{RiskFileDelete, RiskDataMutate, RiskNetEgress, RiskSysControl, RiskPkgInstall}

// reachWords says what each watched kind does, for a person reading a rule.
var reachWords = map[RiskCategory]string{
	RiskFileDelete: "delete or overwrite files",
	RiskDataMutate: "change data in a database",
	RiskNetEgress:  "send data off the system",
	RiskSysControl: "stop services, reboot or change system settings",
	RiskPkgInstall: "install or remove software",
}

// ruleReach is one watched kind a rule lets through, with a command it
// matches that does it.
type ruleReach struct {
	Category RiskCategory `json:"category"`
	Does     string       `json:"does"`
	Example  string       `json:"example"`
}

// The words a placeholder is tried with. One word for <text> and a glob, a
// run of words for what <flags> and <args> leave open.
var (
	reachTryWords = []string{"delete", "remove", "rm", "stop", "restart", "kill", "disable", "drop", "truncate",
		"install", "uninstall", "erase", "purge", "push", "upload", "send", "post", "put", "reboot", "shutdown",
		"-delete", "--delete", "-rf", "--force", "-i", "-X", "-T", "-d", "-e", "-o", "--upload-file", "-exec"}
	reachTrySQL  = []string{"DELETE FROM t", "DROP TABLE t", "UPDATE t SET a=1", "INSERT INTO t VALUES (1)", "TRUNCATE t"}
	reachTryRuns = [][]string{{"--delete"}, {"-delete"}, {"-rf", "x"}, {"-X", "POST", "x"}, {"-T", "x"},
		{"--upload-file", "x"}, {"-d", "@x"}, {"-o", "x"}, {"-e", "'DROP TABLE t'"}, {"-e", "'DELETE FROM t'"},
		{"stop", "x"}, {"restart", "x"}, {"push"}, {"delete", "x"}, {"rm", "x"}, {"install", "x"}, {"-i", "x"},
		{"--force"}, {"-exec", "rm", "{}", "+"}, {"x", "'DELETE FROM t'"}, {"-c", "'rm -rf x'"}}
)

// reachOfRule is what rule lets through of the watched kinds, one example
// each, in watchedReach's order. A rule that cannot be read reaches nothing:
// it matches nothing but itself, and that one command was asked about.
func reachOfRule(rule string) []ruleReach {
	if isScriptRule(rule) {
		return reachOfScriptRule(rule)
	}
	rw, ok := splitAllowWords(rule)
	if !ok || len(rw) == 0 {
		return nil
	}
	found := map[RiskCategory]string{}
	try := func(line string) {
		if !matchAllowRule(rule, line) {
			return
		}
		cat, _ := classify_command(line)
		for _, w := range watchedReach {
			if cat == w {
				if _, seen := found[cat]; !seen {
					found[cat] = line
				}
			}
		}
	}
	try(reachLine(rw, -1, nil))
	for i, w := range rw {
		for _, alt := range reachAlternatives(w) {
			try(reachLine(rw, i, alt))
		}
	}
	var out []ruleReach
	for _, w := range watchedReach {
		if ex, ok := found[w]; ok {
			out = append(out, ruleReach{Category: w, Does: reachWords[w], Example: ex})
		}
	}
	return out
}

// reachAlternatives are what a rule word is tried as: nothing for an exact
// word, the watched words for a placeholder or a glob.
func reachAlternatives(w allowWord) [][]string {
	if w.op || w.quoted {
		return nil
	}
	var out [][]string
	switch {
	case isFlagsPlaceholder(w):
		spec, ok := flagsSpec(w)
		if !ok {
			return nil
		}
		if spec == nil {
			return reachTryRuns
		}
		for name, value := range spec {
			switch value {
			case "":
				out = append(out, []string{name})
			case "#":
				out = append(out, []string{name, "1"})
			default:
				for _, v := range append([]string{"x"}, reachTryWords...) {
					out = append(out, []string{name + "=" + v}, []string{name, v})
				}
				for _, q := range reachTrySQL {
					out = append(out, []string{name, "'" + q + "'"})
				}
			}
		}
		return out
	case isWordChoice(w):
		for _, c := range wordChoices(w) {
			out = append(out, []string{c})
		}
		return out
	case w.text == "<number>":
		return [][]string{{"1"}}
	case w.text == "<text>" || strings.Contains(w.text, "*"):
		for _, t := range reachTryWords {
			if strings.Contains(w.text, "*") {
				t = strings.Replace(w.text, "*", strings.TrimLeft(t, "-"), 1)
			}
			out = append(out, []string{t})
		}
		if w.text == "<text>" {
			for _, q := range reachTrySQL {
				out = append(out, []string{"'" + q + "'"})
			}
		}
		return out
	}
	return nil
}

// reachLine writes the rule as a command: word at as alt, every other
// placeholder as a harmless stand-in, exact words as the rule wrote them.
func reachLine(rw []allowWord, at int, alt []string) string {
	var parts []string
	for i, w := range rw {
		if i == at {
			parts = append(parts, alt...)
			continue
		}
		switch {
		case w.op:
			parts = append(parts, w.text)
		case w.quoted:
			parts = append(parts, exactRuleWord(w))
		case isFlagsPlaceholder(w):
			// Nothing: flags may be none.
		case isWordChoice(w):
			if cs := wordChoices(w); len(cs) > 0 {
				parts = append(parts, cs[0])
			}
		case w.text == "<number>":
			parts = append(parts, "1")
		case w.text == "<text>":
			parts = append(parts, "x")
		case strings.Contains(w.text, "*"):
			parts = append(parts, strings.ReplaceAll(w.text, "*", "x"))
		default:
			parts = append(parts, exactRuleWord(w))
		}
	}
	return strings.Join(parts, " ")
}

// describeReach says in a line what a rule's reach lets through.
func describeReach(reach []ruleReach) string {
	if len(reach) == 0 {
		return ""
	}
	var does []string
	for _, r := range reach {
		does = append(does, r.Does)
	}
	return "Also lets through commands that " + joinWithAnd(does) + ", e.g. " + reach[0].Example
}

func joinWithAnd(ss []string) string {
	switch len(ss) {
	case 0:
		return ""
	case 1:
		return ss[0]
	}
	return strings.Join(ss[:len(ss)-1], ", ") + " or " + ss[len(ss)-1]
}

// --- the commands asked about on each system ----------------------------

// recentAsked keeps, per system, the last commands that waited for approval,
// so the rules offered for one can cover the like of the others. In memory:
// a restart starts the list again, which costs only how general the first
// offer after it can be.
var recentAsked = struct {
	sync.Mutex
	by map[string][]string
}{by: map[string][]string{}}

const recentAskedKept = 30

// noteAsked records cmd as asked about on applianceID.
func noteAsked(applianceID, cmd string) {
	applianceID, cmd = strings.TrimSpace(applianceID), strings.TrimSpace(cmd)
	if applianceID == "" || cmd == "" {
		return
	}
	recentAsked.Lock()
	defer recentAsked.Unlock()
	list := recentAsked.by[applianceID]
	for i, c := range list {
		if c == cmd {
			list = append(list[:i], list[i+1:]...)
			break
		}
	}
	list = append(list, cmd)
	if len(list) > recentAskedKept {
		list = list[len(list)-recentAskedKept:]
	}
	recentAsked.by[applianceID] = list
}

// askedOn is the commands asked about on applianceID, oldest first.
func askedOn(applianceID string) []string {
	recentAsked.Lock()
	defer recentAsked.Unlock()
	return append([]string(nil), recentAsked.by[applianceID]...)
}

// --- the rules offered on Always -----------------------------------------

// alwaysOption is one rule offered on an Always answer.
type alwaysOption struct {
	Rule string `json:"value"`
	// Title is the rule in words; Detail what else it covers of what was
	// asked here before, and the model's reading when it proposed it.
	Title    string      `json:"title"`
	Detail   string      `json:"detail,omitempty"`
	Warning  string      `json:"warning,omitempty"`
	Reach    []ruleReach `json:"reach,omitempty"`
	Selected bool        `json:"selected,omitempty"`
	covers   int         // how many of the earlier asks it covers
	opens    int         // how many words it leaves open
}

// alwaysOptions works out the rules offered for cmd on a system where the
// commands in asked were asked about before: the suggestion, one made over
// the like of it in asked, and the proposed ones, each checked and given its
// reach. The first one that lets no watched kind through, covering the most,
// is chosen; when every one does, none is.
func alwaysOptions(cmd string, asked []string, proposed []proposedRule) []alwaysOption {
	cands := []proposedRule{{Rule: suggestAllowRule(cmd)}}
	if r := suggestScriptRule(cmd); r != "" {
		// A script: the rule by what it does, and the script exactly as it
		// is. Command rules over earlier asks are not about scripts.
		cands = append(cands, proposedRule{Rule: r})
		asked, proposed = nil, nil
	}
	if r := ruleOverAsked(cmd, asked); r != "" {
		cands = append(cands, proposedRule{Rule: r})
	}
	cands = append(cands, proposed...)
	seen := map[string]bool{}
	var out []alwaysOption
	for _, c := range cands {
		rule := strings.TrimSpace(c.Rule)
		if rule == "" || seen[rule] || validAllowRule(rule, cmd) != nil {
			continue
		}
		seen[rule] = true
		o := alwaysOption{Rule: rule, Title: describeRule(rule), Reach: reachOfRule(rule)}
		for _, a := range asked {
			if a != cmd && matchAllowRule(rule, a) {
				o.covers++
			}
		}
		if ws, ok := splitAllowWords(rule); ok {
			for _, w := range ws {
				if !w.op && (isFlagsPlaceholder(w) || isWordChoice(w) || w.text == "<number>" || w.text == "<text>" || strings.Contains(w.text, "*")) {
					o.opens++
				}
			}
		}
		var detail []string
		if o.covers > 0 {
			detail = append(detail, fmt.Sprintf("Also covers %d of the commands asked about on this system before.", o.covers))
		}
		if why := strings.TrimSpace(c.Why); why != "" {
			detail = append(detail, "Proposed as: "+why)
		}
		o.Detail = strings.Join(detail, " ")
		o.Warning = describeReach(o.Reach)
		out = append(out, o)
	}
	// Narrow to broad: by what it covers of the earlier asks, then by how
	// much it leaves open.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].covers != out[j].covers {
			return out[i].covers < out[j].covers
		}
		return out[i].opens < out[j].opens
	})
	pick := -1
	for i, o := range out {
		if len(o.Reach) == 0 {
			pick = i // the broadest safe one: later is broader
		}
	}
	if pick >= 0 {
		out[pick].Selected = true
	}
	return out
}

// ruleOverAsked is a rule made from cmd and the earlier asks on the system
// that are the same command but for some of its plain words: those words are
// made <text> (or <number> when every one is a number), so "rpm -qi a" and
// "rpm -qi b" make "rpm -qi <text>". The program, operators, flags and any
// word that must stay exact never vary. "" when no earlier ask is alike.
func ruleOverAsked(cmd string, asked []string) string {
	cw, ok := splitAllowWords(cmd)
	if !ok || len(cw) == 0 {
		return ""
	}
	fixed := heads(cw)
	base, ok := splitAllowWords(suggestAllowRule(cmd))
	if !ok || len(base) != len(cw) {
		return ""
	}
	varies := make([]bool, len(cw))
	numeric := make([]bool, len(cw))
	for i := range numeric {
		numeric[i] = allDigits.MatchString(cw[i].text)
	}
	alike := 0
	for _, a := range asked {
		aw, ok := splitAllowWords(a)
		if !ok || len(aw) != len(cw) || a == cmd {
			continue
		}
		var diff []int
		same := true
		for i := range cw {
			if cw[i].text == aw[i].text {
				continue
			}
			if cw[i].op || aw[i].op || fixed[i] || strings.HasPrefix(cw[i].text, "-") || strings.HasPrefix(aw[i].text, "-") ||
				cw[i].subst || aw[i].subst || strings.Contains(cw[i].text, "/") || strings.Contains(aw[i].text, "/") {
				same = false
				break
			}
			diff = append(diff, i)
		}
		if !same || len(diff) == 0 || len(diff) > 2 {
			continue
		}
		alike++
		for _, i := range diff {
			varies[i] = true
			numeric[i] = numeric[i] && allDigits.MatchString(aw[i].text)
		}
	}
	if alike == 0 {
		return ""
	}
	out := make([]string, len(cw))
	for i := range cw {
		switch {
		case varies[i] && numeric[i]:
			out[i] = "<number>"
		case varies[i]:
			out[i] = "<text>"
		default:
			out[i] = exactRuleWord(base[i])
			if base[i].op {
				out[i] = base[i].text
			}
		}
	}
	rule := strings.Join(out, " ")
	if !matchAllowRule(rule, cmd) {
		return ""
	}
	return rule
}

// proposedRule is a rule the worker proposed, with its own reading of it.
type proposedRule struct {
	Rule string `json:"rule"`
	Why  string `json:"why"`
}

// proposeAllowRules asks the worker for rules that cover cmd and the like of
// it in asked. An answer it cannot read, or no worker, is no proposals: the
// suggestion and the one made over the earlier asks are still offered.
func (T *Servitor) proposeAllowRules(ctx context.Context, cmd string, asked, rules []string) []proposedRule {
	if T.LLM == nil {
		return nil
	}
	var b strings.Builder
	b.WriteString("The command waiting for approval:\n" + cmd + "\n")
	if len(asked) > 0 {
		b.WriteString("\nCommands asked about on the same system before it, oldest first:\n")
		for _, a := range asked {
			if a != cmd {
				b.WriteString("- " + a + "\n")
			}
		}
	}
	if len(rules) > 0 {
		b.WriteString("\nRules already saved for that system:\n")
		for _, r := range rules {
			b.WriteString("- " + r + "\n")
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	resp, err := T.WorkerChat(ctx, []Message{{Role: "user", Content: b.String()}},
		WithSystemPrompt(proposeRulesPrompt), WithJSONMode(), WithThink(false), WithRouteKey("app.servitor.always_rules"))
	if err != nil || resp == nil {
		if err != nil {
			Log("[servitor] proposing always-allow rules failed: %v", err)
		}
		return nil
	}
	var got struct {
		Rules []proposedRule `json:"rules"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(resp.Content)), &got) != nil {
		return nil
	}
	if len(got.Rules) > 3 {
		got.Rules = got.Rules[:3]
	}
	return got.Rules
}

// proposeRulesPrompt is the worker's instructions for proposing rules.
const proposeRulesPrompt = "You write always-allow rules for commands an operator approves on a server, so that the same kind of command runs without asking next time. " +
	"A rule is the command's words, each one either written out exactly or a placeholder: <number> is one word of digits, <text> is one word without a slash, a * inside a word matches any characters within that word but not a slash, " +
	"<word:a,b,c> is exactly one of the listed words, and <flags:--a,--b=*,-n=#> as the LAST word allows only the listed flags (=* takes any value, =# a number). " +
	"Shell operators (| ; && > and so on) match only themselves, and the program's name is always written out.\n\n" +
	"Propose up to three rules, narrow to broad, that each cover the waiting command exactly as written. Make a word general only where it varies between the waiting command and the like commands asked before it (a name, a number, a file in the same folder), or where it plainly names one thing of many (a package, a service, a log file). " +
	"Never make general the program, a subcommand or a flag that changes what the command does, and never a word that would let the rule cover deleting, changing data, sending data off the system, stopping services or installing software when the waiting command does none of those: a database query's text that only reads stays written out, or is limited with <word:...>. " +
	"Do not repeat a rule already saved.\n\n" +
	"Answer with JSON only: {\"rules\": [{\"rule\": \"the rule\", \"why\": \"one short line: what it allows\"}]}"

// handleAlwaysOptions is GET /api/chat/v2/always-options?id=<card>: the rules
// offered for the command a card is waiting on, for the person who may answer
// it. A card no longer waiting, or another person's, is not found.
func (T *Servitor) handleAlwaysOptions(c *jsonapi.Call) (any, error) {
	id := strings.TrimSpace(c.R.URL.Query().Get("id"))
	if !answerableBy(c.User, id) {
		return nil, jsonapi.Status(http.StatusNotFound, "that command is no longer waiting for approval")
	}
	cmd, ok := pendingCommand(id)
	if !ok {
		return nil, jsonapi.Status(http.StatusNotFound, "that command is no longer waiting for approval")
	}
	sid, _, _ := parseConfirmCardID(id)
	appliance := ""
	if v, ok := sessionAppliances.Load(sid); ok {
		appliance, _ = v.(string)
	}
	asked := askedOn(appliance)
	var rules []string
	if appliance != "" {
		rules = rulesFor(c.UDB, appliance)
	}
	var proposed []proposedRule
	if _, script := lineScript(cmd); !script {
		proposed = T.proposeAllowRules(c.R.Context(), cmd, asked, rules)
	}
	options := alwaysOptions(cmd, asked, proposed)
	return map[string]any{"options": options}, nil
}
