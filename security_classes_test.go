package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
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
//
// A function is checked when it names a workspace in any of the ways the code
// has: resolving a path in one, or taking the folder (EnsureWorkspaceDir, a
// session's WorkspaceDir, a turn's or agent's workspace). Checking only the
// first let the Builder hand-off read through a link the agent made in its
// folder to any file on the machine (0.9.1443).
func TestWorkspacePathsAreUsedThroughSafefile(t *testing.T) {
	// Functions that name a workspace and also use os on paths that are not
	// in one.
	notWorkspace := map[string]string{
		"core/service/media.go: func (t *musicTool) RunWithSession":             "os calls are on the connector's own temp file",
		"core/service/media_tool.go: func (t *mediaTool) RunWithSession":        "os calls are on the connector's own temp files",
		"tools/temptool/dispatch.go: func (sd *shellDispatch) prepareWorkspace": "a fresh run folder of the server's, before any script runs in it",
		"core/peer_images.go: func HandlePeerImageRender":                       "reads and removes the file the image backend just rendered, a path of the server's",
		"tools/imagefetch/image_generate.go: func saveImageResultRef":           "reads and removes the file the image backend just rendered, a path of the server's",
		"core/workspace.go: func EnsureWorkspaceDir":                            "makes the workspace folder itself, under the server's workspaces root",
		"core/workspace_agent.go: func EnsureAgentWorkspaceDir":                 "makes the workspace folder itself, under the server's workspaces root",
		"core/workspace_managed.go: func ManagedWorkspaceDir":                   "makes the workspace folder itself, under the server's workspaces root",
		"core/workspace_managed.go: func DeleteManagedWorkspace":                "removes the whole workspace folder, by the path the server computes for it",
	}
	plain := regexp.MustCompile(`\bos\.(WriteFile|Create|OpenFile|Open|ReadFile|Remove|RemoveAll|Rename|MkdirAll|Mkdir|Symlink|Link|Chmod|Truncate)\(`)
	fnStart := regexp.MustCompile(`(?m)^func `)
	wsMark := regexp.MustCompile(`ResolveWorkspacePath\(|Ensure(Agent|Session)?Workspace(Dir)?\(|ManagedWorkspaceDir\(|\.WorkspaceDir\b|\b(turn|agent|family|delegated|Inherited)Workspace\(`)
	seen := map[string]bool{}
	serverSources(t, false, func(path, src string) {
		if strings.HasPrefix(path, "core/safefile/") || !wsMark.MatchString(src) {
			return
		}
		starts := fnStart.FindAllStringIndex(src, -1)
		for i, s := range starts {
			end := len(src)
			if i+1 < len(starts) {
				end = starts[i+1][0]
			}
			fn := src[s[0]:end]
			if !wsMark.MatchString(fn) {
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

// An app's chat send takes what a chat send takes (64 MB, orchestrate's own
// cap): a handler that reads the body before passing it on, to find the
// editor or the open document, once capped it at 16 MB, so a large photo
// went through in chat and was refused there.
func TestAppChatSendsTakeWhatChatTakes(t *testing.T) {
	const chat = 64 << 20
	lit := func(e ast.Expr) (int64, bool) {
		b, ok := e.(*ast.BasicLit)
		if !ok || b.Kind != token.INT {
			return 0, false
		}
		n, err := strconv.ParseInt(b.Value, 0, 64)
		return n, err == nil
	}
	size := func(e ast.Expr) (int64, bool) {
		if n, ok := lit(e); ok {
			return n, true
		}
		if b, ok := e.(*ast.BinaryExpr); ok && b.Op == token.SHL {
			x, ok1 := lit(b.X)
			y, ok2 := lit(b.Y)
			return x << y, ok1 && ok2
		}
		return 0, false
	}
	checked := 0
	serverSources(t, false, func(path, src string) {
		if !strings.Contains(src, "PublicHandleSend") || !strings.Contains(src, "MaxBytesReader") {
			return
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			sends := false
			var caps []ast.Expr
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				c, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if sel, ok := c.Fun.(*ast.SelectorExpr); ok {
					switch {
					case strings.HasPrefix(sel.Sel.Name, "PublicHandleSend"):
						sends = true
					case sel.Sel.Name == "MaxBytesReader" && len(c.Args) == 3:
						caps = append(caps, c.Args[2])
					}
				}
				return true
			})
			if !sends {
				continue
			}
			for _, e := range caps {
				checked++
				if n, ok := size(e); !ok || n < chat {
					t.Errorf("%s %s caps its chat send below chat's 64 MB (or not as a number this test reads)", path, fn.Name.Name)
				}
			}
		}
	})
	if checked < 2 {
		t.Errorf("found %d capped chat sends; CodeWriter's and co-author's are two", checked)
	}
}

// Every connection to a remote MCP server names the client it dials through,
// which checks the address actually dialled (MCPServerConfig.httpClient, the
// personal servers' own). Left out, the MCP client falls back to a bare
// http.Client with no check at all: a draft connector's test reached the
// machine gohort runs on and the cloud metadata address (0.9.1444).
func TestEveryMCPConnectionNamesACheckedClient(t *testing.T) {
	opts := regexp.MustCompile(`mcpclient\.HTTPOptions\{`)
	found := 0
	serverSources(t, false, func(path, src string) {
		for _, at := range opts.FindAllStringIndex(src, -1) {
			found++
			end := strings.Index(src[at[1]:], "}")
			if end < 0 || !strings.Contains(src[at[1]:at[1]+end], "Client:") {
				t.Errorf("%s:%d: an MCP connection with no Client: it dials with no check on where", path, strings.Count(src[:at[0]], "\n")+1)
			}
		}
	})
	if found < 3 {
		t.Errorf("found %d MCP connections, expected at least 3: has the client moved?", found)
	}
}

// Every HTTP server bounds how long a request's header may take to arrive:
// without it, a connection that sends its header a byte at a time is held
// open for good (Slowloris; gosec G112). The desktop app's local server had
// none (0.9.1445). http.ListenAndServe builds a server with no timeouts, so it
// appears only where listed.
func TestEveryHTTPServerBoundsItsHeaderWait(t *testing.T) {
	bare := map[string]string{
		"private/blogger/blogger.go": "the command-line --web mode, run by hand on the operator's machine",
		"private/debate/web.go":      "the command-line --web mode, run by hand on the operator's machine",
		"private/research/web.go":    "the command-line --web mode, run by hand on the operator's machine",
	}
	lit := regexp.MustCompile(`&?http\.Server\{`)
	found, seen := 0, map[string]bool{}
	serverSources(t, true, func(path, src string) {
		for _, at := range lit.FindAllStringIndex(src, -1) {
			found++
			end := strings.Index(src[at[1]:], "\n}")
			if close := strings.Index(src[at[1]:], "}\n"); end < 0 || (close >= 0 && close < end) {
				end = close
			}
			if end < 0 || !strings.Contains(src[at[1]:at[1]+end], "ReadHeaderTimeout") {
				t.Errorf("%s:%d: an http.Server with no ReadHeaderTimeout", path, strings.Count(src[:at[0]], "\n")+1)
			}
		}
		if strings.Contains(src, "http.ListenAndServe(") || strings.Contains(src, "http.ListenAndServeTLS(") {
			if _, ok := bare[path]; !ok {
				t.Errorf("%s: http.ListenAndServe builds a server with no timeouts: make an http.Server with ReadHeaderTimeout", path)
			}
			seen[path] = true
		}
	})
	if found < 4 {
		t.Errorf("found %d http.Server literals, expected at least 4: has the check stopped seeing them?", found)
	}
	if _, err := os.Stat("private/"); err == nil {
		for p := range bare {
			if !seen[p] {
				t.Errorf("%s no longer needs its exception: take it off the list", p)
			}
		}
	}
}

// An app folder is in a workspace the agent's shell writes, so everything the
// server reads or writes in one goes through the folder's root (safefile's
// ...In forms): a link planted in it otherwise put any file the server can
// read into a collection or a tool's script (0.9.1446), or had a copy write
// through it. The folder code names its folder in the function's name; the
// few readers that do not are listed by name.
func TestAppFoldersAreReadThroughTheirRoot(t *testing.T) {
	serverMade := map[string]string{
		"func appFoldersIn":       "lists the workspace's folder names; reads no file in one",
		"func writeAppRepoFolder": "the app's history repository, in the server's data, and a stage it made itself",
		"func appFolderFiles":     "a temporary folder it made itself and wrote from the app's record",
		"func ownedFolderFrom":    "a temporary folder it made itself and wrote from the draft",
		"func appVersionFolder":   "a temporary folder it made itself and wrote from the version",
	}
	alsoReaders := map[string]bool{"func readCollectionSeeds": true, "func readAppToolScript": true}
	plain := regexp.MustCompile(`\bos\.(ReadFile|ReadDir|Open|OpenFile|WriteFile|Create)\(`)
	fnStart := regexp.MustCompile(`(?m)^func `)
	folderFn := regexp.MustCompile(`(?i)^func (\([^)]*\) )?\w*folder`)
	found, seen := 0, map[string]bool{}
	serverSources(t, false, func(path, src string) {
		if !strings.HasPrefix(path, "apps/orchestrate/") {
			return
		}
		starts := fnStart.FindAllStringIndex(src, -1)
		for i, s := range starts {
			end := len(src)
			if i+1 < len(starts) {
				end = starts[i+1][0]
			}
			fn := src[s[0]:end]
			name := funcHeader(fn)
			if !folderFn.MatchString(name) && !alsoReaders[name] {
				continue
			}
			found++
			m := plain.FindStringIndex(fn)
			if m == nil {
				continue
			}
			if _, ok := serverMade[name]; ok {
				seen[name] = true
				continue
			}
			line := strings.Count(src[:s[0]+m[0]], "\n") + 1
			t.Errorf("%s:%d: %s uses os.%s in an app folder: use safefile's ...In form with the folder as its root, or add the function here if the folder is one the server made itself",
				path, line, name, plain.FindStringSubmatch(fn[m[0]:])[1])
		}
	})
	if found < 20 {
		t.Errorf("found %d app folder functions, expected at least 20: has the check stopped seeing them?", found)
	}
	for name := range serverMade {
		if !seen[name] {
			t.Errorf("%s no longer needs its exception: take it off the list", name)
		}
	}
}
