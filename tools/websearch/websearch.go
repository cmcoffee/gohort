package websearch

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/media"
	"github.com/cmcoffee/gohort/core/outbound"
	"github.com/cmcoffee/gohort/core/safefile"
	"github.com/cmcoffee/gohort/core/service"
	"github.com/cmcoffee/gohort/core/sourcehooks"
	"github.com/cmcoffee/gohort/core/textutil"
	"github.com/cmcoffee/gohort/tools/browser"
	"github.com/cmcoffee/snugforge/apiclient"
	"github.com/cmcoffee/snugforge/iotimeout"
	readability "github.com/go-shiori/go-readability"
)

func init() {
	RegisterChatTool(new(WebSearchTool))
	RegisterChatTool(new(FetchURLTool))
	CrossSearchFunc = CrossProviderSearch
	SearchWithProviderFunc = SearchWithProvider
}

// Source represents a single search result with title, URL, and snippet.
type Source struct {
	Title   string `json:"Title"`
	URL     string `json:"URL"`
	Snippet string `json:"Snippet,omitempty"`
}

// ParseSearchResults parses numbered search results into Source structs.
// Expected format: "N. Title\n   URL\n   Snippet" separated by blank lines.
func ParseSearchResults(results string) []Source {
	var sources []Source
	blocks := strings.Split(results, "\n\n")
	for _, block := range blocks {
		lines := strings.Split(strings.TrimSpace(block), "\n")
		if len(lines) < 2 {
			continue
		}
		title := strings.TrimSpace(lines[0])
		if idx := strings.Index(title, ". "); idx >= 0 && idx < 4 {
			title = title[idx+2:]
		}
		u := strings.TrimSpace(lines[1])
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			continue
		}
		var snippet string
		if len(lines) > 2 {
			snippet = strings.TrimSpace(strings.Join(lines[2:], " "))
		}
		sources = append(sources, Source{Title: title, URL: u, Snippet: snippet})
	}
	return sources
}

// DomainFromURL extracts the hostname from a URL string, stripping www. prefix.
func DomainFromURL(u string) string {
	if parsed, err := url.Parse(u); err == nil {
		return strings.TrimPrefix(parsed.Hostname(), "www.")
	}
	return ""
}

// isLowValueURL returns true if the URL likely points to a non-article page
// (profiles, directories, about pages, tag listings, etc.)
func isLowValueURL(u string) bool {
	lower := strings.ToLower(u)
	// Non-article page patterns.
	for _, seg := range []string{
		"/fellows/", "/fellow/", "/staff/", "/people/", "/profile/",
		"/profiles/", "/directory/", "/about/", "/about-us",
		"/team/", "/author/", "/authors/", "/bio/",
		"/tag/", "/tags/", "/category/", "/categories/",
		"/search?", "/login", "/signup", "/subscribe",
		"/contact", "/careers", "/jobs/",
	} {
		if strings.Contains(lower, seg) {
			return true
		}
	}
	// Product review/affiliate patterns.
	for _, pattern := range []string{
		"-reviews-", "/reviews/", "product-review",
		"affiliate", "discount-code", "coupon",
		"a-closer-look-at", "honest-review",
		"buy-now", "order-now", "special-offer",
		"/friends-forum/topic/", "/forum/topic/",
	} {
		if strings.Contains(lower, pattern) {
			return true
		}
	}
	return false
}

// SelectDiverseArticles picks up to n sources, ensuring domain diversity
// and prioritizing higher-credibility domains.
func SelectDiverseArticles(sources []Source, n int) []Source {
	type scored struct {
		source Source
		score  int
	}

	var items []scored
	for _, s := range sources {
		if s.URL == "" {
			continue
		}
		if isLowValueURL(s.URL) {
			continue
		}
		domain := DomainFromURL(s.URL)
		items = append(items, scored{source: s, score: DomainCredibility(domain)})
	}

	// Sort by credibility score descending.
	for i := 0; i < len(items); i++ {
		best := i
		for j := i + 1; j < len(items); j++ {
			if items[j].score > items[best].score {
				best = j
			}
		}
		items[i], items[best] = items[best], items[i]
	}

	// Pick top n with domain diversity.
	var selected []Source
	seen_domains := make(map[string]int)
	for _, item := range items {
		if len(selected) >= n {
			break
		}
		domain := DomainFromURL(item.source.URL)
		if seen_domains[domain] >= 1 {
			continue
		}
		seen_domains[domain]++
		selected = append(selected, item.source)
	}

	return selected
}

// WebSearchTool performs web searches using the configured provider.
type WebSearchTool struct{}

func (t *WebSearchTool) Name() string       { return "web_search" }
func (t *WebSearchTool) Caps() []Capability { return []Capability{CapNetwork, CapRead} } // search engine API call
func (t *WebSearchTool) Desc() string {
	return "Search the live web for information. Returns results with titles, URLs, and snippets. Use for current state, recent events, and topics where freshness matters. The query goes to an outside search engine: search for the general, public concept (the technology, library, error or technique), never the private names in your work (a project, repository, ticket ID or internal host) or the details of a flaw not yet made public."
}

func (t *WebSearchTool) Params() map[string]ToolParam {
	return map[string]ToolParam{
		"query": {Type: "string", Description: "The search query."},
	}
}

func (t *WebSearchTool) IsInternetTool() bool { return true }

// SchemaWithSession offers the tool only while web search is on: Disabled
// under Admin > Services > Web Search withdraws it from every catalog.
func (t *WebSearchTool) SchemaWithSession(sess *ToolSession) (string, map[string]ToolParam) {
	if strings.TrimSpace(LoadWebSearchConfig().Provider) == "none" {
		return "", nil
	}
	return t.Desc(), t.Params()
}

func (t *WebSearchTool) Run(args map[string]any) (string, error) {
	return t.runWithSession(args, nil)
}

// RunWithSession is the session-aware entry. Checks the session's
// network connector before issuing any request — privacy mode blocks.
func (t *WebSearchTool) RunWithSession(args map[string]any, sess *ToolSession) (string, error) {
	return t.runWithSession(args, sess)
}

func (t *WebSearchTool) runWithSession(args map[string]any, sess *ToolSession) (string, error) {
	if sess != nil && !sess.NetworkAllowed() {
		return "", fmt.Errorf("web_search refused: network is blocked for this turn (private mode is on)")
	}
	query := StringArg(args, "query")
	if query == "" {
		return "", fmt.Errorf("'query' is required")
	}

	cfg := LoadWebSearchConfig()
	provider := cfg.Provider
	if provider == "" {
		provider = "duckduckgo"
	}

	// The turn's context, so the search sees what the work names as private
	// (WithPrivateTerms).
	var ctx context.Context
	if sess != nil {
		ctx = sess.Context()
	}
	result, spelled, err := searchWithProvider(SearchRequest{
		Query: query, Provider: provider, APIKey: cfg.APIKey, Endpoint: cfg.Endpoint, Source: cfg.Source,
		Ctx: ctx,
	})
	// The operator's own searches are priced too. Recording only a peer's would
	// make a shared key look like the peer was spending all of it.
	recordSearchCost(cfg, provider)
	if err != nil {
		return result, err
	}
	if result == "" || result == "No results found." {
		return noResultsFor(spelled), nil
	}
	note := ""
	if spelled != "" {
		note = spellingNote(spelled)
	} else if rs := resultsSpelling(query, result); len(rs) > 0 {
		// The engine said nothing, but its results spell a word of the
		// query otherwise: most often a correction it made quietly.
		for _, r := range rs {
			Debug("[web_search] spelling from results: %q -> %q (%d of %d results)", r.query, r.results, r.found, r.of)
		}
		note = respellingNote(rs)
	}
	result = renderPublished(result, sessLocation(sess), time.Now())
	if note != "" {
		result = note + "\n\n" + result
	}
	Debug("[web_search] results:\n%s", result)
	return result, nil
}

// spellingNote says the spelling the engine gave for a query, its own and
// not a guess: the agent passes it on, and the user says which they meant.
// A model left to correct spellings itself "fixes" names it has not seen.
func spellingNote(spelled string) string {
	return fmt.Sprintf("The search engine gave a different spelling of this query: %q (these results may be for it). If the answer depends on the spelling, tell the user the spelling the engine gave and ask which they meant; do not swap it in yourself.", spelled)
}

// noResultsFor is what web_search says when a search finds nothing: with
// the engine's spelling when it gave one, and otherwise that a misspelled
// name is said to the user rather than guessed at.
func noResultsFor(spelled string) string {
	if spelled != "" {
		return "No results found. " + spellingNote(spelled)
	}
	return "No results found. If a name or word in the query may be misspelled, tell the user and ask which they meant rather than guessing a spelling."
}

// sessLocation is the zone of the user a tool runs for, the deployment's
// when there is none.
func sessLocation(sess *ToolSession) *time.Location {
	if sess == nil {
		return time.Local
	}
	return UserLocation(sess.Username)
}

// FetchURLTool is the chat tool for reading the full text of a specific
// URL. Used as the natural follow-up to web_search — the LLM gets
// snippets from a search, identifies a promising URL, then fetches
// that page's readable text to answer in detail. Also useful when the
// user pastes a URL directly and asks for a summary.
//
// HTML is stripped; only readable text is returned, 8000 characters at a time
// to keep the chat context manageable (fetch_parts.go). Loopback and private
// addresses are rejected to prevent SSRF — this tool reaches the live
// web, not internal infrastructure.
type FetchURLTool struct{}

func (t *FetchURLTool) Name() string       { return "fetch_url" }
func (t *FetchURLTool) Caps() []Capability { return []Capability{CapNetwork, CapRead} } // HTTP against live web
func (t *FetchURLTool) Desc() string {
	return "Fetch a URL from the live web. Defaults to GET; pass method=POST/PUT/PATCH/DELETE with optional body for write calls. Two response modes: (a) without save_to, returns the readable text (HTML stripped) 8000 characters at a time, use for articles, JSON APIs, plain-text endpoints: a longer page says where it stopped, and the same url with offset reads on; (b) with save_to=<workspace-relative path>, streams the raw bytes straight to disk (up to 100MB), use for binary downloads (PDF, image, audio, video, archive). Pair save_to with attach_file to deliver the saved file to the user. Binary responses without save_to return an error pointing you at the right mode.\n\nJSON endpoints: the body comes back as JSON text, read fields directly out of the text (the model handles it fluently) or, inside a script, json.loads(body). There is no separate fetch_json tool.\n\nFor credentialed endpoints, use the matching `fetch_url_<credential>` tool (e.g. fetch_url_github), same shape (method / body / request_headers / save_to all work the same), auth injected server-side.\n\nA blocked or empty page (403, 429, a captcha or bot-check page, a JS-required skeleton) is retried in the headless browser automatically, and the result says so; when even that fails, the error says what is left to try. When you can fetch an image to look at it, the page's images are listed after its text: fetch the one the answer may be IN (a chart, a photo) to see it."
}

