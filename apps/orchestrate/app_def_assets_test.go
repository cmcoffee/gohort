package orchestrate

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A file in the workspace becomes one of the app's assets, listed by get and
// removable; a file outside the workspace, a missing one or a disallowed type
// is refused.
func TestAWorkspaceFileBecomesAnAppAsset(t *testing.T) {
	prevRoot, prevAssets, prevWS := RootDB, AppAssetsDir(), WorkspacesDir()
	RootDB = &DBase{Store: kvlite.MemStore()}
	SetAppAssetsDir(t.TempDir())
	SetWorkspacesDir(t.TempDir())
	t.Cleanup(func() { RootDB = prevRoot; SetAppAssetsDir(prevAssets); SetWorkspacesDir(prevWS) })

	SaveAppSpec(AppSpec{Owner: "u", Slug: "game", Name: "Game"})
	turn := &chatTurn{user: "u", agent: AgentRecord{ID: "builder"}}
	dir, _ := turn.turnWorkspace()
	if err := os.MkdirAll(filepath.Join(dir, "art"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "art", "hero.png"), []byte("\x89PNG\r\n\x1a\nIHDR"), 0o644)
	os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("hi"), 0o644)

	out, err := turn.appDefAddAsset(map[string]any{"id": "game", "path": "art/hero.png"})
	if err != nil || !strings.Contains(out, "assets/hero.png") {
		t.Fatalf("add: %q %v", out, err)
	}
	if data, _, err := ReadAppAsset("u", "game", "hero.png"); err != nil || string(data) != "\x89PNG\r\n\x1a\nIHDR" {
		t.Fatalf("the asset reads %q %v", data, err)
	}
	if _, err := turn.appDefAddAsset(map[string]any{"id": "game", "path": "art/hero.png", "asset": "boss.png"}); err != nil {
		t.Fatalf("add under another name: %v", err)
	}
	if names := appAssetNames("u", "game"); strings.Join(names, ",") != "boss.png,hero.png" {
		t.Errorf("assets = %v", names)
	}
	for _, bad := range []map[string]any{
		{"id": "game", "path": "notes.txt"},
		{"id": "game", "path": "missing.png"},
		{"id": "game", "path": "../../etc/passwd", "asset": "x.png"},
		{"id": "nope", "path": "art/hero.png"},
	} {
		if _, err := turn.appDefAddAsset(bad); err == nil {
			t.Errorf("%v was accepted", bad)
		}
	}
	// The live page may still use it: it goes when the draft is committed.
	if _, err := turn.appDefRemoveAsset(map[string]any{"id": "game", "asset": "boss.png"}); err != nil {
		t.Fatal(err)
	}
	if names := appAssetNames("u", "game"); strings.Join(names, ",") != "boss.png,hero.png" {
		t.Errorf("an asset the live app has was taken out before the commit: %v", names)
	}
	makeLive(t, turn, "game")
	if names := appAssetNames("u", "game"); strings.Join(names, ",") != "hero.png" {
		t.Errorf("after the commit: %v", names)
	}
}

