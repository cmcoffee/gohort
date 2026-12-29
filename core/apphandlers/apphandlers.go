// Package apphandlers lets an app be asked something from outside gohort.
//
// An app's agent does its app's work only with the tools the app hands it
// for that work: Anvil's agent edits a project because Anvil gives it the
// project's files, and a publishing agent publishes because its app gives it
// the document and the destinations. Reached as a bare agent from an outside
// client, it had none of that and could do nothing useful, so app agents are
// no longer offered as agents anywhere outside gohort.
//
// Instead an app that can act on a request from outside registers a Handler:
// its own code, which sets its agent up with the app's tools for the request
// and returns the reply. Only apps that register one are offered, as Apps,
// over MCP at /mcp/<name>/ (apps/mcpserver), each reached by a key that
// lists it (Target). An app that has not built a handler is simply not there.
//
// A leaf package: the standard library only, so any app can register and the
// MCP server can serve without either importing the other.
package apphandlers

import (
	"context"
	"sort"
	"strings"
	"sync"
)

// Handler is one app's way to be asked.
type Handler struct {
	// Name is the app's address under /mcp/ ("anvil" serves /mcp/anvil/):
	// lowercase letters, digits and dashes. "app" and "status" are the MCP
	// server's own.
	Name string
	// Title is what a client lists the app as, and Description what it is
	// told the app does and how to ask it: written for the client's model.
	Title       string
	Description string
	// Params are what an ask carries beside the request: a project, say.
	Params []Param
	// Reachable reports whether user may use the app at all, by the app's
	// own rules (its framework grant, say). Nil is everyone who may use MCP.
	Reachable func(user string) bool
	// Ask runs the app's agent on the request for its user, with the app's
	// tools, and returns the reply. It may run long: it is run as a job the
	// client checks back on, on a context that outlives the call, and
	// status reports what it is doing meanwhile.
	Ask func(ctx context.Context, a Ask, status func(string)) (string, error)
	// Preflight, when set, checks an ask without running it (a project that
	// is not there, say), so a caller that hands the ask to the background
	// hears the mistake while it can still fix it. Cheap and side-effect
	// free. Nil checks nothing.
	Preflight func(a Ask) error
}

// Param is one thing an ask carries beside the request.
type Param struct {
	Name        string
	Description string
	Required    bool
}

// Ask is one request to an app.
type Ask struct {
	User    string            // whose app, and whose work
	Request string            // what was asked, in the client's words
	Args    map[string]string // the Params given
	Caller  string            // the key it came with, as its owner named it
	// Thread is the client's conversation with the app: one per key, so a
	// client's asks continue one another, for an app that keeps threads.
	Thread string
	// Admin is whether the ask carries an administrator's rights: User is
	// an admin AND the request behind it passed the admin checks a person
	// at the admin pages passes (admin_allowed_ips). An app grants
	// admin-only power on this, never on User's name: a key used from an
	// address off the list, or a schedule, wake or background run with no
	// person's request behind it, is not an admin (0.9.1342).
	Admin bool
}

// targetPrefix begins the key target that reaches an app's handler.
const targetPrefix = "appask:"

// Target is what a key lists to reach the app named name.
func Target(name string) string { return targetPrefix + name }

// NameOfTarget is the app a key target reaches, "" when it is not one.
func NameOfTarget(target string) string {
	name, ok := strings.CutPrefix(strings.TrimSpace(target), targetPrefix)
	if !ok {
		return ""
	}
	return name
}

var (
	mu       sync.RWMutex
	handlers = map[string]Handler{}
)

// reserved are the MCP server's own addresses under /mcp/.
var reserved = map[string]bool{"app": true, "status": true}

// Register adds an app's handler; call it from the app's init. A handler
// with no usable name or no Ask is ignored, and reports false.
func Register(h Handler) bool {
	h.Name = strings.TrimSpace(h.Name)
	if !validName(h.Name) || reserved[h.Name] || h.Ask == nil {
		return false
	}
	mu.Lock()
	defer mu.Unlock()
	handlers[h.Name] = h
	return true
}

// Lookup is the handler registered under name.
func Lookup(name string) (Handler, bool) {
	mu.RLock()
	defer mu.RUnlock()
	h, ok := handlers[name]
	return h, ok
}

// All is every registered handler, by name.
func All() []Handler {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]Handler, 0, len(handlers))
	for _, h := range handlers {
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// For is every handler user may use.
func For(user string) []Handler {
	var out []Handler
	for _, h := range All() {
		if h.Reachable == nil || h.Reachable(user) {
			out = append(out, h)
		}
	}
	return out
}

func validName(s string) bool {
	if s == "" || len(s) > 40 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}
