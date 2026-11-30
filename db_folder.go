package main

// The databases live in data_dir/db, the per-app files in data_dir/db/apps
// (docs/design/data-db-folder.md). An install from before keeps them at the
// top of data_dir; the first start of this version moves them, once, by
// rename, and leaves a link at each old path so an older binary still finds
// them.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// dbLayout is where this start opens its database files.
type dbLayout struct {
	dir  string // gohort.db, and the stores whose setting is unset
	apps string // the per-app files (OpenAppDB)
}

// mainFile is the deployment's own database.
func (l dbLayout) mainFile() string { return filepath.Join(l.dir, APPNAME+".db") }

// appFile is one per-app file, by the name OpenAppDB is asked for.
func (l dbLayout) appFile(name string) string {
	return filepath.Join(l.apps, APPNAME+"_"+name+".db")
}

// storeFiles are the stores that move with gohort.db when their own setting
// is unset: [paths] vector_dir, repo_dir and bundle_dir.
var storeFiles = []struct{ setting, file string }{
	{"vector_dir", APPNAME + "_vectors.db"},
	{"repo_dir", APPNAME + "_repos.db"},
	{"bundle_dir", APPNAME + "_bundles.db"},
}

// dbRelocation is the once-only move into data_dir/db.
type dbRelocation struct {
	dataDir string
	// set reports whether a [paths] store setting is set; a store whose
	// setting is set stays where the setting puts it and is not moved.
	set func(setting string) bool
	// link makes a symbolic link (os.Symlink); a test stands in for a system
	// that refuses one.
	link func(target, name string) error
	// note logs a line.
	note func(vars ...interface{})
}

// dbMove is one file to move. via is set for a link someone else made at the
// old path: the real file it points at (absolute), which stays where it is
// and is linked to from the new path instead of moved.
type dbMove struct{ from, to, target, via string }

// run moves what the old layout has into db/ and says where to open
// everything. A rename that fails is an error: gohort must not start without
// its database and must not copy one. Where no link can be made the old
// layout is kept, so an older binary run here later still finds its files.
func (r dbRelocation) run() (dbLayout, error) {
	l := dbLayout{dir: filepath.Join(r.dataDir, "db"), apps: filepath.Join(r.dataDir, "db", "apps")}
	moves, err := r.plan(l)
	if err != nil {
		return l, err
	}
	if len(moves) == 0 {
		return l, r.ensure(l)
	}
	if err := r.ensure(l); err != nil {
		return l, err
	}
	if why := r.canLink(l); why != nil {
		r.note("Databases stay at the top of %s: no link can be made here (%v), and without one an older version would start empty.", r.dataDir, why)
		return dbLayout{dir: r.dataDir, apps: r.dataDir}, nil
	}
	for _, m := range moves {
		if m.via != "" {
			if err := r.carryLink(m); err != nil {
				return l, err
			}
			continue
		}
		if err := os.Rename(m.from, m.to); err != nil {
			return l, fmt.Errorf("could not move %s to %s (%v): gohort does not copy a database, so move it there yourself (same disk), or point [paths] data_dir at where it is", m.from, m.to, err)
		}
		if err := r.link(m.target, m.from); err != nil {
			if back := os.Rename(m.to, m.from); back != nil {
				return l, fmt.Errorf("moved %s to %s but could not leave a link at the old path (%v), nor move it back (%v)", m.from, m.to, err, back)
			}
			return l, fmt.Errorf("could not leave a link at %s after moving it (%v); it was moved back", m.from, err)
		}
		r.note("Moved %s to %s (a link stays at the old path).", m.from, m.to)
	}
	return l, nil
}

// carryLink brings a link someone else made at the old path into the new
// layout: a link at the new path to the real file, then the old path's link
// pointed at the new path, as a move leaves it. The real file is not touched.
// If the old link cannot be replaced, the new one is taken away again.
func (r dbRelocation) carryLink(m dbMove) error {
	old, err := os.Readlink(m.from)
	if err != nil {
		return fmt.Errorf("could not read the link at %s (%v)", m.from, err)
	}
	if err := os.Symlink(m.via, m.to); err != nil {
		return fmt.Errorf("could not link %s to %s (%v): %s is a link to it, and gohort does not open an empty database in its place", m.to, m.via, err, m.from)
	}
	if err := os.Remove(m.from); err != nil {
		os.Remove(m.to)
		return fmt.Errorf("could not replace the link at %s (%v); it is left as it was", m.from, err)
	}
	if err := r.link(m.target, m.from); err != nil {
		os.Remove(m.to)
		if back := os.Symlink(old, m.from); back != nil {
			return fmt.Errorf("could not re-point the link at %s (%v), nor put it back to %s (%v)", m.from, err, old, back)
		}
		return fmt.Errorf("could not re-point the link at %s (%v); it was put back to %s", m.from, err, old)
	}
	r.note("Linked %s to %s, where the link at %s pointed (the file was not moved).", m.to, m.via, m.from)
	return nil
}

