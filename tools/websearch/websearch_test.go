package websearch

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/outbound"
	"github.com/cmcoffee/gohort/core/service"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A service connector that searches is a search provider: Web Search names
// it as service:<name>, the web_search tool asks it, and its results come
// back in the numbered shape the tool reads.
func TestAConnectorIsTheSearchEngine(t *testing.T) {
	savedRoot, savedAuth := RootDB, AuthDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	auth := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return auth }
	t.Cleanup(func() { RootDB, AuthDB = savedRoot, savedAuth })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("q") != "solar panels" {
			t.Errorf("the query went as %q", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"hits":[{"name":"Panels compared","href":"https://example.org/panels","text":"What each one costs."}]}`))
	}))
	defer srv.Close()
	spec := `{"provider":{"transport":"http","base_url":"` + srv.URL + `","auth":{"none":true},
		"operations":{"search":{"url":"/find?q={query}"}}},
		"provides":[{"capability":"web.search","steps":[{"call":"search"}],
		"output":{"results":{"path":"hits","fields":{"title":"name","url":"href","snippet":"text"}}}}]}`
	if err := SaveConnector(RootDB, Connector{Name: "finder", Kind: "service", Spec: []byte(spec)}); err != nil {
		t.Fatal(err)
	}
	ApproveConnector(RootDB, "finder")
	out, err := SearchWithProvider(SearchRequest{Query: "solar panels", Provider: "finder"})
	src := ParseSearchResults(out)
	if err != nil || len(src) != 1 || src[0].Title != "Panels compared" || src[0].URL != "https://example.org/panels" || src[0].Snippet != "What each one costs." {
		t.Fatalf("want the result as a search result: %q %v -> %+v", out, err, src)
	}
	if _, err := SearchWithProvider(SearchRequest{Query: "x", Provider: "elsewhere"}); err == nil || !strings.Contains(err.Error(), "not an engine here") {
		t.Errorf("an unknown provider: %v", err)
	}
	// A connector whose address is inside this network is not where a query
	// leaves: a private one to it is neither refused nor recorded.
	outbound.SetStore(&DBase{Store: kvlite.MemStore()})
	t.Cleanup(func() { outbound.SetStore(nil) })
	outbound.SetQueryMode(outbound.ModeRefuse)
	ctx := outbound.WithPrivateTerms(context.Background(), "solar panels")
	if _, err := SearchWithProvider(SearchRequest{Query: "solar panels", Provider: "finder", Ctx: ctx}); err != nil || len(outbound.Events(0, nil)) != 0 {
		t.Errorf("a private query to a connector inside the network: %v, %+v", err, outbound.Events(0, nil))
	}
}

// Since 2026-10-30 Google lets only the first few result links of a search be
// opened, and search APIs serving its results give the rest as
// google.com/goto links. Every provider's results are marked where that
// happens: the title and snippet stay for an agent to read, the link says why
// it is missing, and research, which reads only a web address there, passes
// over the result.
func TestGoogleRedirectLinksAreMarked(t *testing.T) {
	savedRoot, savedAuth := RootDB, AuthDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	auth := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return auth }
	t.Cleanup(func() { RootDB, AuthDB = savedRoot, savedAuth })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"organic":[
			{"title":"First","link":"https://example.org/one","snippet":"Opens."},
			{"title":"Fourth","link":"https://www.google.com/goto?id=abc123","snippet":"Was a goto."},
			{"title":"Fifth","link":"https://google.co.uk/url?q=https://example.org/five","snippet":"Was a url redirect."},
			{"title":"Sixth","link":"https://www.googleblog.com/goto","snippet":"Not Google's redirect."}]}`))
	}))
	defer srv.Close()
	spec := `{"provider":{"transport":"http","base_url":"` + srv.URL + `","auth":{"none":true},
		"operations":{"search":{"method":"POST","path":"/search","body":{"q":"{query}"}}}},
		"provides":[{"capability":"web.search","steps":[{"call":"search"}],
		"output":{"results":{"path":"organic","fields":{"title":"title","url":"link","snippet":"snippet"}}}}]}`
	if err := SaveConnector(RootDB, Connector{Name: "serpish", Kind: "service", Spec: []byte(spec)}); err != nil {
		t.Fatal(err)
	}
	ApproveConnector(RootDB, "serpish")
	out, err := SearchWithProvider(SearchRequest{Query: "x", Provider: "serpish"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "google.com/goto") || strings.Contains(out, "google.co.uk/url") {
		t.Errorf("a redirect link was handed on:\n%s", out)
	}
	if !strings.Contains(out, "2. Fourth\n   "+noUsableLink+"\n   Was a goto.") || !strings.Contains(out, "3. Fifth\n   "+noUsableLink) {
		t.Errorf("the redirected results lost their place, title or snippet:\n%s", out)
	}
	src := ParseSearchResults(out)
	if len(src) != 2 || src[0].URL != "https://example.org/one" || src[1].URL != "https://www.googleblog.com/goto" {
		t.Errorf("research reads only the links that open: %+v", src)
	}
	if got := service.MarkUnopenable("No results found."); got != "No results found." {
		t.Errorf("no results: %q", got)
	}
}

