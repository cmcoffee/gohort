package core

import (
	"sync"
	"testing"
)

// A session's owner is set while the live list is being read from another
// goroutine (an agent loop tags its row as the ribbon refreshes). The write
// takes the map's lock the reader holds; unlocked, the race detector caught
// it (go test -race).
func TestSettingAnOwnerDoesNotRaceTheLiveList(t *testing.T) {
	m := NewLiveSessionMap[struct{}](0)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			m.Register("s", "label", func() {}).SetOwner("alice")
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			m.ActiveSessions()
		}
	}()
	wg.Wait()
	if owner, ok := m.OwnerOf("s"); !ok || owner != "alice" {
		t.Errorf("owner %q %v", owner, ok)
	}
}
