// Package mcpserver exposes gohort's agents to an external MCP client
// (Claude Desktop) over a minimal JSON-RPC endpoint. It is the inverse of
// core/mcp_manager.go: that dials OUT to remote MCP servers; this lets a
// remote MCP client call IN and drive a gohort agent.
//
// Why this exists: Claude Desktop is a stateless client with no daemon, so it
// cannot do "every morning at 8". gohort is a persistent server that already
// schedules (standing agents). This bridges the gap: Claude asks the agent to
// set something up, gohort owns the durable execution and delivery.
//
// Auth is an MCP key, a personal access token from the Account page, in
// X-API-Key. Dispatch runs through core.RunMCPAgent, which is synchronous and returns
// the agent's reply: a perfect fit for an MCP tools/call round trip.
//
// Transport note: this speaks JSON-RPC over a single POST, not the full MCP
// Streamable-HTTP spec (no SSE channel, no session ids). The local stdio shim
// is what makes Claude Desktop happy, and for a single local user that is
// enough. Grow to full Streamable HTTP only for a remote connector.
//
// Not enabled by default. Turn it on with a blank import in agents.go:
//
//	_ "github.com/cmcoffee/gohort/apps/mcpserver"
package mcpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/apphandlers"
	"github.com/cmcoffee/gohort/core/netgate"
	"github.com/cmcoffee/gohort/core/ui"
)

func init() {
	RegisterApp(new(MCPServer))
	// Declare the MCP endpoint as an admin-gateable, per-key feature — the
	// same two-tier control the /v1 endpoint has. Without this, a personal
	// access token the user scoped to NOTHING (or to openai only) still
	// dispatched agents over MCP: the endpoint authenticated the key but
	// never consulted its scope. Admin gate defaults open (live feature,
	// non-breaking); the per-key gate honors AccountToken.Scope.Features
	// with the usual nil-scope legacy grandfather.
	RegisterShareableFeature(ShareableFeature{
		Key:   MCPFeatureKey,
		Label: "MCP endpoint (external clients)",
		Desc:  "Let a user's personal access tokens dispatch their MCP-exposed agents from an external MCP client (e.g. Claude Desktop).",
	})
}

// MCPFeatureKey gates the /mcp/ endpoint per admin policy and per key scope.
const MCPFeatureKey = "mcp"

// defaultAgentLabel is the default agent as a person knows it: its name, with
// the id a client passes beside it.
func defaultAgentLabel(user string) string {
	for _, o := range AgentNameOptions(user) {
		if o.Value == defaultAgent && strings.TrimSpace(o.Label) != "" && o.Label != defaultAgent {
			return o.Label + " (" + defaultAgent + ")"
		}
	}
	return defaultAgent
}

// defaultAgent is where an un-targeted ask lands. seed-chat absorbed the
// Operator, so it carries the scheduling tool (schedule).
const defaultAgent = "seed-chat"

// mcpSession is the single rolling thread Claude Desktop talks to. It is
// owner-scoped by RunMCPAgent (runs under the resolved user's store), so
// one constant is fine for a single-user deployment.
const mcpSession = MCPThreadPrefix

type MCPServer struct {
	AppCore
}

// --- core.Agent interface (dashboard-only app) -------------------------------

func (T MCPServer) Name() string         { return "mcpserver" }
func (T MCPServer) SystemPrompt() string { return "" }
func (T MCPServer) Desc() string {
	return "Apps: MCP server - expose gohort agents to an external MCP client."
}
func (T *MCPServer) Init() error { return T.Flags.Parse() }
func (T *MCPServer) Main() error {
	Log("mcpserver is dashboard/endpoint-only. Start with: gohort serve")
	return nil
}

// --- core.WebApp (SimpleWebApp) ----------------------------------------------

func (T *MCPServer) WebPath() string { return "/mcp" }
func (T *MCPServer) WebName() string { return "MCP Server" }
func (T *MCPServer) WebDesc() string { return "External MCP client bridge." }

// WebHidden keeps the /mcp/ endpoint mounted but drops the dashboard tile —
// the human-facing info now lives as a section in Bridges, so a standalone
// tile would be redundant. The
// status page at /mcp/ still renders for anyone who navigates there directly.
func (T *MCPServer) WebHidden() bool { return true }

func (T *MCPServer) Routes() {
	// Public path: auth is the X-API-Key header, NOT a dashboard cookie, so it
	// must bypass AuthMiddleware. Mirrors how bridges registers /api/hook.
	RegisterPublicPath("/mcp/")
	T.mountBare()
	T.HandleFunc("/", T.handle)
	// One app as its own server (app_server.go).
	T.HandleFunc("/app/", T.handleApp)
	// An app that takes requests, at its own address (app_handlers.go).
	for _, h := range apphandlers.All() {
		T.HandleFunc("/"+h.Name+"/", T.handleAppHandler)
	}
	T.HandleFunc("/status", T.handleStatus) // JSON for the status page (auth'd in-handler)
}

