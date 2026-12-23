// Dictation in Anvil's chat: the 🎤 beside the message box, for describing a
// change out loud (core/media dictate.go). Replies are not read aloud here:
// an answer about code is mostly code, which reads badly.

package anvil

import "github.com/cmcoffee/gohort/core/media"

// dictationHead is what the workspace page's head carries for dictation.
// Empty parts when transcription is not set up, so no mic shows.
func dictationHead() string {
	return media.TranscribeRuntimeFlagScript() + media.DictationScript()
}
