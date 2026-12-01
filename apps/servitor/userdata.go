package servitor

// What Servitor does when an account is deleted (core.UserDataHandler).
//
// Shares are filed by username. A name left on a system's lists, or in the
// indexes that find it, reached whoever was next given the name: a new
// account "bob" opened the system the deleted bob had, at Full access
// running commands with the owner's login. So a deleted account comes off
// every system it was shared with, whoever owns it, and the systems it owned
// come out of the indexes that point others at them. The systems themselves,
// and what was gathered about them, are the deleted person's data and go with
// their store.

import (
	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/peershare"
)

type servitorUserData struct {
	app *Servitor
}

func (h *servitorUserData) AppName() string { return "servitor" }

func (h *servitorUserData) Describe(uid string) UserDataSummary {
	sum := UserDataSummary{AppName: "servitor", Counts: map[string]int{}, Actions: []string{"purge"}}
	if udb := UserDB(h.app.DB, uid); udb != nil {
		sum.Counts["systems"] = len(udb.Keys(applianceTable))
	}
	return sum
}

func (h *servitorUserData) Reassign(from, to string) error { return ErrUserDataActionNotSupported }
func (h *servitorUserData) Anonymize(uid string) error     { return ErrUserDataActionNotSupported }

// Purge takes uid off every system shared with it and out of the share
// indexes, and takes the systems it owned out of the indexes.
func (h *servitorUserData) Purge(uid string) error {
	T := h.app
	if uid == "" || T == nil || T.DB == nil {
		return nil
	}
	peershare.DropRecipient(T.DB, namedSharedTable, uid)
	for id, owner := range T.listSharedAppliances() {
		if owner == uid {
			T.setApplianceShared(id, owner, false)
		}
	}
	if udb := UserDB(T.DB, uid); udb != nil {
		for _, id := range udb.Keys(applianceTable) {
			peershare.DropAll(T.DB, namedSharedTable, uid, id)
		}
	}
	if AuthDB == nil {
		return nil
	}
	for _, u := range AuthListUsers(AuthDB()) {
		if u.Username == uid {
			continue
		}
		udb := UserDB(T.DB, u.Username)
		if udb == nil {
			continue
		}
		for _, id := range udb.Keys(applianceTable) {
			var a Appliance
			if !udb.Get(applianceTable, id, &a) {
				continue
			}
			users, uc := withoutName(a.AllowedUsers, uid)
			full, fc := withoutName(a.FullAccess, uid)
			if !uc && !fc {
				continue
			}
			a.AllowedUsers, a.FullAccess = users, full
			saveAppliance(udb, id, a)
			T.indexNamedShares(u.Username, id, a.AllowedUsers)
		}
	}
	return nil
}

// withoutName is list without name, and whether it was on it.
func withoutName(list []string, name string) ([]string, bool) {
	out := list[:0:0]
	for _, n := range list {
		if n != name {
			out = append(out, n)
		}
	}
	return out, len(out) != len(list)
}
