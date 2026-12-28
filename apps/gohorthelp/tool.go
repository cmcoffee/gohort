package gohorthelp

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/sitehelp"
)

// HelpTool is gohort_help: an agent asked how to do something in gohort, or
// where a setting is, looks it up in gohort's own pages and guides instead of
// answering from what it thinks gohort probably has.
type HelpTool struct{}

func (t *HelpTool) Name() string { return "gohort_help" }

func (t *HelpTool) Desc() string {
	return "Look up where something is in gohort and how to do it, from gohort's own pages and guides: which page holds a setting, what it is for, the steps, and a link to open it. Also how gohort's safeguards work: what checks outside content, why an action was blocked, what a memory mark means. Use it when someone asks how to do something in gohort, where a setting is, what a page is for, or how gohort protects them, rather than answering from memory. Returns up to five places, or says nothing covers it. About gohort itself only: not your own setup (use introspect for that) and not the outside world."
}

func (t *HelpTool) Caps() []Capability { return []Capability{CapRead} }

func (t *HelpTool) IsFrameworkTool() bool { return true }

func (t *HelpTool) Params() map[string]ToolParam {
	return map[string]ToolParam{
		"question": {
			Type:        "string",
			Description: "What the person wants to do or find, in their words or yours: the task or the setting, not a greeting.",
		},
	}
}

func (t *HelpTool) Run(args map[string]any) (string, error) {
	return t.RunWithSession(args, nil)
}

func (t *HelpTool) RunWithSession(args map[string]any, sess *ToolSession) (string, error) {
	q, _ := args["question"].(string)
	if strings.TrimSpace(q) == "" {
		return "", fmt.Errorf("question is required")
	}
	ctx := context.Background()
	if sess != nil {
		ctx = sess.Context()
	}
	admin := askerIsAdmin(sess)
	return answer(forAsker(sitehelp.Search(ctx, q, 10), admin, 5), admin), nil
}

// forAsker is the first n hits this person may be told of. The reference
// guides are for whoever runs gohort, so someone else is not told of them at
// all: the place an administrator's setting lives is worth naming to anyone,
// a section of the reference is not.
func forAsker(hits []sitehelp.Hit, admin bool, n int) []sitehelp.Hit {
	var out []sitehelp.Hit
	for _, h := range hits {
		if len(out) == n {
			break
		}
		if h.Area == referenceTopic && !admin {
			continue
		}
		out = append(out, h)
	}
	return out
}

// askerIsAdmin is whether the person this turn answers may see an
// administrator's pages: the account is an administrator's and the person on
// the other end is that account holder, not someone the agent is shared
// with, a contact on a channel or someone using an app of theirs.
func askerIsAdmin(sess *ToolSession) bool {
	if sess == nil || sess.StorePerson != "" || sess.CredentialPerson != "" {
		return false
	}
	if sess.SpeakerHandle != "" && !sess.SpeakerIsOwner {
		return false
	}
	return UserIsAdmin(sess.Username)
}

// What one place may say: the steps are cut where they run long, the field
// help is the first few fields.
const (
	maxSteps      = 1200
	maxFieldLines = 8
	maxFieldLine  = 300
)

func answer(hits []sitehelp.Hit, admin bool) string {
	if len(hits) == 0 {
		return "Nothing in gohort's pages or guides covers this. Say you could not find it, rather than describing a page or setting from memory: it may not exist, it may be named differently (try other words), or it may be on a page nobody has opened since the server last started."
	}
	var b strings.Builder
	for i, h := range hits {
		fmt.Fprintf(&b, "%d. %s\n", i+1, h.Where())
		if h.AdminOnly && !admin {
			b.WriteString("   An administrator's setting: your administrator sets this, from their own pages. Say so rather than giving steps.\n\n")
			continue
		}
		if h.Purpose != "" {
			fmt.Fprintf(&b, "   For: %s\n", h.Purpose)
		}
		if s := strings.TrimSpace(h.Steps); s != "" {
			fmt.Fprintf(&b, "   How: %s\n", indent(cut(s, maxSteps)))
		}
		if len(h.Fields) > 0 {
			b.WriteString("   Settings on it:\n")
			for j, f := range h.Fields {
				if j == maxFieldLines {
					fmt.Fprintf(&b, "   - and %d more on the page\n", len(h.Fields)-j)
					break
				}
				fmt.Fprintf(&b, "   - %s\n", indent(cut(f, maxFieldLine)))
			}
		}
		if h.Link != "" {
			fmt.Fprintf(&b, "   Open: %s%s\n", DashboardURL(), h.Link)
		}
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.TrimSpace(s[:n]) + "... (the rest is on the page)"
}

func indent(s string) string { return strings.ReplaceAll(s, "\n", "\n     ") }
