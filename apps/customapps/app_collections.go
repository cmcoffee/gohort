package customapps

import (
	. "github.com/cmcoffee/gohort/core"
)

// appsOpenableBy are the apps of other people that user may open, slug to
// owner: shared with them (with everyone, a team of theirs, or them by
// name), switched on, granted to them as the apps page grants it, and not
// shadowed by an app of their own at the same slug. The collections those
// apps open to their users reach them through this (appreach.OpenableBy).
func (T *CustomApps) appsOpenableBy(user string) map[string]string {
	if T == nil || user == "" {
		return nil
	}
	out := map[string]string{}
	for slug, owner := range ListSharedOwners(T.DB, sharedAppsIndex) {
		if owner == user {
			continue
		}
		if _, own := loadSpec(user, slug); own {
			continue
		}
		spec, ok := loadSpec(owner, slug)
		if !ok || spec.Disabled || !appReaches(spec, user) || !T.sharedAppGrantedTo(user, slug) {
			continue
		}
		out[slug] = owner
	}
	return out
}