func (t *FetchURLTool) Params() map[string]ToolParam {
	return map[string]ToolParam{
		"url":    {Type: "string", Description: "The URL to fetch. Must be http:// or https://."},
		"method": {Type: "string", Description: "Optional HTTP method. Defaults to GET. Use POST/PUT/PATCH/DELETE for write operations."},
		"body":   {Type: "string", Description: "Optional request body (typically JSON-encoded). Sent as-is with Content-Type: application/json unless overridden by request_headers."},
		"request_headers": {
			Type:        "object",
			Description: "Optional extra headers as a {name: value} object (e.g. Accept, X-Custom-Token). Cannot override the auth header on credentialed fetch_url_<name> variants.",
		},
		"offset": {
			Type:        "integer",
			Description: "Optional. Where in the page's text to start, for reading on past where a result stopped: pass the offset its Truncated note gives. 0 or omitted is the start.",
		},
		"save_to": {
			Type:        "string",
			Description: "Optional. Workspace-relative path to write the response body to as raw bytes (e.g. \"report.pdf\", \"image.jpg\"). When set, response is streamed straight to disk and the tool result is a short metadata line instead of the body: use for binary content the LLM can't usefully read as text.",
		},
	}
}

func (t *FetchURLTool) IsInternetTool() bool { return true }

// fetchURLMaxSaveBytes caps save_to writes. Mirrors the secure-API
// save cap so the two paths behave the same: 100MB covers PDFs, audio,
// short videos. Larger content has to be retrieved by another mechanism.
const fetchURLMaxSaveBytes = 100 * 1024 * 1024

// fetchURLCacheTTL is how long a cached entry is considered fresh.
// Repeat fetches within this window skip the network call and serve
// from disk; older entries trigger a refetch. Mtime is touched on
// each cache hit so frequently-accessed entries float to the top of
// the LRU eviction order. Default 10 minutes — tight enough that
// rapidly-changing content (weather, stock prices) doesn't stick,
// generous enough that the LLM iterating on a doc within one session
// gets free re-reads.
const fetchURLCacheTTL = 10 * time.Minute

// fetch_url's network calls go through sourcehooks.FetchHTTPClient, which
// ties the connect + time-to-first-byte bounds to the operator-configured
// Network Timeouts so a dead server fails fast instead of stalling the
// agent round / pipeline stage behind it (see that helper for details).

func (t *FetchURLTool) Run(args map[string]any) (string, error) {
	return t.runImpl(args, nil)
}

// RunWithSession is the session-aware entry point. Required when
// save_to is used — sess.WorkspaceDir is the only writable destination.
func (t *FetchURLTool) RunWithSession(args map[string]any, sess *ToolSession) (string, error) {
	return t.runImpl(args, sess)
}

func (t *FetchURLTool) runImpl(args map[string]any, sess *ToolSession) (string, error) {
	// Keys beginning "__" are dispatch internals (a raised timeout, the
	// script read cap, an upload), set by gohort's own callers. From the
	// model they are ignored, or it could lift the limits on its own calls.
	args = modelArgs(args)
	if sess != nil && !sess.NetworkAllowed() {
		return "", fmt.Errorf("fetch_url refused: network is blocked for this turn (private mode is on)")
	}
	target := StringArg(args, "url")
	if target == "" {
		return "", fmt.Errorf("'url' is required")
	}
	parsed, err := url.Parse(target)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", fmt.Errorf("'url' must be an http:// or https:// URL%s", SameOriginURLHint(target))
	}
	// A secret never travels in a URL the model wrote: refuse it before
	// anything is sent.
	if why := textutil.URLSecretReason(target); why != "" {
		return "", fmt.Errorf("refused: this URL carries %s. Secrets are never passed in tool arguments: use the credential's own fetch_url_<name> tool (check_credential shows which exist), which attaches the key server-side. Nothing was sent", why)
	}
	// Auto-route FIRST: when a registered credential covers this host, dispatch
	// THROUGH it (auth injected server-side) instead of an anonymous request that
	// 401s. The model reaches for the always-live fetch_url even on credentialed
	// hosts — routing it makes that Just Work. Crucially this runs BEFORE the SSRF
	// refusal below, so a credential-covered INTERNAL host (a self-hosted API on
	// .local / a private IP that an admin registered as a credential's BaseURL)
	// dispatches through that credential exactly as the per-credential
	// fetch_url_<cred> tool does — running the refusal first (the old order) made
	// such a host unreachable via fetch_url even though its credential could reach
	// it. Only hosts covered by NO credential fall through to the refusal.
	// Multiple-covering / disabled / secretless hosts return a precise error.
	// Mirrors the sandbox hook's handleFetch ordering.
	if sess != nil {
		if credName, rerr := Secure().AutoRouteCredential(target, sess.Username); rerr != nil {
			return "", rerr
		} else if credName == "" {
			if err := Secure().SecuredCoverRefusal(target, sess.Username, false); err != nil {
				return "", err
			}
		} else {
			// Credential scope: this agent may be barred from the credential
			// that covers the host. Block rather than route (or fall through
			// anonymous, which would 401 and leak that the host is credentialed)
			// — the scope pill's deny is authoritative here too.
			if sess.DirectCredentialRefusal != nil {
				if why := sess.DirectCredentialRefusal(credName); why != "" {
					return "", fmt.Errorf("%s", why)
				}
			}
			if sess.CredentialDenied(credName) {
				return "", fmt.Errorf("this host is served by credential %q, which this agent is not allowed to use (revoked in its credential scope). Ask an admin to re-enable %q for this agent under Admin > API Credentials > Manage scope, or use a different source", credName, credName)
			}
			// fetch_url does not stop to ask, so a credential that asks before
			// each call is reached through its own tool, which does.
			method := StringArg(args, "method")
			if method == "" {
				method = "GET"
			}
			// A write the key's owner listed as a read (a search sent as a
			// POST) is judged on the address and body it goes out with.
			hdrs, _ := args["request_headers"].(map[string]any)
			if c, ok := Secure().Resolve(credName, sess.Username); ok && c.AsksBeforeCall(method, target, StringArg(args, "body"), hdrs) {
				return "", fmt.Errorf("this host is served by credential %q, which asks before %s calls: use fetch_url_%s, which asks the user first", credName, strings.ToUpper(method), credName)
			}
			out, derr := Secure().DispatchToolCallArgs(sess, credName, args)
			if derr != nil {
				return out, derr
			}
			return fmt.Sprintf("[Sent through the %q credential: authenticated for you automatically.]\n\n%s", credName, out), nil
		}
	}

	// A host no credential covers (covered ones were routed above) is
	// fetched plainly: on this network as well as the internet, never a
	// cloud metadata address, and on a turn for a person outside gohort
	// public addresses only (IsNonPublicHost, the one list: CGNAT and every
	// other reserved range, .localhost). The address dialled is checked
	// again (sourcehooks.FetchHTTPClient).
	if host := parsed.Hostname(); host != "" {
		if sess.ForOutsideParty() && IsNonPublicHost(host) {
			return "", nonPublicRefusal(target, host, sess)
		}
		if err := RefuseHostFor(target, sess.ForOutsideParty()); err != nil {
			return "", err
		}
	}

	// Non-GET / body-bearing / custom-header path: send the request
	// directly via NewBoundedHTTPClient. No credential machinery, no
	// hidden "no_auth" record — fetch_url IS the no-auth path. The
	// text-extraction + cache + JS-heavy auto-route below applies
	// only to bare-GET reads, which is what fetch_url's article-style
	// shaping was designed for.
	method := strings.ToUpper(strings.TrimSpace(StringArg(args, "method")))
	if method == "" {
		method = "GET"
	}
	bodyStr := StringArg(args, "body")
	customHeaders, hasHeaders := args["request_headers"].(map[string]any)
	if hasHeaders {
		// A raw auth header to a credential-covered host is always the
		// wrong path (stale-key 401 loops + key leaked into context) —
		// the guard redirects to the credential dispatch instead.
		if err := CredentialAuthGuard(target, customHeaders); err != nil {
			return "", err
		}
	}
	if method != "GET" || bodyStr != "" || hasHeaders {
		return fetchURLDirect(sess, target, method, bodyStr, customHeaders, StringArg(args, "save_to"))
	}

	// save_to path — streams raw bytes to workspace. Caller must have
	// a session with WorkspaceDir set.
	if saveTo := strings.TrimSpace(StringArg(args, "save_to")); saveTo != "" {
		if sess == nil || sess.WorkspaceDir == "" {
			return "", fmt.Errorf("save_to requires a session with WorkspaceDir set")
		}
		savePath, err := ResolveWorkspacePath(sess.WorkspaceDir, saveTo)
		if err != nil {
			return "", fmt.Errorf("save_to: %w", err)
		}
		return fetchURLToFile(sess, target, savePath, saveTo)
	}

	// Text-extraction path. Peek Content-Type first; binary responses
	// auto-cache to workspace so the LLM has a path to recover from
	// (rather than a hard error wasting the round). Text responses
	// that would be truncated also cache the full content for follow-up
	// reading via read_file.
	mime, _ := peekContentType(sess.FetchContext(), target)
	if isBinaryMime(mime) {
		if sess != nil && sess.WorkspaceDir != "" {
			cachePath, savedAt, written, err := fetchAndCache(sess.FetchContext(), target, sess.WorkspaceDir, mime)
			if err != nil {
				return "", fmt.Errorf("response is %q (binary) and auto-cache failed: %w. Retry with save_to=<path>", mime, err)
			}
			Debug("[fetch_url] auto-cached %s → %s (%d bytes, %s)", target, cachePath, written, mime)
			return fmt.Sprintf(
				"Response is binary (%s, %d bytes). Auto-cached to %s.%s To choose a friendlier filename, retry with save_to=<name>.",
				mime, written, savedAt, binaryRecoveryHint(sess, savedAt)), nil
		}
		// No session — can't cache, fall back to hard error.
		return "", fmt.Errorf("response Content-Type is %q (binary). fetch_url can't return binary content as text. Retry with save_to=<workspace-relative path>", mime)
	}

	// A later part of a page read in the last few minutes comes from what was
	// kept of it (fetch_parts.go); anything else reads the page, whole.
	offset := IntArg(args, "offset")
	user := ""
	if sess != nil {
		user = sess.Username
	}
	page, kept := fetchedPage{}, false
	if offset > 0 {
		page, kept = keptPage(user, target)
	}
	if !kept {
		read, err := readWholePage(sess, target)
		if err != nil {
			return "", err
		}
		page = read
		page.mime = mime
		if page.text != "" {
			keepPage(user, target, page)
		}
	}
	return fetchResult(sess, target, page, offset), nil
}

