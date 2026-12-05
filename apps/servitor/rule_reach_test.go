package servitor

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/core/jsonapi"
)

func reachKinds(rule string) []RiskCategory {
	var out []RiskCategory
	for _, r := range reachOfRule(rule) {
		out = append(out, r.Category)
	}
	return out
}

func hasKind(kinds []RiskCategory, k RiskCategory) bool {
	for _, x := range kinds {
		if x == k {
			return true
		}
	}
	return false
}

// <text> and a name's glob stand for names, never flags: a rule that read a
// package's details must not run "--erase" in the package's place.
func TestATextPlaceholderIsNeverAFlag(t *testing.T) {
	for rule, cmd := range map[string]string{
		"rpm -qi <text>":       "rpm -qi --erase",
		"journalctl -u <text>": "journalctl -u -f",
		"cat /var/log/*.log":   "cat -n",
	} {
		if matchAllowRule(rule, cmd) {
			t.Errorf("%q matched the flag in %q", rule, cmd)
		}
	}
	if !matchAllowRule("grep -e <text> /var/log/app.log", "grep -e '-v' /var/log/app.log") {
		t.Error("a quoted word starting with a dash is text, not a flag")
	}
}

// A rule's reach is what its placeholders let through of the watched kinds:
// SQL left open as <text> lets through a DELETE as surely as a SELECT, an
// open subcommand lets through stop, any flags let through an upload. A
// placeholder that can only stand for a name, a number or a file in a folder
// reaches nothing.
func TestARulesReachIsWhatItsPlaceholdersLetThrough(t *testing.T) {
	for rule, want := range map[string]RiskCategory{
		"/opt/bin/mysql -u root <text> -N -B -e <text>": RiskDataMutate,
		"systemctl <text> nginx":                        RiskSysControl,
		"rm /tmp/app/*.log":                             RiskFileDelete,
		"find /var/log <flags>":                         RiskFileDelete,
	} {
		if kinds := reachKinds(rule); !hasKind(kinds, want) {
			t.Errorf("%q reaches %v, want %s among them", rule, kinds, want)
		}
	}
	for _, rule := range []string{"rpm -qi <text>", "tail -n <number> /var/log/app/*.log", "systemctl status <text> --no-pager",
		"journalctl -u <text> --since <text>", "rpm -qi <text> 2> /dev/null | head -<number>"} {
		if kinds := reachKinds(rule); len(kinds) > 0 {
			t.Errorf("%q should reach nothing watched, reaches %v (%+v)", rule, kinds, reachOfRule(rule))
		}
	}
	r := reachOfRule("/opt/bin/mysql -u root <text> -N -B -e <text>")
	if len(r) == 0 || !matchAllowRule("/opt/bin/mysql -u root <text> -N -B -e <text>", r[0].Example) {
		t.Errorf("the example must be a command the rule matches: %+v", r)
	}
	if w := describeReach(r); !strings.Contains(w, "change data in a database") || strings.ContainsAny(w, "—…") {
		t.Errorf("warning: %q", w)
	}
}

// Commands asked about on the same system that differ only in a plain word
// make a rule with that word open: three package queries make one rule.
// Flags, paths and the program never vary into a placeholder; a file keeps
// the suggestion's pattern for its folder.
func TestEarlierAsksMakeTheRuleGeneral(t *testing.T) {
	asked := []string{"rpm -qi pkg-alpha 2> /dev/null | head -20", "rpm -qi pkg-beta 2> /dev/null | head -20"}
	if got := ruleOverAsked("rpm -qi pkg-gamma 2> /dev/null | head -20", asked); got != "rpm -qi <text> 2> /dev/null | head -20" {
		t.Errorf("over the earlier asks: %q", got)
	}
	if got := ruleOverAsked("tail -n 50 /var/log/a.log", []string{"tail -n 200 /var/log/a.log"}); got != "tail -n <number> /var/log/*.log" {
		t.Errorf("a count that varies: %q", got)
	}
	for _, other := range []string{"rpm -e pkg-alpha", "rpm -qa", "cat /etc/hosts", "rpm -qi /tmp/x"} {
		if got := ruleOverAsked("rpm -qi pkg-gamma", []string{other}); got != "" {
			t.Errorf("%q is not alike, but made %q", other, got)
		}
	}
}

