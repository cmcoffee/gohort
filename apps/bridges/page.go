package bridges

import (
	"net/http"

	"github.com/cmcoffee/gohort/core/ui"
)

// integrationsURL is where what this app's page held now lives: message
// relays, linked services and Teams bots, each with its Chats, under
// Extensions > Integrations. A channel picks its source and chat in its own
// editor, a polling bridge its channel on its task row, and the
// deployment's switch is under Admin > Oversight > Messaging
// (docs/design/bridges-fold.md).
var integrationsURL = "/extensions#" + ui.SectionSlug("Integrations")

// handleDashboard sends the app's old page, and its dashboard card, to
// Integrations. Only the bare path: anything else under it that no route
// claimed is a wrong address, and answering it with a redirect would hide a
// mistyped API path the way answering it with the page did.
func (T *Bridges) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, integrationsURL, http.StatusFound)
}
