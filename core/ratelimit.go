// A ceiling on work a caller can demand.
//
// Several surfaces let somebody who has presented little or nothing make this
// instance do something expensive: run a sandboxed script, start an LLM turn,
// read a table. Authentication answers whether they may; it says nothing about
// how often, and "as often as requests can be issued" is the answer whenever
// nothing is counting.
//
// The peer surface worked this out first and grew two limiters of its own (see
// peer_key.go): a per-key call ceiling and a per-source failure throttle, both
// over a rolling window with a bounded map. Those are the right shapes, and
// writing them a third time by hand is how they drift. This is the generic
// version; peer_key.go's remain because they carry peer-specific policy on top.
package core

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/cmcoffee/gohort/core/netgate"
)

// RateLimiter counts events per key within a rolling window.
//
// In memory on purpose. The ceiling exists to stop a runaway or hostile caller
// from saturating this instance right now; one that survives restarts would be
// a different feature, and a heavier one.
type RateLimiter struct {
	mu      sync.Mutex
	windows map[string]*rateWindow
	// wide counts each IPv6 /56 over the /64 keys inside it (wideSource), at
	// wideFactor times the limit: a home line is handed a /56 or a /60, so a
	// /64 each was still sixteen to 256 fresh identities for one sender.
	wide   map[string]*rateWindow
	limit  int
	window time.Duration
	// maxKeys caps the tracking map. Reached only under a distributed attempt,
	// where the map itself would otherwise be the exhaustion vector the
	// limiter exists to prevent.
	maxKeys int
}

type rateWindow struct {
	start time.Time
	n     int
}

// defaultRateLimiterKeys bounds the tracking map for a limiter built without
// an explicit cap. Generous next to any real caller count, small enough that
// the map cannot become the problem.
const defaultRateLimiterKeys = 4096

// NewRateLimiter returns a limiter allowing limit events per key per window.
// A limit of zero or less allows everything, so a caller can disable one by
// configuration without the call sites growing a branch.
func NewRateLimiter(limit int, window time.Duration) *RateLimiter {
	if window <= 0 {
		window = time.Minute
	}
	return &RateLimiter{
		windows: map[string]*rateWindow{},
		wide:    map[string]*rateWindow{},
		limit:   limit,
		window:  window,
		maxKeys: defaultRateLimiterKeys,
	}
}

// Allow records one event against key and reports whether it fits under the
// ceiling. An empty key is always allowed: a limiter cannot meaningfully
// bucket what it cannot identify, and refusing would turn "we could not tell
// who this is" into an outage.
// SetLimit changes how many events a key may have per window, keeping every
// key's count so far: a new limit applies at once, without handing everyone a
// fresh window.
func (r *RateLimiter) SetLimit(limit int) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.limit = limit
	r.mu.Unlock()
}

func (r *RateLimiter) Allow(key string) bool {
	if r == nil || r.limit <= 0 || key == "" {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	var ww *rateWindow
	if wk := wideSource(key); wk != "" {
		// The wide counters are never pushed out: filling 4096 of them takes
		// a /44, and pushing one out would hand its senders a fresh count.
		ww = r.slot(r.wide, wk, now, false)
		if ww == nil || ww.n >= r.limit*wideFactor {
			return false
		}
	}
	w := r.slot(r.windows, key, now, true)
	if w.n >= r.limit {
		return false
	}
	w.n++
	if ww != nil {
		ww.n++
	}
	return true
}

// wideFactor is how many times a key's limit its IPv6 /56 is allowed.
const wideFactor = 4

// wideSource is the IPv6 /56 over a /64 key as RequestSource writes it, or
// "" for any other key.
func wideSource(key string) string {
	if !strings.HasSuffix(key, "/64") {
		return ""
	}
	_, n, err := net.ParseCIDR(key)
	if err != nil || n.IP.To4() != nil {
		return ""
	}
	return n.IP.Mask(net.CIDRMask(56, 128)).String() + "/56"
}

// slot is key's current window in m, started fresh when it has none or its
// window has passed. A full map is swept of passed windows first; still full,
// the oldest window is pushed out when push is set, and otherwise nil comes
// back. Pushing out rather than refusing: refusing every new key once the map
// was full let one sender with enough addresses shut everybody else out.
func (r *RateLimiter) slot(m map[string]*rateWindow, key string, now time.Time, push bool) *rateWindow {
	w := m[key]
	if w != nil && now.Sub(w.start) < r.window {
		return w
	}
	if w == nil && len(m) >= r.maxKeys {
		oldest, at := "", now
		for k, old := range m {
			if now.Sub(old.start) >= r.window {
				delete(m, k)
			} else if !old.start.After(at) {
				oldest, at = k, old.start
			}
		}
		if len(m) >= r.maxKeys {
			if !push {
				return nil
			}
			delete(m, oldest)
		}
	}
	w = &rateWindow{start: now}
	m[key] = w
	return w
}

// Spent reports whether key has used its allowance for the current window,
// WITHOUT recording an event: for a caller that must refuse before doing the
// work a failure would be counted for.
func (r *RateLimiter) Spent(key string) bool {
	if r == nil || r.limit <= 0 || key == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	spent := func(w *rateWindow, limit int) bool {
		return w != nil && time.Since(w.start) < r.window && w.n >= limit
	}
	if wk := wideSource(key); wk != "" && spent(r.wide[wk], r.limit*wideFactor) {
		return true
	}
	return spent(r.windows[key], r.limit)
}

// RequestSource identifies a caller for rate limiting: the client address as
// netgate.ClientIP reads it, which believes a forwarding header ONLY from a
// trusted proxy (loopback, or one the admin listed).
//
// Never a header a client can set for itself: that would let one source
// present a fresh identity per request and walk around the limit. But not the
// bare TCP address either: behind a reverse proxy every caller shares the
// proxy's, so one source failing its way to the limit locked out every other
// caller, which made the limiter a way to deny service.
//
// An IPv6 address is taken as its /64, as a sign-in is counted
// (loginSource): one host is handed the whole block, so counting single
// addresses gave it a fresh identity per request, past every per-source
// limit, and let it fill a limiter's map until it refused everyone.
func RequestSource(r *http.Request) string {
	a := requestAddr(r)
	if ip := net.ParseIP(a); ip != nil {
		return loginSource(ip)
	}
	return a
}

// requestAddr is the caller's own address, not grouped: for showing or
// passing on, where RequestSource is for counting.
func requestAddr(r *http.Request) string {
	if r == nil {
		return ""
	}
	if ip := netgate.ClientIP(r); ip != nil {
		return ip.String()
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil || host == "" {
		return strings.TrimSpace(r.RemoteAddr)
	}
	return host
}

// TooManyRequests writes a 429 with a Retry-After, so a well-behaved client
// backs off instead of hammering.
func TooManyRequests(w http.ResponseWriter, retryAfter time.Duration, msg string) {
	if retryAfter < time.Second {
		retryAfter = time.Second
	}
	w.Header().Set("Retry-After", itoaSeconds(retryAfter))
	http.Error(w, msg, http.StatusTooManyRequests)
}

func itoaSeconds(d time.Duration) string {
	n := int(d / time.Second)
	if n < 1 {
		n = 1
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+n%10)) + digits
		n /= 10
	}
	if digits == "" {
		digits = "1"
	}
	return digits
}