// plan lists the files at their old paths that move, and only when nothing is
// at the new path. A regular file moves. A link this already made (to the new
// path) is skipped. A link someone else made, to a file kept elsewhere, is
// carried: the file stays and the new path links to it (carryLink). A link
// that leads nowhere stops the start, since opening the new path would make
// an empty database in place of one that has gone missing. A file at both is
// left alone with a warning: the new one is opened.
func (r dbRelocation) plan(l dbLayout) ([]dbMove, error) {
	var moves []dbMove
	var bad []string
	add := func(name, toDir, target string) {
		from, to := filepath.Join(r.dataDir, name), filepath.Join(toDir, name)
		fi, err := os.Lstat(from)
		if err != nil {
			return
		}
		via := ""
		switch {
		case fi.Mode().IsRegular():
		case fi.Mode()&os.ModeSymlink != 0:
			dest, err := os.Readlink(from)
			if err != nil {
				bad = append(bad, fmt.Sprintf("%s is a link that cannot be read (%v)", from, err))
				return
			}
			if !filepath.IsAbs(dest) {
				dest = filepath.Join(filepath.Dir(from), dest)
			}
			dest = filepath.Clean(dest)
			if dest == filepath.Clean(to) {
				return // a link this made: already moved
			}
			if _, err := os.Stat(dest); err != nil {
				if _, inNew := os.Lstat(to); inNew == nil {
					r.note("%s is a link to %s, which is not there, and %s is: opening %s.", from, dest, to, to)
					return
				}
				bad = append(bad, fmt.Sprintf("%s is a link to %s, which is not there", from, dest))
				return
			}
			via = dest
		default:
			return
		}
		if _, err := os.Lstat(to); err == nil {
			r.note("Both %s and %s are present: opening %s and leaving the other alone. Remove whichever is stale.", from, to, to)
			return
		}
		moves = append(moves, dbMove{from: from, to: to, target: target, via: via})
	}
	add(APPNAME+".db", l.dir, filepath.Join("db", APPNAME+".db"))
	stores := map[string]bool{}
	for _, s := range storeFiles {
		stores[s.file] = true
		if !r.set(s.setting) {
			add(s.file, l.dir, filepath.Join("db", s.file))
		}
	}
	// Every other gohort_*.db at the top is a per-app file.
	names, _ := filepath.Glob(filepath.Join(r.dataDir, APPNAME+"_*.db"))
	for _, p := range names {
		if n := filepath.Base(p); !stores[n] {
			add(n, l.apps, filepath.Join("db", "apps", n))
		}
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("%s: gohort does not open an empty database in place of one that is missing. Point the link at the database, or remove it to start empty", strings.Join(bad, "; "))
	}
	return moves, nil
}

// ensure makes the two folders.
func (r dbRelocation) ensure(l dbLayout) error {
	if err := os.MkdirAll(l.apps, 0o755); err != nil {
		return fmt.Errorf("could not make %s: %w", l.apps, err)
	}
	return nil
}

// canLink tries one link in db/ and takes it away again.
func (r dbRelocation) canLink(l dbLayout) error {
	probe := filepath.Join(l.dir, ".link-check")
	os.Remove(probe)
	if err := r.link(".", probe); err != nil {
		return err
	}
	os.Remove(probe)
	return nil
}

// removeAppFile deletes one per-app file and the link left at its old path.
// The handle is closed first (core); a file never made is not an error.
func (l dbLayout) removeAppFile(dataDir, name string) error {
	file := l.appFile(name)
	var errs []string
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err.Error())
	}
	if old := filepath.Join(dataDir, APPNAME+"_"+name+".db"); old != file {
		if fi, err := os.Lstat(old); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			if err := os.Remove(old); err != nil {
				errs = append(errs, err.Error())
			}
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}
