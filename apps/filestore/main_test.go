package filestore

import (
	"os"
	"path/filepath"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// packageTunables are the settings every test here starts from. The free-space
// floor is set low so the tests do not depend on how full the disk they run on
// is: with the 10 GB default, a build machine short of space refused the
// tests' own few-byte writes and every pull and upload test failed.
var packageTunables Database

func TestMain(m *testing.M) {
	packageTunables = &DBase{Store: kvlite.MemStore()}
	packageTunables.Set(WebTable, "tune_disk_floor_gb", float64(1))
	SetTunablesDB(packageTunables)
	// Most tests register commands at paths this host does not have
	// (/opt/bin/kb): those resolve to themselves. A path that IS here is
	// resolved for real; command_path_test.go tests the real resolver.
	resolveCommandPath = func(p string) (string, error) {
		if _, err := os.Lstat(p); err != nil && filepath.IsAbs(p) {
			return p, nil
		}
		return resolveOnDisk(p)
	}
	// Store paths are reported resolved (a store root is EvalSymlinks'd), so
	// the tests' temp folders are made under the resolved temp dir: on macOS
	// /var is /private/var, and every comparison of what a command was handed
	// against t.TempDir() read as different. core/pathhold tests that the
	// two spellings are one folder where that matters.
	if real, err := filepath.EvalSymlinks(os.TempDir()); err == nil {
		os.Setenv("TMPDIR", real)
	}
	os.Exit(m.Run())
}

// withTunables runs a test with these settings on top of the package's, and
// puts the package's back afterwards.
func withTunables(t *testing.T, vals map[string]float64) {
	t.Helper()
	db := &DBase{Store: kvlite.MemStore()}
	db.Set(WebTable, "tune_disk_floor_gb", float64(1))
	for k, v := range vals {
		db.Set(WebTable, k, v)
	}
	SetTunablesDB(db)
	t.Cleanup(func() { SetTunablesDB(packageTunables) })
}
