// Package ui provides a declarative component framework for gohort web
// apps. Apps describe a page as a Go struct tree (Page → Sections →
// Components); the framework renders an HTML shell with a JSON config
// blob, and a single shared runtime (ui.js + ui.css) hydrates the page
// in the browser. App authors never write HTML, CSS, or JS directly —
// new apps describe their UI in pure Go.
//
// The shared runtime handles iOS-style switches, sticky bars, tables
// with row actions, auto-refresh, pull-to-refresh, modals, toasts, and
// the gohort theme tokens (Blackboard scheme by default). Per-component
// static state is in the JSON blob; per-component handlers are URLs
// the runtime fetches with the right method/body.
//
// Usage in an app:
//
//	mux.HandleFunc("/myapp/", func(w http.ResponseWriter, r *http.Request) {
//	    ui.Page{
//	        Title: "My App",
//	        Sections: []ui.Section{
//	            {Title: "Settings", Body: ui.ToggleGroup{
//	                Source: "api/config",
//	                Toggles: []ui.Toggle{{Field: "enabled", Label: "On"}},
//	            }},
//	        },
//	    }.ServeHTTP(w, r)
//	})
//
// The runtime endpoints (/_ui/ui.css, /_ui/ui.js) are registered by
// MountRuntime, called once at server startup.
package ui

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/cmcoffee/gohort/core/editor"
	"github.com/cmcoffee/gohort/core/webui"
)

// Component is anything that can describe itself as a runtime
// configuration object. The runtime JS dispatches on the "type" field
// to pick the right hydration logic. Implementations live alongside
// their UI definitions in components.go.
type Component interface {
	componentType() string
}

