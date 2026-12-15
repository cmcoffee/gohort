package browser

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/launcher/flags"

	. "github.com/cmcoffee/gohort/core"
)

// A browser check is told from a page by what it says and how little: the
// check a study page showed, and one in another wording, are checks; a page
// that mentions one, a consent wall (waiting does not get past it) and an
// empty read are not.
func TestABrowserCheckIsToldFromAPage(t *testing.T) {
	checks := []string{
		"Checking your browser before accessing example.test ...\nClick here if you are not automatically redirected after 5 seconds.",
		"example.test\nVerifying you are human. This may take a few seconds.",
	}
	for _, c := range checks {
		if !isBrowserCheck(c) {
			t.Errorf("not taken for a browser check: %q", c)
		}
	}
	article := "How sites tell browsers from scripts\n\n" + strings.Repeat("A site may show a page that says checking your browser while a script runs. ", 12)
	pages := []string{
		article,
		"We use cookies. Accept all to continue.",
		"",
		"   ",
	}
	for _, p := range pages {
		if isBrowserCheck(p) {
			t.Errorf("taken for a browser check: %q", p)
		}
	}
}

// The page a study page showed for its check, which moves on by itself to
// /real once its script has run, and a check that never moves on.
func checkServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/clears":
			w.Write([]byte(`<html><body><p>Checking your browser before accessing example.test ...</p>` +
				`<script>setTimeout(function(){ location.replace('/real') }, 1500)</script></body></html>`))
		case "/stays":
			w.Write([]byte(`<html><body><p>Checking your browser before accessing example.test ...</p></body></html>`))
		default:
			w.Write([]byte(`<html><body><article><h1>Study record</h1><p>Enrollment 120 participants. Primary outcome measured at twelve weeks.</p></article></body></html>`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A page that shows a browser check first is read once the check has
// cleared, not while it still shows: the read came back as the check.
func TestAPageIsReadOnceItsBrowserCheckClears(t *testing.T) {
	b := testBrowser(t)
	srv := checkServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	got, err := renderPage(ctx, b, srv.URL+"/clears", true)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(got.visible, "Enrollment 120 participants") || isBrowserCheck(got.visible) {
		t.Errorf("read before the check cleared: %q", got.visible)
	}
	if got.base == nil || got.base.Path != "/real" {
		t.Errorf("base = %v, want the page the check moved on to", got.base)
	}
}

// A check that never clears is reported as one, so the agent is not handed
// the check as the page. With scripts off nothing is waited for: no check
// could clear.
func TestABrowserCheckThatNeverClearsIsReported(t *testing.T) {
	b := testBrowser(t)
	srv := checkServer(t)
	prev := browserCheckWait
	browserCheckWait = 1500 * time.Millisecond
	t.Cleanup(func() { browserCheckWait = prev })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	start := time.Now()
	if _, err := renderPage(ctx, b, srv.URL+"/stays", true); !errors.Is(err, errBrowserCheck) {
		t.Fatalf("err = %v, want errBrowserCheck", err)
	}
	if took := time.Since(start); took < browserCheckWait {
		t.Errorf("gave up after %s, before the %s wait", took, browserCheckWait)
	}

	// A wait past the render's own budget: a render that waited for the
	// check would end on the budget instead of reading the page. (A
	// scripts-off render takes seconds of its own: its idle wait runs out.)
	browserCheckWait = time.Hour
	got, err := renderPage(ctx, b, srv.URL+"/stays", false)
	if err != nil {
		t.Fatalf("scripts off: %v", err)
	}
	if !isBrowserCheck(got.visible) {
		t.Errorf("scripts off read %q", got.visible)
	}
}

// The window is on by default, since some checks never pass headless. Where
// xvfb-run is missing the browser runs headless instead of failing to start.
func TestTheBrowserRunsInAWindowWhereItCan(t *testing.T) {
	if !TuneBool(tuneBrowserWindowed) {
		t.Fatal("the window setting is off by default")
	}

	t.Setenv("PATH", t.TempDir())
	l, windowed := windowedLauncher(launcher.New())
	if windowed {
		t.Error("windowed with no xvfb-run on PATH")
	}
	if l.Has(flags.XVFB) || l.Get(flags.Headless) != "new" {
		t.Errorf("without xvfb-run the browser is not headless: %v", l.FormatArgs())
	}

	if runtime.GOOS != "linux" {
		return
	}
	dir := t.TempDir()
	fake := filepath.Join(dir, "xvfb-run")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if _, err := exec.LookPath("xvfb-run"); err != nil {
		t.Fatalf("stand-in xvfb-run not found: %v", err)
	}
	l, windowed = windowedLauncher(launcher.New())
	if !windowed {
		t.Error("not windowed with xvfb-run on PATH")
	}
	if l.Has(flags.Headless) {
		t.Errorf("windowed launcher still headless: %v", l.FormatArgs())
	}
}
