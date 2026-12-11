package mcpclient

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// RateLimitedError reports that the server answered 429: it is up, and it is
// refusing us for asking too often. Typed, like ErrUnauthorized, because the
// right response is the opposite of a dead link's: a dead link is redialed at
// once, and redialing a server that is rate limiting us is more of the asking
// it refused, which keeps the limit in force.
//
// After is the wait the server asked for in Retry-After, zero when it named
// none. The message keeps the "http 429: <body>" wording the untyped error
// had, so a log or a person reading it sees what they saw before.
type RateLimitedError struct {
	After time.Duration
	Msg   string
}

func (e *RateLimitedError) Error() string {
	if e.Msg == "" {
		return "http 429"
	}
	return fmt.Sprintf("http 429: %s", e.Msg)
}

// rateLimited builds the error for a 429 response.
func rateLimited(resp *http.Response, msg string) error {
	return &RateLimitedError{After: retryAfter(resp.Header.Get("Retry-After"), time.Now()), Msg: msg}
}

// retryAfter reads a Retry-After value, which is either a count of seconds or
// an HTTP date. Zero when it is absent, unreadable or already past.
func retryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if at, err := http.ParseTime(v); err == nil && at.After(now) {
		return at.Sub(now)
	}
	return 0
}
