package admin

import (
	"net/http"
	"strings"

	. "github.com/cmcoffee/gohort/core"
)

// handleMCPOAuthStart begins the per-user OAuth connect for a hosted MCP
// server. It 302-redirects the browser to the authorization server, so
// the "Connect" row button (a GET that opens this in a new tab) flows
// straight into the consent screen. The redirect_uri is derived from
// this request's host so it matches the callback route below.
func (a *AdminApp) handleMCPOAuthStart(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" {
		http.Error(w, "name required", http.StatusBadRequest)
		return
	}
	user := AuthCurrentUser(r)
	if user == "" {
		http.Error(w, "not logged in", http.StatusUnauthorized)
		return
	}
	callback, err := mcpOAuthCallbackURL(r)
	if err != nil {
		mcpOAuthResultPage(w, "Could not start authorization for "+name+":\n\n"+err.Error())
		return
	}
	authURL, err := MCP().StartOAuth(user, name, callback)
	if err != nil {
		mcpOAuthResultPage(w, "Could not start authorization for "+name+":\n\n"+err.Error())
		return
	}
	http.Redirect(w, r, authURL, http.StatusFound)
}

// handleMCPOAuthCallback redeems the authorization code. The state is the
// unguessable secret tying the callback to the pending request (and the
// authorizing user), so this needs no admin check of its OWN — but note
// it gets one anyway: the whole admin sub-mux is gated behind
// AuthIsAdmin (see admin.go), so a non-admin who arrives here is
// refused before this runs.
//
// That is why the per-user flow has a separate callback under /account
// (account.go: mcpConnectCallbackURI) rather than sharing this path.
// The two are otherwise interchangeable — both call the same
// MCP().CompleteOAuth, which looks the pending request up by state — so
// a provider with a pre-registered client must have BOTH redirect URIs
// registered, and the admin form's Client ID help says so.
func (a *AdminApp) handleMCPOAuthCallback(w http.ResponseWriter, r *http.Request) {
	user := AuthCurrentUser(r)
	if user == "" {
		http.Error(w, "not logged in", http.StatusUnauthorized)
		return
	}
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		mcpOAuthResultPage(w, "Authorization was declined or failed: "+e+" "+q.Get("error_description"))
		return
	}
	code, state := q.Get("code"), q.Get("state")
	if code == "" || state == "" {
		mcpOAuthResultPage(w, "Missing authorization code or state.")
		return
	}
	if err := MCP().CompleteOAuth(state, code, user); err != nil {
		mcpOAuthResultPage(w, "Could not complete the connection:\n\n"+err.Error())
		return
	}
	mcpOAuthResultPage(w, "Connected. You can close this tab and return to Admin -> MCP Servers.")
}

// mcpOAuthCallbackURL is the absolute callback URL on this site (SiteBase:
// the External URL first, as the account flow does, since the request's Host
// is whatever the client sent). Must be https or localhost (OAuth 2.1 +
// Atlassian requirement); plain http on a non-local host will be rejected by
// the authorization server.
func mcpOAuthCallbackURL(r *http.Request) (string, error) {
	base, err := SiteBase(r)
	if err != nil {
		return "", err
	}
	return base + "/admin/api/mcp-servers/oauth/callback", nil
}

// mcpOAuthResultPage renders a minimal self-contained result page (no
// proxied assets needed — this tab may be a fresh OAuth popup).
func mcpOAuthResultPage(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(`<!DOCTYPE html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>MCP Connect</title>` +
		`<style>html,body{height:100%;margin:0}body{background:#0d1117;color:#c9d1d9;` +
		`font-family:-apple-system,system-ui,sans-serif;display:flex;align-items:center;justify-content:center}` +
		`.card{max-width:480px;width:90%;background:#161b22;border:1px solid #30363d;border-radius:10px;padding:28px;white-space:pre-wrap;line-height:1.5}</style>` +
		`</head><body><div class="card">` + htmlEscape(msg) + `</div></body></html>`))
}

// htmlEscape is a tiny escaper for the result message (avoids importing
// html/template for one string).
func htmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}