// Page is the top-level UI declaration. Render emits an HTML document
// that loads ui.css + ui.js and embeds a JSON config the runtime reads
// at startup.
type Page struct {
	// Title for the <title> tag and (when ShowHeader is true) the page header.
	Title string
	// BackURL renders a "← Back" link at the top-left of the page.
	// Empty omits the back link. Set to "/" to return to the gohort
	// app menu, or to any path the operator wants.
	//
	// It is the page's SEMANTIC parent, and a FALLBACK rather than the whole
	// answer. When the page was reached by following a link from elsewhere in
	// this deployment, the back link walks history instead, because history
	// knows something the declared parent cannot: where the reader actually
	// was. That matters most for a hub of peer apps, where the declared parent
	// is the dashboard for every one of them — Back from one hub page used to
	// skip the hub page you came from and drop you at the top.
	//
	// BackURL still does the work when there is no trail: a bookmark, a fresh
	// tab, a pasted link. It is also the href, so opening the parent in a new
	// tab and no-JS both behave.
	BackURL string
	// HomeURL is where the « arrow goes — the dashboard, in one press, from
	// anywhere. It sits beside the ← arrow (the page you came from) so the two
	// jobs a single back link used to guess between are each a control the
	// reader can aim. Defaults to "/"; set it only for a deployment whose hub
	// is somewhere else. The arrow is omitted on the home page itself.
	HomeURL string
	// ShowTitle renders the Title visibly at the top of the page (in
	// addition to the document <title>). Pairs with BackURL — the
	// header bar shows back-arrow + title + optional badge area.
	ShowTitle bool
	// Nav renders a shared row of page-link tabs INLINE ON THE HEADER ROW
	// (same line as the back link), highlighting the active page. Use it to
	// give a multi-page app one persistent top nav instead of chained Footer
	// links — set the same Nav on every page, marking the current page's link
	// Active. Empty omits the tabs. The header row appears when any of BackURL,
	// ShowTitle, or Nav is set.
	Nav []NavLink
	// Sticky is rendered above all sections, sticky to the top of the
	// viewport. Typically a PanicBar or AlertBar.
	Sticky Component
	// Sections are rendered in order. Most apps have 2-5.
	Sections []Section
	// Grid lays the sections out in a responsive grid instead of a single
	// stacked column: two columns on desktop, one on mobile. Narrow
	// sections pack two-up; a section marked Wide spans the full width.
	// For settings-heavy pages (admin) this uses the horizontal space
	// instead of a tall ribbon. Pair with a wider MaxWidth. Default false
	// (the classic single column). NoChrome sections always stack at full
	// width, outside the grid (they manage their own layout).
	Grid bool
	// Tabbed renders a button bar of the distinct Section.Group names
	// across the top and shows one group's sections at a time. For pages
	// with many sections (admin) this replaces an endless scroll with
	// category navigation. Combines with Grid: each group's sections lay
	// out in the grid within its panel. Sections with no Group fall under
	// "General". Default false.
	Tabbed bool
	// SectionNav (Tabbed only): within each group's tab panel, render a left-rail
	// sub-navigation of that group's sections, showing one at a time — for tabs
	// with many sections (e.g. admin Extensions). Opt-in; unset keeps sections
	// stacked, so other tabbed pages are unaffected.
	SectionNav bool
	// MaxWidth caps the central column width. Default 600px (mobile-first
	// even on desktop). Set to "" or "100%" for full width.
	MaxWidth string
	// Theme override. "" uses the default Blackboard tokens.
	Theme string
	// Footer text or a link, rendered centered below the last section.
	Footer string
	// FooterURL turns Footer into a link.
	FooterURL string
	// LiveURL is where the global live-activity pill's entries link — the
	// expanded live view. Generic on purpose: core/ui names no app. Falls back
	// to DefaultLiveURL (set by whichever app provides the live view) when empty,
	// so every page's pill points there without each page wiring it.
	LiveURL string
	// Head is the typed builder for app-specific browser behavior injected
	// into the <head> — client actions, block renderers, markdown extensions,
	// CSS, etc. Prefer this over ExtraHeadHTML: the framework assembles the
	// register calls and <script> wrapping so apps don't hand-write JS blobs.
	// See extensions.go. Its output is emitted before ExtraHeadHTML.
	Head *Head
	// ExtraHeadHTML is injected into the <head> verbatim, after Head. Use
	// sparingly — escape hatch for apps that need to bring in legacy CSS/JS
	// that hasn't been ported into the framework yet (e.g. an inline diff
	// renderer an app already ships). Trusted strings only; the
	// framework does not escape this.
	ExtraHeadHTML string
	// Help puts the page in the deployment's help index as people view it:
	// each section's title, info-icon detail and field help, so "where do I"
	// and "how do I" questions are answered from the page itself. Set it on
	// a page whose sections describe settings in fixed words; leave it nil
	// on a page made of someone's records. See PageHelp.
	Help *PageHelp
	// viewer is the request the page is drawn for, set by ServeHTTP, so it
	// is drawn in its viewer's own theme and style (RenderPageJSONFor).
	viewer *http.Request
}

// PageHelp says where a page is, for the help index (Page.Help).
type PageHelp struct {
	// Area is where the page is, as a person would name it: the app's name.
	Area string
	// Group narrows it, for a page that shows one record: "An agent's
	// settings" rather than the agent's own name.
	Group string
	// Link opens the place. Empty means this page, at each section; set it
	// on a page that shows one record, to the list a person opens it from,
	// so the index never points at one person's record.
	Link string
}

// helpPageViewed hears each view of a page that has Help set. One hearer:
// the help index registers it (OnHelpPageViewed).
var helpPageViewed func(r *http.Request, p Page)

// OnHelpPageViewed sets what hears a view of a page that has Help set, and
// returns what heard it before, for a test to put back.
func OnHelpPageViewed(fn func(r *http.Request, p Page)) func(r *http.Request, p Page) {
	prev := helpPageViewed
	helpPageViewed = fn
	return prev
}

