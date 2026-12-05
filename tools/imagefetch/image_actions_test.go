package imagefetch

import (
	"encoding/json"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// fullImageActions is the largest schema a deployment can give: every
// action, several backends, an editor that composes and refines faces.
func fullImageActions() imageActions {
	return imageActions{find: true, fetch: true, generate: true, edit: true,
		backends: []ImageBackendChoice{{Name: "comfy_lan", Default: true}, {Name: "gemini-images", Edits: true, Generates: true, MaxImages: 3}},
		editors:  []ImageBackendChoice{{Name: "comfy_lan", Default: true, MaxImages: 2}, {Name: "gemini-images", Edits: true, Generates: true, MaxImages: 3}}}
}

// imageSchemaBytes is what the schema costs in the prompt: its description and
// its parameters as they are sent.
func imageSchemaBytes(a imageActions) int {
	s := imageSchemaFor(a)
	p, _ := json.Marshal(s.params)
	return len(s.desc) + len(p)
}

// The image tool rides on every turn of every agent that has it, so its size is
// paid on every cold prompt. It was the largest tool in the catalog at about
// 11 KB; this holds it to its budget, so a new rule is written short or an old
// one is tightened to make room.
func TestTheImageSchemaStaysWithinItsBudget(t *testing.T) {
	const budget = 8500
	if n := imageSchemaBytes(fullImageActions()); n > budget {
		t.Errorf("the image schema is %d bytes, over its %d budget", n, budget)
	} else {
		t.Logf("image schema: %d bytes", n)
	}
}
