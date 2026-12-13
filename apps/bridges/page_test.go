package bridges

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The app's old page, and its dashboard card, land on Integrations, where
// its relays, linked services and Teams bots are. Only the bare path: a
// mistyped API path under it is a 404, not a redirect.
func TestTheOldPageLandsOnIntegrations(t *testing.T) {
	T := &Bridges{}
	for path, notFound := range map[string]bool{"/api/typo": true, "/nope/deeper": true, "/": false} {
		w := httptest.NewRecorder()
		T.handleDashboard(w, httptest.NewRequest("GET", path, nil))
		if (w.Code == http.StatusNotFound) != notFound {
			t.Errorf("GET %s answered %d", path, w.Code)
		}
		if !notFound && (w.Code != http.StatusFound || w.Header().Get("Location") != "/extensions#integrations") {
			t.Errorf("GET %s: %d to %q", path, w.Code, w.Header().Get("Location"))
		}
	}
	if _, isHub := any(T).(interface{ HubTab() (string, int) }); isHub {
		t.Error("Bridges is still a tab in the hub, with no page of its own")
	}
}
