// Package look is a person's own theme and style: the administrator's Theme
// and Style are the deployment's default, and each person may pick their own
// on their Account page while the administrator allows it ("People may
// choose their own theme", on until switched off).
//
// It lives apart from core so core gains no name for it (core is at its
// ceiling): the choice is two fields on the account (AuthUser.UITheme and
// UIStyle, empty following the default), and this package registers with the
// page renderer (ui.RegisterViewerLook) so every page drawn for someone signed
// in uses theirs. A page drawn for nobody, the sign-in page among them, uses
// the default. Switched off, everyone sees the default; their choices are
// kept, and return when it is switched back on.
package look

import (
	"fmt"
	"net/http"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/ui"
)

// offKey marks, in WebTable, that people may NOT choose their own look.
// Stored as off so a deployment that never decided lets them.
const offKey = "ui_people_choose_look_off"

func init() {
	ui.RegisterViewerLook(func(r *http.Request) (string, string) {
		if AuthDB == nil {
			return "", ""
		}
		return For(AuthDB(), AuthCurrentUser(r))
	})
}

// PeopleChoose reports whether people may pick their own theme and style.
func PeopleChoose(db Database) bool {
	if db == nil {
		return true
	}
	var off bool
	db.Get(WebTable, offKey, &off)
	return !off
}

// SetPeopleChoose records the administrator's answer.
func SetPeopleChoose(db Database, allow bool) {
	if db == nil {
		return
	}
	if allow {
		db.Unset(WebTable, offKey)
		return
	}
	db.Set(WebTable, offKey, true)
}

// Chosen is user's own theme and style as they chose them, "" for one that
// follows the default, whether or not they may choose now.
func Chosen(db Database, user string) (theme, style string) {
	if db == nil || strings.TrimSpace(user) == "" {
		return "", ""
	}
	u, ok := AuthGetUser(db, user)
	if !ok {
		return "", ""
	}
	return u.UITheme, u.UIStyle
}

// For is the theme and style user sees: their own while people may choose
// and each is still one that exists, "" for one that follows the default.
func For(db Database, user string) (theme, style string) {
	if !PeopleChoose(db) {
		return "", ""
	}
	theme, style = Chosen(db, user)
	if !ui.IsValidTheme(theme) {
		theme = ""
	}
	if !ui.IsValidStyle(style) {
		style = ""
	}
	return theme, style
}

// Set records user's choice: a theme and a style, each "" to follow the
// default. Refused while people may not choose, or for one that does not
// exist.
func Set(db Database, user, theme, style string) error {
	if !PeopleChoose(db) {
		return fmt.Errorf("the administrator sets the theme and style for everyone")
	}
	theme, style = strings.TrimSpace(theme), strings.TrimSpace(style)
	if theme != "" && !ui.IsValidTheme(theme) {
		return fmt.Errorf("there is no theme %q", theme)
	}
	if style != "" && !ui.IsValidStyle(style) {
		return fmt.Errorf("there is no style %q", style)
	}
	u, ok := AuthGetUser(db, user)
	if !ok {
		return fmt.Errorf("no such account")
	}
	u.UITheme, u.UIStyle = theme, style
	db.Set(AuthTable, "user:"+u.Username, u)
	return nil
}
