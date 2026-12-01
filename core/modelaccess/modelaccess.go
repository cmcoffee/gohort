// Package modelaccess is who may use the Ollama-protocol model proxy
// (apps/ollama_proxy) from another machine, its key, and the limits on that
// raw use of the deployment's worker model: raw
// compute has no persona, no guardrails and no agent's spend limit, so every
// request made with a key counts against limits an administrator sets. The
// proxy's own key names nobody, so everyone using it counts as one caller;
// an administrator using their own key counts alone. (It was the limits on
// Model access, a feature granting people raw use through keys of their
// own; that feature is gone.)
//
// A leaf package rather than a file in core for the reason core/notices is:
// core sits at its file ceiling.
package modelaccess

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/netgate"
)

// Where the limits are kept, in the auth store's settings table.
const (
	perMinuteKey = "model_access_per_minute"
	atOnceKey    = "model_access_at_once"
)

// The limits until an administrator sets others.
const (
	DefaultPerMinute = 30
	DefaultAtOnce    = 2
)

// Limits are the limits on raw model use, for each caller the proxy counts.
type Limits struct {
	PerMinute int `json:"per_minute"` // requests started per minute
	AtOnce    int `json:"at_once"`    // requests running at once
}

// Load is the limits now: what an administrator set, else the defaults. A zero
// or negative stored value reads as the default, never as unlimited.
func Load() Limits {
	l := Limits{PerMinute: DefaultPerMinute, AtOnce: DefaultAtOnce}
	if core.AuthDB == nil {
		return l
	}
	db := core.AuthDB()
	if db == nil {
		return l
	}
	var n int
	if db.Get(core.WebTable, perMinuteKey, &n) && n > 0 {
		l.PerMinute = n
	}
	n = 0
	if db.Get(core.WebTable, atOnceKey, &n) && n > 0 {
		l.AtOnce = n
	}
	return l
}

// Save stores the limits. Administrator-authorized at the caller. A value of
// zero or less is refused rather than read as unlimited.
func Save(l Limits) error {
	if l.PerMinute <= 0 || l.AtOnce <= 0 {
		return fmt.Errorf("each limit is at least 1")
	}
	if core.AuthDB == nil || core.AuthDB() == nil {
		return fmt.Errorf("the store is not ready")
	}
	db := core.AuthDB()
	db.Set(core.WebTable, perMinuteKey, l.PerMinute)
	db.Set(core.WebTable, atOnceKey, l.AtOnce)
	return nil
}

// The limiters, rebuilt when the limits change so a new number applies at once.
var state struct {
	mu     sync.Mutex
	limits Limits
	rate   *core.RateLimiter
	busy   *netgate.InFlight
}

// Admit counts one raw model request for caller against the limits,
// returning the func that ends it, or why it is refused: the per-minute limit
// or the at-once one, said so a client can tell which.
func Admit(caller string) (release func(), refusal string) {
	l := Load()
	state.mu.Lock()
	switch {
	case state.rate == nil:
		state.limits = l
		state.rate = core.NewRateLimiter(l.PerMinute, time.Minute)
		state.busy = netgate.NewInFlight(l.AtOnce)
	case state.limits != l:
		// Changed in place. Rebuilt, every count went back to zero: a
		// request running released into the old limiter, the new one
		// started empty, and for a moment anyone could run twice the
		// at-once limit and have a fresh minute.
		state.limits = l
		state.rate.SetLimit(l.PerMinute)
		state.busy.SetMax(l.AtOnce)
	}
	rate, busy := state.rate, state.busy
	state.mu.Unlock()
	if !rate.Allow(caller) {
		return func() {}, fmt.Sprintf("model proxy: more than %d requests this minute; wait and try again", l.PerMinute)
	}
	release, ok := busy.Acquire(caller)
	if !ok {
		return func() {}, fmt.Sprintf("model proxy: %d requests already running; wait for one to finish", l.AtOnce)
	}
	return release, ""
}

// proxyKeySetting is where the proxy's key is kept, encrypted, in the
// settings table (the admin page sets it).
const proxyKeySetting = "ollama_proxy_key"

// ProxyKey is the key an administrator set for the model proxy, "" when none
// is set, in which case nothing off this machine gets in.
func ProxyKey() string {
	if core.AuthDB == nil {
		return ""
	}
	db := core.AuthDB()
	if db == nil {
		return ""
	}
	var key string
	db.Get(core.WebTable, proxyKeySetting, &key)
	return strings.TrimSpace(key)
}

// SetProxyKey keeps key, encrypted, as the model proxy's key; "" removes it.
func SetProxyKey(key string) {
	if core.AuthDB == nil || core.AuthDB() == nil {
		return
	}
	db := core.AuthDB()
	if key = strings.TrimSpace(key); key == "" {
		db.Unset(core.WebTable, proxyKeySetting)
		return
	}
	db.CryptSet(core.WebTable, proxyKeySetting, key)
}
