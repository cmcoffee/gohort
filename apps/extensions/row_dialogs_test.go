package extensions

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/core/ui"
)

// Extensions opens its rows' panels in dialogs. Its Edit, Security, Choose
// tools, Calls, View and What changed unfolded under their rows, and the long ones (a skill's form with its
// pickers and history) pushed the rest of the table off the screen, beside
// other actions on the same page that already opened as dialogs.
func TestExtensionsOpensItsRowsInDialogs(t *testing.T) {
	app, req := authedExtensions(t)
	serve(app)
	sections := []ui.Section{
		app.integrationsSection(req("GET", "/extensions"), "alice"),
		app.toolsSection("alice"),
		app.skillsSection(),
		{Body: maintainedSkillsSubsection()},
	}
	b, err := json.Marshal(sections)
	if err != nil {
		t.Fatal(err)
	}
	page := string(b)
	if strings.Contains(page, `"type":"expand"`) {
		t.Error("a row on Extensions still unfolds in place")
	}
	for _, label := range []string{"Edit", "Security", "Choose tools", "Calls", "View", "What changed"} {
		if !strings.Contains(page, `"type":"modal","label":"`+label+`"`) {
			t.Errorf("%s does not open a dialog", label)
		}
	}
	if !strings.Contains(page, `"width":"720px"`) {
		t.Error("the long dialogs are not widened")
	}
}

// A skill's share list is its own Share dialog, as a tool's is under
// Security: at the foot of Edit, who has a skill read as part of editing it.
func TestASkillIsSharedFromItsOwnDialog(t *testing.T) {
	app, _ := authedExtensions(t)
	raw, err := json.Marshal(app.skillsSection())
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	edit := strings.Index(page, `"type":"modal","label":"Edit"`)
	share := strings.Index(page, `"type":"modal","label":"Share"`)
	picker := strings.Index(page, `everyone=skill`)
	if edit < 0 || share < 0 || picker < 0 {
		t.Fatalf("edit=%d share=%d picker=%d", edit, share, picker)
	}
	if !(share < picker) || strings.Contains(page[edit:share], `"field":"allowed_users"`) {
		t.Error("the share list is still in the Edit dialog, not in Share")
	}
}
