package account

import (
	"net/http"

	. "github.com/cmcoffee/gohort/core"
)

// unlessGiven refuses h to a person not given feature (Feature Access, a
// PersonalFeature), with a reason they can act on. The page leaves the section off too; a section gone from the page while
// its endpoint still answered would be decoration.
func unlessGiven(feature ShareableFeature, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if user := AuthCurrentUser(r); user != "" && !feature.AllowedFor(user) {
			http.Error(w, feature.Refusal(), http.StatusForbidden)
			return
		}
		h(w, r)
	}
}
