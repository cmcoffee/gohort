package admin

// Each tier says whether it reads images, saved and read back like the other
// tier settings, under the key the loader reads, and offered on both forms as
// "Reads images" (stored inverted, so an unset key reads images as before).

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

func TestEachTierSaysWhetherItReadsImages(t *testing.T) {
	providedWorld(t)
	a := &AdminApp{db: &DBase{Store: kvlite.MemStore()}}
	for _, c := range []struct {
		table  string
		worker bool
		body   string
		want   bool
	}{
		{LLMTable, true, `{"provider":"llama.cpp","no_images":false}`, false},
		{LeadLLMTable, false, `{"provider":"vllm","no_images":true}`, true},
	} {
		w := httptest.NewRecorder()
		a.llmConfigRoutes(c.table, c.worker)(w, httptest.NewRequest("POST", "/api/llm", strings.NewReader(c.body)))
		if w.Code != 204 {
			t.Fatalf("%s save: %d %s", c.table, w.Code, w.Body.String())
		}
		w = httptest.NewRecorder()
		a.llmConfigRoutes(c.table, c.worker)(w, httptest.NewRequest("GET", "/api/llm", nil))
		var out map[string]any
		json.Unmarshal(w.Body.Bytes(), &out)
		if out["no_images"] != c.want {
			t.Errorf("%s read back no_images=%v", c.table, out["no_images"])
		}
		var stored bool
		a.db.Get(c.table, "no_images", &stored)
		if stored != c.want {
			t.Errorf("%s stored under a different key", c.table)
		}
	}
	for _, s := range (&AdminApp{}).llmSections()[:2] {
		forms := formPanelsIn(s.Body)
		if len(forms) != 1 {
			t.Fatalf("%s: body is %T with %d forms", s.Title, s.Body, len(forms))
		}
		panel := forms[0]
		found := false
		for _, f := range panel.Fields {
			if f.Field == "no_images" {
				found = f.Label == "Reads images" && f.Type == "toggle" && f.Invert
			}
		}
		if !found {
			t.Errorf("%s does not offer Reads images", s.Title)
		}
	}
}

// A lead not set up yet starts with Reads images off when the worker reads
// them, so pictures stay with the worker, and on when nothing else would see
// them or every model is declared private. A lead already set up keeps what
// it has: nothing stored changes.
func TestANewLeadStartsWithoutImages(t *testing.T) {
	prevAuth := AuthDB
	auth := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return auth }
	t.Cleanup(func() { AuthDB = prevAuth })
	a := &AdminApp{db: &DBase{Store: kvlite.MemStore()}}
	leadNoImages := func() any {
		w := httptest.NewRecorder()
		a.llmConfigRoutes(LeadLLMTable, false)(w, httptest.NewRequest("GET", "/api/llm", nil))
		var out map[string]any
		json.Unmarshal(w.Body.Bytes(), &out)
		return out["no_images"]
	}
	a.db.Set(LLMTable, "provider", "vllm")
	if got := leadNoImages(); got != true {
		t.Errorf("a new lead beside a worker that reads images starts reading them: no_images=%v", got)
	}
	a.db.Set(LLMTable, "no_images", true)
	if got := leadNoImages(); got != false {
		t.Errorf("a new lead starts blind beside a worker that cannot see either: no_images=%v", got)
	}
	a.db.Set(LLMTable, "no_images", false)
	auth.Set(WebTable, "all_llms_private", true)
	if got := leadNoImages(); got != false {
		t.Errorf("a new lead starts without images though every model is private: no_images=%v", got)
	}
	auth.Set(WebTable, "all_llms_private", false)
	a.db.Set(LeadLLMTable, "provider", "gemini")
	if got := leadNoImages(); got != false {
		t.Errorf("a lead already set up was changed: no_images=%v", got)
	}
}
