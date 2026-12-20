package admin

import (
	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/sitehelp"
	"github.com/cmcoffee/gohort/core/ui"
)

// helpEntries are the administrator's sections for the help index
// (core/sitehelp), each with the tab it is on and a link that opens it: its
// own, and those other apps registered for it at start. Only an
// administrator can open them, so anyone else asking is told their
// administrator sets it. Left out: the Apps tab, and sections a source adds
// per request, which are built for the request that shows them.
func (a *AdminApp) helpEntries() []sitehelp.Entry {
	var secs []ui.Section
	for _, b := range a.ownSections() {
		secs = append(secs, builtForHelp(b)...)
	}
	for _, e := range AdminSectionEntries() {
		secs = append(secs, e.Section)
	}
	var out []sitehelp.Entry
	for _, s := range secs {
		tab := sectionTab(s.Title, s.Group)
		if tab == "" {
			tab = "General"
		}
		if tab == AppsTabGroup {
			continue
		}
		for _, e := range sitehelp.FromSections([]ui.Section{s}) {
			e.Area, e.Group, e.AdminOnly = "Administrator", tab, true
			e.Link = a.WebPath() + "/" + ui.SectionSlug(tab) + ui.SectionOnTab(tab, e.Title)
			out = append(out, e)
		}
	}
	return out
}

// builtForHelp builds one part of the sections, and a part that fails takes
// only itself out of the index.
func builtForHelp(b ownSectionBuilder) (secs []ui.Section) {
	defer func() {
		if r := recover(); r != nil {
			Log("[admin] the help index left out the %s sections: %v", b.name, r)
			secs = nil
		}
	}()
	return b.build()
}