// fetchResult is what fetch_url returns for a page it read: the part starting
// at offset, with what the page's first part carries (a wall warning, when it
// was published, its images) and, when there is more, where to read on.
func fetchResult(sess *ToolSession, target string, page fetchedPage, offset int) string {
	text, meta, via := page.text, page.meta, page.via
	// The tool-claim note rides on every outcome below, including the empty
	// one: "no readable text" is exactly the moment the reader most needs to
	// know something else already serves this host.
	claim := ToolClaimNote(sess, target)
	imagesNote := textutil.PageImagesNote(meta.Images, textutil.ImageLookHint(sess.HasTool))
	if text == "" {
		return "Fetched successfully but the page has no readable text (likely JavaScript-heavy or empty)." + imagesNote + claim
	}
	if offset >= len(text) {
		return fmt.Sprintf("The page %s has %d characters of text, so offset=%d is past its end: there is no more to read.", target, len(text), offset)
	}
	part, from, to := pagePart(text, offset)
	// The whole page also goes to the workspace when there is one, for an
	// agent that would rather grep it than read it in order. Written from
	// the text already read: it used to be a second fetch of the page.
	savedAt := ""
	if from == 0 && to < len(text) && sess != nil && sess.WorkspaceDir != "" && FetchCacheQuotaBytes() > 0 {
		if cachePath, at, _, cerr := writeCacheString(target, sess.WorkspaceDir, text, page.mime); cerr == nil {
			Debug("[fetch_url] whole page saved: %s → %s (%d chars)", target, cachePath, len(text))
			savedAt = at
		}
	}
	suffix := partNote(sess, to, len(text), savedAt)
	// The page's own notes (a consent wall, when it was published, the images
	// it shows) go with its first part, where they are read.
	lead, published := "", ""
	if from == 0 {
		// A page that answered with its consent wall reads, mechanically,
		// exactly like a page that answered with its content. Name the
		// difference.
		if note := LowYieldNote(part); note != "" {
			lead = "[Heads up: " + note + ".]\n\n"
			Debug("[fetch_url] low-yield result for %s: %s", target, note)
		}
		published = publishedLine(meta.PubDate, sessLocation(sess), time.Now())
	} else {
		imagesNote = ""
	}
	Debug("[fetch_url] %s → %s", target, partHeader(from, to, len(text)))
	return fmt.Sprintf("%sFetched %s%s (%s):\n\n%s%s%s%s%s", lead, target, via, partHeader(from, to, len(text)), published, part, imagesNote, suffix, claim)
}

// readWholePage reads a page's text, all of it: the plain request, and the
// headless browser when that was refused or walled. The caller serves it a
// part at a time.
func readWholePage(sess *ToolSession, target string) (fetchedPage, error) {
	text, meta, err := fetchArticleInternal(sess.FetchContext(), target, 0)
	text = strings.TrimSpace(text)
	// A refused request or a wall (a captcha, a "checking your browser"
	// page) gets one try in the headless browser before the agent hears of
	// it, as a thin page already did. The description told the agent to do
	// this itself, and at the moment of failure a model often did not.
	via := ""
	if blocked := blockedFetch(err, text); blocked != "" {
		rendered, images, berr := browser.FetchPageCtx(sess.FetchContext(), target, 0)
		rendered = strings.TrimSpace(rendered)
		// A page, not a wall and not a stub: a refusal rendered in a browser is
		// still a refusal ("Forbidden"), and reading it as the page would be
		// worse than saying it could not be read.
		if berr == nil && len(rendered) >= textutil.ThinResultMinChars && !textutil.IsWallPage(rendered) {
			Debug("[fetch_url] %s for %s, read through the browser instead (%d chars)", blocked, target, len(rendered))
			text, err, via = rendered, nil, " (the plain request got "+blocked+", so it was loaded in the headless browser)"
			if len(images) > 0 {
				meta.Images = images
			}
		} else if err != nil {
			why := "it got only a wall again"
			if berr != nil {
				why = berr.Error()
			}
			next := "Tell the user this page cannot be read, rather than guessing what it says"
			if sess.HasTool("screenshot_page") {
				next = "If seeing the page would answer the question, try screenshot_page; otherwise tell the user this page cannot be read, rather than guessing what it says"
			}
			return fetchedPage{}, fmt.Errorf("fetch failed: %s, and the headless browser could not read it either (%s). The site is refusing automated access. %s", blocked, why, next)
		}
	}
	if err != nil {
		return fetchedPage{}, fmt.Errorf("fetch failed: %w", err)
	}
	return fetchedPage{text: text, meta: meta, via: via}, nil
}

// blockedFetch names why a plain fetch of a page looks refused rather than
// missing, or "" when it does not: a status a site answers a bot with (403,
// 429, a 503 or a Cloudflare 52x), or a page that came back as a wall.
// A 404 or a 500 is the page's own answer, and a browser would get it too.
func blockedFetch(err error, text string) string {
	var se *httpStatusError
	if errors.As(err, &se) {
		switch c := se.code; {
		case c == 403, c == 406, c == 429, c == 503, c >= 520 && c <= 530:
			return fmt.Sprintf("HTTP %d", c)
		}
		return ""
	}
	if err == nil && textutil.IsWallPage(text) {
		return "a wall instead of the page"
	}
	return ""
}

// pageImageCap is how many images a fetched page lists.
const pageImageCap = 10

// errFetchCacheOff is what a cache write returns when the operator set the
// fetch cache quota to 0. It used to be the evictor alone that read the quota,
// and it read 0 as "nothing to enforce", so 0 meant an unbounded cache rather
// than none.
var errFetchCacheOff = errors.New("the fetch cache is disabled on this deployment (quota 0)")

// fetchAndCache downloads target into the workspace's .fetch_cache dir
// using a sha256-prefixed filename and a content-type-derived extension.
// Hits the cache (skipping the network call) when an entry exists
// and is younger than fetchURLCacheTTL — touches mtime on hit so the
// LRU evictor sees real access times, not just write times.
func fetchAndCache(parent context.Context, target, workspaceDir, mime string) (string, string, int64, error) {
	// Refused before the hit check too: an operator who turned the cache off
	// should not have it keep answering from what it held before.
	if FetchCacheQuotaBytes() <= 0 {
		return "", "", 0, errFetchCacheOff
	}
	cacheRel, cacheAbs, err := cachePathForURL(workspaceDir, target, mime)
	if err != nil {
		return "", "", 0, err
	}
	// Cache hit + fresh: touch + return. Free re-reads of the same
	// URL within the TTL window.
	if info, err := os.Stat(cacheAbs); err == nil && time.Since(info.ModTime()) < fetchURLCacheTTL {
		now := time.Now()
		_ = os.Chtimes(cacheAbs, now, now)
		Debug("[fetch_url] cache hit %s → %s (%d bytes, age %s)", target, cacheRel, info.Size(), time.Since(info.ModTime()).Round(time.Second))
		return cacheAbs, cacheRel, info.Size(), nil
	}
	// Held inside the workspace as it is written: a script running there
	// can swap a folder on the path for a link (core/safefile).
	if err := safefile.MkdirAllIn(workspaceDir, filepath.Dir(cacheAbs), 0755); err != nil {
		return "", "", 0, err
	}
	ctx, cancel := context.WithTimeout(parent, 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
	if err != nil {
		return "", "", 0, err
	}
	req.Header.Set("User-Agent", "gohort/fetch_url")
	resp, err := sourcehooks.FetchHTTPClient(ctx).Do(req)
	if err != nil {
		return "", "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", "", 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	f, err := safefile.CreateIn(workspaceDir, cacheAbs, 0666)
	if err != nil {
		return "", "", 0, err
	}
	defer f.Close()
	limited := io.LimitReader(resp.Body, fetchURLMaxSaveBytes+1)
	written, err := io.Copy(f, limited)
	if err != nil {
		return "", "", 0, err
	}
	if written > fetchURLMaxSaveBytes {
		safefile.RemoveIn(workspaceDir, cacheAbs)
		return "", "", 0, fmt.Errorf("response exceeded %d byte cap", fetchURLMaxSaveBytes)
	}
	enforceFetchCacheQuota(workspaceDir)
	return cacheAbs, cacheRel, written, nil
}

// writeCacheString writes a string body (truncated text) to the cache
// directly without re-fetching. Used when FetchArticle has already
// retrieved the full text body.
func writeCacheString(target, workspaceDir, body, mime string) (string, string, int64, error) {
	if FetchCacheQuotaBytes() <= 0 {
		return "", "", 0, errFetchCacheOff
	}
	cacheRel, cacheAbs, err := cachePathForURL(workspaceDir, target, mime)
	if err != nil {
		return "", "", 0, err
	}
	if err := safefile.MkdirAllIn(workspaceDir, filepath.Dir(cacheAbs), 0755); err != nil {
		return "", "", 0, err
	}
	if err := safefile.WriteFileIn(workspaceDir, cacheAbs, []byte(body), 0644); err != nil {
		return "", "", 0, err
	}
	enforceFetchCacheQuota(workspaceDir)
	return cacheAbs, cacheRel, int64(len(body)), nil
}

// cachePathForURL builds the workspace-relative + absolute cache path
// for a URL. Stable across repeat fetches so the same URL hits the
// same cache file, enabling free re-reads.
func cachePathForURL(workspaceDir, target, mime string) (string, string, error) {
	hash := sha256.Sum256([]byte(target))
	id := hex.EncodeToString(hash[:8])
	ext := extensionForMime(mime)
	rel := filepath.Join(".fetch_cache", id+ext)
	abs, err := ResolveWorkspacePath(workspaceDir, rel)
	if err != nil {
		// First-time call for this dir: ResolveWorkspacePath rejects
		// paths whose parent doesn't exist yet. Create the dir and
		// retry without symlink validation since we control the path.
		if err := os.MkdirAll(filepath.Join(workspaceDir, ".fetch_cache"), 0755); err != nil {
			return "", "", err
		}
		abs, err = ResolveWorkspacePath(workspaceDir, rel)
		if err != nil {
			return "", "", err
		}
	}
	return rel, abs, nil
}

// extensionForMime maps a Content-Type to a likely file extension. Best-
// effort — falls back to .bin for unknown binary, .txt for unknown text.
func extensionForMime(mime string) string {
	mime = strings.ToLower(strings.TrimSpace(mime))
	if i := strings.IndexByte(mime, ';'); i >= 0 {
		mime = strings.TrimSpace(mime[:i])
	}
	switch mime {
	case "text/html":
		return ".html"
	case "text/plain":
		return ".txt"
	case "text/css":
		return ".css"
	case "text/javascript", "application/javascript":
		return ".js"
	case "application/json", "application/ld+json":
		return ".json"
	case "application/xml", "text/xml":
		return ".xml"
	case "application/pdf":
		return ".pdf"
	case "application/zip":
		return ".zip"
	case "application/x-tar":
		return ".tar"
	case "application/gzip", "application/x-gzip":
		return ".gz"
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/svg+xml":
		return ".svg"
	case "audio/mpeg":
		return ".mp3"
	case "audio/wav", "audio/x-wav":
		return ".wav"
	case "audio/ogg":
		return ".ogg"
	case "audio/mp4", "audio/aac":
		return ".m4a"
	case "video/mp4":
		return ".mp4"
	case "video/webm":
		return ".webm"
	case "video/quicktime":
		return ".mov"
	}
	if strings.HasPrefix(mime, "text/") {
		return ".txt"
	}
	return ".bin"
}

// enforceFetchCacheQuota walks the .fetch_cache dir and evicts oldest
// files (LRU-by-mtime) until total size is under the configured quota.
// Best-effort — silent no-op on any error since failure to GC isn't
// fatal to the calling fetch.
func enforceFetchCacheQuota(workspaceDir string) {
	quota := FetchCacheQuotaBytes()
	if quota <= 0 {
		return
	}
	// Listed and evicted through the workspace's root: a run writes this
	// folder, and a .fetch_cache swapped for a link would otherwise have the
	// eviction delete the oldest files wherever it pointed.
	cacheDir := filepath.Join(workspaceDir, ".fetch_cache")
	entries, err := safefile.ReadDirIn(workspaceDir, cacheDir)
	if err != nil {
		return
	}
	type entry struct {
		path  string
		size  int64
		mtime time.Time
	}
	var files []entry
	var total int64
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, entry{
			path:  filepath.Join(cacheDir, e.Name()),
			size:  info.Size(),
			mtime: info.ModTime(),
		})
		total += info.Size()
	}
	if total <= quota {
		return
	}
	// Sort by mtime ascending — oldest first.
	for i := 1; i < len(files); i++ {
		for j := i; j > 0 && files[j].mtime.Before(files[j-1].mtime); j-- {
			files[j], files[j-1] = files[j-1], files[j]
		}
	}
	for i := 0; i < len(files) && total > quota; i++ {
		if err := safefile.RemoveIn(workspaceDir, files[i].path); err == nil {
			total -= files[i].size
			Debug("[fetch_url] evicted cache entry %s (%d bytes, mtime %s)", files[i].path, files[i].size, files[i].mtime.Format(time.RFC3339))
		}
	}
}

