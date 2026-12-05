package admin

import (
	"context"
	"encoding/json"
	"hash/fnv"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/notices"
	"github.com/cmcoffee/gohort/core/staticembed"
	"github.com/cmcoffee/snugforge/kvlite"
)

// wordVector embeds text as a bag of its words, hashed into 256 dimensions:
// texts sharing words point the same way, texts sharing none are near
// orthogonal. firstOnly keeps only the first word, which is what an embedder
// pooling on the first token returns.
func wordVector(text string, firstOnly bool) []float64 {
	v := make([]float64, 256)
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) })
	if firstOnly && len(words) > 1 {
		words = words[:1]
	}
	for _, w := range words {
		h := fnv.New32a()
		h.Write([]byte(w))
		v[h.Sum32()%256]++
	}
	var n float64
	for _, x := range v {
		n += x * x
	}
	if n > 0 {
		for i := range v {
			v[i] /= math.Sqrt(n)
		}
	}
	return v
}

// wordEmbedServer answers OpenAI-shaped embedding requests with wordVector,
// one vector per input, and records each request's model and key.
func wordEmbedServer(t *testing.T, firstOnly bool, got *[]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		model := writeWordVectors(w, r, firstOnly)
		if got != nil {
			*got = append(*got, r.URL.Path+" "+r.Header.Get("Authorization")+" "+model)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// writeWordVectors answers one OpenAI-shaped embedding request with
// wordVector, one vector per input, and returns the model it named.
func writeWordVectors(w http.ResponseWriter, r *http.Request, firstOnly bool) string {
	var body struct {
		Model string          `json:"model"`
		Input json.RawMessage `json:"input"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	var inputs []string
	if json.Unmarshal(body.Input, &inputs) != nil {
		var one string
		json.Unmarshal(body.Input, &one)
		inputs = []string{one}
	}
	var data []map[string]any
	for _, in := range inputs {
		data = append(data, map[string]any{"embedding": wordVector(in, firstOnly)})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"data": data})
	return body.Model
}

// embedWorld is a store, an admin and an embedder at srv, configured with the
// query prefix given.
func embedWorld(t *testing.T, srv *httptest.Server, queryPrefix string) {
	t.Helper()
	saved, savedAuth, savedCfg := RootDB, AuthDB, GetEmbeddingConfig()
	RootDB = &DBase{Store: kvlite.MemStore()}
	adb := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return adb }
	t.Cleanup(func() { RootDB, AuthDB = saved, savedAuth; SetEmbeddingConfig(savedCfg) })
	embedConnector(t, "vec", srv.URL, "m")
	cfg, err := resolveEmbedding(EmbeddingConfig{Enabled: true, Provider: "vec", QueryPrefix: queryPrefix}, nil)
	if err != nil {
		t.Fatal(err)
	}
	SetEmbeddingConfig(cfg)
}

// An embedder pooling on the first token gives every query the same vector
// once the query instruction is added: that is named, with the fix. Without
// the instruction it still cannot tell an answer from an unrelated page. A
// working one passes.
func TestTheEmbedderCheckNamesVectorsThatDoNotTellTextsApart(t *testing.T) {
	embedWorld(t, wordEmbedServer(t, true, nil), qwen3QueryPrefix)
	problem, dims, err := embedderProblem(context.Background())
	if err != nil || dims != 256 || !strings.Contains(problem, "same vector") || !strings.Contains(problem, "--pooling last") {
		t.Errorf("first-token pooling under a query instruction: %q (%d dims, %v)", problem, dims, err)
	}

	embedWorld(t, wordEmbedServer(t, true, nil), "")
	if problem, _, _ := embedderProblem(context.Background()); !strings.Contains(problem, "do not tell related text from unrelated") {
		t.Errorf("first-token pooling with no instruction: %q", problem)
	}

	embedWorld(t, wordEmbedServer(t, false, nil), qwen3QueryPrefix)
	if problem, _, err := embedderProblem(context.Background()); problem != "" || err != nil {
		t.Errorf("a working embedder: %q %v", problem, err)
	}
}

// The Test fails an embedder that answers with vectors that are wrong, and
// says why; one that works passes and says it was checked.
func TestTheEmbeddingsTestFailsVectorsThatAreWrong(t *testing.T) {
	test := func() map[string]any {
		a := &AdminApp{db: RootDB}
		out, _ := a.handleEmbeddingsTest(&jsonapi.Call{R: httptest.NewRequest("POST", "/api/embeddings/test", nil)},
			withSettings[EmbeddingConfig]{Form: EmbeddingConfig{Enabled: true, Provider: "vec", QueryPrefix: qwen3QueryPrefix}})
		body, _ := out.(map[string]any)
		return body
	}
	embedWorld(t, wordEmbedServer(t, true, nil), qwen3QueryPrefix)
	if body := test(); body["ok"] != false || !strings.Contains(body["error"].(string), "the vectors are wrong") || !strings.Contains(body["error"].(string), "same vector") {
		t.Errorf("a broken embedder's Test: %v", body)
	}
	embedWorld(t, wordEmbedServer(t, false, nil), qwen3QueryPrefix)
	if body := test(); body["ok"] != true || !strings.Contains(body["message"].(string), "tell related text from unrelated") {
		t.Errorf("a working embedder's Test: %v", body)
	}
}

// The background check tells each administrator once when the embedder turns
// broken, not again while it stays so, and lets go when it is fixed. An
// embedder that does not answer keeps the last result.
func TestTheBackgroundCheckTellsTheAdminsOnce(t *testing.T) {
	embedWorld(t, wordEmbedServer(t, true, nil), qwen3QueryPrefix)
	adb := AuthDB()
	adb.Set(AuthTable, "user:root@example.com", AuthUser{Username: "root@example.com", Admin: true})
	adb.Set(AuthTable, "user:pat@example.com", AuthUser{Username: "pat@example.com"})
	was := checkEmbedderOnce(context.Background(), "")
	if was == "" {
		t.Fatal("a broken embedder passed")
	}
	was = checkEmbedderOnce(context.Background(), was)
	got := notices.List(RootDB, "root@example.com")
	if len(got) != 1 || got[0].Count != 1 || !strings.Contains(got[0].Body, "Re-embed EVERY chunk") {
		t.Errorf("the admin's notices: %+v", got)
	}
	if n := notices.List(RootDB, "pat@example.com"); len(n) != 0 {
		t.Errorf("someone who is not an admin was told: %+v", n)
	}

	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer down.Close()
	embedConnector(t, "vec", down.URL, "m")
	if still := checkEmbedderOnce(context.Background(), was); still != was {
		t.Errorf("an embedder that did not answer changed the result: %q", still)
	}

	embedConnector(t, "vec", wordEmbedServer(t, false, nil).URL, "m")
	if fixed := checkEmbedderOnce(context.Background(), was); fixed != "" {
		t.Errorf("a fixed embedder: %q", fixed)
	}
}

// everySent reports whether at least one request was made and every one
// satisfies ok: the Test now makes several, each of which must carry the
// form's choice.
func everySent(got []string, ok func(string) bool) bool {
	for _, s := range got {
		if !ok(s) {
			return false
		}
	}
	return len(got) > 0
}

// A save that puts an embedder with wrong vectors to use still saves, and
// says what is wrong while the person is looking; a working one saves quietly.
func TestASaveSaysWhenTheVectorsAreWrong(t *testing.T) {
	save := func() any {
		a := &AdminApp{db: RootDB}
		out, err := a.handleEmbeddingsSave(&jsonapi.Call{R: httptest.NewRequest("POST", "/api/embeddings", nil)},
			withSettings[EmbeddingConfig]{Form: EmbeddingConfig{Enabled: true, Provider: "vec", QueryPrefix: qwen3QueryPrefix}})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	embedWorld(t, wordEmbedServer(t, true, nil), qwen3QueryPrefix)
	out := save()
	if m, _ := out.(map[string]string); !strings.HasPrefix(m["message"], "Saved, but the embedder's vectors are wrong.") {
		t.Errorf("a broken embedder's save: %v", out)
	}
	var stored EmbeddingConfig
	if !RootDB.Get(EmbeddingTable, "current", &stored) || stored.Provider != "vec" {
		t.Errorf("the save was not kept: %+v", stored)
	}
	embedWorld(t, wordEmbedServer(t, false, nil), qwen3QueryPrefix)
	if m, _ := save().(map[string]string); strings.Contains(m["message"], "vectors are wrong") {
		t.Errorf("a working embedder's save: %v", m)
	}
}

// The built-in embedder passes the check it is held to every few hours, so an
// instance that never chose an embedder is not told its vectors are broken.
// Run when GOHORT_TEST_STATICEMBED names a folder holding the model (a test
// does not download it), as core/staticembed's real-model test is.
func TestTheBuiltinEmbedderPassesTheCheck(t *testing.T) {
	dir := os.Getenv("GOHORT_TEST_STATICEMBED")
	if dir == "" {
		t.Skip("GOHORT_TEST_STATICEMBED is not set")
	}
	saved, savedCfg := RootDB, GetEmbeddingConfig()
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = saved; SetEmbeddingConfig(savedCfg) })
	SetBuiltinEmbedderDir(filepath.Dir(dir))
	SetEmbeddingConfig(BuiltinEmbeddingConfig())
	problem, dims, err := embedderProblem(context.Background())
	if err != nil || problem != "" || dims != staticembed.Dims {
		t.Errorf("the built-in embedder: %q (%d dims, %v)", problem, dims, err)
	}
	q, _ := Embed(context.Background(), embedProbeQuestion)
	o, _ := Embed(context.Background(), embedProbeOther)
	a, _ := EmbedDocument(context.Background(), embedProbeAnswer)
	u, _ := EmbedDocument(context.Background(), embedProbeUnrelated)
	t.Logf("unrelated questions %.3f (fails at %.2f); answer %.3f, unrelated page %.3f, margin %.3f (needs %.2f)",
		Cosine(q, o), embedSameVector, Cosine(q, a), Cosine(q, u), Cosine(q, a)-Cosine(q, u), embedMinMargin)
}
