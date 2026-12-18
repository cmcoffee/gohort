package temptool

// The approval checklist: a toolbox action set to show what a call acts on
// runs its read for the call's items, and the card lists them. Everything
// that goes wrong falls back to the ordinary card with a reason, and the list
// only ever narrows the call.

import (
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// checklistBox is a mail-like toolbox: delete (writes, items in ids) shows
// get (a read that prints reply) before asking.
func checklistBox(reply string) *TempTool {
	return &TempTool{
		Name: "mailbox", Description: "mail", Mode: TempToolModeToolbox,
		Actions: []TempToolAction{
			{
				Name: "delete", Description: "deletes messages", Method: "DELETE",
				URLTemplate: "https://mail.example.com/messages",
				Params:      map[string]ToolParam{"ids": {Type: "array", Items: &ToolParam{Type: "string"}}, "folder": {Type: "string"}},
				CheckWith:   "get", CheckItems: "ids",
			},
			{
				Name: "get", Description: "shows messages", Reads: true,
				CommandTemplate: "printf '%s' '" + reply + "'",
				Params:          map[string]ToolParam{"ids": {Type: "array", Items: &ToolParam{Type: "string"}}, "folder": {Type: "string"}},
			},
		},
	}
}

func checklistSession(t *testing.T, tool *TempTool) *ToolSession {
	t.Helper()
	sess := &ToolSession{Username: "alice", ChatSessionID: "s1",
		DB: &DBase{Store: kvlite.MemStore()}, WorkspaceDir: workDirTestWorkspace(t)}
	if err := sess.AppendTempTool(tool); err != nil {
		t.Fatalf("inject: %v", err)
	}
	return sess
}

func TestAChecklistListsTheCallsItemsFromItsRead(t *testing.T) {
	reply := `{"count":3,"messages":[{"id":"m1","subject":"Invoice","from":"billing@example.com","size":{"kb":3}},` +
		`{"id":"m2","subject":"Lunch?","from":"pat@example.com"},{"id":"m9","subject":"not asked about"}]}`
	tool := checklistBox(reply)
	sess := checklistSession(t, tool)
	cl := ChecklistFor(sess, tool, "delete", map[string]any{"action": "delete", "ids": []any{"m1", "m2", "m3", "m1"}})
	if cl.Missing != "" {
		t.Fatalf("no list: %s", cl.Missing)
	}
	if cl.Param != "ids" || len(cl.Items) != 3 {
		t.Fatalf("got %+v, want three items from ids", cl)
	}
	one, two, three := cl.Items[0], cl.Items[1], cl.Items[2]
	if one.ID != "m1" || !one.Ticked || strings.Join(one.Fields, "|") != "Invoice|billing@example.com" {
		t.Errorf("first item %+v: its fields in the reply's order, the id and a nested value left out", one)
	}
	if two.ID != "m2" || !two.Ticked {
		t.Errorf("second item %+v", two)
	}
	if three.ID != "m3" || three.Ticked || three.Note != "not found" {
		t.Errorf("an id with no row should be listed unticked as not found: %+v", three)
	}
	for _, it := range cl.Items {
		if it.ID == "m9" {
			t.Error("a row the call did not name was listed")
		}
	}
}

func TestAChecklistThatCannotBeDrawnSaysWhy(t *testing.T) {
	cases := []struct {
		name, reply string
		ids         []any
		want        string
	}{
		{"not JSON", "all good", []any{"m1"}, "did not reply with JSON"},
		{"no rows match", `[{"id":"x1","subject":"other"}]`, []any{"m1"}, "none of the rows"},
		{"two lists", `{"a":[{"id":"m1"}],"b":[{"id":"m1"}]}`, []any{"m1"}, "one list of rows"},
		{"too many items", `[]`, manyIDs(101), "more than 100 items"},
	}
	for _, c := range cases {
		tool := checklistBox(c.reply)
		cl := ChecklistFor(checklistSession(t, tool), tool, "delete", map[string]any{"ids": c.ids})
		if cl.Items != nil || !strings.Contains(cl.Missing, c.want) {
			t.Errorf("%s: got %+v, want no list and a reason with %q", c.name, cl, c.want)
		}
	}

	// A read that fails (a command's failure comes back as its output, which
	// is not rows) or takes too long.
	tool := checklistBox("")
	tool.Actions[1].CommandTemplate = "exit 3"
	if cl := ChecklistFor(checklistSession(t, tool), tool, "delete", map[string]any{"ids": []any{"m1"}}); cl.Items != nil || !strings.HasPrefix(cl.Missing, "get ") {
		t.Errorf("a failing read: %+v", cl)
	}
	was := checklistReadTimeout
	checklistReadTimeout = 50 * time.Millisecond
	defer func() { checklistReadTimeout = was }()
	tool = checklistBox("")
	tool.Actions[1].CommandTemplate = "sleep 2"
	if cl := ChecklistFor(checklistSession(t, tool), tool, "delete", map[string]any{"ids": []any{"m1"}}); cl.Items != nil || !strings.Contains(cl.Missing, "did not answer") {
		t.Errorf("a slow read: %+v", cl)
	}

	// A read that turned into a write since it was chosen.
	tool = checklistBox(`[{"id":"m1"}]`)
	tool.Actions[1].Reads = false
	if cl := ChecklistFor(checklistSession(t, tool), tool, "delete", map[string]any{"ids": []any{"m1"}}); cl.Items != nil || !strings.Contains(cl.Missing, "no longer fits") {
		t.Errorf("a read that now writes: %+v", cl)
	}

	// Not set, or nothing named: the ordinary card, with nothing to say.
	tool = checklistBox(`[{"id":"m1"}]`)
	if cl := ChecklistFor(nil, tool, "delete", map[string]any{"ids": []any{}}); cl.Items != nil || cl.Missing != "" {
		t.Errorf("no items named: %+v", cl)
	}
	tool.Actions[0].CheckWith = ""
	if cl := ChecklistFor(nil, tool, "delete", map[string]any{"ids": []any{"m1"}}); cl.Items != nil || cl.Missing != "" {
		t.Errorf("not set: %+v", cl)
	}
}

func manyIDs(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = "id" + strings.Repeat("x", i%5) + string(rune('a'+i%26)) + string(rune('a'+i/26))
	}
	return out
}

