package customapps

// Who is using an app, told to the app: its page (app.me(), the "me" route)
// and its scripts (caller_username, caller_name, caller_email beside caller
// and caller_role). An agent knows who it is talking to; an app is part of
// gohort the same way, so it knows who is using it, and decides itself what
// it keeps about them, in their own records or in a shared collection.
//
// Read from the person's account on every request, never stored here. id is
// the alias an app's scripts have always had as caller (appscript.
// CallerAlias), kept so records an app already keyed by it still match;
// username is their gohort username; email is that username when it is an
// email address, as gohort itself treats it for notifications, and "" when
// it is not; name is their display name, or the username when they set none.

import (
	"net/http"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/tools/appscript"
)

// appPerson is one person as an app is told about them.
type appPerson struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Name     string `json:"name"`
	Email    string `json:"email"`
	Role     string `json:"role"`
}

// personFor is uid as spec's app is told about them.
func personFor(spec AppSpec, uid string) appPerson {
	uid = strings.TrimSpace(uid)
	p := appPerson{ID: appscript.CallerAlias(spec, uid), Username: uid, Name: uid, Role: spec.Role(uid)}
	if uid == "" {
		return p
	}
	if AuthDB != nil {
		if u, ok := AuthGetUser(AuthDB(), uid); ok && strings.TrimSpace(u.DisplayName) != "" {
			p.Name = strings.TrimSpace(u.DisplayName)
		}
	}
	if looksLikeEmail(uid) {
		p.Email = uid
	}
	return p
}

// looksLikeEmail reports whether s is an email address: one @ with text on
// both sides, a dot in the domain, and no spaces.
func looksLikeEmail(s string) bool {
	at := strings.LastIndex(s, "@")
	return at > 0 && at < len(s)-1 && strings.Contains(s[at+1:], ".") && !strings.ContainsAny(s, " \t\r\n")
}

// withPerson adds who is running a script to its args, after everything
// else, so neither a param nor a setting can name someone else.
func withPerson(args map[string]any, spec AppSpec, uid string) {
	p := personFor(spec, uid)
	args["caller"] = p.ID
	args["caller_role"] = p.Role
	args["caller_username"] = p.Username
	args["caller_name"] = p.Name
	args["caller_email"] = p.Email
}

// handleMe answers the page's app.me(): who is using the app.
func handleMe(w http.ResponseWriter, r *http.Request, spec AppSpec, uid string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	jsonapi.Write(w, personFor(spec, uid))
}
