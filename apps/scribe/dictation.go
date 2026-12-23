// Dictation in Scribe's chat: the 🎤 beside the Guide Author's message box,
// and replies to a dictated message read aloud on a phone, as in the main
// chat (core/media dictate.go and read_aloud.go). The transcriber is told the
// author's name, so it is not heard as some ordinary word.

package scribe

import (
	"strings"

	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/media"
)

// dictationHead is what the page head carries for dictation. Each part is
// empty when its service is not set up, so a deployment without transcription
// shows no mic.
func dictationHead() string {
	return media.TranscribeRuntimeFlagScript() + media.ReadAloudScript() + media.DictationScript()
}

// registerDictationNames tells the transcriber, for a recording made on
// Scribe's page, the name of the person's Guide Author.
func (T *Scribe) registerDictationNames() {
	media.RegisterDictationNames(T.dictationNames)
}

// dictationNames is the person's Guide Author's name for a recording made on
// Scribe's page; nothing for any other page.
func (T *Scribe) dictationNames(p media.DictationPage) []string {
	if !onPage(T.WebPath(), p.Path) {
		return nil
	}
	orch := agenthost.Get()
	if orch == nil {
		return nil
	}
	if agent, ok := orch.LookupAppAgent(p.User, guideAgentID); ok {
		return []string{agent.Name}
	}
	return nil
}

// onPage reports whether path is the app at base or a page under it.
func onPage(base, path string) bool {
	return path == base || strings.HasPrefix(path, base+"/")
}
