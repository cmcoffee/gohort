package workspace

// An agent reads its own folder and nothing outside it. Reads used to fall
// back to the user's root, which every agent could reach, so a file one agent
// kept there was every agent's to send.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

func TestAnAgentReadsOnlyItsOwnFolder(t *testing.T) {
	saved := WorkspacesDir()
	SetWorkspacesDir(t.TempDir())
	t.Cleanup(func() { SetWorkspacesDir(saved) })
	root, _ := EnsureWorkspaceDir("alice")
	mine, _ := EnsureAgentWorkspaceDir("alice", "wren")
	os.WriteFile(filepath.Join(root, "private.png"), []byte("not really a png"), 0600)
	os.WriteFile(filepath.Join(mine, "mine.png"), []byte("not really a png"), 0600)
	sess := &ToolSession{Username: "alice", AgentID: "wren", WorkspaceDir: mine}

	if _, err := AttachWorkspaceFile(sess, "mine.png", "", false); err != nil {
		t.Fatalf("its own file: %v", err)
	}
	if _, err := AttachWorkspaceFile(sess, "private.png", "", false); err == nil {
		t.Error("attached a file from the user's root")
	}
	if _, err := handleViewImage(map[string]any{"path": "private.png"}, sess); err == nil || !strings.Contains(err.Error(), "private.png") {
		t.Errorf("view_image read a file from the user's root: %v", err)
	}
}

// list names the agent's own folder and what is in it. It used to say "No
// workspaces: use action=create" while the files the agent was asked about sat
// in its own folder; the agent made an empty workspace, switched into it, and
// searched the whole machine. create now says what it set aside, and use
// id=own goes back.
func TestListShowsTheAgentsOwnFolder(t *testing.T) {
	saved := WorkspacesDir()
	SetWorkspacesDir(t.TempDir())
	t.Cleanup(func() { SetWorkspacesDir(saved) })
	mine, _ := EnsureAgentWorkspaceDir("alice", "wren")
	os.MkdirAll(filepath.Join(mine, "logs"), 0700)
	os.WriteFile(filepath.Join(mine, "logs", "app.log"), []byte("x\n"), 0600)
	sess := &ToolSession{Username: "alice", AgentID: "wren", WorkspaceDir: mine}

	got, err := handleList(nil, sess)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "id=own") || !strings.Contains(got, "active now") || !strings.Contains(got, "logs/ (1 entries)") {
		t.Errorf("list does not show the own folder with its logs:\n%s", got)
	}
	if strings.Contains(got, "use action=create") {
		t.Errorf("list still sends the agent to create:\n%s", got)
	}

	if ownFolderLine(&ToolSession{Username: "alice"}) != "" {
		t.Error("a session for no agent has no own folder to show")
	}
	away := &ToolSession{Username: "alice", AgentID: "wren", WorkspaceDir: t.TempDir()}
	if !strings.Contains(setAsideNote(away, mine), "logs/ (1 entries)") || !strings.Contains(setAsideNote(away, mine), "use id=own") {
		t.Errorf("leaving the own folder does not say what was left: %q", setAsideNote(away, mine))
	}
	if setAsideNote(away, t.TempDir()) != "" {
		t.Error("leaving some other folder spoke of the own folder")
	}
	if out, err := handleUse(map[string]any{"id": "own"}, away); err != nil || away.WorkspaceDir != mine || away.WorkspaceID != "" {
		t.Errorf("use id=own did not go back: %q %v dir=%s", out, err, away.WorkspaceDir)
	}
	if !strings.Contains(ownFolderLine(&ToolSession{Username: "alice", AgentID: "wren", WorkspaceDir: "/elsewhere"}), "not active") {
		t.Error("an own folder that is not active reads as active")
	}
}