// With an image generator configured, add_asset prompt= draws the picture
// straight into the app; without one it says to make or find it instead. The
// name follows what came back, and renders stop at the turn's ceiling.
func TestAnAssetCanBeGenerated(t *testing.T) {
	prevRoot, prevAssets := RootDB, AppAssetsDir()
	RootDB = &DBase{Store: kvlite.MemStore()}
	SetAppAssetsDir(t.TempDir())
	prevAvail, prevGen := assetImageAvailable, assetImageGenerate
	t.Cleanup(func() {
		RootDB = prevRoot
		SetAppAssetsDir(prevAssets)
		assetImageAvailable, assetImageGenerate = prevAvail, prevGen
	})
	SaveAppSpec(AppSpec{Owner: "u", Slug: "wx", Name: "Weather"})
	turn := &chatTurn{user: "u", agent: AgentRecord{ID: "builder"}}

	assetImageAvailable = func() bool { return false }
	if _, err := turn.appDefAddAsset(map[string]any{"id": "wx", "prompt": "rain clouds"}); err == nil || !strings.Contains(err.Error(), "no image generator") {
		t.Fatalf("no generator: %v", err)
	}

	assetImageAvailable = func() bool { return true }
	var asked []string
	assetImageGenerate = func(_ context.Context, backend, prompt string, _ bool) (*ImageGenResult, error) {
		asked = append(asked, prompt)
		f := filepath.Join(t.TempDir(), "out.bin")
		os.WriteFile(f, []byte("\xff\xd8\xff\xe0JFIF....."), 0o644)
		return &ImageGenResult{URL: f}, nil
	}
	out, err := turn.appDefAddAsset(map[string]any{"id": "wx", "prompt": "rain clouds over hills", "asset": "rain.png"})
	if err != nil || !strings.Contains(out, "assets/rain.jpg") || !strings.Contains(out, "not rain.png") {
		t.Fatalf("generate: %q %v", out, err)
	}
	if data, _, err := ReadAppAsset("u", "wx", "rain.jpg"); err != nil || !strings.HasPrefix(string(data), "\xff\xd8\xff") {
		t.Fatalf("the generated asset reads %q %v", data, err)
	}
	if len(asked) != 1 || asked[0] != "rain clouds over hills" {
		t.Fatalf("prompts = %q", asked)
	}
	turn.assetRenders = ImageGenHardCap()
	if _, err := turn.appDefAddAsset(map[string]any{"id": "wx", "prompt": "snow"}); err == nil || !strings.Contains(err.Error(), "ceiling") {
		t.Fatalf("past the ceiling: %v", err)
	}
}

// swapLinkIn keeps replacing name in dir, alternately with a file of the
// run's and a link to secret, until stop closes: the race a run can stage
// between gohort's check of a path and its read of it.
func swapLinkIn(t *testing.T, dir, name, secret string, own []byte, stop chan struct{}) {
	t.Helper()
	// Waited for before the folders go: cleanups run last first, so this one
	// runs after the caller's close(stop) and before t.TempDir's removal,
	// which otherwise raced a swap still writing ("directory not empty").
	done := make(chan struct{})
	t.Cleanup(func() { <-done })
	go func() {
		defer close(done)
		tmp := filepath.Join(dir, ".swap")
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			os.Remove(tmp)
			if i%2 == 0 {
				os.WriteFile(tmp, own, 0o644)
			} else {
				os.Symlink(secret, tmp)
			}
			os.Rename(tmp, filepath.Join(dir, name))
		}
	}()
}

// A workspace file swapped for a link after its path was checked becomes
// no asset of the server's file, and no memory quotes it: both read what
// was opened through the workspace.
func TestAWorkspaceReadRacingALinkNeverReadsOutside(t *testing.T) {
	prevRoot, prevAssets, prevWS := RootDB, AppAssetsDir(), WorkspacesDir()
	RootDB = &DBase{Store: kvlite.MemStore()}
	SetAppAssetsDir(t.TempDir())
	SetWorkspacesDir(t.TempDir())
	t.Cleanup(func() { RootDB = prevRoot; SetAppAssetsDir(prevAssets); SetWorkspacesDir(prevWS) })
	SaveAppSpec(AppSpec{Owner: "u", Slug: "game", Name: "Game"})
	turn := &chatTurn{user: "u", agent: AgentRecord{ID: "builder"}}
	dir, _ := turn.turnWorkspace()
	os.MkdirAll(dir, 0o755)
	secret := filepath.Join(t.TempDir(), "secret.png")
	os.WriteFile(secret, []byte("\x89PNG\r\n\x1a\nthe server's own"), 0o644)
	stop := make(chan struct{})
	defer close(stop)
	swapLinkIn(t, dir, "hero.png", secret, []byte("\x89PNG\r\n\x1a\nthe run's art"), stop)
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
		if _, err := turn.appDefAddAsset(map[string]any{"id": "game", "path": "hero.png"}); err == nil {
			if data, _, _ := ReadAppAsset("u", "game", "hero.png"); strings.Contains(string(data), "server's own") {
				t.Fatal("a file outside the workspace became an asset")
			}
		}
		if out, err := turn.evidenceFromFile("hero.png", "1-3", "check"); err == nil && strings.Contains(out, "server's own") {
			t.Fatal("a file outside the workspace was quoted")
		}
	}
}
