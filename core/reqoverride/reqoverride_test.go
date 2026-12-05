package reqoverride

import (
	"context"
	"encoding/json"
	"testing"
)

// memStore is a Store in memory.
type memStore map[string]map[string][]byte

func (s memStore) Get(table, key string, out interface{}) bool {
	b, ok := s[table][key]
	return ok && json.Unmarshal(b, out) == nil
}
func (s memStore) Set(table, key string, v interface{}) {
	if s[table] == nil {
		s[table] = map[string][]byte{}
	}
	s[table][key], _ = json.Marshal(v)
}
func (s memStore) Keys(table string) []string {
	var out []string
	for k := range s[table] {
		out = append(out, k)
	}
	return out
}
func (s memStore) Unset(table, key string) { delete(s[table], key) }

// An override edits every request sent to its model, as data: a field left
// out, one set (making the objects on its path), one renamed. Edits that
// cannot apply are refused when saved; no edits removes it; a trial stands in
// for one model only.
func TestAnOverrideEditsItsModelsRequests(t *testing.T) {
	db := memStore{}
	body := []byte(`{"model":"m","continue_final_message":true,"max_tokens":5,"chat_template_kwargs":{"a":1}}`)
	if err := Set(db, Override{Model: "m", Reason: "test", Ops: []Op{
		{Op: "omit", Path: "continue_final_message"},
		{Op: "set", Path: "chat_template_kwargs.enable_thinking", Value: false},
		{Op: "set", Path: "extra.deep.flag", Value: "on"},
		{Op: "rename", Path: "max_tokens", To: "max_completion_tokens"},
	}}); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	json.Unmarshal(ApplyJSON(body, Load(db, "m")), &got)
	kw, _ := got["chat_template_kwargs"].(map[string]any)
	deep, _ := got["extra"].(map[string]any)["deep"].(map[string]any)
	if _, left := got["continue_final_message"]; left || kw["enable_thinking"] != false || kw["a"] != float64(1) ||
		deep["flag"] != "on" || got["max_completion_tokens"] != float64(5) || got["max_tokens"] != nil {
		t.Errorf("edited: %v", got)
	}
	if string(ApplyJSON(body, Load(db, "other"))) != string(body) {
		t.Error("another model's request was edited")
	}
	if string(ApplyJSON([]byte(`[1,2]`), Load(db, "m"))) != `[1,2]` {
		t.Error("a body that is not an object was changed")
	}
	if ops, ok := Trial(WithTrial(context.Background(), "m", []Op{{Op: "omit", Path: "x"}}), "m"); !ok || len(ops) != 1 {
		t.Error("a trial for its model")
	}
	if _, ok := Trial(WithTrial(context.Background(), "m", nil), "other"); ok {
		t.Error("a trial reached another model")
	}
	for _, bad := range []Op{{Op: "drop", Path: "x"}, {Op: "set", Path: "x"}, {Op: "omit", Path: "a[0]"}, {Op: "rename", Path: "x"}} {
		if Set(db, Override{Model: "m", Ops: []Op{bad}}) == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if Set(db, Override{Model: " ", Ops: []Op{{Op: "omit", Path: "x"}}}) == nil {
		t.Error("an override with no model was accepted")
	}
	if len(List(db)) != 1 || !Forget(db, "m") || len(List(db)) != 0 || Forget(db, "m") {
		t.Error("list or forget")
	}
	Set(db, Override{Model: "n", Ops: []Op{{Op: "omit", Path: "x"}}})
	Set(db, Override{Model: "n"})
	if _, ok := Get(db, "n"); ok {
		t.Error("saving no edits did not remove it")
	}
}
