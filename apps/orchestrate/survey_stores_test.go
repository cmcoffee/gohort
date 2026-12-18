package orchestrate

import (
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appstores"
)

// Builder's survey shows the file stores and the commands registered on them,
// and the other sources an agent can attach, so a request naming one starts
// from what is there instead of rebuilding it.
func TestSurveyShowsFileStoresAndSources(t *testing.T) {
	prev := appstores.Provider
	appstores.Provider = fakeStoreCatalog{}
	t.Cleanup(func() { appstores.Provider = prev })
	RegisterReferenceSource(fakeRefSource{kind: "testfiles", label: "Test files"})
	_, _, user := newTestOrchestrate(t)
	pinRootDB(t)
	out := surveyWorkspace(user)
	for _, want := range []string{
		"FILE STORES (2)",
		`- Intake (store "intake"), 3 folder(s) | commands: extract (two steps)`,
		`- Analysis (store "analysis"), 0 folder(s), pulls from intake`,
		"SOURCES (", "- Test files: Prod logs (attach as testfiles:prod), Nightly capture.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("survey is missing %q:\n%s", want, out)
		}
	}
}

// A survey logs how long it took and names each section that took 100ms
// or more, so a slow one says where the time went.
func TestASurveyLogsItsSlowSections(t *testing.T) {
	t0 := time.Unix(1000, 0)
	st := newSurveyTimer(t0)
	st.mark("agents", t0.Add(20*time.Millisecond))
	st.mark("sources", t0.Add(1520*time.Millisecond))
	st.mark("apps", t0.Add(1619*time.Millisecond))
	st.mark("monitors", t0.Add(1719*time.Millisecond))
	got := st.line("u", t0.Add(1800*time.Millisecond))
	if want := `[builder.survey] user="u" took 1.8s, slow: sources 1.5s, monitors 100ms`; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if got := newSurveyTimer(t0).line("u", t0.Add(40*time.Millisecond)); got != `[builder.survey] user="u" took 40ms` {
		t.Errorf("a quick survey: %s", got)
	}
}