// fetchURLDirect is the verb-surface implementation: any HTTP method,
// optional body, optional custom headers, optional save_to. Used for
// non-GET / body-bearing / header-customized calls. No auth header is
// injected; URL has already cleared the SSRF guard upstream. Returns
// either {status, headers, body} as text or a save_to metadata line.
func fetchURLDirect(sess *ToolSession, target, method, body string, customHeaders map[string]any, saveTo string) (string, error) {
	// Every request that is not a plain read is logged, because the tool-call
	// line says only how big the arguments were: without this an upload made
	// through fetch_url left nothing in the server log. A credential-covered
	// host never gets here (it was routed through its credential above), so
	// what reaches the check is a write to a host nobody registered.
	if IsWriteMethod(method) {
		shown := target
		if u, err := url.Parse(target); err == nil {
			shown = u.Redacted()
		}
		Log("[fetch_url] %s %s (%d-byte body)", method, shown, len(body))
		if refusal := sess.OutboundWriteRefusal(method, target, true); refusal != "" {
			return refusal, nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var bodyReader io.Reader
	if body != "" {
		bodyReader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bodyReader)
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	// Caller headers first; then ensure a sensible UA + Content-Type
	// (if a body is present and the caller didn't supply one).
	for k, v := range customHeaders {
		if s, ok := v.(string); ok {
			req.Header.Set(k, s)
		}
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	}
	if body != "" && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := sourcehooks.FetchHTTPClient(sess.FetchContext()).Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch_url: %w", err)
	}
	defer resp.Body.Close()
	// save_to: stream to disk, return a metadata line.
	saveTo = strings.TrimSpace(saveTo)
	if saveTo != "" {
		if sess == nil || sess.WorkspaceDir == "" {
			return "", fmt.Errorf("save_to requires a session with WorkspaceDir set")
		}
		savePath, perr := ResolveWorkspacePath(sess.WorkspaceDir, saveTo)
		if perr != nil {
			return "", fmt.Errorf("save_to: %w", perr)
		}
		f, ferr := safefile.CreateIn(sess.WorkspaceDir, savePath, 0666)
		if ferr != nil {
			return "", fmt.Errorf("create save_to: %w", ferr)
		}
		defer f.Close()
		written, werr := io.Copy(f, io.LimitReader(resp.Body, fetchURLMaxSaveBytes+1))
		if werr != nil {
			safefile.RemoveIn(sess.WorkspaceDir, savePath)
			return "", werr
		}
		if written > fetchURLMaxSaveBytes {
			safefile.RemoveIn(sess.WorkspaceDir, savePath)
			return "", fmt.Errorf("response exceeded %d byte cap", fetchURLMaxSaveBytes)
		}
		return fmt.Sprintf("Saved %d bytes to %s (status=%d, content-type=%s).",
			written, saveTo, resp.StatusCode, resp.Header.Get("Content-Type")), nil
	}
	// Read body (capped at 10 MB to match the script-side hook fetch).
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil {
		return "", fmt.Errorf("read response: %w", err)
	}
	return fmt.Sprintf("HTTP %d %s\n\n%s", resp.StatusCode, http.StatusText(resp.StatusCode), string(respBody)), nil
}

// fetchURLToFile streams target to absPath, capped at fetchURLMaxSaveBytes.
// Returns the tool-result message describing what was saved.
// binaryRecoveryHint names what THIS caller can actually do with a file that
// landed in its workspace, and says nothing when it can do nothing.
//
// These messages used to read "Use attach_file(...) to deliver to the user, or
// read_file/run_local for binary inspection" — unconditionally. read_file and
// run_local are servitor-scoped, so for a research pipeline stage (web_search +
// fetch_url + browse_page) every one of those was a door that wasn't there.
// Observed cost: a stage re-fetched the same 4.2MB PDF five times, never read a
// byte of it, and the sub-question it was chasing stayed unanswered.
//
// Silence beats a wrong suggestion. A caller with no way to open the file
// should conclude exactly that and move on — an honest dead end is a finding.
// Being pointed at an imaginary tool turns it into a retry loop.
func binaryRecoveryHint(sess *ToolSession, savedAt string) string {
	var parts []string
	if reader := sess.FirstAvailableTool("read_file", "shell", "python", "run_local"); reader != "" {
		parts = append(parts, fmt.Sprintf("Read or convert it with %s.", reader))
	}
	if sess.HasTool("attach_file") {
		parts = append(parts, fmt.Sprintf("attach_file(%q) delivers it to the user.", savedAt))
	} else if sess.HasTool("workspace") {
		parts = append(parts, fmt.Sprintf("workspace(action=\"attach\", path=%q) delivers it to the user.", savedAt))
	}
	if len(parts) == 0 {
		// Say so plainly rather than leaving a bare "saved to X" that reads
		// as though something more is possible.
		return " You have no tool that can open it: treat the content as unavailable."
	}
	return " " + strings.Join(parts, " ")
}

func fetchURLToFile(sess *ToolSession, target, absPath, displayPath string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", "gohort/fetch_url")
	resp, err := sourcehooks.FetchHTTPClient(sess.FetchContext()).Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("fetch returned HTTP %d", resp.StatusCode)
	}
	// Auto-create parent directories. Without this, a save_to path
	// like "output/data.csv" would fail when output/ doesn't exist
	// — same friction as workspace(write) before its MkdirAll.
	if err := safefile.MkdirAllIn(sess.WorkspaceDir, filepath.Dir(absPath), 0700); err != nil {
		return "", fmt.Errorf("create parent dir: %w", err)
	}
	f, err := safefile.CreateIn(sess.WorkspaceDir, absPath, 0666)
	if err != nil {
		return "", fmt.Errorf("create file: %w", err)
	}
	defer f.Close()
	limited := io.LimitReader(resp.Body, fetchURLMaxSaveBytes+1)
	written, err := io.Copy(f, limited)
	if err != nil {
		return "", fmt.Errorf("write file: %w", err)
	}
	if written > fetchURLMaxSaveBytes {
		return "", fmt.Errorf("response exceeded %d byte cap (got %d, partial write left at %s)", fetchURLMaxSaveBytes, written, displayPath)
	}
	mime := resp.Header.Get("Content-Type")
	Debug("[fetch_url] %s → %d bytes → %s (%s)", target, written, displayPath, mime)
	return fmt.Sprintf("HTTP %d %s: saved %d bytes to %s (%s).%s",
		resp.StatusCode, http.StatusText(resp.StatusCode), written, displayPath, mime,
		binaryRecoveryHint(sess, displayPath)), nil
}

