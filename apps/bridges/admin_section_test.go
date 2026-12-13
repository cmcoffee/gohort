package bridges

// The deployment's messaging settings are on the admin page, under
// Oversight beside Channel Wake Rules, and their controls reach the same
// administrator-only endpoints the Bridges page used.

import (
	"encoding/json"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

func TestMessagingSettingsAreOnTheAdminPage(t *testing.T) {
	var found *AdminSectionEntry
	for _, e := range AdminSectionEntries() {
		if e.Section.Title == messagingAdminSectionTitle {
			e := e
			found = &e
		}
	}
	if found == nil {
		t.Fatal("no Messaging section on the admin page")
	}
	if found.App != "/bridges" {
		t.Errorf("the section is not marked as this app's: %q", found.App)
	}
	b, _ := json.Marshal(found.Section)
	s := string(b)
	for _, want := range []string{
		`"source":"/bridges/api/config"`,
		`"field":"enabled"`,
		`"url":"/bridges/api/panic"`,
		`"invalidate":["/bridges/api/config"]`,
		`"field":"self_name"`, `"field":"self_handle"`, `"field":"tag_override"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("the Messaging section lost %s", want)
		}
	}
}
