// A limiter that can be walked around is not a limiter. These pin the two
// properties that make it one: the key comes from the TCP peer rather than a
// header a caller controls, and the tracking map has a ceiling of its own so
// it cannot become the exhaustion it exists to prevent.
package core

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"
)

func TestLimiterAllowsUpToTheCeilingThenRefuses(t *testing.T) {
	rl := NewRateLimiter(3, time.Minute)
	for i := 0; i < 3; i++ {
		if !rl.Allow("caller") {
			t.Fatalf("call %d should have been allowed", i+1)
		}
	}
	if rl.Allow("caller") {
		t.Error("the fourth call should have been refused")
	}
	// A different key has its own budget.
	if !rl.Allow("other") {
		t.Error("one caller's ceiling blocked a different caller")
	}
}

func TestLimiterWindowRolls(t *testing.T) {
	rl := NewRateLimiter(1, 40*time.Millisecond)
	if !rl.Allow("caller") {
		t.Fatal("first call refused")
	}
	if rl.Allow("caller") {
		t.Fatal("second call inside the window should be refused")
	}
	time.Sleep(60 * time.Millisecond)
	if !rl.Allow("caller") {
		t.Error("the window did not roll")
	}
}

func TestLimiterDisabledByAZeroCeiling(t *testing.T) {
	// So a call site can be switched off by configuration without growing a
	// branch of its own.
	rl := NewRateLimiter(0, time.Minute)
	for i := 0; i < 50; i++ {
		if !rl.Allow("caller") {
			t.Fatal("a zero ceiling should allow everything")
		}
	}
}

func TestLimiterAllowsAnUnidentifiableCaller(t *testing.T) {
	// A limiter cannot bucket what it cannot name, and refusing would turn
	// "we could not tell who this is" into an outage.
	rl := NewRateLimiter(1, time.Minute)
	for i := 0; i < 5; i++ {
		if !rl.Allow("") {
			t.Fatal("an empty key should not be throttled")
		}
	}
}

func TestLimiterMapIsBounded(t *testing.T) {
	// The map must not grow with attacker-supplied keys. Every distinct source
	// gets one entry; past the cap, the oldest is pushed out for a new one.
	rl := NewRateLimiter(5, time.Minute)
	rl.maxKeys = 8
	allowed := 0
	for i := 0; i < 200; i++ {
		if rl.Allow(string(rune('a'+i%26)) + string(rune('0'+i/26))) {
			allowed++
		}
	}
	rl.mu.Lock()
	size := len(rl.windows)
	rl.mu.Unlock()
	if size > rl.maxKeys {
		t.Errorf("the tracking map grew past its cap: %d > %d", size, rl.maxKeys)
	}
	if allowed == 0 {
		t.Error("the cap refused everything, which is an outage rather than a limit")
	}
}

func TestRequestSourceIgnoresForwardingHeaders(t *testing.T) {
	// The whole point: honoring X-Forwarded-For would let one caller present a
	// fresh identity per request and never hit any ceiling.
	r := httptest.NewRequest("POST", "/custom/pub/tok/data/x", nil)
	r.RemoteAddr = "198.51.100.7:5555"
	for _, h := range []string{"X-Forwarded-For", "X-Real-IP", "Forwarded"} {
		r.Header.Set(h, "10.0.0.1")
	}
	if got := RequestSource(r); got != "198.51.100.7" {
		t.Errorf("RequestSource honored a caller-supplied header: %q", got)
	}
}

func TestRequestSourceHandlesAnOddRemoteAddr(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "not-a-host-port"
	if got := RequestSource(r); got != "not-a-host-port" {
		t.Errorf("unparseable RemoteAddr should pass through, got %q", got)
	}
	if got := RequestSource(nil); got != "" {
		t.Errorf("a nil request should yield no source, got %q", got)
	}
}