// peekContentType issues a tiny GET (range-limited if the server
// supports it) just to read the Content-Type header. Falls back to
// silent success on error — the caller treats unknown as "try text".
func peekContentType(parent context.Context, target string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "gohort/fetch_url")
	req.Header.Set("Range", "bytes=0-0")
	resp, err := sourcehooks.FetchHTTPClient(parent).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	// Drain a single byte so the connection can be reused.
	_, _ = io.CopyN(io.Discard, resp.Body, 1)
	return resp.Header.Get("Content-Type"), nil
}

// isBinaryMime returns true for Content-Types that fetch_url's text
// extraction path will mangle. Conservative — anything not text-like
// counts as binary.
func isBinaryMime(mime string) bool {
	mime = strings.ToLower(strings.TrimSpace(mime))
	if mime == "" {
		return false
	}
	// Strip parameters: "text/html; charset=utf-8" → "text/html"
	if i := strings.IndexByte(mime, ';'); i >= 0 {
		mime = strings.TrimSpace(mime[:i])
	}
	switch {
	case strings.HasPrefix(mime, "text/"):
		return false
	case mime == "application/json", mime == "application/xml",
		mime == "application/xhtml+xml", mime == "application/javascript",
		mime == "application/ld+json", mime == "application/rss+xml",
		mime == "application/atom+xml":
		return false
	}
	return true
}

// SearchWithProvider runs a search query using a specific provider.
// This is exported so callers can run cross-provider searches.
func SearchWithProvider(req SearchRequest) (string, error) {
	out, _, err := searchWithProvider(req)
	return out, err
}

// searchWithProvider is SearchWithProvider, and the spelling the engine
// gave for the query (a search connector's corrected), "" for none.
func searchWithProvider(req SearchRequest) (string, string, error) {
	query, provider := req.Query, req.Provider
	ctx := req.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	// A peer's query is done as its proxy: not logged here (PeerRequestOf).
	if peer := PeerRequestOf(ctx); peer != "" {
		Debug("[web_search] provider=%s, a query for %s (%d chars)", provider, peer, len(query))
	} else {
		Debug("[web_search] provider=%s query=%q", provider, query)
	}
	var result, spelled string
	var err error
	name, named := media.ChosenConnection(provider)
	if named {
		// A name that is no connector here (an engine gohort once had in
		// Go: brave, serper) is no engine either, said as one.
		_, named = GetConnector(RootDB, name)
	}
	// Checked before it leaves (core/outbound): a connector checks its own,
	// knowing whether its address is inside the deployment (service.Search).
	// A peer's query is the peer's to check, against its own work.
	if provider != "none" && !named && PeerRequestOf(ctx) == "" {
		dest := ProviderTitle(provider)
		if strings.HasPrefix(req.Source, "peer:") {
			dest = "the search lent by " + strings.TrimPrefix(req.Source, "peer:")
		}
		if refusal := outbound.CheckQuery(ctx, outbound.Query{Kind: outbound.KindSearch, Dest: dest, Text: query}); refusal != "" {
			return "", "", errors.New(refusal)
		}
	}
	switch {
	case provider == "none":
		return "", "", fmt.Errorf("web search is disabled: an admin turns it on under Admin > Services > Web Search")
	case provider == "duckduckgo":
		result, err = searchDuckDuckGo(query)
	case named:
		// A service connector that searches (core/service, web.search),
		// chosen under Web Search: it counts and prices its own calls.
		result, spelled, err = service.SearchSpelled(ctx, name, query)
	case provider == "searxng" && strings.HasPrefix(req.Source, "peer:"):
		// A peer lends its search in SearXNG's shape (ResolveSearchProvider).
		result, err = searchPeer(req)
	default:
		return "", "", fmt.Errorf("web search is set to %q, which is not an engine here: choose one under Admin > Services > Web Search, or add a connector that searches from a template (Brave, Serper, Tavily, Google Programmable Search, SearXNG)", provider)
	}
	if err != nil {
		Debug("[web_search] error: %s", err)
	} else if result == "" || result == "No results found." {
		Debug("[web_search] no results")
	} else {
		result = service.MarkUnopenable(result)
	}
	// Count every actual provider invocation — quota is consumed on
	// the network call, not on whether useful results came back.
	// Paid providers (Brave / Google / Serper) bill per call even
	// when zero results come back; failed/rate-limited calls also
	// consumed a request slot. Only true cache hits (which never
	// reach SearchWithProvider) skip the count.
	ProcessUsage().AddSearchCall()
	return result, spelled, err
}

// CrossProviderSearch runs a search query using the configured provider.
func CrossProviderSearch(query string) (string, error) {
	cfg := LoadWebSearchConfig()
	provider := cfg.Provider
	if provider == "" {
		provider = "duckduckgo"
	}

	out, err := SearchWithProvider(SearchRequest{
		Query: query, Provider: provider, APIKey: cfg.APIKey, Endpoint: cfg.Endpoint, Source: cfg.Source,
	})
	recordSearchCost(cfg, provider)
	return out, err
}

// recordSearchCost prices one search into the ledger, sourced by provider so
// "search:serper" sits beside the credential rows the chart already shows.
//
// A no-op until an operator sets a per-call price, which is the only way this
// number can be right: what a provider charges is on their invoice, not in any
// response.
func recordSearchCost(cfg WebSearchConfig, provider string) {
	if media.IsConnection(provider) {
		return // the connector prices its own calls
	}
	RecordExternalCost("search:"+provider, "Web search ("+ProviderTitle(provider)+")", cfg.CostPerCall)
}

