package mcpserver

// An app that takes requests, as an MCP server of its own at /mcp/<name>/
// (core/apphandlers). The client asks the app, not an agent: the app's own
// handler sets its agent up with the app's tools for the request, which is
// what lets it do the app's work. Two tools: ask, run as a job the client
// checks back on as ask_agent is (ask_jobs.go), and agent_result to check.
//
// A key reaches the app only when it names it (Account page, API keys, under
// Apps): an app that takes requests acts for its owner, so it is never part
// of a key by default, and a key from before scoping does not reach it.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/apphandlers"
)

// appHandlerName is the app a request's path names: "/<name>/" as the
// endpoint's mux sees it, or with the /mcp mount still on it.
func appHandlerName(path string) string {
	path = strings.TrimPrefix(path, "/mcp")
	name, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	return name
}

// handleAppHandler serves one app's address.
func (T *MCPServer) handleAppHandler(w http.ResponseWriter, r *http.Request) {
	h, ok := apphandlers.Lookup(appHandlerName(r.URL.Path))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if tokenForAnotherAddress(w, r, "/mcp/"+h.Name) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			T.handleSSE(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintf(w, "%s takes requests here over MCP (Streamable HTTP), with an MCP key that names it under Apps.\n", h.Title)
	case http.MethodPost:
		T.handleAppHandlerRPC(w, r, h)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (T *MCPServer) handleAppHandlerRPC(w http.ResponseWriter, r *http.Request, h apphandlers.Handler) {
	var req rpcRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, rpcMaxBody)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if len(req.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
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
			"serverInfo":      map[string]any{"name": h.Title, "version": AppVersion},
			"instructions":    h.Description,
		}
	case "tools/list":
		resp.Result = map[string]any{"tools": appHandlerTools(h)}
	case "tools/call":
		owner, refusal, _ := T.authorize(r, "tools/call on app "+h.Name)
		if refusal == "" {
			refusal = appHandlerRefusal(h, owner, AccountTokenFromRequest(r))
		}
		if refusal != "" {
			resp.Result = toolText(refusal, true)
			break
		}
		// An admin's key used from an address off admin_allowed_ips is the
		// owner without admin rights, as the admin pages would treat them.
		admin := UserIsAdmin(owner) && IsAdminAllowed(r)
		text, err := T.callAppHandler(r.Context(), h, appCaller{owner: owner, admin: admin, token: AccountTokenFromRequest(r)}, req.Params)
		if err != nil {
			resp.Result = toolText("error: "+err.Error(), true)
		} else {
			resp.Result = toolText(text, false)
		}
	default:
		resp.Error = &rpcError{Code: -32601, Message: "method not found: " + req.Method}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// appHandlerRefusal is why owner's key may not ask the app, "" when it may.
func appHandlerRefusal(h apphandlers.Handler, owner string, token *AccountToken) string {
	if token != nil && !token.ExplicitTarget(apphandlers.Target(h.Name)) {
		Log("[mcpserver] %s: key %q does not name app %s", owner, token.Name, h.Name)
		return fmt.Sprintf("Forbidden: this key does not reach %s. Tick it under Apps in the key's Access (Account page, API keys).", h.Title)
	}
	if h.Reachable != nil && !h.Reachable(owner) {
		return fmt.Sprintf("Forbidden: %s is not open to your account.", h.Title)
	}
	return ""
}

// appHandlerTools are the app's two tools.
func appHandlerTools(h apphandlers.Handler) []map[string]any {
	props := map[string]any{
		"request": map[string]any{"type": "string", "description": "What you want " + h.Title + " to do, in full: it does not see this conversation."},
	}
	required := []string{"request"}
	for _, p := range h.Params {
		props[p.Name] = map[string]any{"type": "string", "description": p.Description}
		if p.Required {
			required = append(required, p.Name)
		}
	}
	return []map[string]any{
		{
			"name":        "ask",
			"description": "Ask " + h.Title + " to do something. " + h.Description + " A long request answers \"Still working\" with a job id: call agent_result with it for the reply.",
			"inputSchema": map[string]any{"type": "object", "properties": props, "required": required},
		},
		{
			"name":        "agent_result",
			"description": "Get the reply to an ask that answered \"Still working\" with a job id. Waits up to 20 seconds for it; if it is still working it says so again, with what it is doing now, and you call this again.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{"job": map[string]any{"type": "string", "description": "The job id ask gave."}},
				"required":   []string{"job"},
			},
		},
	}
}

// appCaller is who a tools/call on an app comes from: the key's owner,
// whether the request proved them an admin, and the key.
type appCaller struct {
	owner string
	admin bool
	token *AccountToken
}

// callAppHandler runs a tools/call on the app.
func (T *MCPServer) callAppHandler(ctx context.Context, h apphandlers.Handler, c appCaller, params json.RawMessage) (string, error) {
	owner, token := c.owner, c.token
	var call struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(params, &call); err != nil {
		return "", fmt.Errorf("bad tools/call params")
	}
	switch call.Name {
	case "agent_result":
		text, _, err := T.agentResult(ctx, owner, token, call.Arguments)
		return text, err
	case "ask":
	default:
		return "", fmt.Errorf("unknown tool %q: this app has ask and agent_result", call.Name)
	}
	request, _ := call.Arguments["request"].(string)
	if strings.TrimSpace(request) == "" {
		return "", fmt.Errorf("request is required")
	}
	args := map[string]string{}
	for _, p := range h.Params {
		v, _ := call.Arguments[p.Name].(string)
		if v = strings.TrimSpace(v); v != "" {
			args[p.Name] = v
		} else if p.Required {
			return "", fmt.Errorf("%s is required: %s", p.Name, p.Description)
		}
	}
	caller := ""
	if token != nil {
		caller = token.Name
	}
	Log("[mcpserver] %s asks app %s (key %q)", owner, h.Name, caller)
	job := startAskJob(ctx, owner, keyID(token), "app:"+h.Name, "", func(ctx context.Context, status func(string)) (string, []string, error) {
		text, err := h.Ask(ctx, apphandlers.Ask{User: owner, Request: request, Args: args, Caller: caller, Thread: "mcp-" + chFirstNonBlank(keyID(token), "session"), Admin: c.admin}, status)
		return text, nil, err
	})
	text, _, err := job.await(ctx, askWait)
	return text, err
}