// NavLink is one entry in a Page.Nav top menu: a label and the URL it
// points to. Active marks the current page so the runtime underlines it.
// Action, instead of a URL, names a browser-side handler registered with
// window.uiRegisterClientAction: the entry runs it (to open a dialog, say)
// rather than going anywhere. Icon names one of the runtime's drawn glyphs
// ("settings"): the entry is then not a tab but a control just right of the
// page's title, the glyph alone, its Label the tooltip.
type NavLink struct {
	Label  string
	URL    string
	Active bool
	Action string
	Icon   string
}

// ServeHTTP renders the Page to w. Apps wire it directly into HandleFunc.
func (p Page) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Drawn for whoever is looking: their own theme and style when they chose
	// them (core/look), else the deployment's.
	p.viewer = r
	if p.Help != nil && helpPageViewed != nil {
		helpPageViewed(r, p)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := p.Render(w); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// Render writes the full HTML document for the page.
func (p Page) Render(w http.ResponseWriter) error {
	blob, err := p.ConfigJSON()
	if err != nil {
		return err
	}
	// Typed Head extensions render first, then the raw ExtraHeadHTML escape
	// hatch — so a page can use both while migrating off hand-written blobs.
	if p.viewer != nil {
		return RenderPageJSONFor(w, p.viewer, blob, p.Theme, p.Head.Render()+p.ExtraHeadHTML, p.Title)
	}
	return RenderPageJSON(w, blob, p.Theme, p.Head.Render()+p.ExtraHeadHTML, p.Title)
}

// ConfigJSON marshals the page into the JSON config blob the client runtime
// reads (the same bytes Render embeds). Exposed so a data-driven host can build
// a page from Go ui types once and STORE the result, then serve it later with
// RenderPageJSON — no Go Component round-trip needed. The wire format already
// carries each component's "type" tag, so the stored blob is self-describing.
func (p Page) ConfigJSON() (json.RawMessage, error) {
	cfg := pageConfig{
		Title:      p.Title,
		Sticky:     marshalComponent(p.Sticky),
		Sections:   make([]sectionConfig, 0, len(p.Sections)),
		MaxWidth:   p.MaxWidth,
		Grid:       p.Grid,
		Tabbed:     p.Tabbed,
		SectionNav: p.SectionNav,
		Footer:     p.Footer,
		FooterURL:  p.FooterURL,
		BackURL:    p.BackURL,
		HomeURL:    p.HomeURL,
		LiveURL:    p.LiveURL,
		ShowTitle:  p.ShowTitle,
	}
	if cfg.MaxWidth == "" {
		cfg.MaxWidth = "600px"
	}
	if cfg.HomeURL == "" {
		cfg.HomeURL = "/"
	}
	// The live pill's link target: page override, else the framework default
	// that the live-view app registers (keeps the app's route out of core/ui).
	if cfg.LiveURL == "" {
		cfg.LiveURL = DefaultLiveURL
	}
	for _, n := range p.Nav {
		cfg.Nav = append(cfg.Nav, navLinkConfig{Label: n.Label, URL: n.URL, Active: n.Active, Action: n.Action, Icon: n.Icon})
	}
	for _, s := range p.Sections {
		// A section with nothing in it is not rendered at all.
		//
		// A builder that returns ui.Section{} to mean "there is nothing to
		// report" is a reasonable thing to write — admin's store-health panel
		// does exactly that, and says so — but the caller appends the result
		// either way, so the empty one reached the page. The section rail
		// labels an untitled section "Section N" by position, which is how a
		// healthy database came to show up in the admin nav as a bare number.
		//
		// Dropped here rather than at each call site: every builder that wants
		// a conditional section would otherwise need its own filter, and the
		// one that forgets produces a ghost nav entry nobody can click into.
		if s.Title == "" && s.Subtitle == "" && s.Detail == "" && s.Body == nil {
			continue
		}
		cfg.Sections = append(cfg.Sections, sectionConfig{
			Title:     s.Title,
			Subtitle:  s.Subtitle,
			Detail:    s.Detail,
			Body:      marshalComponent(s.Body),
			NoChrome:  s.NoChrome,
			Collapsed: s.Collapsed,
			Wide:      s.Wide,
			MaxWidth:  s.MaxWidth,
			Group:     s.Group,
			Indent:    s.Indent,
		})
	}
	blob, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("ui: marshal page: %w", err)
	}
	return blob, nil
}

