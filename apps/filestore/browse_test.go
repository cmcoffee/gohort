package filestore

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// browseCall runs one request to /api/browse as user ("" signed out; root is
// an administrator, alice is not).
func browseCall(t *testing.T) func(user, method, query, body string) (int, browseAnswer, string) {
	t.Helper()
	adb := &DBase{Store: kvlite.MemStore()}
	adb.Set(AuthTable, "user:alice", AuthUser{Username: "alice"})
	adb.Set(AuthTable, "user:root", AuthUser{Username: "root", Admin: true})
	prev := AuthDB
	AuthDB = func() Database { return adb }
	t.Cleanup(func() { AuthDB = prev })
	app := &FileStoreApp{}
	app.DB = &DBase{Store: kvlite.MemStore()}
	mux := routed(app)
	return func(user, method, query, body string) (int, browseAnswer, string) {
		r := httptest.NewRequest(method, "/api/browse?"+query, strings.NewReader(body))
		if user != "" {
			r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(adb, user)})
		}
		w := httptest.NewRecorder()
		mux(w, r)
		var a browseAnswer
		json.Unmarshal(w.Body.Bytes(), &a)
		return w.Code, a, strings.TrimSpace(w.Body.String())
	}
}

func browseTree(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX paths and modes")
	}
	root := t.TempDir()
	for _, d := range []string{"logs", "Beta", ".hidden"} {
		os.Mkdir(filepath.Join(root, d), 0o755)
	}
	os.WriteFile(filepath.Join(root, "notes.txt"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, "unpack"), []byte("#!/bin/sh\necho usage: unpack FOLDER\n"), 0o755)
	os.Symlink(filepath.Join(root, "unpack"), filepath.Join(root, "unpack-link"))
	return root
}

// Only an administrator browses: this lists the server's folders.
func TestOnlyAnAdministratorBrowsesTheServer(t *testing.T) {
	call := browseCall(t)
	root := browseTree(t)
	q := "path=" + url.QueryEscape(root)
	if code, _, _ := call("", "GET", q, ""); code == http.StatusOK {
		t.Error("signed out, a folder was listed")
	}
	if code, _, _ := call("alice", "GET", q, ""); code != http.StatusForbidden {
		t.Errorf("a user who is not an administrator: %d", code)
	}
	if code, _, _ := call("alice", "POST", "", `{"path":"`+root+`","name":"x"}`); code != http.StatusForbidden {
		t.Errorf("a user made a folder: %d", code)
	}
	if _, err := os.Stat(filepath.Join(root, "x")); err == nil {
		t.Error("the folder was made anyway")
	}
}

// A listing: folders first then files, by name, with what each is; a
// folder picker gets folders only; a file's path, or one not there yet,
// lists the nearest folder that is.
func TestAFolderIsListed(t *testing.T) {
	call := browseCall(t)
	root := browseTree(t)
	code, a, body := call("root", "GET", "path="+url.QueryEscape(root), "")
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	var names []string
	for _, e := range a.Entries {
		names = append(names, e.Name)
	}
	if got := strings.Join(names, ","); got != ".hidden,Beta,logs,notes.txt,unpack,unpack-link" {
		t.Errorf("order: %s", got)
	}
	byName := map[string]browseEntry{}
	for _, e := range a.Entries {
		byName[e.Name] = e
	}
	if !byName["logs"].Dir || byName["notes.txt"].Exec || !byName["unpack"].Exec || byName["unpack-link"].Link != filepath.Join(root, "unpack") || !byName["unpack-link"].Exec {
		t.Errorf("entries: %+v", a.Entries)
	}
	if byName["logs"].Path != filepath.Join(root, "logs") || a.Path != root || a.Parent != filepath.Dir(root) || !a.Writable || !a.CanFind || !a.CanPreview {
		t.Errorf("answer: %+v", a)
	}
	_, folders, _ := call("root", "GET", "mode=folder&path="+url.QueryEscape(root), "")
	for _, e := range folders.Entries {
		if !e.Dir {
			t.Errorf("a folder picker was given a file: %s", e.Name)
		}
	}
	if _, a, _ := call("root", "GET", "path="+url.QueryEscape(filepath.Join(root, "unpack")), ""); a.Path != root {
		t.Errorf("a file's path should list its folder: %q", a.Path)
	}
	if _, a, _ := call("root", "GET", "path="+url.QueryEscape(filepath.Join(root, "logs", "not", "yet")), ""); a.Path != filepath.Join(root, "logs") {
		t.Errorf("a path not there yet should list the nearest folder: %q", a.Path)
	}
	if _, a, _ := call("root", "GET", "", ""); a.Path != "/" || a.Parent != "" {
		t.Errorf("no path lists the root: %q %q", a.Path, a.Parent)
	}
	if code, _, _ := call("root", "GET", "path=relative/dir", ""); code != http.StatusBadRequest {
		t.Errorf("a relative path: %d", code)
	}
}

