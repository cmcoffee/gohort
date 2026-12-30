package extensions

// Everyone in a tool's or a skill's share list.
//
// Sharing, phase 3 (docs/design/sharing-phase-3.md): a tool or a skill is
// shared from one picker, people, teams you are on, and Everyone. Naming
// people or a team is the owner's call and applies at once. Everyone is the
// deployment catalog a tool used to be published to and the deployment list a
// skill used to be published to, under the name the rest of gohort uses for
// it: the same request, the same administrator's approval, the same approved
// version for everybody else. An administrator's own applies at once.
// Taking Everyone out is the owner's and applies at once.
//
// What is stored does not change: a tool in the catalog, a skill in the
// deployment's list. Everyone is how the picker shows and sets it.

import (
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/promotion"
)

// splitEveryone takes Everyone out of a posted share list: the named people
// and teams, and whether Everyone was in it.
func splitEveryone(list []string) (names []string, everyone bool) {
	names = []string{}
	for _, v := range list {
		if strings.TrimSpace(v) == ShareEveryone {
			everyone = true
			continue
		}
		names = append(names, v)
	}
	return names, everyone
}

// withEveryone is a stored share list as the picker reads it: Everyone first
// when it holds or is waiting for an administrator.
func withEveryone(names []string, on bool) []string {
	out := []string{}
	if on {
		out = append(out, ShareEveryone)
	}
	return append(out, names...)
}

// everyoneDoor is one record's Everyone: the promotion kind and the name its
// request is filed under, whether it holds now, and how it is taken back.
type everyoneDoor struct {
	kind      string // "tool" or SkillPromotionKind
	owner     string
	name      string // what a request is filed under
	has       bool   // shared with Everyone now
	unpublish func() error
}

// pending is whether a request to share with Everyone is waiting.
func (d everyoneDoor) pending() bool {
	return !d.has && PendingPromotion(AuthDB(), d.owner, d.kind, d.name)
}

// settle applies one save's Everyone. Widening files the request, or for an
// administrator files and approves it in one step, so it is versioned and
// recorded as anybody else's is. admin is the save's request having proved
// one (an address on admin_allowed_ips), not the owner's name: from anywhere
// else an administrator's request waits like anybody's. Narrowing takes it
// back, or withdraws the request still waiting.
func (d everyoneDoor) settle(want, admin bool) error {
	switch {
	case want && d.has:
		return nil
	case want:
		if d.pending() {
			return nil // asked already; a re-save does not re-date it
		}
		if err := CreatePromotionRequest(AuthDB(), d.owner, d.kind, d.name, ""); err != nil {
			return err
		}
		if admin {
			if err := promotion.Approve(AuthDB(), promotion.RequestKey(d.kind, d.owner, d.name), d.owner); err != nil {
				promotion.WithdrawPromotionRequest(AuthDB(), d.owner, d.kind, d.name)
				return err
			}
		}
		return nil
	case d.has:
		return d.unpublish()
	default:
		promotion.WithdrawPromotionRequest(AuthDB(), d.owner, d.kind, d.name)
		return nil
	}
}

// toolEveryone is the door for one of the user's pool tools.
func toolEveryone(user, name string) (everyoneDoor, []string, bool) {
	for _, p := range LoadPersistentTempTools(AuthDB(), user) {
		if p.Tool.Name == name {
			return everyoneDoor{kind: "tool", owner: user, name: name, has: p.Shared,
				unpublish: func() error { return SetPersistentTempToolShared(AuthDB(), user, name, false) },
			}, nonNilList(p.SharedWith), true
		}
	}
	return everyoneDoor{}, nil, false
}

// skillEveryone is the door for one of the user's skills. A skill's request
// is filed under its name, which is what the administrator reads.
func skillEveryone(rec ownedSkill) everyoneDoor {
	user, id := rec.user, rec.ID
	return everyoneDoor{kind: SkillPromotionKind, owner: user, name: rec.Name, has: rec.published,
		unpublish: func() error { return NarrowSkillToOwner(AuthDB(), user, id) },
	}
}

// everyoneLabel is how the picker names Everyone for the record a candidate
// list was asked for (?everyone=tool&name= or ?everyone=skill&id=), or "" to
// leave it out. admin is the request having proved an administrator, as the
// save will decide it.
func everyoneLabel(user, kind, ref string, admin bool) string {
	var d everyoneDoor
	switch kind {
	case "tool":
		door, _, ok := toolEveryone(user, ref)
		if !ok {
			return ""
		}
		d = door
	case "skill":
		rec, ok := findOwnSkill(user, ref)
		if !ok {
			return ""
		}
		d = skillEveryone(rec)
	default:
		return ""
	}
	return EveryoneChoiceLabel(d.has, d.pending(), admin)
}
