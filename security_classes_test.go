package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Guards for the kinds of hole an outside review found one of each of
// (0.9.1428-1432). Each fix closed one place; these keep the kind from coming
// back anywhere, since the same mistake written a second time is the usual
// way a closed hole reopens.

// serverSources calls fn with every non-test Go file under the server's trees,
// and the desktop app's when desktop is set. private/ is a link to another
// checkout, absent from a clean clone, so it is walked through its trailing
// slash when it is there.
func serverSources(t *testing.T, desktop bool, fn func(path, src string)) {
	t.Helper()
	roots := []string{"apps", "core", "tools", "private/"}
	if desktop {
		roots = append(roots, "gohort-desktop")
	}
	for _, root := range roots {
		if _, err := os.Stat(root); err != nil {
			continue
		}
		filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			src, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			fn(filepath.ToSlash(path), string(src))
			return nil
		})
	}
}

// Certificate checks are turned off only where something decides to: a
// credential's own setting, the page check of gohort's own loopback page,
// and a page fetch from a private address or an excepted site. fetch_url's
// reader once set InsecureSkipVerify on every connection, the public
// internet included.
func TestCertificateChecksAreOffOnlyWhereSomethingDecides(t *testing.T) {
	allowed := map[string]string{
		"core/secure_api.go":           "skipVerify: a credential's Allow self-signed setting, for its own host",
		"core/secure_fields.go":        "InsecureSkipVerify: cc.c.InsecureSkipTLS, the same setting",
		"tools/browser/pagecheck.go":   "the dashboard's own loopback certificate, on that page's session only",
		"tools/websearch/websearch.go": "certSkipped: a private address or an administrator's exception",
		// One app calling another in this same process (NewInternalRequest:
		// this process's own listener, the local certificate it serves).
		"private/blogger/autoblog_scheduler.go": "internalClient, for NewInternalRequest only",
		"private/blogger/chat_endpoints.go":     "loopbackClient, for NewInternalRequest only",
		"private/research/web.go":               "bloggerInternalClient, for NewInternalRequest only",
	}
	off := regexp.MustCompile(`InsecureSkipVerify|IgnoreCertificateErrors|ignore-certificate-errors`)
	seen := map[string]bool{}
	serverSources(t, true, func(path, src string) {
		if !off.MatchString(src) {
			return
		}
		seen[path] = true
		if _, ok := allowed[path]; !ok {
			t.Errorf("%s turns certificate checks off: make it depend on a setting or the address, and add it here with the reason", path)
		}
	})
	_, havePrivate := os.Stat("private/")
	for path := range allowed {
		if strings.HasPrefix(path, "private/") && havePrivate != nil {
			continue // not in a clean clone
		}
		if !seen[path] {
			t.Errorf("%s no longer turns checks off: take it off this list", path)
		}
	}
	if src, err := os.ReadFile("tools/websearch/websearch.go"); err == nil && !strings.Contains(string(src), "InsecureSkipVerify: certSkipped(") {
		t.Error("the page fetch no longer decides per address and site")
	}
}

// Every cookie the server sets is HttpOnly, SameSite and Secure over HTTPS,
// the way the session cookie decides it: a TLS-terminating proxy that says
// so counts. Clearing one sends the same attributes. Logout cleared the
// session cookie with neither, and two cookies decided Secure by r.TLS
// alone, which is never set behind such a proxy.
func TestCookiesCarryTheirAttributes(t *testing.T) {
	set := regexp.MustCompile(`http\.SetCookie\(\s*w,\s*&http\.Cookie\{`)
	secure := regexp.MustCompile(`Secure:\s*(requestIsHTTPS|previewHTTPS)\(r\)`)
	serverSources(t, false, func(path, src string) {
		for _, at := range set.FindAllStringIndex(src, -1) {
			body := literalBody(src, at[1])
			line := strings.Count(src[:at[0]], "\n") + 1
			for _, want := range []string{"HttpOnly: true", "SameSite:"} {
				if !regexp.MustCompile(strings.ReplaceAll(regexp.QuoteMeta(want), " ", `\s*`)).MatchString(body) {
					t.Errorf("%s:%d: a cookie without %s", path, line, want)
				}
			}
			if !secure.MatchString(body) {
				t.Errorf("%s:%d: a cookie whose Secure is not decided by requestIsHTTPS (behind an HTTPS proxy, r.TLS is nil)", path, line)
			}
		}
	})
}

