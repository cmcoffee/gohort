package imagefetch

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// generate_image works through a set the way image does. Asked for two
// pictures side by side, it ran the first in the background, refused the
// second, and the refusal pointed at a count parameter this tool does not
// have: the reply promised a second picture nothing was going to make.
func TestGenerateImageWorksThroughASet(t *testing.T) {
	if st, ok := ChatTool(new(GenerateImageTool)).(SeriesTool); !ok || !st.SeriesCapable() {
		t.Fatal("generate_image does not book its pieces, so a refused second call is dropped")
	}
	const chat = "sess-genimage-set"
	t.Cleanup(func() { CloseTaskSeries(chat, RenderDetachIdentity) })
	savedProvider := ImageProviderFunc
	ImageProviderFunc = func() string { return "genset_test" }
	t.Cleanup(func() { ImageProviderFunc = savedProvider })
	RegisterImageBackend("genset_test", func(ctx context.Context, prompt string, landscape bool) (*ImageGenResult, error) {
		f := filepath.Join(t.TempDir(), "out.png")
		if err := os.WriteFile(f, shade(120), 0o644); err != nil {
			return nil, err
		}
		return &ImageGenResult{URL: f, Prompt: prompt}, nil
	})

	// The second call, refused while the first ran, made this a set of two.
	if of := ExtendTaskSeries(chat, RenderDetachIdentity, "show them side by side", ""); of != 2 {
		t.Fatalf("the refused second call made a set of %d", of)
	}
	sess := &ToolSession{Username: "alice", WorkspaceDir: t.TempDir(), ChatSessionID: chat, Detached: true}
	out, err := new(GenerateImageTool).RunWithSession(map[string]any{"prompt": "a dense model"}, sess)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "picture 1 of the 2") {
		t.Errorf("the first picture was not booked against the set:\n%s", out)
	}
	if next := sess.TakeTaskContinuation(); !strings.Contains(next, "PIECE 1 OF 2") {
		t.Errorf("the first picture did not ask for the second: %q", next)
	}
}
