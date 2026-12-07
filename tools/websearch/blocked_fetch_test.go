package websearch

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A refusal gets a try in the browser; a page's own answer does not.
func TestBlockedFetchTellsARefusalFromAMiss(t *testing.T) {
	for _, c := range []struct {
		err  error
		text string
		want string
	}{
		{&httpStatusError{code: 403}, "", "HTTP 403"},
		{&httpStatusError{code: 429}, "", "HTTP 429"},
		{&httpStatusError{code: 522}, "", "HTTP 522"},
		{&httpStatusError{code: 404}, "", ""},
		{&httpStatusError{code: 500}, "", ""},
		{nil, "Verify you are human by completing the action below.", "a wall instead of the page"},
		{nil, `{"status":"ok"}`, ""},
		{nil, "", ""},
	} {
		if got := blockedFetch(c.err, c.text); got != c.want {
			t.Errorf("blockedFetch(%v, %q) = %q, want %q", c.err, c.text, got, c.want)
		}
	}
}

// A page answered with a refusal keeps its status code, so the caller can
// tell it from a miss.
func TestARefusedFetchKeepsItsStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusForbidden)
	}))
	defer srv.Close()
	_, _, err := fetchArticleInternal(srv.URL+"/page", 8000)
	if got := blockedFetch(err, ""); got != "HTTP 403" {
		t.Errorf("a 403 read as %q (err %v)", got, err)
	}
}

// An API that serves only JSON answers a request that does not accept it
// with HTTP 415, as api.github.com does. fetch_url accepts it, and keeps the
// JSON as it came, HTML inside its strings included.
func TestAJSONOnlyAPIIsRead(t *testing.T) {
	const body = `[{"tag_name": "v2.0", "body": "Fix <b>prefill</b> & more"}]`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept"), "application/json") && !strings.Contains(r.Header.Get("Accept"), "*/*") {
			http.Error(w, "Unsupported Media Type", http.StatusUnsupportedMediaType)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Write([]byte(body + "\n"))
	}))
	defer srv.Close()
	text, _, err := fetchArticleInternal(srv.URL+"/repos/x/y/releases", 0)
	if err != nil {
		t.Fatalf("the API refused the fetch: %v", err)
	}
	if text != body {
		t.Errorf("the JSON was changed:\n got %s\nwant %s", text, body)
	}
	// And a page is still what it asks for first.
	if !strings.HasPrefix(fetchAccept, "text/html,") {
		t.Errorf("a page should come first: %s", fetchAccept)
	}
}

func TestJSONTypes(t *testing.T) {
	for ct, want := range map[string]bool{
		"application/json": true, "application/json; charset=utf-8": true,
		"application/vnd.github+json": true, "application/ld+json": true,
		"text/html": false, "application/jsonp": false, "": false,
	} {
		if isJSONType(ct) != want {
			t.Errorf("isJSONType(%q) = %v", ct, !want)
		}
	}
}
