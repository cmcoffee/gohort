// Package reqoverride holds an administrator's edits to one model's requests:
// what a learned request field cannot do (core/request_adapt.go).
//
// The fields core learns are refusals it knows how to read. A refusal none of
// them reads ("Something gohort cannot adapt to yet") was a dead end until
// someone wrote Go. An override is the edit that fixes it, as data: leave a
// field out, set one, or rename one, in every request sent to that model. An
// administrator writes it, through the refusal row's Need help? (the
// assistant proposes and tries it, the administrator saves), and it stands
// until forgotten.
//
// Keyed by the client's identity, "provider/model", the name refusals are
// learned under: the client's retry layer finds the override by it and puts
// the edits on the call (Applying), and the client applies them as the
// request goes on the wire, whatever id the request itself carries.
//
// Paths are dotted ("chat_template_kwargs.enable_thinking"); a path into a
// list is not supported. A leaf of core, as costledger is: core sits at its
// export ceiling, and this needs nothing of core but somewhere to keep rows.
package reqoverride

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Store is what overrides are kept in; core's Database is one.
type Store interface {
	Get(table, key string, output interface{}) bool
	Set(table, key string, value interface{})
	Keys(table string) []string
	Unset(table, key string)
}

// Table holds Override records keyed by model.
const Table = "llm_request_overrides"

// Op is one edit: Op "omit" removes Path, "set" puts Value at Path, "rename"
// moves what is at Path to To.
type Op struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
	To    string `json:"to,omitempty"`
}

// Override is the edits made to every request sent to Model, with why and
// who.
type Override struct {
	Model  string    `json:"model"`
	Ops    []Op      `json:"ops"`
	Reason string    `json:"reason,omitempty"`
	By     string    `json:"by,omitempty"`
	Since  time.Time `json:"since"`
}

// pathRE is a dotted path of plain keys.
var pathRE = regexp.MustCompile(`^[A-Za-z0-9_\-]+(\.[A-Za-z0-9_\-]+)*$`)

// Validate reports the first edit that cannot be applied.
func Validate(ops []Op) error {
	for i, op := range ops {
		if !pathRE.MatchString(op.Path) {
			return fmt.Errorf("edit %d: %q is not a dotted path of field names", i+1, op.Path)
		}
		switch op.Op {
		case "omit":
		case "set":
			if op.Value == nil {
				return fmt.Errorf("edit %d: set %s needs a value", i+1, op.Path)
			}
		case "rename":
			if !pathRE.MatchString(op.To) {
				return fmt.Errorf("edit %d: rename %s needs a dotted path to move it to", i+1, op.Path)
			}
		default:
			return fmt.Errorf("edit %d: %q is not omit, set or rename", i+1, op.Op)
		}
	}
	return nil
}

// Set stores o in db, replacing what its model had; no edits removes it.
func Set(db Store, o Override) error {
	if db == nil {
		return fmt.Errorf("no store")
	}
	if o.Model = strings.TrimSpace(o.Model); o.Model == "" {
		return fmt.Errorf("an override names its model")
	}
	if len(o.Ops) == 0 {
		db.Unset(Table, o.Model)
		return nil
	}
	if err := Validate(o.Ops); err != nil {
		return err
	}
	if o.Since.IsZero() {
		o.Since = time.Now()
	}
	db.Set(Table, o.Model, o)
	return nil
}

// Get is model's stored override, ok false when it has none.
func Get(db Store, model string) (Override, bool) {
	var o Override
	if db == nil || model == "" || !db.Get(Table, model, &o) || len(o.Ops) == 0 {
		return Override{}, false
	}
	return o, true
}

// Load is model's stored edits, nil when it has none.
func Load(db Store, model string) []Op {
	o, _ := Get(db, model)
	return o.Ops
}

// List is every stored override, by model.
func List(db Store) []Override {
	if db == nil {
		return nil
	}
	var out []Override
	for _, k := range db.Keys(Table) {
		if o, ok := Get(db, k); ok {
			out = append(out, o)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Model < out[j].Model })
	return out
}

// Forget removes model's override, reporting whether it had one.
func Forget(db Store, model string) bool {
	if db == nil {
		return false
	}
	_, had := Get(db, model)
	db.Unset(Table, model)
	return had
}

// trialKey carries edits to try on calls to one model (WithTrial).
type trialKey struct{}

// WithTrial makes calls under ctx to model carry ops in place of its stored
// override: what Need help?'s assistant tries before anything is saved.
func WithTrial(ctx context.Context, model string, ops []Op) context.Context {
	return context.WithValue(ctx, trialKey{}, Override{Model: model, Ops: ops})
}

// Trial is the edits a call to model under ctx is trying, ok false for none.
func Trial(ctx context.Context, model string) ([]Op, bool) {
	if t, ok := ctx.Value(trialKey{}).(Override); ok && t.Model == model {
		return t.Ops, true
	}
	return nil, false
}

// applyKey carries the edits a call is made with (Applying).
type applyKey struct{}

// Applying makes calls under ctx carry ops.
func Applying(ctx context.Context, ops []Op) context.Context {
	if len(ops) == 0 {
		return ctx
	}
	return context.WithValue(ctx, applyKey{}, ops)
}

// Applied is the edits calls under ctx carry, nil for none.
func Applied(ctx context.Context) []Op {
	ops, _ := ctx.Value(applyKey{}).([]Op)
	return ops
}

// ApplyJSON is body with ops applied, unchanged when there are none or it is
// not a JSON object.
func ApplyJSON(body []byte, ops []Op) []byte {
	if len(ops) == 0 {
		return body
	}
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return body
	}
	Apply(m, ops)
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}

// Apply applies ops to m in order.
func Apply(m map[string]any, ops []Op) {
	for _, op := range ops {
		switch op.Op {
		case "omit":
			removePath(m, op.Path)
		case "set":
			setPath(m, op.Path, op.Value)
		case "rename":
			if v, ok := removePath(m, op.Path); ok {
				setPath(m, op.To, v)
			}
		}
	}
}

// setPath puts v at the dotted path in m, making the objects on the way.
func setPath(m map[string]any, path string, v any) {
	keys := strings.Split(path, ".")
	for _, k := range keys[:len(keys)-1] {
		next, ok := m[k].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[k] = next
		}
		m = next
	}
	m[keys[len(keys)-1]] = v
}

// removePath deletes the dotted path in m and returns what was there.
func removePath(m map[string]any, path string) (any, bool) {
	keys := strings.Split(path, ".")
	for _, k := range keys[:len(keys)-1] {
		next, ok := m[k].(map[string]any)
		if !ok {
			return nil, false
		}
		m = next
	}
	v, ok := m[keys[len(keys)-1]]
	delete(m, keys[len(keys)-1])
	return v, ok
}
