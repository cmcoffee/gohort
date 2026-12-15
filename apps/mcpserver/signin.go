package mcpserver

import (
	"net/http"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/oauthsrv"
)

// signInFirst sends a client that carries nothing naming a person to sign in,
// when OAuth sign-in is on (core/oauthsrv): a 401 whose header gives the
// address of the sign-in. Such a client starts its sign-in on that answer and
// on nothing else, so the open handshake that serves pasted keys would leave
// it connected with no way in.
//
// Only a request with no session, no pasted key and no token that resolves is
// answered so. A pasted key that is wrong keeps today's answer, a tool error
// saying so, since its client does not sign in; and a browser asking for the
// status page is not a client. Reports whether it answered.
//
// A token from a sign-in is good at the address it was issued for and no
// other (tokenForAnotherAddress).
func signInFirst(w http.ResponseWriter, r *http.Request, resourcePath string) bool {
	if tokenForAnotherAddress(w, r, resourcePath) {
		return true
	}
	if !oauthsrv.Enabled() {
		return false
	}
	if r.Method == http.MethodGet && !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		return false
	}
	if AuthCurrentUser(r) != "" || APIKeyUser(r) != "" || strings.TrimSpace(r.Header.Get("X-API-Key")) != "" {
		return false
	}
	Log("[mcpserver] %s %s: no key or token, sent to sign in", r.Method, resourcePath)
	oauthsrv.Challenge(w, resourcePath, "Unauthorized: sign in to gohort to use this MCP server.")
	return true
}

// tokenForAnotherAddress refuses a sign-in token at an address other than the
// one it was issued for, and reports whether it answered. One issued for an
// app's address does not open the whole server, nor another app. Asked on
// every MCP address, the app's plain-HTTP paths and the app handlers' too,
// and with sign-in switched off as well, since a token issued before still
// resolves: it was asked at two addresses only, of a token sent the one way.
func tokenForAnotherAddress(w http.ResponseWriter, r *http.Request, resourcePath string) bool {
	res, isToken := oauthsrv.AccessResource(r)
	if !isToken || res == "" || res == oauthsrv.ResourceURL(resourcePath) {
		return false
	}
	Log("[mcpserver] %s %s: a token issued for %s, refused here", r.Method, resourcePath, res)
	oauthsrv.Challenge(w, resourcePath, "Unauthorized: this token was issued for another address. Sign in to this one.")
	return true
}