// bareAddress is the server's address without its trailing slash. It is the
// resource a sign-in names ("<External URL>/mcp"), and a client may keep the
// address that way: Claude's connectors post there. Under the app's mount
// alone it was refused by the session layer before the server saw it (no
// log line, no sign-in pointer), and past that the mux answers with a
// redirect a POST does not follow.
const bareAddress = "/mcp"

// mountBare serves bareAddress to MCP clients as the server itself.
func (T *MCPServer) mountBare() {
	RegisterPublicPath(bareAddress)
	RegisterRootRoute(bareAddress, T.handleBare)
}

// handleBare is the server at bareAddress. A browser asking for the status
// page is sent to "/mcp/" as before: the page reads "status" relative to its
// own address, which from "/mcp" would be "/status".
func (T *MCPServer) handleBare(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		to := bareAddress + "/"
		if r.URL.RawQuery != "" {
			to += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, to, http.StatusMovedPermanently)
		return
	}
	T.handle(w, r)
}

// handle dispatches by method. MCP's Streamable HTTP transport opens the
// server→client channel with a GET (an SSE stream) and sends JSON-RPC with
// POST; a POST-only endpoint 405s the GET and the client never connects.
func (T *MCPServer) handle(w http.ResponseWriter, r *http.Request) {
	if signInFirst(w, r, "/mcp") {
		return
	}
	switch r.Method {
	case http.MethodGet:
		// An MCP client opens the server→client channel with
		// Accept: text/event-stream; a browser hitting the dashboard tile
		// sends text/html. Stream to the former, show a status page to the
		// latter (so clicking the tile isn't a hung event-stream).
		if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			T.handleSSE(w, r)
		} else {
			T.handleStatusPage(w, r)
		}
	case http.MethodPost:
		T.handleRPC(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleStatusPage renders the human-facing dashboard view: what the endpoint
// is, how to connect, and what it exposes. Auth'd as a normal dashboard page.
// The protocol side authenticates itself: the POST handshake and tools/list
// stay open, and tools/call and the SSE stream need a key (see authorize).
func (T *MCPServer) handleStatusPage(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := RequireUser(w, r, T.DB); !ok {
		return
	}
	ui.Page{
		Title:     "MCP Server",
		ShowTitle: true,
		BackURL:   "/",
		MaxWidth:  "800px",
		Sections: []ui.Section{{
			Title:    "Inbound MCP Endpoint",
			Subtitle: "Point an MCP client at the endpoint below and authenticate with an access token.",
			Detail:   "The transport is Streamable HTTP. Create a personal access token on your Account page and send it in the X-API-Key header. The client can then dispatch to your agents via tools/call.",
			Body: ui.DisplayPanel{
				Source: "status",
				Pairs: []ui.DisplayPair{
					{Label: "Endpoint", Field: "endpoint", Mono: true},
					{Label: "Transport", Field: "transport"},
					{Label: "Auth", Field: "auth"},
					{Label: "Exposed tools", Field: "tools"},
					{Label: "Default agent", Field: "agent"},
				},
			},
		}},
	}.ServeHTTP(w, r)
}

// handleStatus is the JSON feed behind the status page's DisplayPanel.
func (T *MCPServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	user, _, ok := RequireUser(w, r, T.DB)
	if !ok {
		return
	}
	names := make([]string, 0)
	for _, d := range toolDefs() {
		if n, ok := d["name"].(string); ok {
			names = append(names, n)
		}
	}
	scheme := "https"
	if r.TLS == nil {
		scheme = "http"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"endpoint":  scheme + "://" + r.Host + "/mcp/",
		"transport": "Streamable HTTP (GET opens an SSE stream, POST carries JSON-RPC)",
		"auth":      "X-API-Key header, an MCP key (Account > API keys > + New API key)",
		"tools":     strings.Join(names, ", "),
		"agent":     defaultAgentLabel(user),
	})
}

// authorize applies the MCP endpoint's gates to a request and returns the
// owner it acts for. On refusal, refusal is the message for the caller and
// status the HTTP status that fits it; what is logged names the action.
//
// Three tiers, mirroring the /v1 endpoint:
//  1. a credential: the viewer's session, or a personal access token. A
//     desktop or bridge key resolves to a user too, but carries no scope, so
//     it is refused rather than let through unscoped, as /v1 refuses it.
//  2. admin: may this USER use the MCP endpoint at all
//  3. key: is THIS key an MCP key (nil scope = legacy unscoped key,
//     grandfathered by AllowsFeature)
//
// A session-cookie request has no account token and skips tier 3, and cannot
// call a tool either (tools/call requires an account token).
//
// Its own resolution, not the desktop bridge's: that one also demands the
// "desktop" scope on a personal token, so a key scoped to MCP alone was
// refused, and the way through was to tick "Desktop bridge", which let the
// same key open the desktop tool bridge as well.
func (T *MCPServer) authorize(r *http.Request, action string) (owner, refusal string, status int) {
	owner = AuthCurrentUser(r)
	// /mcp is a public path, so the login gate's Origin check never ran for
	// it: a cookie-authenticated write from another site rode SameSite=Lax
	// alone. A cookie caller writes from this site or not at all; MCP
	// clients send a key and are unaffected.
	if owner != "" && IsStateChangingMethod(r.Method) && !SameOriginRequest(r) {
		Log("[mcpserver] %s REJECTED: cross-site request carrying the session cookie", action)
		return "", "Forbidden: cross-site request.", http.StatusForbidden
	}
	byKey := false
	if owner == "" {
		owner = APIKeyUser(r)
		byKey = owner != ""
	}
	if owner == "" {
		Log("[mcpserver] %s REJECTED: no valid X-API-Key (an MCP key from the Account page)", action)
		return "", "Unauthorized: this endpoint needs a valid gohort personal access token in the X-API-Key header. Create one on your Account page (/account) and put it in the connector config.", http.StatusUnauthorized
	}
	if !FeatureAllowedForUser(RootDB, MCPFeatureKey, owner) {
		Log("[mcpserver] %s REJECTED: admin policy denies MCP for user=%s", action, owner)
		return "", "Forbidden: an admin has not enabled MCP access for your account (Admin > Feature Access).", http.StatusForbidden
	}
	tok := AccountTokenFromRequest(r)
	if byKey && tok == nil {
		Log("[mcpserver] %s REJECTED: user=%s presented a desktop or bridge key, not a personal access token", action, owner)
		return "", "Forbidden: the MCP endpoint takes an MCP key from your Account page (Account > API keys > + New API key). Desktop and connector keys are not API keys.", http.StatusForbidden
	}
	// A key and a session at once must be the same person's: one user's key
	// scope was applied to another's agents. Nothing was gained by it, the
	// run being the session's, but a request is one person.
	if tok != nil && tok.Owner != owner {
		Log("[mcpserver] %s REJECTED: key %q belongs to %s, the session to %s", action, tok.Name, tok.Owner, owner)
		return "", "Forbidden: this key is not yours.", http.StatusForbidden
	}
	if tok != nil && !tok.AllowsFeature(MCPFeatureKey) {
		Log("[mcpserver] %s REJECTED: key %q is not an MCP key (owner=%s)", action, tok.Name, owner)
		return "", "Forbidden: this key is not an MCP key. Each key does one thing: make an MCP key on your Account page (Account > API keys > + New API key).", http.StatusForbidden
	}
	return owner, "", http.StatusOK
}

// handleSSE serves the GET server→client stream. We have no server-initiated
// messages to push (every JSON-RPC response rides its POST), so this just
// opens text/event-stream and holds the connection open with heartbeats until
// the client disconnects — which is what a Streamable HTTP client needs to
// consider itself connected.
//
// Gated like tools/call. It carries no data, but an open stream is a held
// connection and a goroutine for as long as the caller likes, and handing
// those out to anyone who can reach the port is a resource for an
// unauthenticated stranger to exhaust. A client that has a key sends it on
// this GET as on every POST.
func (T *MCPServer) handleSSE(w http.ResponseWriter, r *http.Request) {
	if _, refusal, status := T.authorize(r, "SSE stream"); refusal != "" {
		http.Error(w, refusal, status)
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	fl.Flush()
	Log("[mcpserver] SSE stream opened from %s", r.RemoteAddr)
	ticker := time.NewTicker(25 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			Log("[mcpserver] SSE stream closed (%s)", r.RemoteAddr)
			return
		case <-ticker.C:
			fmt.Fprint(w, ": keep-alive\n\n")
			fl.Flush()
		}
	}
}

// --- JSON-RPC plumbing -------------------------------------------------------

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"` // absent on notifications
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  interface{}     `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (T *MCPServer) handleRPC(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req rpcRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, rpcMaxBody)).Decode(&req); err != nil {
		Log("[mcpserver] bad request: %v", err)
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	// Notifications (no id) get no response body.
	if len(req.ID) == 0 {
		Log("[mcpserver] notification %q", req.Method)
		w.WriteHeader(http.StatusAccepted)
		return
	}

	resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		// The handshake is OPEN — no auth — so a key problem can't kill the
		// connection before it starts (only tools/call, the action, is gated
		// below). Echo the client's protocol version when it sends one, for
		// maximum compatibility; fall back to a known-good version.
		pv := "2024-11-05"
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if json.Unmarshal(req.Params, &p) == nil && p.ProtocolVersion != "" {
			pv = p.ProtocolVersion
		}
		resp.Result = map[string]any{
			"protocolVersion": pv,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "gohort", "version": AppVersion},
		}
		Log("[mcpserver] initialize (protocol=%s)", pv)
	case "tools/list":
		// Filtered by the calling key. A client shown a tool its own key will
		// refuse learns the refusal by calling it, which reads as the server
		// being broken rather than the key being narrow. Unauthenticated
		// listing keeps the full set: initialize/list are how a client decides
		// whether to bother authenticating at all.
		defs := toolDefs()
		// Say WHY the list is the size it is. "N tools" alone cannot tell a
		// client that cached an old list from a key narrowed to fewer, and
		// those need opposite fixes — reconnect the client, or retick the
		// scope. Names, because the question is always about one tool.
		scopeNote := "unauthenticated request: full list"
		if tok := AccountTokenFromRequest(r); tok != nil {
			// An app's tools are listed only for an owner who may use the app,
			// matching the refusal tools/call gives.
			kept := defs[:0]
			for _, d := range defs {
				name, _ := d["name"].(string)
				if spec, ok := LookupMCPTool(name); ok && !userMayUseApp(tok.Owner, spec.App) {
					continue
				}
				kept = append(kept, d)
			}
			defs = kept
			// The key owner's own apps, what each offers beyond its page; for
			// a key made for apps, those alone (app_tools.go).
			defs = withAppTools(defs, tok)
			before := len(defs)
			defs = allowedToolDefs(defs, tok)
			switch {
			case tok.Scope == nil:
				scopeNote = "key predates scoping: full list"
			case tok.Scope.Tools == nil:
				scopeNote = "key has no tool list: not narrowed, full list"
			default:
				scopeNote = fmt.Sprintf("key narrowed to %d tool(s): %s", len(*tok.Scope.Tools), strings.Join(*tok.Scope.Tools, ", "))
			}
			if len(defs) != before {
				scopeNote += fmt.Sprintf(", %d of %d hidden", before-len(defs), before)
			}
		}
		names := make([]string, 0, len(defs))
		for _, d := range defs {
			if n, _ := d["name"].(string); n != "" {
				names = append(names, n)
			}
		}
		resp.Result = map[string]any{"tools": defs}
		Log("[mcpserver] tools/list -> %d tools [%s] (%s)", len(defs), strings.Join(names, ", "), scopeNote)
	case "tools/call":
		// Only the ACTION needs auth. Resolve the MCP key -> owner here and
		// return a CLEAR JSON-RPC tool error (not an opaque HTTP 401 the client
		// won't surface) when it's missing/unrecognized.
		owner, refusal, _ := T.authorize(r, "tools/call")
		if refusal != "" {
			resp.Result = toolText(refusal, true)
			break
		}
		text, images, err := T.callTool(r.Context(), owner, AccountTokenFromRequest(r), req.Params)
		if err != nil {
			Log("[mcpserver] tools/call error (owner=%s): %v", owner, err)
			resp.Result = toolText("error: "+err.Error(), true)
		} else {
			Log("[mcpserver] tools/call ok (owner=%s, %d chars, %d image(s))", owner, len(text), len(images))
			resp.Result = toolResult(text, images)
		}
	default:
		Log("[mcpserver] unknown method %q", req.Method)
		resp.Error = &rpcError{Code: -32601, Message: "method not found: " + req.Method}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// toolText wraps a string in MCP's content envelope.
func toolText(s string, isErr bool) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": s}},
		"isError": isErr,
	}
}

// maxMCPImages bounds how many pictures ride back on one call. A turn that
// produced a contact sheet should not put twenty multi-megabyte blocks through
// a JSON-RPC response; the text says how many were held back.
const maxMCPImages = 4

// maxMCPImageBytes is the per-image ceiling, decoded. Base64 inflates by a
// third and the whole response is one JSON document, so a very large render is
// named in the text rather than sent.
const maxMCPImageBytes = 8 << 20

// toolResult wraps text PLUS any images the turn produced. An agent that
// generates a picture and hands it back had nowhere to put it before: the
// envelope was text-only, so the reply arrived describing an image that never
// travelled. MCP content blocks are the channel; this fills them.
func toolResult(text string, images []string) map[string]any {
	content := []map[string]any{{"type": "text", "text": text}}
	sent, skipped := 0, 0
	for _, b64 := range images {
		if sent >= maxMCPImages {
			skipped++
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(raw) == 0 || len(raw) > maxMCPImageBytes {
			skipped++
			continue
		}
		content = append(content, map[string]any{
			"type":     "image",
			"data":     b64,
			"mimeType": http.DetectContentType(raw),
		})
		sent++
	}
	if skipped > 0 {
		// Say what did not come. A silent drop reads as the agent claiming an
		// image it never sent, which is the failure this whole channel exists
		// to avoid.
		content[0]["text"] = fmt.Sprintf("%s\n\n[%d image(s) attached; %d not included (too large, or past the %d-image limit for one reply): they remain in the agent's workspace and can be re-sent]",
			text, sent, skipped, maxMCPImages)
	}
	return map[string]any{"content": content, "isError": false}
}

// --- the two tools -----------------------------------------------------------

func init() {
	// Published for the per-key scope picker on the account page. Registered
	// from here because core must not know these names — it owns the registry,
	// this package owns the tools.
	RegisterMCPBuiltinTool("ask_agent", "Ask an agent")
	RegisterMCPBuiltinTool("list_agents", "List agents")
	RegisterMCPBuiltinTool("recent_results", "Recent background results")
}

func toolDefs() []map[string]any {
	defs := []map[string]any{
		{
			"name":        "ask_agent",
			"description": "Send a message to a gohort agent and get its reply. The agent has persistent memory, scheduling (it can set up recurring tasks that run on gohort's server), and delivery channels. To schedule something, just ask in plain language, e.g. 'every weekday at 8am, summarize my calendar and text it to me'. Pass times exactly as the user said them; do NOT convert to UTC. A turn still running after about 20 seconds answers \"Still working\" with a job id: call agent_result with that id to get the reply, as often as it takes. The turn keeps running in the meantime.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"message":      map[string]any{"type": "string", "description": "What to ask the agent."},
					"agent":        map[string]any{"type": "string", "description": "Agent id (optional; defaults to the main agent)."},
					"conversation": map[string]any{"type": "string", "description": "A short name for the piece of work this belongs to, e.g. \"check test review\" (optional). The same name continues that conversation with the agent; a new name starts a fresh one. Without it, every call from this key goes to one ongoing conversation."},
				},
				"required": []string{"message"},
			},
		},
		{
			"name":        "list_conversations",
			"description": "List the conversations this key has with gohort's agents, newest first: each one's name (pass it as ask_agent's `conversation` to continue it), the agent it is with, how many messages it holds and when it was last active. Use it to pick up earlier work in a new session instead of starting over.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			"name":        "agent_result",
			"description": "Get the reply to an ask_agent call that answered \"Still working\" with a job id. Waits up to 20 seconds for it; if the agent is still working it says so again, with what it is doing now, and you call this again.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"job": map[string]any{"type": "string", "description": "The job id ask_agent gave."},
				},
				"required": []string{"job"},
			},
		},
		{
			"name":        "list_agents",
			"description": "List the gohort agents you can send messages to, with what each one is for. Call this before ask_agent when you don't already know which agent to use, or when the user names an agent you haven't seen: the `id` on each row is what ask_agent's `agent` argument takes. Only agents the account has made reachable from outside appear here.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			"name":        "recent_results",
			"description": "List recent results from gohort's scheduled and background runs, newest first. Use this to report back on what scheduled tasks have produced since you last checked.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"since_hours": map[string]any{"type": "integer", "description": "Only runs in the last N hours (optional)."},
					"limit":       map[string]any{"type": "integer", "description": "Max rows (optional, default 20)."},
				},
			},
		},
	}
	// App-contributed tools (apps/guides etc. register via core.RegisterMCPTool):
	// the MCP server stays domain-agnostic and just surfaces whatever apps add.
	// Each is gated by the admin exposure policy (default off) so the external
	// surface is opt-in.
	for _, s := range RegisteredMCPTools() {
		if !MCPAppToolExposed(s.Name) {
			continue
		}
		schema := s.InputSchema
		if schema == nil {
			schema = map[string]any{"type": "object"}
		}
		defs = append(defs, map[string]any{
			"name":        s.Name,
			"description": s.Description,
			"inputSchema": schema,
		})
	}
	return defs
}

// allowedToolDefs keeps only the tools this key may call.
func allowedToolDefs(defs []map[string]any, tok *AccountToken) []map[string]any {
	out := make([]map[string]any, 0, len(defs))
	for _, d := range defs {
		name, _ := d["name"].(string)
		if keyMayCall(tok, name) {
			out = append(out, d)
		}
	}
	return out
}

func (T *MCPServer) callTool(ctx context.Context, owner string, token *AccountToken, raw json.RawMessage) (string, []string, error) {
	var p struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", nil, fmt.Errorf("bad params: %w", err)
	}
	// Enforced here as well as in the listing, because a client can call a name
	// it learned somewhere else — a filtered list is a courtesy, not a gate.
	if !keyMayCall(token, p.Name) {
		return "", nil, fmt.Errorf("this key may not call %q: enable it on the key under Account → API keys → Access", p.Name)
	}
	if err := appOnlyRefusal(token, p.Name); err != nil {
		return "", nil, err
	}
	switch p.Name {
	case "ask_agent":
		return T.askAgent(ctx, owner, token, p.Arguments)
	case "agent_result":
		return T.agentResult(ctx, owner, token, p.Arguments)
	case "list_conversations":
		return T.listConversations(owner, token), nil, nil
	case "list_agents":
		text, err := T.listAgents(owner, token)
		return text, nil, err
	case "recent_results":
		text, err := T.recentResults(owner, token, p.Arguments)
		return text, nil, err
	default:
		// App-contributed tools registered via core.RegisterMCPTool. They run
		// scoped to the bridge-key owner, like the built-ins above — but only when
		// the admin has exposed them (defense in depth alongside the tools/list
		// filter, since a client could call a name it learned elsewhere).
		if spec, ok := LookupMCPTool(p.Name); ok {
			if !MCPAppToolExposed(p.Name) {
				return "", nil, fmt.Errorf("tool %q is not exposed over MCP: enable it in Admin → MCP Tools", p.Name)
			}
			// The tool is the app's, so it runs for whoever may use the app,
			// as the app's own pages would: not for someone the admin has not
			// granted it, and not while it is switched off.
			if !userMayUseApp(owner, spec.App) {
				return "", nil, fmt.Errorf("tool %q belongs to an app your account cannot use (or that is switched off)", p.Name)
			}
			text, err := spec.Handler(ctx, owner, p.Arguments)
			return text, nil, err
		}
		// The owner's own apps, what each offers beyond its page (app_tools.go).
		if text, handled, err := callAppTool(ctx, token, "", p.Name, p.Arguments); handled {
			return text, nil, err
		}
		// Name what IS here. An agent's own tools (image, web_search, ...) are not
		// MCP tools — they belong to the agent and are reached by ASKING it — so
		// a bare "unknown tool" leaves a caller guessing whether it typed the
		// name wrong or the server is broken.
		var have []string
		for _, d := range toolDefs() {
			if n, _ := d["name"].(string); n != "" {
				have = append(have, n)
			}
		}
		return "", nil, fmt.Errorf("unknown tool %q, this server exposes: %s. An agent's own tools (image, web_search, ...) are not callable here; ask the agent to use them via ask_agent", p.Name, strings.Join(have, ", "))
	}
}

// userMayUseApp reports whether user may use the app at path: switched on,
// and the user an administrator, granted it, or on a deployment with no
// accounts. An empty path is not an app gate.
func userMayUseApp(user, path string) bool {
	if strings.TrimSpace(path) == "" {
		return true
	}
	if !AppEnabledHere(path) {
		return false
	}
	if AuthDB == nil {
		return true
	}
	db := AuthDB()
	if db == nil || !AuthHasUsers(db) {
		return true
	}
	u, ok := AuthGetUser(db, user)
	if !ok {
		return false
	}
	if u.Admin {
		return true
	}
	for _, p := range AuthResolveUserApps(db, u) {
		if p == path || strings.HasPrefix(p, path+"/") {
			return true
		}
	}
	return false
}

// listAgents answers "which agent should I ask?" — the question ask_agent's
// schema poses and, until now, gave no way to answer. The set is the one the
// resolver would accept for this caller, so everything listed is dispatchable
// and everything dispatchable is listed.
func (T *MCPServer) listAgents(owner string, token *AccountToken) (string, error) {
	if ListExternalReachableAgentsFn == nil {
		return "", fmt.Errorf("agent listing not available (orchestrate not loaded)")
	}
	agents := ListExternalReachableAgentsFn(T.DB, owner, token.AgentGrant())
	if keyListsAgents(token) {
		kept := agents[:0]
		for _, a := range agents {
			if token.AllowsTarget("agent:" + a.ID) {
				kept = append(kept, a)
			}
		}
		agents = kept
		if len(agents) == 0 {
			return "This API key reaches no agents. On the gohort Account page, open the key's Access and tick the agents it may reach under Can reach.", nil
		}
	}
	if len(agents) == 0 {
		// Say what turns this on. An empty list otherwise reads as "you have
		// no agents", which is almost never what happened.
		return "No agents are reachable through this key. On the gohort Account page, open the key's Access and tick the agents it may reach under Can reach, then reconnect this connector so it re-reads the list. An app's built-in agents (Servitor, Guides, ...) are reached by app name, not listed.", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d agent(s) you can ask:\n", len(agents))
	for _, a := range agents {
		// id FIRST on every row: it is the value ask_agent takes, and a list
		// whose items cannot be passed back to the tool that needs them sends
		// the caller guessing at names.
		fmt.Fprintf(&b, "\n- id: %s\n  name: %s\n", a.ID, a.Name)
		if d := strings.TrimSpace(a.Description); d != "" {
			fmt.Fprintf(&b, "  what it does: %s\n", d)
		}
		// Say when one is a sub-agent. It is dispatchable — its owner ticked
		// the toggle — but a caller should know it normally works through its
		// parent, so asking the parent may be the better route.
		if a.ParentID != "" {
			fmt.Fprintf(&b, "  note: sub-agent of %s, usually reached by asking that agent instead\n", a.ParentID)
		}
	}
	b.WriteString("\nPass one of these ids as ask_agent's `agent` argument.")
	if def, err := defaultAgentFor(owner, token); err == nil {
		b.WriteString(" Omitting it uses " + def + ", the account's main agent or the one agent this key reaches.")
	}
	return b.String(), nil
}

// keyListsAgents reports a key whose own agent list is its whole reach over
// MCP. A key from before scoping (nil scope) still reaches every agent with
// the retired "Reachable over MCP" switch on (AccountToken.AgentGrant).
func keyListsAgents(token *AccountToken) bool {
	return token != nil && token.Scope != nil
}

// keyMayAsk refuses an agent a scoped key does not list.
func keyMayAsk(token *AccountToken, agent string) error {
	if keyListsAgents(token) && !token.AllowsTarget("agent:"+agent) {
		return fmt.Errorf("this API key does not reach agent %q: tick it under Can reach in the key's Access (Account page, API keys), or ask one it lists (list_agents)", agent)
	}
	return nil
}

// keySeesRun reports whether a scoped key may see a run: one of an agent it
// reaches.
func keySeesRun(owner string, token *AccountToken, subject string) bool {
	id, isAgent := strings.CutPrefix(subject, "agent:")
	if !isAgent || id == "" {
		return false
	}
	return token.AllowsTarget(subject)
}

// defaultAgentFor is the agent an ask with none named goes to: the account's
// main agent (orchestrate answers an empty name with it) when this key
// reaches it, or for a scoped key that does not, the one agent the key lists.
// A key listing several has to name one, and so does an account with no main
// agent yet.
func defaultAgentFor(owner string, token *AccountToken) (string, error) {
	if ResolveExternalAgentFn != nil {
		if id, ok := ResolveExternalAgentFn(nil, owner, "", token.AgentGrant()); ok {
			return id, nil
		}
	}
	if !keyListsAgents(token) {
		return "", fmt.Errorf("no agent named, and this account has no main agent this key reaches: name one in `agent` (list_agents shows them), or choose your main agent on your Account page")
	}
	var listed []string
	for _, t := range token.Scope.Targets {
		if id, ok := strings.CutPrefix(t, "agent:"); ok && id != "" {
			listed = append(listed, id)
		}
	}
	switch len(listed) {
	case 1:
		return listed[0], nil
	case 0:
		return "", fmt.Errorf("this API key reaches no agents: tick the agents it may reach under Can reach in the key's Access (Account page, API keys)")
	}
	return "", fmt.Errorf("this API key reaches several agents and not the main one: name one in `agent` (list_agents shows them)")
}

// Per-user ceilings on ask_agent, each call a full agent turn.
var (
	askPerMinute = NewRateLimiter(30, time.Minute)
	askInFlight  = netgate.NewInFlight(3)
)

func (T *MCPServer) askAgent(ctx context.Context, owner string, token *AccountToken, args map[string]any) (string, []string, error) {
	msg, _ := args["message"].(string)
	if strings.TrimSpace(msg) == "" {
		return "", nil, fmt.Errorf("message is required")
	}
	if !askPerMinute.Allow(owner) {
		return "", nil, fmt.Errorf("too many ask_agent calls this minute for this account: slow down")
	}
	agent, _ := args["agent"].(string)
	if strings.TrimSpace(agent) == "" {
		var err error
		if agent, err = defaultAgentFor(owner, token); err != nil {
			return "", nil, err
		}
	}
	if !MCPAgentHostReady() {
		return "", nil, fmt.Errorf("agent runner not ready (orchestrate not loaded)")
	}
	// Only reachable agents can be dispatched. Fails closed. Resolution goes
	// name-or-id → canonical ID so the per-app gate below sees the real id: a
	// USER agent is reachable when this key lists it (its own, or one shared
	// with its owner); an APP agent (Servitor, Guides, ...) when the admin
	// enabled the app under Feature Access — it has no editor page, so the
	// feature grant IS its consent.
	if ResolveExternalAgentFn == nil {
		return "", nil, fmt.Errorf("agent runner not ready (orchestrate not loaded)")
	}
	id, ok := ResolveExternalAgentFn(T.DB, owner, agent, token.AgentGrant())
	if !ok {
		return "", nil, fmt.Errorf("agent %q is not reachable through this key: tick it under Can reach in the key's Access (Account page, API keys), or ask one it lists (list_agents). An app is not asked here: those that can be asked have their own address, /mcp/<app>/, listed under Apps on the key", agent)
	}
	agent = id
	// A scoped key reaches the agents it lists, here as over the Model API.
	if err := keyMayAsk(token, agent); err != nil {
		return "", nil, err
	}
	// Held for the whole turn, which can outlive this request (ask_jobs.go),
	// so taken only once nothing else can refuse it.
	release, ok := askInFlight.Acquire(owner)
	if !ok {
		return "", nil, fmt.Errorf("this account already has the most agent turns it may run at once over MCP: wait for one to finish")
	}
	// The turn runs as a job: answered here when it ends within askWait,
	// else a job id for agent_result. It runs in a thread of its own (an
	// ordinary session the owner reads under Threads, not a channel inbound
	// noted into Cortex): the key's one thread, or a named conversation's,
	// titled with its name (mcpThread). Sender attributes the turn to the
	// client in the transcript.
	conversation, _ := args["conversation"].(string)
	conversation = strings.TrimSpace(conversation)
	turn := MCPTurn{
		Owner:   owner,
		AgentID: agent,
		Thread:  mcpThread(token, conversation),
		Title:   chFirstNonBlank(conversation, mcpSender(token)),
		Sender:  mcpSender(token),
		Text:    msg,
	}
	job := startAskJob(ctx, owner, keyID(token), agent, conversation, func(ctx context.Context, status func(string)) (string, []string, error) {
		defer release()
		turn.Status = status
		reply, err := RunMCPAgent(ctx, turn)
		if err != nil {
			return "", nil, err
		}
		return replyText(reply), reply.Images, nil
	})
	return job.await(ctx, askWait)
}

// replyText is an agent's reply as one text. Videos have no content type
// every client renders, so they are named rather than sent, which is better
// than a block the other side drops silently.
func replyText(reply ChannelReply) string {
	text := strings.Join(append([]string{reply.Text}, reply.More...), "\n\n")
	if n := len(reply.Videos); n > 0 {
		text += fmt.Sprintf("\n\n[%d video(s) produced; this connector carries images only. Ask the agent to deliver them over a messaging channel, or open the thread in gohort.]", n)
	}
	return text
}

// recentResults lists the owner's recent runs. A key narrowed to particular
// agents sees only those agents' runs: the owner's whole run history is wider
// than the key was given.
func (T *MCPServer) recentResults(owner string, token *AccountToken, args map[string]any) (string, error) {
	f := RunFilter{Limit: 20}
	if n, ok := args["limit"].(float64); ok && n > 0 {
		f.Limit = int(n)
	}
	if h, ok := args["since_hours"].(float64); ok && h > 0 {
		f.Since = time.Now().Add(-time.Duration(h) * time.Hour)
	}
	runs := ListRuns(RootDB, owner, f)
	if keyListsAgents(token) {
		kept := runs[:0]
		for _, rr := range runs {
			if keySeesRun(owner, token, rr.Subject) {
				kept = append(kept, rr)
			}
		}
		runs = kept
	}
	if len(runs) == 0 {
		return "No recent runs.", nil
	}
	var b strings.Builder
	for _, rr := range runs {
		// Name the schedule when the run came from one: otherwise every
		// recurring fire prints under its agent's label and the line cannot
		// say which task ran.
		label := rr.Agent
		if rr.Task != "" && rr.Task != rr.Agent {
			label = rr.Agent + " - " + rr.Task
		}
		fmt.Fprintf(&b, "[%s] %s (%s): %s\n",
			rr.Started.Local().Format("Jan 2 15:04"), label, rr.Status, rr.Summary)
	}
	return b.String(), nil
}