// Always offers rules narrow to broad, each covering the command, and picks
// the broadest that lets nothing watched through. A proposal that does not
// cover the command is dropped; one that lets a watched kind through is
// offered with its warning and never picked.
func TestAlwaysOffersTheBroadestSafeRule(t *testing.T) {
	cmd := "rpm -qi pkg-gamma"
	opts := alwaysOptions(cmd, []string{"rpm -qi pkg-alpha", "rpm -qi pkg-beta"}, []proposedRule{
		{Rule: "rpm <flags>", Why: "any rpm query"},
		{Rule: "dnf info <text>", Why: "not this command"},
	})
	var picked string
	byRule := map[string]alwaysOption{}
	for _, o := range opts {
		byRule[o.Rule] = o
		if o.Selected {
			picked = o.Rule
		}
		if !matchAllowRule(o.Rule, cmd) {
			t.Errorf("offered %q, which does not cover the command", o.Rule)
		}
	}
	if _, offered := byRule["dnf info <text>"]; offered {
		t.Error("a proposal that does not cover the command was offered")
	}
	if picked != "rpm -qi <text>" {
		t.Errorf("picked %q, want the rule over the earlier asks: %+v", picked, opts)
	}
	if o, ok := byRule["rpm <flags>"]; !ok || o.Warning == "" || o.Selected || !strings.Contains(o.Detail, "any rpm query") {
		t.Errorf("any flags on rpm installs software: it should be offered with a warning, not picked: %+v", o)
	}
	if o := byRule["rpm -qi <text>"]; o.covers != 2 || !strings.Contains(o.Detail, "2 of the commands asked about") {
		t.Errorf("it should say what it covers of the earlier asks: %+v", o)
	}

	// Every offer reaching a watched kind: none is picked for the person.
	opts = alwaysOptions("/opt/bin/mysql -u root -pX -N -B -e 'DELETE FROM t'", nil, nil)
	for _, o := range opts {
		if o.Selected {
			t.Errorf("picked %q though it lets data change", o.Rule)
		}
	}
}

// The asks kept per system are the latest, each once.
func TestAskedCommandsAreKeptPerSystem(t *testing.T) {
	for i := 0; i < recentAskedKept+5; i++ {
		noteAsked("sys-a", "cmd "+strings.Repeat("x", i%7))
	}
	noteAsked("sys-b", "other")
	a := askedOn("sys-a")
	if len(a) != 7 {
		t.Errorf("a command asked twice should be kept once: %d kept", len(a))
	}
	if b := askedOn("sys-b"); len(b) != 1 || b[0] != "other" {
		t.Errorf("another system's asks: %v", b)
	}
}

// The choices are offered only to the person who may answer the card, while
// its command waits, and cover that command. With no worker there are still
// the suggestion and the rule over the earlier asks.
func TestAlwaysChoicesAreTheAnswerersOnly(t *testing.T) {
	_, card := register(t, "s-choices", "alice", true)
	sessionAppliances.Store("s-choices", "box-choices")
	t.Cleanup(func() { sessionAppliances.Delete("s-choices") })
	noteAsked("box-choices", "systemctl restart api")
	T := &Servitor{}
	ask := func(user, id string) (any, error) {
		r := httptest.NewRequest("GET", "/api/chat/v2/always-options?id="+url.QueryEscape(id), nil)
		return T.handleAlwaysOptions(&jsonapi.Call{User: user, R: r})
	}
	got, err := ask("alice", card)
	if err != nil {
		t.Fatalf("the answerer was refused: %v", err)
	}
	opts, _ := got.(map[string]any)["options"].([]alwaysOption)
	if len(opts) == 0 {
		t.Fatal("no choices offered")
	}
	for _, o := range opts {
		if !matchAllowRule(o.Rule, "systemctl restart web") {
			t.Errorf("offered %q, which does not cover the waiting command", o.Rule)
		}
		if o.Warning == "" || o.Selected {
			t.Errorf("a restart is system control: %q should be marked and not picked", o.Rule)
		}
	}
	for _, who := range []struct{ user, id string }{{"bob", card}, {"alice", "c~nope~x~y"}} {
		if _, err := ask(who.user, who.id); err == nil {
			t.Errorf("%s got choices for %q", who.user, who.id)
		}
	}
}
