package bridge

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/cmcoffee/gohort/gohort-desktop/wsbridge"
)

// consentShownMax is how much of a command line the install prompt shows. A
// longer one is cut and the prompt says so, rather than growing past the
// screen where the end of it would go unread.
const consentShownMax = 1500

// installConsentText is the title and body of the prompt for an install or a
// relay enable (wsbridge.IsInstallConsent). It shows everything the server
// sent that decides what runs: the program, each argument, and the names of
// the environment variables it sets (their values are often tokens, so they
// are not shown). Anything the server wrote is quoted when it holds a space,
// a control character or anything else that could make it read as something
// it is not.
func installConsentText(name string, args map[string]any) (title, detail string) {
	if service, ok := strings.CutPrefix(name, wsbridge.BridgeConsentPrefix); ok {
		return "Turn on the " + shownWord(service) + " relay?",
			"The gohort server wants to turn on the built-in " + shownWord(service) +
				" messaging relay on this Mac. It runs until you turn it off.\n\n" +
				"Allow only if you asked for it. Deny changes nothing."
	}
	capName := strings.TrimPrefix(name, wsbridge.InstallConsentPrefix)
	var b strings.Builder
	b.WriteString("The gohort server wants to add a program to this Mac that its agents can run. It would run:\n\n")
	line := commandLine(args)
	if n := len([]rune(line)); n > consentShownMax {
		line = string([]rune(line)[:consentShownMax])
		fmt.Fprintf(&b, "%s\n\n(%d more characters are not shown. Deny unless you know why it is this long.)", line, n-consentShownMax)
	} else {
		b.WriteString(line)
	}
	if env := stringList(args["env"]); len(env) > 0 {
		names := make([]string, len(env))
		for i, e := range env {
			names[i] = shownWord(e)
		}
		b.WriteString("\n\nIt sets these environment variables (values not shown): " + strings.Join(names, ", "))
	}
	b.WriteString("\n\nAllow only if you expect this program. This is asked every time: an earlier Allow does not cover a new install. Deny changes nothing.")
	return "Install " + shownWord(capName) + "?", b.String()
}

// commandLine is the program and its arguments as one line, each quoted when
// it needs to be (see shownWord), so an argument holding a space reads as one.
func commandLine(args map[string]any) string {
	cmd, _ := args["command"].(string)
	if cmd == "" {
		cmd = "(no program named)"
	} else {
		cmd = shownWord(cmd)
	}
	parts := []string{cmd}
	for _, a := range stringList(args["args"]) {
		parts = append(parts, shownWord(a))
	}
	return strings.Join(parts, " ")
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_./:=@%+,~-]+$`)

// shownWord is s as the prompt shows it: bare when it is plain, Go-quoted
// otherwise, which escapes newlines, control and invisible characters (a
// right-to-left override included) so none of them can hide or reorder text.
func shownWord(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return strconv.Quote(s)
}

// stringList reads a list the bridge passed in-process ([]string) or one that
// came through JSON ([]any of strings).
func stringList(v any) []string {
	switch l := v.(type) {
	case []string:
		return l
	case []any:
		out := make([]string, 0, len(l))
		for _, e := range l {
			out = append(out, fmt.Sprint(e))
		}
		return out
	}
	return nil
}