// searchDuckDuckGo scrapes DuckDuckGo's lite HTML interface (no API key needed).
func searchDuckDuckGo(query string) (string, error) {
	client := &apiclient.APIClient{
		Server:         "lite.duckduckgo.com",
		ConnectTimeout: 5 * time.Second,
		RequestTimeout: 15 * time.Second,
	}

	form_data := url.Values{"q": {query}}.Encode()

	req, err := client.NewRequest("POST", "/lite/")
	if err != nil {
		return "", fmt.Errorf("duckduckgo request failed: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Body = io.NopCloser(bytes.NewReader([]byte(form_data)))
	req.ContentLength = int64(len(form_data))

	resp, err := client.SendRawRequest("", req)
	if err != nil {
		return "", fmt.Errorf("duckduckgo request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("reading response: %w", err)
	}

	return parseDDGLite(string(body)), nil
}

// parseDDGLite extracts search results from DuckDuckGo Lite HTML.
func parseDDGLite(html string) string {
	var results []string
	count := 0

	// DuckDuckGo lite results are in table rows with class "result-link" for URLs
	// and "result-snippet" for descriptions. Parse simply by finding patterns.
	lines := strings.Split(html, "\n")
	var current_title, current_url, current_snippet string

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)

		// Extract links: <a rel="nofollow" href="..." class="result-link">Title</a>
		if strings.Contains(trimmed, "class=\"result-link\"") {
			if idx := strings.Index(trimmed, "href=\""); idx >= 0 {
				rest := trimmed[idx+6:]
				if end := strings.Index(rest, "\""); end >= 0 {
					current_url = rest[:end]
				}
			}
			// Extract title text between > and </a>
			if idx := strings.Index(trimmed, ">"); idx >= 0 {
				rest := trimmed[idx+1:]
				if end := strings.Index(rest, "</a>"); end >= 0 {
					current_title = stripTags(rest[:end])
				}
			}
		}

		// Extract snippet: <td class="result-snippet">...</td>
		if strings.Contains(trimmed, "class=\"result-snippet\"") {
			if idx := strings.Index(trimmed, ">"); idx >= 0 {
				rest := trimmed[idx+1:]
				if end := strings.Index(rest, "</td>"); end >= 0 {
					current_snippet = stripTags(rest[:end])
				}
			}

			if current_title != "" && current_url != "" {
				results = append(results, fmt.Sprintf("%d. %s\n   %s\n   %s", count+1, current_title, current_url, current_snippet))
				count++
				current_title = ""
				current_url = ""
				current_snippet = ""
				if count >= 8 {
					break
				}
			}
		}
	}

	if len(results) == 0 {
		return "No results found."
	}
	return strings.Join(results, "\n\n")
}

// stripTags removes HTML tags from a string.
func stripTags(s string) string {
	var out strings.Builder
	in_tag := false
	for _, ch := range s {
		if ch == '<' {
			in_tag = true
		} else if ch == '>' {
			in_tag = false
		} else if !in_tag {
			out.WriteRune(ch)
		}
	}
	return strings.TrimSpace(out.String())
}

// Brave Search API types.
// searxngResponse is a peer's search reply: SearXNG's shape.
type searxngResponse struct {
	Results []struct {
		Title         string `json:"title"`
		URL           string `json:"url"`
		Content       string `json:"content"`
		PublishedDate any    `json:"publishedDate"` // a stamp, or null
	} `json:"results"`
}

// searchPeer searches through a peer, which serves SearXNG's JSON at
// /api/peer/v1/search precisely so that borrowing another instance's search
// needs no client of its own. The peer's credential is sent as a bearer.
func searchPeer(sr SearchRequest) (string, error) {
	endpoint := strings.TrimSuffix(strings.TrimSpace(sr.Endpoint), "/")
	if endpoint == "" {
		return "", fmt.Errorf("the peer web search goes through has no address: pick it again under Web Search")
	}

	parsed, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("invalid peer search address: %w", err)
	}

	target := fmt.Sprintf("%s://%s%s/search?q=%s&format=json&categories=general",
		parsed.Scheme, parsed.Host, parsed.Path, url.QueryEscape(sr.Query))

	req, err := http.NewRequest("GET", target, nil)
	if err != nil {
		return "", fmt.Errorf("peer search request failed: %w", err)
	}
	if key := strings.TrimSpace(sr.APIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	// PeerClientForProvider, on net/http rather than snugforge's APIClient,
	// which has no transport hook to plug this into.
	//
	// This is the peer transport: the Authorization
	// set just above is replaced with a credential resolved NOW, and a refused
	// one is re-exchanged and the request replayed. A peer's search key rotates
	// like every other peer credential, and a stale one here fails as an EMPTY
	// RESULT SET rather than an error — every search quietly returns nothing
	// and the agent above reports it found no sources.
	resp, err := PeerClientForProvider(sr.Source, 15*time.Second).Do(req)
	if err != nil {
		return "", fmt.Errorf("peer search request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("peer search error (%d): %s", resp.StatusCode, string(body))
	}

	var result searxngResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("parsing the peer's search response: %w", err)
	}

	var results []string
	for i, r := range result.Results {
		if i >= 8 {
			break
		}
		date, _ := r.PublishedDate.(string)
		results = append(results, fmt.Sprintf("%d. %s\n   %s\n   %s%s", i+1, r.Title, r.URL, service.PublishedTag(date), r.Content))
	}

	if len(results) == 0 {
		return "No results found.", nil
	}
	return strings.Join(results, "\n\n"), nil
}

// SourceMeta holds metadata extracted from a fetched article.
type SourceMeta struct {
	Title   string // og:title or <title>
	Author  string // author meta tag
	Site    string // og:site_name
	PubDate string // article:published_time, datePublished, etc.
	Domain  string // hostname extracted from URL
	// Images are the content images the page shows (textutil.PageImages),
	// which fetch_url lists after the text.
	Images []textutil.PageImage
}

// httpStatusError is a fetch the server answered with a status other than OK,
// kept as its code so a caller can tell a refusal (403, 429) from a miss (404).
type httpStatusError struct{ code int }

func (e *httpStatusError) Error() string { return fmt.Sprintf("HTTP %d", e.code) }

// pipelineFetch is the context a pipeline's fetch runs in (FetchArticle): a
// pipeline works for gohort's own people, so it reaches this network as well
// as the internet, never a metadata address.
func pipelineFetch() context.Context { return sourcehooks.WithNetworkReach(context.Background()) }

// FetchArticleWithMeta fetches a URL and returns both readable text and metadata.
func FetchArticleWithMeta(target_url string, max_chars int) (string, SourceMeta, error) {
	text, meta, err := fetchArticleInternal(pipelineFetch(), target_url, max_chars)
	return text, meta, err
}

// FetchArticle fetches a URL and extracts readable text content from the HTML.
// Returns up to max_chars characters of extracted text.
func FetchArticle(target_url string, max_chars int) (string, error) {
	text, _, err := fetchArticleInternal(pipelineFetch(), target_url, max_chars)
	return text, err
}

// JS-heavy URL detection lives in core/ (see ShouldAutoBrowseURL) so
// the sandbox-hook gohort.fetch_url routes the same URLs through
// browse_page that fetch_url does. Both call sites here and in
// core/sandbox_hook.go consult ShouldAutoBrowseURL directly.

// pageReadStall is how long a page read may go without a byte before it is
// given up, and pageReadLimit the most the whole read may take. A server that
// sends its headers and then nothing would otherwise hold fetch_url for the
// rest of the turn: the turn's context has no deadline of its own.
var (
	pageReadStall = 10 * time.Second
	pageReadLimit = 60 * time.Second
)

func fetchArticleInternal(ctx context.Context, target_url string, max_chars int) (string, SourceMeta, error) {
	var meta SourceMeta
	if target_url == "" {
		return "", meta, fmt.Errorf("empty URL")
	}

	// Extract domain from URL.
	if parsed, err := url.Parse(target_url); err == nil {
		meta.Domain = parsed.Hostname()
	}

	parsed, err := url.Parse(target_url)
	if err != nil {
		return "", meta, fmt.Errorf("parsing URL: %w", err)
	}
	public := !sourcehooks.NetworkReachIn(ctx)
	if err := RefuseHostFor(target_url, public); err != nil {
		return "", meta, err
	}

	// Known JS-heavy URLs: skip the HTTP path and go straight to the browser.
	// Uses the shared ShouldAutoBrowseURL (core/js_domains.go) so the
	// script-side gohort.fetch_url makes the EXACT SAME routing decision —
	// the LLM probes a URL with fetch_url, sees it work, and the same URL
	// in a script via gohort.fetch_url succeeds via the same Chromium path.
	// Falls through to HTTP on browser failure so the caller's never left empty-handed.
	if ShouldAutoBrowseURL(target_url) {
		text, images, berr := browser.FetchPageCtx(ctx, target_url, max_chars)
		if berr == nil && strings.TrimSpace(text) != "" {
			Debug("[fetch] browser fetch %s → %d chars", target_url, len(text))
			meta.Images = images
			return text, meta, nil
		}
		Debug("[fetch] browser failed for %s (%v), falling back to HTTP", meta.Domain, berr)
	}

	// The address dialled is checked, redirects included, which a plain
	// client did not do: a public page could redirect inward. A site's
	// certificate is checked unless the address dialled is a private one or
	// the administrator excepted the site (certCheckedTLS).
	client := sourcehooks.FetchHTTPClient(ctx)
	tr := sourcehooks.BaseTransport(client.Transport)
	certCheckedTLS(tr)
	tr.ResponseHeaderTimeout = 10 * time.Second
	readCtx, cancel := context.WithTimeout(ctx, pageReadLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(readCtx, "GET", target_url, nil)
	if err != nil {
		return "", meta, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Accept", fetchAccept)

	resp, err := client.Do(req)
	if err != nil {
		return "", meta, fmt.Errorf("fetching URL: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", meta, &httpStatusError{code: resp.StatusCode}
	}

	// PDFs can be large; allow up to 2MB for PDFs, 512KB for HTML.
	content_type := resp.Header.Get("Content-Type")
	is_pdf := strings.Contains(content_type, "application/pdf") || strings.HasSuffix(strings.ToLower(target_url), ".pdf")

	var max_read int64 = 512 * 1024
	if is_pdf {
		max_read = 2 * 1024 * 1024
	}

	// A stall of pageReadStall ends the read (iotimeout), as the client this
	// replaced did; readCtx bounds the whole of it.
	stalled := iotimeout.NewReadCloser(resp.Body, pageReadStall)
	defer stalled.Close()
	limited := io.LimitReader(stalled, max_read)
	body, err := io.ReadAll(limited)
	if err != nil {
		return "", meta, fmt.Errorf("reading body: %w", err)
	}

	var text string
	if is_pdf {
		text = extractPDFText(body)
	} else if feed, ok := feedText(content_type, body); ok {
		text = feed
	} else if isJSONType(content_type) {
		// An API's answer, kept as it came. Read as a page, the HTML inside
		// its string values (an issue's body, a release's notes) was
		// stripped out of the JSON.
		text = strings.TrimSpace(string(body))
	} else {
		html_str := string(body)
		meta = extractMeta(html_str, meta)
		meta.Images = textutil.PageImages(html_str, parsed, pageImageCap)
		article, rerr := readability.FromReader(strings.NewReader(html_str), parsed)
		if rerr == nil && meta.PubDate == "" && article.PublishedTime != nil {
			meta.PubDate = article.PublishedTime.Format(time.RFC3339)
		}
		if rerr == nil && strings.TrimSpace(article.TextContent) != "" {
			text = strings.TrimSpace(article.TextContent)
			if meta.Title == "" && article.Title != "" {
				meta.Title = article.Title
			}
		} else {
			text = extractReadableText(html_str)
		}
		// Post-fetch recovery: an HTML page that rendered to almost
		// nothing is the JS-required-skeleton / soft-block signature.
		// Retry through the headless browser — the same recovery path the
		// tool description tells the LLM to take manually, done
		// automatically so a thin result doesn't get answered from a stub
		// (the findlaw / leginfo per-section case). Targeted by content
		// shape, not body size, so legitimate small JSON/text results are
		// left alone (see ShouldBrowserRetryResult). Keep whichever
		// extraction is richer.
		if ShouldBrowserRetryResult(content_type, text) {
			if rendered, images, berr := browser.FetchPageCtx(ctx, target_url, max_chars); berr == nil {
				if rendered = strings.TrimSpace(rendered); len(rendered) > len(strings.TrimSpace(text)) {
					Debug("[fetch] thin static result (%d chars), recovered %d via browse_page: %s", len(text), len(rendered), target_url)
					text = rendered
					if len(images) > 0 {
						meta.Images = images
					}
				}
			} else {
				Debug("[fetch] browser recovery failed for %s: %v", target_url, berr)
			}
		}
	}
	if max_chars > 0 && len(text) > max_chars {
		// Truncate at a word boundary.
		text = text[:max_chars]
		if idx := strings.LastIndexByte(text, ' '); idx > max_chars/2 {
			text = text[:idx]
		}
		text += "..."
	}
	return text, meta, nil
}

// fetchAccept is what fetch_url asks for: a page first, and after it
// anything. It used to name only HTML, XHTML and PDF, and an API that serves
// JSON alone answered that with HTTP 415: every api.github.com read failed
// until the agent tried the browser (an agent's vLLM check, 2026-12-07).
const fetchAccept = "text/html,application/xhtml+xml,application/pdf,application/json;q=0.9,*/*;q=0.8"

// isJSONType reports a JSON content type: application/json, or any +json.
func isJSONType(contentType string) bool {
	ct := strings.ToLower(contentType)
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	ct = strings.TrimSpace(ct)
	return ct == "application/json" || strings.HasSuffix(ct, "+json")
}

// feedText reads an RSS or Atom feed as text (textutil.FeedText), when the
// response is one. Read as a page, its entries' escaped HTML came back as
// markup, so a search of the saved copy matched tags instead of the notes.
func feedText(contentType string, body []byte) (string, bool) {
	ct := strings.ToLower(contentType)
	head := strings.TrimSpace(string(body[:min(len(body), 512)]))
	if !strings.Contains(ct, "xml") && !strings.Contains(ct, "rss") && !strings.Contains(ct, "atom") &&
		!strings.HasPrefix(head, "<?xml") && !strings.HasPrefix(head, "<rss") && !strings.HasPrefix(head, "<feed") {
		return "", false
	}
	return textutil.FeedText(body)
}

// extractMetaContent finds a <meta> tag by name or property and returns its content.
func extractMetaContent(html string, attr string, value string) string {
	lower := strings.ToLower(html)
	target := strings.ToLower(attr + "=\"" + value + "\"")
	idx := strings.Index(lower, target)
	if idx < 0 {
		return ""
	}
	// Find the enclosing <meta ...> tag.
	start := strings.LastIndex(lower[:idx], "<meta")
	if start < 0 {
		return ""
	}
	end := strings.Index(lower[start:], ">")
	if end < 0 {
		return ""
	}
	tag := html[start : start+end+1]
	// Extract content="..."
	ci := strings.Index(strings.ToLower(tag), "content=\"")
	if ci < 0 {
		return ""
	}
	rest := tag[ci+9:]
	if qi := strings.Index(rest, "\""); qi >= 0 {
		return strings.TrimSpace(rest[:qi])
	}
	return ""
}

// jsonLDDatePublishedRE reads datePublished out of a page's JSON-LD.
var jsonLDDatePublishedRE = regexp.MustCompile(`"datePublished"\s*:\s*"([^"]{8,40})"`)

// extractMeta parses HTML meta tags for article metadata.
func extractMeta(html string, meta SourceMeta) SourceMeta {
	// Title: og:title > <title>
	if t := extractMetaContent(html, "property", "og:title"); t != "" {
		meta.Title = t
	} else {
		lower := strings.ToLower(html)
		if idx := strings.Index(lower, "<title"); idx >= 0 {
			rest := html[idx:]
			if gt := strings.Index(rest, ">"); gt >= 0 {
				rest = rest[gt+1:]
				if end := strings.Index(strings.ToLower(rest), "</title>"); end >= 0 {
					meta.Title = strings.TrimSpace(stripTags(rest[:end]))
				}
			}
		}
	}

	// Author
	if a := extractMetaContent(html, "name", "author"); a != "" {
		meta.Author = a
	} else if a := extractMetaContent(html, "property", "article:author"); a != "" {
		meta.Author = a
	}

	// Site name
	if s := extractMetaContent(html, "property", "og:site_name"); s != "" {
		meta.Site = s
	}

	// Publication date: article:published_time > datePublished > date
	if d := extractMetaContent(html, "property", "article:published_time"); d != "" {
		meta.PubDate = d
	} else if d := extractMetaContent(html, "name", "date"); d != "" {
		meta.PubDate = d
	} else if d := extractMetaContent(html, "name", "pubdate"); d != "" {
		meta.PubDate = d
	} else if d := extractMetaContent(html, "property", "datePublished"); d != "" {
		meta.PubDate = d
	} else if d := extractMetaContent(html, "itemprop", "datePublished"); d != "" {
		meta.PubDate = d
	} else if m := jsonLDDatePublishedRE.FindStringSubmatch(html); m != nil {
		// Many news pages state the date only in their JSON-LD.
		meta.PubDate = m[1]
	}

	return meta
}

// DomainCredibility returns a score (0-100) estimating source reliability
// based on the domain. Higher is more credible.
func DomainCredibility(domain string) int {
	domain = strings.ToLower(domain)

	// Strip www. prefix for matching.
	domain = strings.TrimPrefix(domain, "www.")

	// Exact domain matches for high-credibility sources.
	high_credibility := map[string]int{
		// Fact-check organizations
		"snopes.com":     90,
		"politifact.com": 90,
		"factcheck.org":  90,
		"fullfact.org":   85,
		"apnews.com":     85,
		"reuters.com":    85,
		// Major scientific publishers
		"nature.com":              95,
		"science.org":             95,
		"thelancet.com":           95,
		"nejm.org":                95,
		"pubmed.ncbi.nlm.nih.gov": 95,
		"scholar.google.com":      80,
		// Reference
		"wikipedia.org":    70,
		"en.wikipedia.org": 70,
		"britannica.com":   80,
		// Major news
		"bbc.com":            80,
		"bbc.co.uk":          80,
		"nytimes.com":        80,
		"washingtonpost.com": 80,
		"theguardian.com":    78,
	}

	if score, ok := high_credibility[domain]; ok {
		return score
	}

	// TLD-based scoring.
	if strings.HasSuffix(domain, ".gov") || strings.HasSuffix(domain, ".gov.uk") {
		return 90
	}
	if strings.HasSuffix(domain, ".edu") || strings.HasSuffix(domain, ".ac.uk") {
		return 85
	}
	if strings.HasSuffix(domain, ".org") {
		return 60
	}

	// Check for subdomains of credible domains.
	for d, score := range high_credibility {
		if strings.HasSuffix(domain, "."+d) {
			return score
		}
	}

	// Default score for unknown domains.
	return 40
}

// CredibilityLabel returns a human-readable credibility rating for the given score.
func CredibilityLabel(score int) string {
	if score >= 85 {
		return "High"
	} else if score >= 60 {
		return "Medium"
	} else if score >= 40 {
		return "Low"
	}
	return "Unknown"
}

// FormatArticleMeta builds a bracketed metadata line from a SourceMeta, e.g.
// "[Author: Jane Doe | Published: 2024-03-01 | Source: NYT | Credibility: High]"
func FormatArticleMeta(meta SourceMeta) string {
	var parts []string
	if meta.Author != "" {
		parts = append(parts, "Author: "+meta.Author)
	}
	if meta.PubDate != "" {
		parts = append(parts, "Published: "+meta.PubDate)
	}
	if meta.Site != "" {
		parts = append(parts, "Source: "+meta.Site)
	}
	parts = append(parts, "Credibility: "+CredibilityLabel(DomainCredibility(meta.Domain)))
	return "[" + strings.Join(parts, " | ") + "]"
}

// IsBlockedURL returns true for sites that don't yield useful article content
// (video platforms, social media, etc.).
func IsBlockedURL(u string) bool {
	lower := strings.ToLower(u)
	blocked := []string{
		"youtube.com", "youtu.be", "vimeo.com", "dailymotion.com",
		"tiktok.com", "twitch.tv", "rumble.com", "bitchute.com",
		"instagram.com", "facebook.com", "twitter.com", "x.com",
		"threads.net", "reddit.com", "linkedin.com", "pinterest.com", "quora.com",
	}
	for _, d := range blocked {
		if strings.Contains(lower, d) {
			return true
		}
	}
	return false
}

// DomainCategories holds curated authoritative domain lists by topic category.
// Used by DiscoverDomains to provide topic-specific search guidance.
var DomainCategories = map[string]string{
	"legal":            "- site:scholar.google.com (case law search)\n- site:courtlistener.com (federal/state court opinions)\n- site:law.justia.com (case law and codes)\n- site:law.cornell.edu (Legal Information Institute)\n- site:supremecourt.gov (Supreme Court opinions)\n- site:casetext.com (case law research)\n- site:congress.gov (legislation and CRS reports)",
	"medical":          "- site:pubmed.ncbi.nlm.nih.gov (medical research)\n- site:pmc.ncbi.nlm.nih.gov (full-text medical articles)\n- site:who.int (World Health Organization)\n- site:cdc.gov (CDC data and guidelines)\n- site:cochranelibrary.com (systematic reviews)\n- site:fda.gov (drug/device regulations)",
	"economic":         "- site:bls.gov (labor statistics)\n- site:census.gov (demographic and economic data)\n- site:nber.org (economic research papers)\n- site:cbo.gov (Congressional Budget Office)\n- site:imf.org (international economic data)\n- site:worldbank.org (global economic data)\n- site:fred.stlouisfed.org (Federal Reserve data)",
	"scientific":       "- site:nature.com (Nature journal)\n- site:science.org (Science journal)\n- site:arxiv.org (preprints)\n- site:pnas.org (Proceedings of the National Academy)\n- site:nih.gov (National Institutes of Health)\n- site:nasa.gov (space/earth science)",
	"political":        "- site:congress.gov (legislation)\n- site:gao.gov (Government Accountability Office)\n- site:brookings.edu (policy research)\n- site:rand.org (policy analysis)\n- site:pewresearch.org (public opinion data)",
	"criminal_justice": "- site:bjs.ojp.gov (Bureau of Justice Statistics)\n- site:ussc.gov (US Sentencing Commission)\n- site:sentencingproject.org (sentencing data)\n- site:nij.ojp.gov (National Institute of Justice)\n- site:prisonpolicy.org (incarceration data)\n- site:scholar.google.com (case law search)",
	"environmental":    "- site:epa.gov (Environmental Protection Agency)\n- site:ipcc.ch (climate science)\n- site:noaa.gov (atmospheric/oceanic data)\n- site:nature.com (environmental research)\n- site:iea.org (energy data)\n- site:unep.org (UN Environment Programme)",
	"technology":       "- site:arxiv.org (CS/AI preprints)\n- site:acm.org (computing research)\n- site:ieee.org (engineering/technology)\n- site:nist.gov (standards and technology)\n- site:ftc.gov (tech regulation)\n- site:eff.org (digital rights analysis)",
	"education":        "- site:ed.gov (Department of Education)\n- site:nces.ed.gov (education statistics)\n- site:oecd.org (international education data)\n- site:nber.org (education economics)\n- site:rand.org (education policy)",
	"military":         "- site:defense.gov (Department of Defense)\n- site:sipri.org (arms/military spending data)\n- site:rand.org (defense analysis)\n- site:cbo.gov (defense budget analysis)\n- site:iiss.org (strategic studies)",
}

// DiscoverDomains classifies a topic into research categories and returns
// curated authoritative domain recommendations. The classify function is called
// to ask an LLM to pick 1-3 categories from the available set.
func DiscoverDomains(topic, posFor, posAgainst string, classify func(prompt string) (string, error)) (string, []string) {
	var categories []string
	for k := range DomainCategories {
		categories = append(categories, k)
	}

	prompt := fmt.Sprintf(`Classify this debate topic into 1-3 research categories.

Topic: "%s"
FOR: "%s"
AGAINST: "%s"

Available categories: %s

Strict guidance:
- "legal" ONLY for case law / specific court rulings / litigation. NOT for policy or laws being passed.
- "criminal_justice" ONLY for crimes, sentencing, policing, incarceration
- "military" for warfare, defense, weapons, international security
- "political" for laws, policy, treaties, regulations, government action
- "technology" only for civilian tech: military tech goes under "military"

Reply with ONLY a JSON array of 1-3 category names that best fit this topic:
["category1", "category2"]`, topic, posFor, posAgainst, strings.Join(categories, ", "))

	text, err := classify(prompt)
	if err != nil {
		return "", nil
	}

	text = strings.TrimSpace(text)
	if start := strings.Index(text, "["); start >= 0 {
		if end := strings.LastIndex(text, "]"); end > start {
			text = text[start : end+1]
		}
	}
	var picked []string
	if json.Unmarshal([]byte(text), &picked) != nil || len(picked) == 0 {
		return "", nil
	}

	var sb strings.Builder
	var validCategories []string
	seen := make(map[string]bool)
	for _, cat := range picked {
		cat = strings.ToLower(strings.TrimSpace(cat))
		if domains, ok := DomainCategories[cat]; ok {
			validCategories = append(validCategories, cat)
			for _, line := range strings.Split(domains, "\n") {
				line = strings.TrimSpace(line)
				if line != "" && !seen[line] {
					seen[line] = true
					fmt.Fprintln(&sb, line)
				}
			}
		}
	}
	return sb.String(), validCategories
}

// extractReadableText strips HTML and extracts the main text content.
// It removes script, style, nav, header, and footer elements, then
// collapses whitespace for a clean readable output.
func extractReadableText(html string) string {
	content := html

	// Remove elements that don't contain article content.
	for _, tag := range []string{"script", "style", "nav", "header", "footer", "noscript", "svg", "iframe"} {
		for {
			open := strings.Index(strings.ToLower(content), "<"+tag)
			if open < 0 || open >= len(content) {
				break
			}
			close_tag := "</" + tag + ">"
			end := strings.Index(strings.ToLower(content[open:]), close_tag)
			if end < 0 {
				if gt := strings.Index(content[open:], ">"); gt >= 0 {
					content = content[:open] + content[open+gt+1:]
				} else {
					break
				}
			} else {
				cut := open + end + len(close_tag)
				if cut > len(content) {
					cut = len(content)
				}
				content = content[:open] + content[cut:]
			}
		}
	}

	// Try to find main content area.
	best := content
	for _, marker := range []string{"<article", "<main", "id=\"content\"", "id=\"article\"", "class=\"article"} {
		if idx := strings.Index(strings.ToLower(best), marker); idx >= 0 {
			candidate := best[idx:]
			if marker == "<article" || marker == "<main" {
				tag_name := marker[1:]
				close_tag := "</" + tag_name + ">"
				if end := strings.Index(strings.ToLower(candidate), close_tag); end >= 0 {
					candidate = candidate[:end]
				}
			}
			if len(stripTags(candidate)) > 200 {
				best = candidate
				break
			}
		}
	}

	text := stripTags(best)

	// Collapse whitespace, preserving paragraph breaks.
	var out strings.Builder
	lines := strings.Split(text, "\n")
	for _, line := range lines {
		trimmed := collapseSpaces(strings.TrimSpace(line))
		if trimmed == "" {
			if out.Len() > 0 {
				out.WriteString("\n\n")
			}
			continue
		}
		if out.Len() > 0 && !strings.HasSuffix(out.String(), "\n\n") {
			out.WriteString(" ")
		}
		out.WriteString(trimmed)
	}

	return strings.TrimSpace(out.String())
}

// collapseSpaces replaces runs of whitespace with a single space.
func collapseSpaces(s string) string {
	var out strings.Builder
	was_space := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !was_space {
				out.WriteRune(' ')
				was_space = true
			}
		} else {
			out.WriteRune(r)
			was_space = false
		}
	}
	return out.String()
}

// extractPDFText extracts readable text from a PDF byte slice.
// Handles FlateDecode compressed streams and common text operators.
func extractPDFText(data []byte) string {
	var all_text strings.Builder

	// Find and decompress all streams in the PDF.
	for i := 0; i < len(data); {
		// Find next stream.
		idx := bytes.Index(data[i:], []byte("stream"))
		if idx < 0 {
			break
		}
		stream_start := i + idx + len("stream")
		// Skip \r\n or \n after "stream".
		if stream_start < len(data) && data[stream_start] == '\r' {
			stream_start++
		}
		if stream_start < len(data) && data[stream_start] == '\n' {
			stream_start++
		}

		// Find endstream.
		end_idx := bytes.Index(data[stream_start:], []byte("endstream"))
		if end_idx < 0 {
			break
		}
		stream_data := data[stream_start : stream_start+end_idx]

		// Check if this stream's dictionary has FlateDecode.
		// Look backwards from "stream" for the dictionary.
		dict_region := data[i : i+idx]
		is_flate := bytes.Contains(dict_region, []byte("FlateDecode"))

		var decoded []byte
		if is_flate {
			r, err := zlib.NewReader(bytes.NewReader(stream_data))
			if err == nil {
				decoded, _ = io.ReadAll(io.LimitReader(r, 256*1024))
				r.Close()
			}
		} else {
			decoded = stream_data
		}

		if len(decoded) > 0 {
			text := extractTextFromPDFStream(string(decoded))
			if text != "" {
				all_text.WriteString(text)
				all_text.WriteString("\n")
			}
		}

		i = stream_start + end_idx + len("endstream")
	}

	result := strings.TrimSpace(all_text.String())

	// Clean up: collapse excessive whitespace while preserving paragraphs.
	var cleaned strings.Builder
	lines := strings.Split(result, "\n")
	for _, line := range lines {
		trimmed := collapseSpaces(strings.TrimSpace(line))
		if trimmed == "" {
			if cleaned.Len() > 0 {
				cleaned.WriteString("\n\n")
			}
			continue
		}
		if cleaned.Len() > 0 && !strings.HasSuffix(cleaned.String(), "\n\n") {
			cleaned.WriteString(" ")
		}
		cleaned.WriteString(trimmed)
	}

	return strings.TrimSpace(cleaned.String())
}

// Regex patterns for PDF text operators.
var (
	pdfTjPattern    = regexp.MustCompile(`\(([^)]*)\)\s*Tj`)
	pdfTJPattern    = regexp.MustCompile(`\[([^\]]*)\]\s*TJ`)
	pdfTJStrings    = regexp.MustCompile(`\(([^)]*)\)`)
	pdfQuotePattern = regexp.MustCompile(`\(([^)]*)\)\s*['"]\s`)
)

// extractTextFromPDFStream extracts text from a decompressed PDF content stream
// by parsing text-showing operators: Tj, TJ, ', ".
func extractTextFromPDFStream(stream string) string {
	var out strings.Builder

	// Handle Tj operator: (text) Tj
	for _, match := range pdfTjPattern.FindAllStringSubmatch(stream, -1) {
		out.WriteString(decodePDFString(match[1]))
	}

	// Handle TJ operator: [(text) num (text) ...] TJ
	for _, match := range pdfTJPattern.FindAllStringSubmatch(stream, -1) {
		array := match[1]
		for _, s := range pdfTJStrings.FindAllStringSubmatch(array, -1) {
			out.WriteString(decodePDFString(s[1]))
		}
	}

	// Handle ' and " operators: (text) '
	for _, match := range pdfQuotePattern.FindAllStringSubmatch(stream, -1) {
		out.WriteString(decodePDFString(match[1]))
	}

	// Also look for BT...ET blocks with plain text that might not match operators.
	// Some PDFs use simple text placement without standard operators.

	return out.String()
}

// decodePDFString handles basic PDF string escape sequences.
func decodePDFString(s string) string {
	var out strings.Builder
	i := 0
	for i < len(s) {
		if s[i] == '\\' && i+1 < len(s) {
			switch s[i+1] {
			case 'n':
				out.WriteRune('\n')
			case 'r':
				out.WriteRune('\r')
			case 't':
				out.WriteRune('\t')
			case '(':
				out.WriteRune('(')
			case ')':
				out.WriteRune(')')
			case '\\':
				out.WriteRune('\\')
			default:
				// Octal escape or unknown — skip.
				if s[i+1] >= '0' && s[i+1] <= '7' {
					val := int(s[i+1] - '0')
					j := i + 2
					for k := 0; k < 2 && j < len(s) && s[j] >= '0' && s[j] <= '7'; k++ {
						val = val*8 + int(s[j]-'0')
						j++
					}
					if val > 0 && val < 128 {
						out.WriteByte(byte(val))
					}
					i = j
					continue
				}
				out.WriteByte(s[i+1])
			}
			i += 2
		} else {
			out.WriteByte(s[i])
			i++
		}
	}
	return out.String()
}

// modelArgs is a model's tool arguments without the dispatch internals (keys
// beginning "__"), as a copy.
func modelArgs(args map[string]any) map[string]any {
	out := make(map[string]any, len(args))
	for k, v := range args {
		if !strings.HasPrefix(k, "__") {
			out[k] = v
		}
	}
	return out
}

// nonPublicRefusal is the refusal for a private host no credential covers.
// When one of the user's credentials is on that host under a base path the
// URL left out, it says so: the usual cause is a URL written from the host
// alone, and "non-public host" by itself sent the model looking elsewhere.
func nonPublicRefusal(target, host string, sess *ToolSession) error {
	if sess != nil {
		if near := Secure().SameHostCredentials(target, sess.Username); len(near) > 0 {
			return fmt.Errorf("refusing to fetch %s: no credential's base URL contains it, and an uncovered non-public host is not fetched. This host belongs to credential %s: a URL reaches it only when it starts with that base URL, path included", target, strings.Join(near, ", "))
		}
	}
	return fmt.Errorf("refusing to fetch non-public host: %s", host)
}

// fetchTLSHandshake bounds a page fetch's TLS handshake.
const fetchTLSHandshake = 5 * time.Second

// certCheckedTLS makes tr's HTTPS connections check the site's certificate,
// except where certSkipped says not to. Until 0.9.1432 this read checked no
// certificate at all, so anyone on the path to a public site could hand an
// agent a page of their own. The dial is tr's own, the guarded one, so what
// may be reached is unchanged; only the handshake is done here, because
// whether to check depends on the address the dial reached.
func certCheckedTLS(tr *http.Transport) {
	dial := tr.DialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	tr.TLSClientConfig = nil
	tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		raw, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		conn := tls.Client(raw, &tls.Config{
			ServerName:         host,
			InsecureSkipVerify: certSkipped(host, raw.RemoteAddr()),
			NextProtos:         []string{"http/1.1"},
		})
		hctx, cancel := context.WithTimeout(ctx, fetchTLSHandshake)
		defer cancel()
		if err := conn.HandshakeContext(hctx); err != nil {
			raw.Close()
			return nil, err
		}
		return conn, nil
	}
}

// certSkipped reports whether a fetch from host, dialled at remote, goes
// without checking the certificate: a private address (a server on this
// network, which often has a certificate of its own making; only a fetch
// that may reach this network dials one), or a site the administrator
// excepted under Oversight, Sites Whose Certificate Is Not Checked.
func certSkipped(host string, remote net.Addr) bool {
	if a, ok := remote.(*net.TCPAddr); ok && a.IP != nil {
		if ip := a.IP; ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			return true
		}
	}
	return AdminSites.CertExceptions().Skipped(RootDB, host)
}
