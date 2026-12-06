package extensions

import (
	"encoding/json"
	"strings"
	"testing"
)

// A skill's triggers arrive from the tags editor as a list, or as one pattern
// per line from a caller still sending text; either is the same list, blanks
// dropped. The form field is the tags editor.
func TestSkillTriggersTakeAListOrLines(t *testing.T) {
	var body struct {
		Triggers skillTriggers `json:"triggers"`
	}
	for _, in := range []string{`{"triggers":["contract"," *.pdf ",""]}`, `{"triggers":"contract\n *.pdf \n\n"}`} {
		body.Triggers = nil
		if err := json.Unmarshal([]byte(in), &body); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(body.Triggers, "|"); got != "contract|*.pdf" {
			t.Errorf("%s read as %q", in, got)
		}
	}
	for _, f := range userSkillFormFields() {
		if f.Field == "triggers" && f.Type != "tags" {
			t.Errorf("the triggers field is a %q field", f.Type)
		}
	}
}

// Adding a skill starts with the assistant open, since most people would
// rather say what the skill is for than fill in its fields; editing one keeps
// the button closed until it is clicked.
func TestAddingASkillStartsWithTheAssistant(t *testing.T) {
	raw, err := json.Marshal((&Extensions{}).skillsSection())
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	add := strings.Index(s, `"post_url":"api/skills"`)
	if add < 0 {
		t.Fatal("the Add skill form is gone")
	}
	if !strings.Contains(s[maxInt0(add-400):add+400], `"assist_open":true`) {
		t.Error("Add skill does not start with the assistant open")
	}
	edit := strings.Index(s, `"post_url":"api/skills?id={id}"`)
	if edit < 0 {
		t.Fatal("the skill edit form is gone")
	}
	if strings.Contains(s[maxInt0(edit-400):edit+400], `"assist_open":true`) {
		t.Error("editing a skill opened the assistant")
	}
}

func maxInt0(n int) int {
	if n < 0 {
		return 0
	}
	return n
}
