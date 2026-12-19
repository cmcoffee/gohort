package extensions

// A credential made of fields, from the person's form: its fields saved,
// a secret field's value stored and never sent back, a blank one keeping
// what is saved.

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/ui"
)

func TestTheFormSavesACredentialOfFields(t *testing.T) {
	app, req := authedExtensions(t)
	call := func(method, path, body string) *httptest.ResponseRecorder {
		r := req(method, path)
		if body != "" {
			r.Body = readCloser(body)
		}
		w := httptest.NewRecorder()
		serve(app)(w, r)
		return w
	}
	rows := `[{"name":"server","label":"Server","kind":"setting","value":" imap.example.org "},
		{"name":"password","label":"Password","kind":"secret","secret_value":"s3cret-pass-word"},
		{"name":"","kind":"setting","value":"an empty row"}]`
	if w := call("POST", "/api/credentials", `{"name":"mail","type":"fields","base_url":"https://imap.example.org","fields":`+rows+`}`); w.Code >= 300 {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	c, ok := Secure().LoadUser("alice", "mail")
	if !ok || len(c.Fields) != 2 || c.Fields[0].Value != "imap.example.org" || !c.Fields[1].Secret || c.Fields[1].Value != "" {
		t.Fatalf("stored: %+v", c.Fields)
	}
	w := call("GET", "/api/credentials?name=mail", "")
	if strings.Contains(w.Body.String(), "s3cret-pass-word") {
		t.Errorf("the form was sent the secret: %s", w.Body)
	}
	var row struct {
		Fields    []map[string]string `json:"fields"`
		HasSecret bool                `json:"has_secret"`
	}
	json.Unmarshal(w.Body.Bytes(), &row)
	if len(row.Fields) != 2 || row.Fields[1]["kind"] != "secret" || !row.HasSecret {
		t.Errorf("the form reads back: %s", w.Body)
	}
	// Saved again with the secret left blank: kept. Its own key door is shut.
	if w := call("POST", "/api/credentials", `{"name":"mail","type":"fields","base_url":"https://imap.example.org","fields":[{"name":"server","kind":"setting","value":"imap2.example.org"},{"name":"password","kind":"secret"}]}`); w.Code >= 300 {
		t.Fatalf("re-save: %d %s", w.Code, w.Body)
	}
	if err := Secure().SetOwnedSecret("alice", "mail", "x"); err == nil {
		t.Error("a whole key was set on it")
	}
	out, n := Secure().RedactSecretsFor("alice", "pw s3cret-pass-word")
	if n != 1 || strings.Contains(out, "s3cret") {
		t.Errorf("the kept value is not the saved one: %q", out)
	}
}

// The edit form keeps what a login is made of; its secret values are filled
// in under Connected accounts, as a key is, and the form says so.
func TestTheEditFormLeavesFieldValuesToConnectedAccounts(t *testing.T) {
	var rows *ui.FormField
	for i, f := range credentialEditFields() {
		if f.Field == "fields" {
			rows = &credentialEditFields()[i]
		}
	}
	if rows == nil || !strings.Contains(rows.Help, "filled in under Connected accounts") {
		t.Fatalf("the edit form does not say where its values go: %+v", rows)
	}
	for _, c := range rows.Columns {
		if c.Field == "secret_value" {
			t.Error("the edit form still takes secret values")
		}
	}
	add := false
	for _, f := range credentialFormFields() {
		if f.Field == "fields" {
			for _, c := range f.Columns {
				add = add || c.Field == "secret_value"
			}
		}
	}
	if !add {
		t.Error("the add form lost its secret values: setting one up is no longer one step")
	}
	if !strings.Contains(connectionsHTML, "fieldsForm(c, row)") || !strings.Contains(connectionsHTML, "fields:values") {
		t.Error("Connected accounts does not draw a fields credential's form")
	}
}

// A credential named any way is saved under the name made of it and the
// reply says so; one already a name saves quietly, as it always has.
func TestACredentialNamedAnyWayIsSavedAndSaysSo(t *testing.T) {
	app, req := authedExtensions(t)
	post := func(body string) *httptest.ResponseRecorder {
		r := req("POST", "/api/credentials")
		r.Body = readCloser(body)
		w := httptest.NewRecorder()
		serve(app)(w, r)
		return w
	}
	w := post(`{"name":"My Confluence","type":"bearer","base_url":"https://wiki.example.org","secret":"k-1"}`)
	if w.Code >= 300 || !strings.Contains(w.Body.String(), `"Saved as my_confluence."`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if _, ok := Secure().LoadUser("alice", "my_confluence"); !ok {
		t.Error("not saved as my_confluence")
	}
	if w := post(`{"name":"plain_api","type":"bearer","base_url":"https://wiki.example.org","secret":"k-2"}`); w.Code != 204 {
		t.Errorf("a name in the rule: %d %s", w.Code, w.Body)
	}
	if w := post(`{"name":" ?! ","type":"bearer","base_url":"https://wiki.example.org","secret":"k-3"}`); w.Code != 400 || !strings.Contains(w.Body.String(), "at least one letter or digit") {
		t.Errorf("no name in it: %d %s", w.Code, w.Body)
	}
}
