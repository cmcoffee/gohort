package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A 429 is typed and carries the wait the server asked for, so the layer above
// can hold off instead of redialing a server that refused us for asking too
// often. The message stays what the untyped error said.
func TestRateLimitSurfacesTypedWithItsWait(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
			ID     any    `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "initialize" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"protocolVersion": protocolVersion, "serverInfo": map[string]any{"name": "t"}},
			})
			return
		}
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Retry-After", "120")
		http.Error(w, "client rate limit exceeded", http.StatusTooManyRequests)
	}))
	defer srv.Close()

	cl := New(NewHTTPTransport(srv.URL, HTTPOptions{}))
	defer cl.Close()
	if err := cl.Initialize(context.Background()); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	_, err := cl.ListTools(context.Background())
	var rl *RateLimitedError
	if !errors.As(err, &rl) {
		t.Fatalf("a 429 is not typed: %v", err)
	}
	if rl.After != 120*time.Second {
		t.Errorf("Retry-After read as %s, want 2m0s", rl.After)
	}
	if want := "mcp tools/list: http 429: client rate limit exceeded"; err.Error() != want {
		t.Errorf("message = %q, want %q", err.Error(), want)
	}
	if errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrSessionExpired) {
		t.Errorf("a 429 read as a credential or session failure: %v", err)
	}
}

// Retry-After is seconds or an HTTP date; anything else, or a time already
// past, is no wait named.
func TestRetryAfterReadsBothForms(t *testing.T) {
	now := time.Date(2026, 12, 11, 9, 20, 0, 0, time.UTC)
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"", 0},
		{"0", 0},
		{"-5", 0},
		{"30", 30 * time.Second},
		{" 45 ", 45 * time.Second},
		{now.Add(90 * time.Second).Format(http.TimeFormat), 90 * time.Second},
		{now.Add(-time.Minute).Format(http.TimeFormat), 0},
		{"soon", 0},
	}
	for _, c := range cases {
		if got := retryAfter(c.in, now); got != c.want {
			t.Errorf("retryAfter(%q) = %s, want %s", c.in, got, c.want)
		}
	}
}