// themeResolver, when set, supplies the active theme name for pages that don't
// pin one (Page.Theme == ""). The app layer registers it (core/webapp.go) so
// core/ui needs no DB/settings dependency. Returns "" to fall through to the
// built-in default.
var themeResolver func() string

// RegisterThemeResolver installs the active-theme lookup. Call once at startup.
func RegisterThemeResolver(fn func() string) { themeResolver = fn }

// RenderPageJSON writes the page HTML shell around a pre-built config blob
// (from Page.ConfigJSON or stored as data). Same output as Render minus the
// marshal step, so a host that keeps the page as data can serve it without
// reconstructing the Go Component tree. title sets the document <title>; theme
// falls back to the default when empty.
func RenderPageJSON(w io.Writer, pageJSON []byte, theme, extraHead, title string) error {
	if theme == "" {
		theme = ActiveTheme() // resolver-or-default; see RegisterThemeResolver
	}
	return renderPage(w, pageJSON, theme, ActiveStyle(), extraHead, title)
}

// RenderPageJSONFor is RenderPageJSON drawn for the person viewing r: their
// own theme and style when they chose them (ThemeFor, StyleFor). A theme the
// page pins (theme != "") still wins.
func RenderPageJSONFor(w io.Writer, r *http.Request, pageJSON []byte, theme, extraHead, title string) error {
	if theme == "" {
		theme = ThemeFor(r)
	}
	return renderPage(w, pageJSON, theme, StyleFor(r), extraHead, title, staticCutFade(r))
}

// staticCutFadeFor, when set, says whether the page drawn for r fades cut
// text without scroll timelines. Registered by the host (RegisterStaticCutFade)
// so core/ui knows nothing about which clients get it.
var staticCutFadeFor func(*http.Request) bool

// RegisterStaticCutFade installs the check for which viewers get the static cut
// fade. Call once at startup.
//
// The static cut (runtime.css, html[data-cut-fade="static"]) gives no element
// a scroll timeline of its own, so a page with thousands of cut elements makes
// none at all. Without the scroll range nothing tells cut text from text that
// fits, so it does not fade either: cut text ends at the edge, with no
// ellipsis. A mask held on the ordinary clock dimmed the end of every badge,
// name and title that fit.
func RegisterStaticCutFade(fn func(*http.Request) bool) { staticCutFadeFor = fn }

func staticCutFade(r *http.Request) bool {
	return r != nil && staticCutFadeFor != nil && staticCutFadeFor(r)
}

// renderPage writes the page HTML shell in theme and style. staticFade marks
// the page for the static cut fade (RegisterStaticCutFade).
func renderPage(w io.Writer, pageJSON []byte, theme, style, extraHead, title string, staticFade ...bool) error {
	fade := ""
	if len(staticFade) > 0 && staticFade[0] {
		fade = ` data-cut-fade="static"`
	}
	fmt.Fprintf(w, `<!doctype html>
<html lang="en" data-theme="%s" data-style="%s"%s>
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
%s<link rel="icon" type="image/svg+xml" href="data:image/svg+xml;utf8,%s">
%s<title>%s</title>
<link rel="stylesheet" href="/_ui/ui.css">
%s</head>`, htmlEscape(theme), htmlEscape(style), fade, ThemeFirstPaintHead(theme), webui.FaviconSVG, AppHead(theme), htmlEscape(title), extraHead)
	fmt.Fprintf(w, `
<body>
<div id="ui-root"></div>
<script id="ui-config" type="application/json">%s</script>
<script src="/_ui/ui.js"></script>
</body>
</html>`, strings.ReplaceAll(string(pageJSON), "</", "<\\/"))
	return nil
}