// noUsableLink is what a marked result's link line says (service.MarkUnopenable).
const noUsableLink = "(no usable link: Google gave a redirect that cannot be opened after the search)"

// The engines that were written in Go are refused by name, saying what to
// choose; SearXNG's shape is taken only from a peer.
func TestOldEnginesAreRefused(t *testing.T) {
	for _, req := range []SearchRequest{
		{Query: "x", Provider: "brave", APIKey: "k"},
		{Query: "x", Provider: "serper", APIKey: "k"},
		{Query: "x", Provider: "google", APIKey: "k:cx"},
		{Query: "x", Provider: "searxng", Endpoint: "http://127.0.0.1:1"},
		{Query: "x", Provider: "searxng", Endpoint: "http://127.0.0.1:1", Source: "local"},
	} {
		if _, err := SearchWithProvider(req); err == nil || !strings.Contains(err.Error(), "not an engine here") {
			t.Errorf("%+v: %v", req, err)
		}
	}
	// From a peer it is searched (here, an address nothing answers at).
	if _, err := SearchWithProvider(SearchRequest{Query: "x", Provider: "searxng", Endpoint: "http://127.0.0.1:1", Source: "peer:den"}); err == nil || strings.Contains(err.Error(), "not an engine here") {
		t.Errorf("a peer's search: %v", err)
	}
}

// Disabled under Web Search withdraws web_search from every catalog, and a
// search asked anyway is told it is off, never sent to some other engine.
func TestADisabledWebSearchIsWithdrawn(t *testing.T) {
	saved := LoadWebSearchConfigFunc
	t.Cleanup(func() { LoadWebSearchConfigFunc = saved })
	provider := "none"
	LoadWebSearchConfigFunc = func() WebSearchConfig { return WebSearchConfig{Provider: provider} }
	tool := &WebSearchTool{}
	if desc, params := tool.SchemaWithSession(&ToolSession{}); desc != "" || params != nil {
		t.Error("offered while disabled")
	}
	if _, err := SearchWithProvider(SearchRequest{Query: "x", Provider: "none"}); err == nil || !strings.Contains(err.Error(), "web search is disabled") {
		t.Errorf("a search while disabled: %v", err)
	}
	provider = "duckduckgo"
	if desc, _ := tool.SchemaWithSession(&ToolSession{}); desc == "" {
		t.Error("not offered once on")
	}
}

// A search the work names as private is in the Outbound record (watched, not
// refused, by default), made for the turn's agent; the tool's search sees
// the turn's context, which is where the names are. Refused, it says why and
// sends nothing.
func TestAPrivateSearchIsWatched(t *testing.T) {
	saved := LoadWebSearchConfigFunc
	t.Cleanup(func() { LoadWebSearchConfigFunc = saved })
	LoadWebSearchConfigFunc = func() WebSearchConfig { return WebSearchConfig{Provider: "duckduckgo"} }
	outbound.SetStore(&DBase{Store: kvlite.MemStore()})
	t.Cleanup(func() { outbound.SetStore(nil) })
	ctx := outbound.WithActor(outbound.WithPrivateTerms(context.Background(), "Kestrel Control"), outbound.Actor{AgentName: "Coder", Owner: "alice"})
	outbound.SetQueryMode(outbound.ModeRefuse)
	tool := &WebSearchTool{}
	if _, err := tool.RunWithSession(map[string]any{"query": "kestrel control reconcile backoff"}, &ToolSession{Ctx: ctx}); err == nil || !strings.Contains(err.Error(), "NOT SENT") {
		t.Fatalf("a refused private search: %v", err)
	}
	ev := outbound.Events(0, nil)
	if len(ev) != 1 || ev[0].Kind != outbound.KindSearch || ev[0].Dest != ProviderTitle("duckduckgo") || ev[0].Who() != "Coder (agent of alice)" {
		t.Fatalf("the record: %+v", ev)
	}
}

