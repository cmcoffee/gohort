// Dictation in Servitor's chat: the 🎤 beside the message box, and replies to
// a dictated message read aloud on a phone, as in the main chat (core/media
// dictate.go and read_aloud.go). The transcriber is told Servitor's name and
// the name of the system picked on the page, the words a speaker here says
// that a transcriber would otherwise hear as something else.

package servitor

import (
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/media"
)

// dictationHead is what the chat page's head carries for dictation. Each part
// is empty when its service is not set up, so a deployment without
// transcription shows no mic.
func dictationHead() string {
	return media.TranscribeRuntimeFlagScript() + media.ReadAloudScript() + media.DictationScript()
}

// registerDictationNames tells the transcriber, for a recording made on
// Servitor's chat page, the names it should expect.
func (T *Servitor) registerDictationNames() {
	media.RegisterDictationNames(T.dictationNames)
}

// dictationNames is "Servitor" and the picked system's name, for a recording
// made on Servitor's chat page; nothing for any other page. Only the name of
// a system the speaker may use: their own, or one shared with them.
func (T *Servitor) dictationNames(p media.DictationPage) []string {
	base := T.WebPath()
	if p.Path != base && !strings.HasPrefix(p.Path, base+"/") {
		return nil
	}
	names := []string{"Servitor"}
	if a, ok := T.dictationSystem(p.User, p.Fields["appliance_id"]); ok && strings.TrimSpace(a.Name) != "" {
		names = append(names, a.Name)
	}
	return names
}

// dictationSystem is the system id names, looked up as the chat page lists
// systems: the user's own first, then those shared with them.
func (T *Servitor) dictationSystem(user, id string) (Appliance, bool) {
	id = strings.TrimSpace(id)
	if T.DB == nil || user == "" || id == "" {
		return Appliance{}, false
	}
	var a Appliance
	if udb := UserDB(T.DB, user); udb != nil && udb.Get(applianceTable, id, &a) {
		return a, true
	}
	owner := T.systemsSharedWith(user)[id]
	if owner == "" || owner == user {
		return Appliance{}, false
	}
	if odb := UserDB(T.DB, owner); odb != nil && odb.Get(applianceTable, id, &a) {
		return a, true
	}
	return Appliance{}, false
}