// MountRuntime registers the shared CSS and JS endpoints on the given
// mux. Call once at startup before any Page handlers are wired.
//
// The runtime assets are served with no-cache + an ETag derived from
// the content hash. This means each page load makes a small
// conditional request that returns 304 when nothing changed, but the
// instant the binary's runtime CSS/JS does change (after a rebuild),
// the new bytes are picked up — no stale assets in browser caches
// across iterations of the framework.
func MountRuntime(mux *http.ServeMux) {
	// Prepend the Orbitron @font-face declaration so the metallic
	// gradient page-title (font-family: Orbitron) actually resolves.
	// Without this the title falls back to a system font and loses
	// the wordmark look the legacy webui chrome has.
	cssBlob := webui.FontFaceCSS() + ThemeCSS() + runtimeCSS + editor.DiffCSS() + editor.CoauthorCSS()
	cssETag := `"` + assetETag(cssBlob) + `"`
	jsETag := `"` + assetETag(runtimeJS) + `"`
	panelScriptETag := `"` + assetETag(panelScript) + `"`
	mux.HandleFunc("/_ui/ui.css", func(w http.ResponseWriter, r *http.Request) {
		serveAsset(w, r, "text/css; charset=utf-8", cssETag, cssBlob)
	})
	mux.HandleFunc("/_ui/ui.js", func(w http.ResponseWriter, r *http.Request) {
		serveAsset(w, r, "application/javascript; charset=utf-8", jsETag, runtimeJS)
	})
	mux.HandleFunc("/_ui/panel.js", func(w http.ResponseWriter, r *http.Request) {
		serveAsset(w, r, "application/javascript; charset=utf-8", panelScriptETag, panelScript)
	})
	// Add to Home Screen: the manifest (in the active theme's colour) and
	// the icons drawn from the mark.
	mux.HandleFunc("/manifest.webmanifest", func(w http.ResponseWriter, r *http.Request) {
		body := string(webui.ManifestJSON(themeBackground(ActiveTheme())))
		serveAsset(w, r, "application/manifest+json", `"`+assetETag(body)+`"`, body)
	})
	for _, p := range webui.AppIconPaths {
		if p == "/manifest.webmanifest" {
			continue
		}
		path := p
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			b, ok := webui.AppIconPNG(path)
			if !ok {
				http.NotFound(w, r)
				return
			}
			serveAsset(w, r, "image/png", `"`+assetETag(string(b))+`"`, string(b))
		})
	}
}

func serveAsset(w http.ResponseWriter, r *http.Request, ct, etag, body string) {
	w.Header().Set("Cache-Control", "no-cache, must-revalidate")
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Write([]byte(body))
}

// assetETag returns a short hex tag derived from the asset content. We
// only need uniqueness across rebuilds, not cryptographic strength —
// FNV-1a-32 is fine and avoids importing crypto packages here.
func assetETag(s string) string {
	const offset = 2166136261
	const prime = 16777619
	var h uint32 = offset
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= prime
	}
	return fmt.Sprintf("%08x", h)
}