// A feed is read as a feed by its content type or, served as anything, by
// how it opens; a page is left to the page reader.
func TestAFetchedFeedIsReadAsText(t *testing.T) {
	atom := []byte(`<feed xmlns="http://www.w3.org/2005/Atom"><title>F</title><entry><title>v1</title><content type="html">&lt;p&gt;Notes.&lt;/p&gt;</content></entry></feed>`)
	rss := []byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>R</title><item><title>i</title><description>d</description></item></channel></rss>`)
	for name, c := range map[string]struct {
		ct   string
		body []byte
		ok   bool
	}{
		"atom by type":        {"application/atom+xml; charset=utf-8", atom, true},
		"atom served as text": {"text/plain", atom, true},
		"rss by how it opens": {"", rss, true},
		"a page":              {"text/html", []byte(`<html><body><p>hi</p></body></html>`), false},
		"xml that is no feed": {"application/xml", []byte(`<multistatus xmlns="DAV:"/>`), false},
	} {
		got, ok := feedText(c.ct, c.body)
		if ok != c.ok {
			t.Errorf("%s: read as a feed = %v", name, ok)
		}
		if ok && strings.Contains(got, "<") {
			t.Errorf("%s: markup survived: %s", name, got)
		}
	}
}

// The agent's web_search says the engine's spelling of a query, ahead of
// the results or after finding none, and asks the agent to put it to the
// user, not swap it in. With no spelling, a search that finds nothing says
// a misspelled name goes to the user rather than a guess. Results with no
// spelling come back as they always did.
func TestWebSearchSaysTheEnginesSpelling(t *testing.T) {
	savedRoot, savedAuth, savedCfg := RootDB, AuthDB, LoadWebSearchConfigFunc
	RootDB = &DBase{Store: kvlite.MemStore()}
	auth := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return auth }
	t.Cleanup(func() { RootDB, AuthDB, LoadWebSearchConfigFunc = savedRoot, savedAuth, savedCfg })
	LoadWebSearchConfigFunc = func() WebSearchConfig { return WebSearchConfig{Provider: "finder"} }
	var reply string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(reply))
	}))
	defer srv.Close()
	spec := `{"provider":{"transport":"http","base_url":"` + srv.URL + `","auth":{"none":true},
		"operations":{"search":{"url":"/find?q={query}"}}},
		"provides":[{"capability":"web.search","steps":[{"call":"search"}],
		"output":{"results":{"path":"hits","fields":{"title":"name","url":"href","snippet":"text"}},"corrected":{"path":"fixed"}}}]}`
	if err := SaveConnector(RootDB, Connector{Name: "finder", Kind: "service", Spec: []byte(spec)}); err != nil {
		t.Fatal(err)
	}
	ApproveConnector(RootDB, "finder")
	hit := `"hits":[{"name":"Nemotron","href":"https://example.org/n","text":"A model."}]`
	tool := &WebSearchTool{}
	run := func() string {
		t.Helper()
		out, err := tool.Run(map[string]any{"query": "nemotorn"})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	reply = `{` + hit + `,"fixed":"nemotron"}`
	out := run()
	if want := spellingNote("nemotron") + "\n\n1. Nemotron\n   https://example.org/n\n   A model."; out != want {
		t.Errorf("results with a spelling:\n%s\nwant\n%s", out, want)
	}
	if !strings.Contains(out, `"nemotron"`) || !strings.Contains(out, "tell the user") || !strings.Contains(out, "do not swap it in") {
		t.Errorf("the note: %q", out)
	}
	if src := ParseSearchResults(out); len(src) != 1 || src[0].URL != "https://example.org/n" {
		t.Errorf("the note hides the result from a reader: %+v", src)
	}

	reply = `{"fixed":"nemotron"}`
	if out := run(); out != "No results found. "+spellingNote("nemotron") {
		t.Errorf("no results with a spelling: %q", out)
	}

	reply = `{}`
	if out := run(); !strings.HasPrefix(out, "No results found. ") || !strings.Contains(out, "misspelled") || !strings.Contains(out, "rather than guessing") {
		t.Errorf("no results and no spelling: %q", out)
	}

	reply = `{` + hit + `}`
	if out := run(); out != "1. Nemotron\n   https://example.org/n\n   A model." {
		t.Errorf("results with no spelling: %q", out)
	}

	// Three results that spell a query word otherwise, with no spelling from
	// the engine: the results' spelling is said. With one from the engine,
	// the engine's is, alone.
	three := `"hits":[{"name":"Nemotron","href":"https://example.org/1","text":"One."},{"name":"Nemotron","href":"https://example.org/2","text":"Two."},{"name":"Nemotron","href":"https://example.org/3","text":"Three."}]`
	reply = `{` + three + `}`
	if out := run(); !strings.HasPrefix(out, respellingNote([]respelling{{query: "nemotorn", results: "nemotron", found: 3, of: 3}})+"\n\n1. Nemotron\n") {
		t.Errorf("results that spell it otherwise: %q", out)
	}
	reply = `{` + three + `,"fixed":"nemotron"}`
	if out := run(); !strings.HasPrefix(out, spellingNote("nemotron")+"\n\n1. Nemotron\n") || strings.Contains(out, "The results spell") {
		t.Errorf("the engine's spelling wins: %q", out)
	}

	// Every other reader of a search takes the results alone.
	reply = `{` + hit + `,"fixed":"nemotron"}`
	if out, err := SearchWithProvider(SearchRequest{Query: "nemotorn", Provider: "finder"}); err != nil || strings.Contains(out, "spelling") {
		t.Errorf("SearchWithProvider: %q %v", out, err)
	}
	if out, err := SearchWithProvider(SearchRequest{Query: "nemotorn", Provider: "finder"}); err != nil || out != "1. Nemotron\n   https://example.org/n\n   A model." {
		t.Errorf("SearchWithProvider: %q %v", out, err)
	}
}

// posing is a connection that reports the address it is told to, so a test
// server on loopback can stand for a site on the internet.
type posing struct {
	net.Conn
	as net.Addr
}

func (p posing) RemoteAddr() net.Addr { return p.as }

// A page fetch checks the site's certificate (it checked none until
// 0.9.1432), except from a private address, from a site or domain the
// administrator excepted, or with checks off for every site.
func TestAFetchChecksTheCertificateUnlessExcepted(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = saved })
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("page")) }))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	get := func(host string, at net.IP) error {
		t.Helper()
		tr := &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
			if err != nil {
				return nil, err
			}
			return posing{c, &net.TCPAddr{IP: at, Port: 443}}, nil
		}}
		certCheckedTLS(tr)
		resp, err := (&http.Client{Transport: tr}).Get("https://" + net.JoinHostPort(host, port) + "/")
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	public, lan := net.ParseIP("203.0.113.7"), net.ParseIP("192.168.1.20")
	if err := get("a.site.example", public); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Errorf("a public site with a certificate of its own making: %v", err)
	}
	if err := get("a.site.example", lan); err != nil {
		t.Errorf("a server on this network: %v", err)
	}
	list := AdminSites.CertExceptions()
	if err := list.Add(RootDB, "a.site.example", false); err != nil {
		t.Fatal(err)
	}
	if err := get("a.site.example", public); err != nil {
		t.Errorf("an excepted site: %v", err)
	}
	if err := get("b.site.example", public); err == nil {
		t.Error("a site beside an excepted one went unchecked")
	}
	list.Remove(RootDB, "a.site.example")
	if err := get("a.site.example", public); err == nil {
		t.Error("a site taken off the list is still unchecked")
	}
	if err := list.Add(RootDB, "site.example", false); err != nil {
		t.Fatal(err)
	}
	if err := get("b.site.example", public); err == nil {
		t.Error("one site excepted covered the sites under it")
	}
	list.Remove(RootDB, "site.example")
	if err := list.Add(RootDB, "example", true); err == nil {
		t.Error("a whole top-level domain was taken as one exception")
	}
	if err := list.Add(RootDB, "site.example", true); err != nil {
		t.Fatal(err)
	}
	if err := get("b.site.example", public); err != nil {
		t.Errorf("a site under an excepted domain: %v", err)
	}
	if err := get("notsite.example", public); err == nil {
		t.Error("a name that only ends the same way went unchecked")
	}
	list.Remove(RootDB, "site.example")
	list.SetEveryOff(RootDB, true)
	if !list.EveryOff(RootDB) || get("other.example", public) != nil {
		t.Error("with checks off for every site, a fetch still checked")
	}
	if len(list.List(RootDB)) != 0 {
		t.Errorf("the switch shows as a site: %v", list.List(RootDB))
	}
	list.SetEveryOff(RootDB, false)
	if err := get("other.example", public); err == nil {
		t.Error("with checks back on, a fetch went unchecked")
	}
}
