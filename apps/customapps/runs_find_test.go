package customapps

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/tools/appscript"
)

// The search names the one record a data source fails on, by halves; says
// the script is to blame when it fails with none; says it is the amount when
// no single record breaks it; says nothing breaks it when nothing does; and
// ends when it is stopped.
func TestSearchRecordsFindsTheRecordThatBreaksASource(t *testing.T) {
	recs := []map[string]any{}
	for i := 0; i < 37; i++ {
		recs = append(recs, map[string]any{"id": "r" + commaInt(i), "score": i})
	}
	recs[29]["score"] = ""
	failsOn := func(bad func([]map[string]any) bool) (recordTry, *int) {
		n := 0
		return func(_ context.Context, set []map[string]any) string {
			n++
			if bad(set) {
				return "printed no valid JSON: it printed: Traceback ValueError"
			}
			return ""
		}, &n
	}
	var lines []string
	progress := func(l string) { lines = append(lines, l) }

	try, n := failsOn(func(set []map[string]any) bool {
		for _, r := range set {
			if r["score"] == "" {
				return true
			}
		}
		return false
	})
	got, err := searchRecords(context.Background(), recs, "id", try, progress)
	if err != nil || !strings.HasPrefix(got, "Record r29 breaks it. On that record alone it printed no valid JSON") || !strings.Contains(got, `"score":""`) {
		t.Errorf("one bad record: %q %v", got, err)
	}
	if *n > 2+2*6 || len(lines) != *n || !strings.HasPrefix(lines[0], "try 1 of at most 14, on 37 record(s)") {
		t.Errorf("%d tries, progress %q", *n, lines)
	}

	try, _ = failsOn(func([]map[string]any) bool { return true })
	if got, _ := searchRecords(context.Background(), recs, "id", try, progress); !strings.HasPrefix(got, "It fails even with no records, so no record is to blame: the trouble is in the script's own work") {
		t.Errorf("a broken script: %q", got)
	}
	try, _ = failsOn(func(set []map[string]any) bool { return len(set) > 30 })
	if got, _ := searchRecords(context.Background(), recs, "id", try, progress); !strings.HasPrefix(got, "No single record breaks it: it fails on 37 records together") {
		t.Errorf("too many records: %q", got)
	}
	try, _ = failsOn(func([]map[string]any) bool { return false })
	if got, _ := searchRecords(context.Background(), recs, "id", try, progress); !strings.HasPrefix(got, "It printed its JSON on your 37 record(s): none of them breaks it now.") {
		t.Errorf("nothing breaks it: %q", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	stopping := func(_ context.Context, set []map[string]any) string {
		if len(set) < 37 {
			cancel()
		}
		return "printed no valid JSON"
	}
	if got, err := searchRecords(ctx, recs, "id", stopping, progress); err == nil || got != "" {
		t.Errorf("stopped: %q %v", got, err)
	}
}

// On the runs page: the owner starts a search, follows it, and reads what it
// found; its tries add no runs; someone the app is shared with cannot reach
// it; a data source that does not read the records is not offered.
func TestFindTheRecordOnTheRunsPage(t *testing.T) {
	T := sharingTestApp(t)
	spec := SaveAppSpec(AppSpec{Slug: "board", Name: "Board", Owner: "alice", RecordKey: "id",
		DataSources: []AppDataSource{{Name: "scores", Script: "recs = records()"}, {Name: "clock", Script: "print('{}')"}}})
	db := T.recordBase(spec, "alice")
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		db.Set(appscript.RecordsTable(spec.Slug), id, map[string]any{"id": id, "score": 1})
	}
	db.Set(appscript.RecordsTable(spec.Slug), "c", map[string]any{"id": "c", "score": "n/a"})
	prev := runAppScript
	t.Cleanup(func() { runAppScript = prev })
	runAppScript = func(j appscript.Job) (string, error) {
		if j.Ctx == nil {
			t.Error("a try ran without the search's context: Stop could not end it")
		}
		if strings.Contains(j.Args["records"].(string), `"n/a"`) {
			return "Traceback: ValueError: could not convert string to float: 'n/a'", nil
		}
		return "[]", nil
	}
	get := func(user, path string) map[string]any {
		w := appAs(t, T, spec, user, httptest.NewRequest(http.MethodGet, "/apps/board/"+path, nil))
		var v map[string]any
		json.Unmarshal(w.Body.Bytes(), &v)
		return v
	}

	w := appAs(t, T, spec, "alice", httptest.NewRequest(http.MethodGet, "/apps/board/_runs/find", nil))
	var rows []map[string]any
	if json.Unmarshal(w.Body.Bytes(), &rows); len(rows) != 1 || rows[0]["name"] != "scores" || rows[0]["history"] != "It has not run yet." {
		t.Fatalf("the sources offered: %d %s", w.Code, w.Body)
	}
	if w := appAs(t, T, spec, "alice", httptest.NewRequest(http.MethodPost, "/apps/board/_runs/find/scores", strings.NewReader("{}"))); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"running":true`) {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	var st map[string]any
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if st = get("alice", "_runs/find/scores/progress"); st["done"] == true {
			break
		}
	}
	if out, _ := st["outcome"].(string); !strings.HasPrefix(out, "Record c breaks it. On that record alone it printed no valid JSON: it printed: Traceback: ValueError") {
		t.Fatalf("what it found: %v", st)
	}
	if runs := appscript.RecentRuns("alice", "board"); len(runs) != 0 {
		t.Errorf("the search's tries were added to the runs: %+v", runs)
	}

	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/apps/board/_runs/find", nil),
		httptest.NewRequest(http.MethodPost, "/apps/board/_runs/find/scores", strings.NewReader("{}")),
		httptest.NewRequest(http.MethodGet, "/apps/board/_runs/find/scores/progress", nil),
	} {
		if w := appAs(t, T, spec, "bob", req); w.Code != http.StatusNotFound {
			t.Errorf("someone it is shared with reached %s %s: %d", req.Method, req.URL.Path, w.Code)
		}
	}
	if w := appAs(t, T, spec, "alice", httptest.NewRequest(http.MethodPost, "/apps/board/_runs/find/clock", strings.NewReader("{}"))); w.Code != http.StatusNotFound {
		t.Errorf("a source that does not read the records was searched: %d", w.Code)
	}
}

// The runs page offers the search only when a data source reads the records.
func TestTheRunsPageOffersTheSearch(t *testing.T) {
	T := sharingTestApp(t)
	page := func(spec AppSpec) string {
		w := httptest.NewRecorder()
		T.handleRunsPage(w, httptest.NewRequest(http.MethodGet, "/apps/x/_runs", nil), spec, true)
		return w.Body.String()
	}
	reads := AppSpec{Slug: "x", Name: "X", DataSources: []AppDataSource{{Name: "s", Script: "recs = records()"}}}
	if p := page(reads); !strings.Contains(p, "Find the record") || !strings.Contains(p, "/_runs/find/{name}/stop") {
		t.Error("the runs page does not offer the search")
	}
	reads.DataSources[0].Script = "print('{}')"
	if p := page(reads); strings.Contains(p, "Find the record") {
		t.Error("the search was offered with nothing that reads the records")
	}
}