func TestTheChecklistSettingMustFitTheTool(t *testing.T) {
	box := *checklistBox("")
	if err := ValidateChecklist(box, "delete", "get", "ids"); err != nil {
		t.Errorf("a fitting setting refused: %v", err)
	}
	if err := ValidateChecklist(box, "delete", "", ""); err != nil {
		t.Errorf("off refused: %v", err)
	}
	for _, c := range [][4]string{
		{"delete", "get", "", "both"},
		{"get", "delete", "ids", "only reads"},
		{"delete", "delete", "ids", "cannot show itself"},
		{"delete", "get", "folder", "no list parameter"},
		{"delete", "nope", "ids", "no action nope"},
	} {
		if err := ValidateChecklist(box, c[0], c[1], c[2]); err == nil || !strings.Contains(err.Error(), c[3]) {
			t.Errorf("%v: got %v, want %q", c, err, c[3])
		}
	}
	if got := ChecklistParams(box, "delete"); strings.Join(got, ",") != "ids" {
		t.Errorf("list params %v", got)
	}
}

func TestNarrowingACallNeverWidensIt(t *testing.T) {
	args := map[string]any{"ids": []any{"m1", "m2", 7.0, "m2"}, "folder": "inbox"}
	note := NarrowCall(args, "ids", []string{"m2", "7", "m99"})
	got := args["ids"].([]any)
	if len(got) != 3 || got[0] != "m2" || got[1] != 7.0 || got[2] != "m2" {
		t.Errorf("narrowed to %v, want the call's own m2, 7 and m2, and never m99", got)
	}
	if args["folder"] != "inbox" {
		t.Error("another argument changed")
	}
	if !strings.Contains(note, "Ran on 2 of the 3 items in ids") || !strings.Contains(note, "unticked 1 (m1)") || !strings.Contains(note, "do not try them again") {
		t.Errorf("note %q", note)
	}
	// A list sent as a JSON string is narrowed the same way.
	args = map[string]any{"ids": `["a","b"]`}
	NarrowCall(args, "ids", []string{"b"})
	if got := args["ids"].([]any); len(got) != 1 || got[0] != "b" {
		t.Errorf("from a string: %v", got)
	}
	// Everything kept: nothing to say.
	if note := NarrowCall(map[string]any{"ids": []any{"a"}}, "ids", []string{"a"}); note != "" {
		t.Errorf("nothing kept out, but %q", note)
	}
}
