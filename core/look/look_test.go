package look

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/ui"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A person picks their own theme and style while the administrator lets
// people choose, which is so until switched off. Off, everyone sees the
// default and their choice is kept for when it is switched back on. A theme
// that no longer exists, or a choice of none, follows the default, and a
// name that is not a theme is refused.
func TestAPersonChoosesTheirOwnLookWhileAllowed(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(db, "sam", "pw", false)
	prev := AuthDB
	AuthDB = func() Database { return db }
	t.Cleanup(func() { AuthDB = prev })

	var theme string
	for _, th := range ui.Themes() {
		if th.Name != ui.ActiveTheme() && th.Dark == "" {
			theme = th.Name
			break
		}
	}
	if theme == "" {
		t.Fatal("no second theme to choose")
	}
	if !PeopleChoose(db) {
		t.Fatal("a deployment that never decided does not let people choose")
	}
	if err := Set(db, "sam", theme, ui.StyleRetro); err != nil {
		t.Fatal(err)
	}
	if got, style := For(db, "sam"); got != theme || style != ui.StyleRetro {
		t.Errorf("sam's look: %q %q", got, style)
	}
	if err := Set(db, "sam", "no-such-theme", ""); err == nil {
		t.Error("a name that is not a theme was kept")
	}

	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(db, "sam")})
	if ui.ThemeFor(r) != theme || ui.StyleFor(r) != ui.StyleRetro {
		t.Errorf("a page for sam is drawn in %q %q", ui.ThemeFor(r), ui.StyleFor(r))
	}
	if ui.ThemeFor(httptest.NewRequest("GET", "/", nil)) != ui.ActiveTheme() {
		t.Error("a page for nobody is not drawn in the default")
	}

	SetPeopleChoose(db, false)
	if got, style := For(db, "sam"); got != "" || style != "" || ui.ThemeFor(r) != ui.ActiveTheme() {
		t.Errorf("switched off, sam still sees their own: %q %q", got, style)
	}
	if err := Set(db, "sam", theme, ""); err == nil || !strings.Contains(err.Error(), "administrator") {
		t.Errorf("a choice was taken while people may not choose: %v", err)
	}
	SetPeopleChoose(db, true)
	if got, _ := For(db, "sam"); got != theme {
		t.Errorf("switched back on, sam's choice did not return: %q", got)
	}
}