// Section groups related components under a titled card. NoChrome
// drops the card padding, background, and border — useful when a
// component manages its own layout (e.g. ChatPanel's two-pane grid)
// and the section wrap would just add visual noise around it.
type Section struct {
	Title    string
	Subtitle string
	Body     Component
	NoChrome bool
	// Detail is the long explanation, behind an ⓘ icon on the section's
	// title (or its subtitle, when it has no title). Subtitle stays one
	// scannable line; see FormField.Detail for the split and why.
	Detail string
	// Collapsed renders the section closed by default, showing just
	// its title bar with a click-to-expand caret. Use for long
	// reference sections (LLM Routing, Cost Sources) that an operator
	// rarely opens. Defaults to false (expanded).
	Collapsed bool
	// Wide makes the section span the full page width when the Page is in
	// Grid mode. Use for tables, charts, and wide Stacks that shouldn't be
	// squeezed into one grid column. No effect when Page.Grid is false.
	Wide bool
	// MaxWidth caps the card itself (any CSS length, e.g. "900px"). Use
	// with Wide for a body that needs more than one grid column but reads
	// as stretched at full screen width — a chart, a short table. The
	// card stays left-aligned in its slot. Empty = no cap.
	MaxWidth string
	// Group names the category this section belongs to. In Tabbed mode,
	// sections sharing a Group appear under the same top tab, tabs ordered
	// by first appearance, and empty means "General". On a page that is not
	// tabbed but has a SectionNav rail, the rail draws the group's name
	// above the first section of each run that shares it (not on a phone,
	// where the rail is one sideways row); keep a group's sections together.
	// No effect otherwise.
	Group string
	// Indent nests this section under the one above it in a SectionNav
	// rail — one step of indentation per level.
	//
	// For a rail whose sections are not a flat list: alternatives that
	// belong to the same fork, sub-parts of a thing above them. A flat
	// rail draws two steps that are ALTERNATIVES exactly like two steps
	// in sequence, which is the one distinction such a list most needs
	// to make. Affects the rail only; the section itself renders the
	// same wherever it sits.
	Indent int
}

// --- internal: serialization shape consumed by ui.js ----------------------

type pageConfig struct {
	Title     string          `json:"title"`
	BackURL   string          `json:"back_url,omitempty"`
	HomeURL   string          `json:"home_url,omitempty"`
	ShowTitle bool            `json:"show_title,omitempty"`
	Nav       []navLinkConfig `json:"nav,omitempty"`
	Sticky    json.RawMessage `json:"sticky,omitempty"`
	Sections  []sectionConfig `json:"sections"`
	MaxWidth  string          `json:"max_width"`
	Grid      bool            `json:"grid,omitempty"`
	Tabbed    bool            `json:"tabbed,omitempty"`
	// SectionNav (Tabbed only): within each group's tab panel, render a left-rail
	// sub-navigation of that group's sections, showing one at a time — for tabs
	// with many sections (e.g. admin Extensions). Opt-in; unset keeps sections
	// stacked, so other tabbed pages are unaffected.
	SectionNav bool   `json:"section_nav,omitempty"`
	Footer     string `json:"footer,omitempty"`
	FooterURL  string `json:"footer_url,omitempty"`
	LiveURL    string `json:"live_url,omitempty"`
}

// DefaultLiveURL is the fallback link target for the global live-activity pill
// when a Page doesn't set LiveURL. The app that provides the central live view
// sets this from its OWN package (e.g. an init()), so core/ui names no app.
var DefaultLiveURL string

type navLinkConfig struct {
	Label  string `json:"label"`
	URL    string `json:"url"`
	Active bool   `json:"active,omitempty"`
	Action string `json:"action,omitempty"`
	Icon   string `json:"icon,omitempty"`
}

type sectionConfig struct {
	Title     string          `json:"title"`
	Subtitle  string          `json:"subtitle,omitempty"`
	Detail    string          `json:"detail,omitempty"`
	Body      json.RawMessage `json:"body,omitempty"`
	NoChrome  bool            `json:"no_chrome,omitempty"`
	Collapsed bool            `json:"collapsed,omitempty"`
	Wide      bool            `json:"wide,omitempty"`
	MaxWidth  string          `json:"max_width,omitempty"`
	Group     string          `json:"group,omitempty"`
	Indent    int             `json:"indent,omitempty"`
}

// marshalComponent serializes a Component as JSON with a "type" tag the
// runtime dispatches on. Returns null when c is nil.
func marshalComponent(c Component) json.RawMessage {
	if c == nil {
		return json.RawMessage("null")
	}
	// Use reflection-free path: every component implements MarshalJSON
	// to inject its own type tag. See components.go.
	b, err := json.Marshal(c)
	if err != nil {
		return json.RawMessage(fmt.Sprintf("{\"type\":\"error\",\"message\":%q}", err.Error()))
	}
	return b
}

// htmlEscape minimally escapes for the page <title>.
func htmlEscape(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
	)
	return r.Replace(s)
}
