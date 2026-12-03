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
	"context"
	"encoding/json"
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
// else, so neither a param nor a setting can name someone else. r, when
// given, is the request the run is for: a test load is told of the stand-in.
func withPerson(args map[string]any, spec AppSpec, uid string, r ...*http.Request) {
	p := personFor(spec, uid)
	if len(r) > 0 {
		p = personForRequest(r[0], spec, uid)
	}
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
	jsonapi.Write(w, personForRequest(r, spec, uid))
}

// A test load (a page check, or an assistant's one-off load of a working copy,
// try_page) is told of a stand-in person rather than the owner: the page shows
// a name and an email, so the assistant sees that its use of app.me() works,
// and the owner's own details never reach its screenshots or its checks. The
// id and role stay the owner's, so what the app keys on them and what a
// manager may do behave as they will for real.
const (
	standInName  = "Test Person"
	standInEmail = "test.person@example.com"
)

type testLoadKey struct{}

// withTestLoad marks r as a test load.
func withTestLoad(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), testLoadKey{}, true))
}

// isTestLoad reports whether r is a test load.
func isTestLoad(r *http.Request) bool {
	if r == nil {
		return false
	}
	v, _ := r.Context().Value(testLoadKey{}).(bool)
	return v
}

// personForRequest is uid as the app is told about them on r: the stand-in
// on a test load.
func personForRequest(r *http.Request, spec AppSpec, uid string) appPerson {
	p := personFor(spec, uid)
	if isTestLoad(r) {
		p.Username, p.Name, p.Email = standInEmail, standInName, standInEmail
	}
	return p
}

// standInRoute answers, on a test load, a route the load may not really use
// with a stand-in the page can carry on with, and reports whether it did: a
// refusal read as the app being broken, so the assistant chased a fault the
// app does not have. What acts on its own (the app's chat, a pipeline, a file
// written to disk) is still refused.
func standInRoute(w http.ResponseWriter, r *http.Request, rest string) bool {
	switch {
	case rest == "ask" && r.Method == http.MethodPost:
		var in struct {
			JSON bool `json:"json"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		text := "(A stand-in answer: the app's agent is not asked on a test load.)"
		if in.JSON {
			text = "{}"
		}
		jsonapi.Write(w, map[string]any{"text": text, "stand_in": true})
		return true
	case rest == "work" && r.Method == http.MethodGet:
		jsonapi.Write(w, map[string]any{"items": []any{}})
		return true
	case rest == "files" && r.Method == http.MethodGet:
		jsonapi.Write(w, map[string]any{"files": []any{}})
		return true
	}
	return false
}