// A path in a workspace is opened, made or removed through safefile, which
// walks it from the workspace a step at a time. ResolveWorkspacePath refuses
// a link that is there when it looks, but a script running in the workspace
// can swap a folder for one after, and a plain os call then follows it out
// with the server's own access.
func TestWorkspacePathsAreUsedThroughSafefile(t *testing.T) {
	// Functions that resolve a workspace path and also use os on paths that
	// are not in a workspace.
	notWorkspace := map[string]string{
		"core/service/media.go: func (t *musicTool) RunWithSession":             "os calls are on the connector's own temp file",
		"core/service/media_tool.go: func (t *mediaTool) RunWithSession":        "os calls are on the connector's own temp files",
		"tools/temptool/dispatch.go: func (sd *shellDispatch) prepareWorkspace": "a fresh run folder of the server's, before any script runs in it",
	}
	plain := regexp.MustCompile(`\bos\.(WriteFile|Create|OpenFile|Open|ReadFile|Remove|RemoveAll|Rename|MkdirAll|Mkdir|Symlink|Link|Chmod|Truncate)\(`)
	fnStart := regexp.MustCompile(`(?m)^func `)
	seen := map[string]bool{}
	serverSources(t, false, func(path, src string) {
		if strings.HasPrefix(path, "core/safefile/") || !strings.Contains(src, "ResolveWorkspacePath(") {
			return
		}
		starts := fnStart.FindAllStringIndex(src, -1)
		for i, s := range starts {
			end := len(src)
			if i+1 < len(starts) {
				end = starts[i+1][0]
			}
			fn := src[s[0]:end]
			if !strings.Contains(fn, "ResolveWorkspacePath(") {
				continue
			}
			m := plain.FindStringIndex(fn)
			if m == nil {
				continue
			}
			name := path + ": " + funcHeader(fn)
			if _, ok := notWorkspace[name]; ok {
				seen[name] = true
				continue
			}
			line := strings.Count(src[:s[0]+m[0]], "\n") + 1
			t.Errorf("%s:%d: %s resolves a workspace path and uses os.%s: use safefile's ...In form, or add the function here if its os calls are not on workspace paths",
				path, line, name, plain.FindStringSubmatch(fn[m[0]:])[1])
		}
	})
	for name := range notWorkspace {
		if !seen[name] {
			t.Errorf("%s no longer needs its exception: take it off the list", name)
		}
	}
}

// funcHeader is a function's declaration up to its parameters:
// "func (t *T) Name" or "func name".
func funcHeader(fn string) string {
	line := strings.SplitN(fn, "\n", 2)[0]
	from := 0
	if strings.HasPrefix(line, "func (") {
		from = strings.Index(line, ")") + 1
	}
	if i := strings.Index(line[from:], "("); i >= 0 {
		return strings.TrimSpace(line[:from+i])
	}
	return line
}

// Every dialog built by hand takes its layer from the framework's one
// counter (uiNextModalZ) and gives it back (uiReleaseModalZ). One pinned at
// its stylesheet's z-index opened level with a dialog already open, or under
// it, and Escape in either closed both (Servitor's, 0.9.1427, then five more).
// Not a security class: the same kind of sweep, for the same reason.
func TestHandBuiltDialogsShareTheLayerCounter(t *testing.T) {
	overlay := regexp.MustCompile(`(className\s*=\s*|class:\s*)['"]([\w -]*-overlay)\b[\w -]*['"]`)
	check := func(path, src string) {
		at := overlay.FindAllStringSubmatchIndex(src, -1)
		for _, m := range at {
			end := m[1] + 1500
			if end > len(src) {
				end = len(src)
			}
			if !strings.Contains(src[m[0]:end], "uiNextModalZ") {
				t.Errorf("%s:%d: the dialog %q does not take a layer from uiNextModalZ", path, strings.Count(src[:m[0]], "\n")+1, src[m[4]:m[5]])
			}
		}
		if len(at) > 0 && !strings.Contains(src, "uiReleaseModalZ") {
			t.Errorf("%s: dialogs take layers and never give them back (uiReleaseModalZ)", path)
		}
	}
	serverSources(t, false, check)
	for _, root := range []string{"apps", "core", "private/"} {
		filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !(strings.HasSuffix(path, ".js") || strings.HasSuffix(path, ".html")) {
				return nil
			}
			src, err := os.ReadFile(path)
			if err == nil {
				check(filepath.ToSlash(path), string(src))
			}
			return nil
		})
	}
}