// New folder makes one empty folder in a writable folder, and nowhere the
// system keeps its own.
func TestNewFolderMakesOneFolder(t *testing.T) {
	call := browseCall(t)
	root := browseTree(t)
	code, _, body := call("root", "POST", "", `{"path":"`+root+`","name":"incoming"}`)
	if code != http.StatusOK || !strings.Contains(body, filepath.Join(root, "incoming")) {
		t.Fatalf("%d %s", code, body)
	}
	if fi, err := os.Stat(filepath.Join(root, "incoming")); err != nil || !fi.IsDir() {
		t.Fatal("the folder was not made")
	}
	for _, bad := range []string{`{"path":"` + root + `","name":"incoming"}`, `{"path":"` + root + `","name":"a/b"}`, `{"path":"` + root + `","name":".."}`,
		`{"path":"` + root + `","name":""}`, `{"path":"relative","name":"x"}`, `{"path":"` + filepath.Join(root, "nope") + `","name":"x"}`} {
		if code, _, _ := call("root", "POST", "", bad); code != http.StatusBadRequest {
			t.Errorf("%s: %d", bad, code)
		}
	}
	os.Symlink("/etc", filepath.Join(root, "etc-link"))
	for _, sys := range []string{"/", "/etc", "/usr/local", filepath.Join(root, "etc-link")} {
		if code, _, _ := call("root", "POST", "", `{"path":"`+sys+`","name":"gohort-test-never"}`); code != http.StatusForbidden {
			t.Errorf("%s: %d", sys, code)
		}
	}
	locked := filepath.Join(root, "locked")
	os.Mkdir(locked, 0o555)
	if os.Geteuid() != 0 {
		if code, _, _ := call("root", "POST", "", `{"path":"`+locked+`","name":"x"}`); code != http.StatusForbidden {
			t.Errorf("a folder the server cannot write: %d", code)
		}
	}
	if inSystemDir(root) {
		t.Error("a temp folder read as a system place")
	}
}

// Finding a program: names holding the words, programs only, an exact
// name first; and what one prints for --help.
func TestAProgramIsFoundByName(t *testing.T) {
	root := browseTree(t)
	other := t.TempDir()
	os.WriteFile(filepath.Join(other, "unpacker"), []byte("#!/bin/sh\n"), 0o755)
	os.WriteFile(filepath.Join(other, "unpack.txt"), []byte(""), 0o644)
	os.Mkdir(filepath.Join(other, "unpack-dir"), 0o755)
	a := findIn([]string{other, root}, "UNPACK")
	var got []string
	for _, e := range a.Entries {
		got = append(got, e.Path)
	}
	want := strings.Join([]string{filepath.Join(root, "unpack"), filepath.Join(root, "unpack-link"), filepath.Join(other, "unpacker")}, ",")
	if strings.Join(got, ",") != want {
		t.Errorf("found %v, want %s", got, want)
	}
	if a := findIn([]string{root, root}, "unpack"); len(a.Entries) != 2 {
		t.Errorf("a folder searched twice listed a program twice: %+v", a.Entries)
	}
	if dirs := browseFindDirs(); len(dirs) == 0 {
		t.Error("no folders to search")
	}

	call := browseCall(t)
	t.Setenv("PATH", other)
	if _, a, _ := call("root", "GET", "find=unpacker", ""); len(a.Entries) == 0 || a.Entries[0].Path != filepath.Join(other, "unpacker") {
		t.Errorf("find over the route: %+v", a.Entries)
	}
	if _, a, _ := call("root", "GET", "preview="+url.QueryEscape(filepath.Join(root, "unpack")), ""); a.Text == "" {
		t.Error("the preview said nothing")
	}
	if code, _, _ := call("root", "GET", "preview=unpack", ""); code != http.StatusBadRequest {
		t.Errorf("a preview of a bare name: %d", code)
	}
}
