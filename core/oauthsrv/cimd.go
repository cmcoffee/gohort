package oauthsrv

// Clients named by a metadata document: the client_id is an https address,
// and the document there says what the client is called and where its codes
// may go. Nothing is registered and nothing is stored until a person
// approves; the document is read when a sign-in starts.
//
// Reading it is gohort fetching an address a stranger chose, so the fetch is
// held tight: https only, a public address only (checked on the address
// actually dialled, so a name resolving inward is refused), no redirects, a
// few kilobytes at most, a short timeout, a few reads an hour from one
// caller's address, and a short cache. The document must name itself: its
// client_id is the address it was read from, or it describes some other
// client and is refused.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

const (
	maxMetadataDoc  = 5 << 10
	metadataTimeout = 5 * time.Second
	metadataTTL     = 5 * time.Minute
	maxMetadataKept = 200
)

// metadataReads bounds how often one caller makes gohort read documents.
var metadataReads = NewRateLimiter(30, time.Hour)

// fetchMetadata reads a client's document; a variable so tests stand in for
// the network.
var fetchMetadata = fetchMetadataHTTP

var (
	metadataMu    sync.Mutex
	metadataCache = map[string]metadataEntry{}
)

type metadataEntry struct {
	c       client
	expires time.Time
}

// isMetadataID reports a client_id that names a metadata document.
func isMetadataID(id string) bool { return strings.HasPrefix(id, "https://") }

// metadataURLAllowed is whether id may be read as a client's document: an
// absolute https address with a path, no fragment, no user part and no dot
// segments.
func metadataURLAllowed(id string) bool {
	if len(id) > maxRedirectLen {
		return false
	}
	u, err := url.Parse(id)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return false
	}
	if u.Path == "" || u.Path == "/" {
		return false
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// metadataClient is the client the document at id describes, with why not
// when it cannot be read or does not hold up. from is the caller's address,
// for the read limit.
func metadataClient(ctx context.Context, id, from string) (client, error) {
	if !metadataURLAllowed(id) {
		return client{}, errors.New("its client_id is not an https address gohort can read a description from")
	}
	metadataMu.Lock()
	e, ok := metadataCache[id]
	metadataMu.Unlock()
	if ok && time.Now().Before(e.expires) {
		return e.c, nil
	}
	if !metadataReads.Allow(from) {
		return client{}, errors.New("too many client descriptions read for this address; try again later")
	}
	body, err := fetchMetadata(ctx, id)
	if err != nil {
		return client{}, err
	}
	var doc struct {
		ClientID      string   `json:"client_id"`
		ClientName    string   `json:"client_name"`
		RedirectURIs  []string `json:"redirect_uris"`
		GrantTypes    []string `json:"grant_types"`
		ResponseTypes []string `json:"response_types"`
		AuthMethod    string   `json:"token_endpoint_auth_method"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return client{}, errors.New("its description is not JSON")
	}
	if doc.ClientID != id {
		return client{}, errors.New("its description names a different client_id than the address it was read from")
	}
	if doc.AuthMethod != "" && doc.AuthMethod != "none" {
		return client{}, errors.New("it describes itself as a client with a secret or key, and gohort signs in public clients only")
	}
	uris, problem := checkRedirects(doc.RedirectURIs)
	if problem != "" {
		return client{}, errors.New("its description: " + problem)
	}
	if problem := checkGrants(doc.GrantTypes, doc.ResponseTypes); problem != "" {
		return client{}, errors.New("its description: " + problem)
	}
	c := client{ID: id, Name: clientName(doc.ClientName), RedirectURIs: uris, From: from}
	metadataMu.Lock()
	if len(metadataCache) >= maxMetadataKept {
		now := time.Now()
		for k, v := range metadataCache {
			if now.After(v.expires) {
				delete(metadataCache, k)
			}
		}
		if len(metadataCache) >= maxMetadataKept {
			metadataCache = map[string]metadataEntry{}
		}
	}
	metadataCache[id] = metadataEntry{c: c, expires: time.Now().Add(metadataTTL)}
	metadataMu.Unlock()
	return c, nil
}

// fetchMetadataHTTP reads a document from the public internet: no redirect
// followed, a public address only, bounded in time and size.
func fetchMetadataHTTP(ctx context.Context, id string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, metadataTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, id, nil)
	if err != nil {
		return nil, errors.New("its client_id is not an address")
	}
	req.Header.Set("Accept", "application/json")
	hc := NewPublicHTTPClient()
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := hc.Do(req)
	if err != nil {
		return nil, errors.New("gohort could not read its description (it must be on the public internet, over https)")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("its description answered " + resp.Status + "; redirects are not followed")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataDoc+1))
	if err != nil {
		return nil, errors.New("gohort could not read its description")
	}
	if len(body) > maxMetadataDoc {
		return nil, errors.New("its description is larger than a client description should be")
	}
	return body, nil
}

// clientFor is the client a sign-in names: one that registered, or one
// described by the document its client_id points at.
func clientFor(r *http.Request, id string) (client, error) {
	if isMetadataID(id) {
		return metadataClient(r.Context(), id, RequestSource(r))
	}
	if c, ok := loadClient(id); ok {
		return c, nil
	}
	return client{}, errors.New("it names a client gohort does not know; it may have registered too long ago: remove the server from your client and add it again")
}
