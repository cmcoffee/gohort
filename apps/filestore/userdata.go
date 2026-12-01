package filestore

// What file stores do when an account is deleted (core.UserDataHandler): the
// account comes off every store's members and full-access lists. They are
// filed by username, so a name left there gave the store to whoever was next
// given the name.

import (
	. "github.com/cmcoffee/gohort/core"
)

type fileStoreUserData struct {
	app *FileStoreApp
}

func (h *fileStoreUserData) AppName() string { return "filestore" }

func (h *fileStoreUserData) Describe(uid string) UserDataSummary {
	return UserDataSummary{AppName: "filestore", Counts: map[string]int{}, Actions: []string{"purge"}}
}

func (h *fileStoreUserData) Reassign(from, to string) error { return ErrUserDataActionNotSupported }
func (h *fileStoreUserData) Anonymize(uid string) error     { return ErrUserDataActionNotSupported }

// Purge takes uid off every store's lists.
func (h *fileStoreUserData) Purge(uid string) error {
	if uid == "" || h.app == nil || h.app.DB == nil {
		return nil
	}
	without := func(list []string) ([]string, bool) {
		out := list[:0:0]
		for _, n := range list {
			if n != uid {
				out = append(out, n)
			}
		}
		return out, len(out) != len(list)
	}
	for _, s := range ListStores(h.app.DB) {
		members, mc := without(s.Members)
		full, fc := without(s.FullAccess)
		if !mc && !fc {
			continue
		}
		s.Members, s.FullAccess = members, full
		h.app.DB.Set(storesTable, s.Slug, s)
	}
	return nil
}
