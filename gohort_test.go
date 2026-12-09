package main

import "testing"

// serveParse runs the serve sub-command's flag handling over args, after
// the top-level parse has left global as it is, and returns the bind address.
func serveParse(t *testing.T, args ...string) string {
	t.Helper()
	fs, _, err := parseServe(args)
	if err != nil {
		t.Fatal(err)
	}
	if rest := fs.Args(); len(rest) > 0 {
		return rest[0]
	}
	return ""
}

// restoreModifiers puts global's modifiers back as they were when the test ends.
func restoreModifiers(t *testing.T) {
	prev := currentModifiers()
	t.Cleanup(func() {
		global.single_thread, global.debug, global.snoop, global.trace, global.cfg_path =
			prev.serial, prev.debug, prev.snoop, prev.trace, prev.config
	})
}

// A modifier given before `serve` survives the serve sub-command's own
// parse: `gohort --config dev.ini serve` used to run on the ini beside the
// binary, its --config wiped when serve registered the flags again. One
// given after `serve` still wins.
func TestModifiersGivenBeforeServeSurviveIt(t *testing.T) {
	restoreModifiers(t)

	global.cfg_path, global.debug, global.trace = "/etc/gohort/dev.ini", true, false
	if addr := serveParse(t, "127.0.0.1:18181"); addr != "127.0.0.1:18181" {
		t.Errorf("the bind address read as %q", addr)
	}
	if global.cfg_path != "/etc/gohort/dev.ini" || !global.debug || global.trace {
		t.Errorf("before serve: config %q debug %v trace %v", global.cfg_path, global.debug, global.trace)
	}

	global.cfg_path, global.debug = "/etc/gohort/dev.ini", false
	if addr := serveParse(t, "--config", "/etc/gohort/other.ini", "--trace", ":8080"); addr != ":8080" {
		t.Errorf("the bind address read as %q", addr)
	}
	if global.cfg_path != "/etc/gohort/other.ini" || !global.trace || global.debug {
		t.Errorf("after serve: config %q trace %v debug %v", global.cfg_path, global.trace, global.debug)
	}
}

// Serve's own flags are read wherever they sit around the bind address.
func TestServeReadsItsOwnFlags(t *testing.T) {
	restoreModifiers(t)
	fs, so, err := parseServe([]string{":9090", "--tls", "--max_concurrent", "3"})
	if err != nil {
		t.Fatal(err)
	}
	if *so.max_concurrent != 3 || !*so.tls_self || *so.tls_cert != "" || len(fs.Args()) != 1 || fs.Args()[0] != ":9090" {
		t.Errorf("max_concurrent %d tls %v cert %q args %q", *so.max_concurrent, *so.tls_self, *so.tls_cert, fs.Args())
	}
}