func TestTooManyRequestsTellsTheClientWhenToRetry(t *testing.T) {
	w := httptest.NewRecorder()
	TooManyRequests(w, time.Minute, "slow down")
	if w.Code != 429 {
		t.Errorf("want 429, got %d", w.Code)
	}
	if got := w.Header().Get("Retry-After"); got != "60" {
		t.Errorf("Retry-After = %q, want 60", got)
	}
	// A sub-second wait still has to be expressible.
	w = httptest.NewRecorder()
	TooManyRequests(w, 0, "slow down")
	if got := w.Header().Get("Retry-After"); got != "1" {
		t.Errorf("Retry-After for a zero wait = %q, want 1", got)
	}
}

// An IPv6 caller is counted by its /64, the block one host is handed: by
// single address, it had a fresh identity per request, past every
// per-source limit. What is shown or passed on stays the caller's own address.
func TestAnIPv6CallerIsCountedByItsBlock(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "[2001:db8:1:2::abcd]:5555"
	other := httptest.NewRequest("GET", "/", nil)
	other.RemoteAddr = "[2001:db8:1:2:ffff::1]:6666"
	if a, b := RequestSource(r), RequestSource(other); a != b || a != "2001:db8:1:2::/64" {
		t.Errorf("two addresses in one /64 counted apart: %q, %q", a, b)
	}
	if got := requestAddr(r); got != "2001:db8:1:2::abcd" {
		t.Errorf("the caller's own address was grouped: %q", got)
	}
	v4 := httptest.NewRequest("GET", "/", nil)
	v4.RemoteAddr = "198.51.100.7:1234"
	if got := RequestSource(v4); got != "198.51.100.7" {
		t.Errorf("an IPv4 caller was changed: %q", got)
	}
	// So a limiter holds one host whatever address it sends from.
	lim := NewRateLimiter(2, time.Minute)
	n := 0
	for i := 0; i < 10; i++ {
		q := httptest.NewRequest("GET", "/", nil)
		q.RemoteAddr = fmt.Sprintf("[2001:db8:1:2::%x]:1", i+1)
		if lim.Allow(RequestSource(q)) {
			n++
		}
	}
	if n != 2 {
		t.Errorf("one /64 got %d requests past a limit of 2", n)
	}
}

// Over the /64s, each IPv6 /56 has its own count, at wideFactor times the
// limit: a home line is handed a /56 or a /60, a /64 each was up to 256 fresh
// identities. Spent sees the wide count too.
func TestAnIPv6BlockIsCountedByItsSlash56Too(t *testing.T) {
	lim := NewRateLimiter(2, time.Minute)
	allowed := 0
	for i := 0; i < 256; i++ {
		if lim.Allow(fmt.Sprintf("2001:db8:7:%x::/64", i)) {
			allowed++
		}
	}
	if allowed != 2*wideFactor {
		t.Errorf("one /56 got %d past a limit of %d per /64, want %d", allowed, 2, 2*wideFactor)
	}
	if !lim.Spent("2001:db8:7:ff::/64") {
		t.Error("a fresh /64 in a spent /56 reads as unspent")
	}
	if !lim.Allow("2001:db8:8::/64") {
		t.Error("the next /56 over was refused")
	}
	for _, k := range []string{"198.51.100.7", "alice", "2001:db8::/48"} {
		if wideSource(k) != "" {
			t.Errorf("%q is counted as an IPv6 /64", k)
		}
	}
}

// A full map pushes out its oldest key for a new one: refusing every new key
// let one sender with enough addresses shut out everybody else.
func TestAFullLimiterTakesNewCallers(t *testing.T) {
	lim := NewRateLimiter(1, time.Minute)
	lim.maxKeys = 4
	for i := 0; i < 4; i++ {
		lim.Allow(fmt.Sprintf("flood-%d", i))
	}
	lim.mu.Lock()
	lim.windows["flood-0"].start = time.Now().Add(-time.Second)
	lim.mu.Unlock()
	if !lim.Allow("newcomer") {
		t.Fatal("a new caller was refused because the map was full")
	}
	lim.mu.Lock()
	_, kept := lim.windows["flood-0"]
	n := len(lim.windows)
	lim.mu.Unlock()
	if kept || n != 4 {
		t.Errorf("the oldest was kept (%v) or the map grew (%d)", kept, n)
	}
}
