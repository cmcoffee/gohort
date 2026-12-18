package main

import (
	"slices"
	"testing"
	"time"

	"github.com/cmcoffee/gohort/gohort-desktop/core"
	"github.com/cmcoffee/gohort/gohort-desktop/wsbridge"
)

// "Approve every tool call" and a tool's "Always allow" cover calls to tools
// already on this computer. An install is new code the server pushes, so the
// viewer asks every time, and an "always" answer to one is not kept.
func TestTheViewerAsksForEveryInstall(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	install := wsbridge.InstallConsentPrefix + "weather"
	if err := core.WriteBridgeConfig(core.BridgeConfig{AutoApprove: true, AllowedTools: []string{install}}); err != nil {
		t.Fatal(err)
	}
	s := newApprovalStore(nil)
	if !s.Request(ApprovalRequest{ID: "1", Name: "read_file"}, func(ApprovalRequest) { t.Error("a tool call was asked about with approve-all on") }) {
		t.Error("approve-all did not approve a tool call")
	}
	asked := make(chan string, 1)
	got := s.Request(ApprovalRequest{ID: "2", Name: install}, func(r ApprovalRequest) {
		asked <- r.ID
		go s.Resolve(r.ID, true, true)
	})
	select {
	case <-asked:
	case <-time.After(time.Second):
		t.Fatal("an install was approved without asking")
	}
	if !got {
		t.Error("an allowed install was refused")
	}
	core.WriteBridgeConfig(core.BridgeConfig{})
	s.Request(ApprovalRequest{ID: "3", Name: install}, func(r ApprovalRequest) { go s.Resolve(r.ID, true, true) })
	if slices.Contains(core.ReadBridgeConfig().AllowedTools, install) {
		t.Error("an always-allow on an install was kept")
	}
}
