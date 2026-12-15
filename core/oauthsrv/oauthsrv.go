// Package oauthsrv is gohort as an OAuth 2.1 authorization server, for MCP
// clients that take a server's address and nothing else and then expect to
// sign the person in (docs/design/mcp-server-oauth.md).
//
// A sign-in makes an ordinary MCP key: the person consents, an AccountToken
// of the MCP kind is minted with the scope they chose, and the client holds
// short-lived tokens that stand for it. Everything about what the key may do
// stays where it is (core/account_token.go, apps/mcpserver); this package is
// the protocol around minting it.
//
// Off unless an administrator turns it on, and never on without an External
// URL a client can trust: every address in the metadata comes from it, never
// from the request's Host, which is whatever the client sent.
package oauthsrv

import (
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strings"

	. "github.com/cmcoffee/gohort/core"
)

// SwitchKey is the administrator's switch for the whole feature.
const SwitchKey = "mcp_oauth_signin"

const (
	// asMetadataPath is the authorization server's metadata (RFC 8414), at
	// the root because the issuer is the deployment itself.
	asMetadataPath = "/.well-known/oauth-authorization-server"
	// prmPrefix is the protected resource metadata (RFC 9728), with the
	// resource's own path inserted after it.
	prmPrefix = "/.well-known/oauth-protected-resource/"
	// prmRoot is the same at the root, with no path. The MCP spec has a
	// client that missed the 401's pointer try the path form first and this
	// one next, so it describes the whole server, /mcp.
	prmRoot = "/.well-known/oauth-protected-resource"
	// Prefix is where the sign-in endpoints live.
	Prefix = "/oauth/"
)

func init() {
	RegisterTunable(TunableSpec{
		Key: SwitchKey, Category: "Sign-in & security", Label: "MCP clients may sign in with OAuth",
		Help: "Lets an MCP client that takes only a server address sign a person in and get an MCP key, " +
			"instead of the person pasting one. Needs the External URL: https unless it is a loopback address, and the bare address with no path.",
		Detail: "With this on, an MCP client connecting without a key is sent to sign in to gohort. The person " +
			"chooses what it may reach, as when making an MCP key on the Account page, and the key it makes is " +
			"listed and revoked there. Clients register themselves, so anyone who can reach this deployment can " +
			"start a sign-in; only a person who signs in and approves gets a key. It stays off while the " +
			"External URL is empty, not https, or has a path after the host, since every address a client is given comes from it. " +
			"Changing the External URL later means each client signs in again once.",
		Kind: KindBool, Default: 1, Min: 0, Max: 1})
	for _, p := range []string{asMetadataPath, prmPrefix, prmRoot} {
		RegisterPublicPath(p)
	}
	RegisterRootRoute(asMetadataPath, handleASMetadata)
	RegisterRootRoute(prmPrefix, handleResourceMetadata)
	RegisterRootRoute(prmRoot, handleResourceMetadata)
}

// Issuer is the deployment's External URL when it can stand as an OAuth
// issuer: https, or http on a loopback host, and the bare address with no
// path. "" when it cannot.
//
// No path, because the well-known documents sit at the host's root, with an
// issuer's path inserted after them (RFC 8414): a deployment served under
// /gohort would be found at /.well-known/oauth-authorization-server/gohort,
// on whatever serves the host's root, not here. Off rather than wrong.
func Issuer() string {
	if AuthDB == nil {
		return ""
	}
	db := AuthDB()
	if db == nil {
		return ""
	}
	var ext string
	db.Get(WebTable, "external_url", &ext)
	ext = strings.TrimRight(strings.TrimSpace(ext), "/")
	u, err := url.Parse(ext)
	if ext == "" || err != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" {
		return ""
	}
	switch u.Scheme {
	case "https":
		return ext
	case "http":
		if loopback(u.Hostname()) {
			return ext
		}
	}
	return ""
}

// Enabled reports whether MCP clients may sign in: the switch is on and the
// External URL can be the issuer.
func Enabled() bool { return TuneBool(SwitchKey) && Issuer() != "" }

// ResourceURL is the resource a token is issued for: the MCP address at
// path ("/mcp", "/mcp/app/<slug>") under the issuer, without a trailing
// slash, so "/mcp" and "/mcp/" name one resource.
func ResourceURL(path string) string {
	iss := Issuer()
	if iss == "" {
		return ""
	}
	return iss + "/" + strings.Trim(path, "/")
}

// Challenge answers a request that needs a token and has none with 401,
// naming the resource's metadata so the client can find the sign-in.
func Challenge(w http.ResponseWriter, resourcePath, msg string) {
	iss := Issuer()
	if iss != "" {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+iss+prmPrefix+strings.Trim(resourcePath, "/")+`"`)
	}
	http.Error(w, msg, http.StatusUnauthorized)
}

// handleASMetadata serves the authorization server's metadata, or 404 while
// the feature is off, so a deployment that has not chosen it looks as it did.
func handleASMetadata(w http.ResponseWriter, r *http.Request) {
	if corsPreflight(w, r, "GET, OPTIONS") {
		return
	}
	if !Enabled() || r.URL.Path != asMetadataPath {
		http.NotFound(w, r)
		return
	}
	iss := Issuer()
	writeJSON(w, map[string]any{
		"issuer":                                iss,
		"authorization_endpoint":                iss + Prefix + "authorize",
		"token_endpoint":                        iss + Prefix + "token",
		"registration_endpoint":                 iss + Prefix + "register",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"client_id_metadata_document_supported": true,
	})
}

// handleResourceMetadata serves the metadata of one MCP address: the whole
// server ("mcp") or one app ("mcp/app/<slug>").
func handleResourceMetadata(w http.ResponseWriter, r *http.Request) {
	if corsPreflight(w, r, "GET, OPTIONS") {
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, prmPrefix), "/")
	if r.URL.Path == prmRoot {
		rest = "mcp"
	}
	name, ok := resourceName(rest)
	if !Enabled() || !ok {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, map[string]any{
		"resource":                 ResourceURL(rest),
		"authorization_servers":    []string{Issuer()},
		"bearer_methods_supported": []string{"header"},
		"resource_name":            name,
	})
}

// resourceName names an MCP address under the site, and says whether it is
// one: the server itself, or one app's address.
func resourceName(path string) (string, bool) {
	if path == "mcp" {
		return "gohort MCP server", true
	}
	slug, found := strings.CutPrefix(path, "mcp/app/")
	if !found || slug == "" || strings.Contains(slug, "/") {
		return "", false
	}
	return "gohort app " + slug, true
}

// corsPreflight answers CORS for what a browser-based client calls directly:
// the metadata, registration and the token exchange. Anyone may call them,
// and none reads a cookie or hands back a secret of gohort's. Reports whether
// the request was a preflight and is answered.
func corsPreflight(w http.ResponseWriter, r *http.Request, methods string) bool {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	if r.Method != http.MethodOptions {
		return false
	}
	h.Set("Access-Control-Allow-Methods", methods)
	h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, MCP-Protocol-Version")
	h.Set("Access-Control-Max-Age", "600")
	w.WriteHeader(http.StatusNoContent)
	return true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func loopback(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
