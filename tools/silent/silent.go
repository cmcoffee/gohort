package silent

import (
	"strings"

	. "github.com/cmcoffee/gohort/core"
)

func init() { RegisterChatTool(new(StaySilentTool)) }

// StaySilentTool lets the LLM signal that no text reply should be sent.
// When called, it sets ToolSession.Silenced = true; the caller suppresses
// the text reply but still flushes any attachments (images, videos) the
// LLM gathered during the turn. So pairing stay_silent with download_video
// delivers the file with no caption.
type StaySilentTool struct{}

func (t *StaySilentTool) Name() string          { return "stay_silent" }
func (t *StaySilentTool) IsFrameworkTool() bool { return true } // always-wired round-shape essential
func (t *StaySilentTool) Caps() []Capability    { return nil }  // control-flow signal — no side effects
func (t *StaySilentTool) Desc() string {
	return "Suppress your text reply this turn: user receives NO text. Use only when (a) attachments you produced are the message, (b) you decided to take no action, or (c) their message only answers a goodbye or good wish you already gave (wishing it back, \"you too\", thanks after a farewell), so a reply would restart an exchange that is over: set last_word for (c). A goodbye or wish they start is answered, once. Do NOT use after completing requested work: user wants confirmation. Calling this closes the turn. Say why in reason."
}

// The reason is the one thing the owner learns about a turn that said
// nothing: their chat shows the turn as having stayed quiet, and with no
// reason that reads the same as a turn that failed.
func (t *StaySilentTool) Params() map[string]ToolParam {
	return map[string]ToolParam{
		"reason":    {Type: "string", Description: "One short line saying why you are staying quiet, for the owner's view of this turn; it is never sent. For example: \"the picture is the reply\", \"they were talking to someone else\", \"nothing new since the last report\"."},
		"last_word": {Type: "boolean", Description: "True only for (c): their message closes a goodbye or good wish you already gave, and asks nothing."},
	}
}

// silenceConfirmation is what the LLM sees as the tool result. It is phrased
// as a hard stop signal so the model halts immediately rather than calling
// stay_silent again or producing additional content that will be discarded.
const silenceConfirmation = "Silence acknowledged. This turn is now closed: your text reply will be suppressed (attachments you've already gathered will still be delivered). Do not produce any further text and do not call any more tools, including stay_silent. Stop now."

// Run is the fallback for callers without a ToolSession — no-op.
func (t *StaySilentTool) Run(args map[string]any) (string, error) {
	return silenceConfirmation, nil
}

// RunWithSession sets the silenced flag on the session.
func (t *StaySilentTool) RunWithSession(args map[string]any, sess *ToolSession) (string, error) {
	sess.Silenced = true
	if r, _ := args["reason"].(string); strings.TrimSpace(r) != "" {
		sess.SilencedReason = strings.TrimSpace(r)
	}
	sess.SilencedLastWord, _ = args["last_word"].(bool)
	return silenceConfirmation, nil
}
