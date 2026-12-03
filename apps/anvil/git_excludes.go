package anvil

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The person's global ignore list, for git in the sandbox.
//
// git run in the sandbox cannot open the person's home, so it never read
// their global ignore file (core.excludesFile, or ~/.config/git/ignore).
// Everything that file leaves out, a .DS_Store or an editor's swap files,
// came back as untracked, and a project committed in full still showed
// changes that never went away. git on the server read the same file and
// said otherwise.
//
// So the server reads it and leaves a copy where the sandbox may open it,
// and sandboxed git is pointed at the copy. A copy rather than the file
// itself, so the sandbox is given one list of patterns and not a path into
// the person's home of whatever their config names.

// globalExcludesMax bounds the copy: an ignore list is a few lines.
const globalExcludesMax = 256 << 10

// globalExcludesTTL is how long a found copy stands before the file is read
// again, so an edit to it is seen without git status paying for a read and a
// git config on every refresh.
const globalExcludesTTL = time.Minute

var globalExcludes struct {
	sync.Mutex
	checked time.Time
	copy    string // the copy's path, or "" when the person has no list
}

// sandboxGitArgs is a sandboxed git command's arguments, with gitSafety, and
// the paths it must reach: the copy of the person's global ignore list when
// they keep one.
func sandboxGitArgs(args []string) (full, reach []string) {
	full = append([]string(nil), gitSafety...)
	if p := globalExcludesCopy(); p != "" {
		full = append(full, "-c", "core.excludesFile="+p)
		reach = []string{p}
	}
	return append(full, args...), reach
}

// globalExcludesCopy is the path of a copy of the person's global ignore
// list, refreshed when older than globalExcludesTTL; "" when they keep none
// or it cannot be read.
func globalExcludesCopy() string {
	globalExcludes.Lock()
	defer globalExcludes.Unlock()
	if !globalExcludes.checked.IsZero() && time.Since(globalExcludes.checked) < globalExcludesTTL {
		return globalExcludes.copy
	}
	globalExcludes.checked = time.Now()
	globalExcludes.copy = ""
	src := globalExcludesFile()
	if src == "" {
		return ""
	}
	b, err := readCapped(src, globalExcludesMax)
	if err != nil {
		return ""
	}
	dst := filepath.Join(os.TempDir(), fmt.Sprintf("gohort-anvil-%d", os.Getuid()), "git-ignore")
	if err := writeIfChanged(dst, b); err != nil {
		return ""
	}
	globalExcludes.copy = dst
	return dst
}

// globalExcludesFile is the ignore file git on the server reads for the
// person, by git's own order: core.excludesFile from their global config,
// then $XDG_CONFIG_HOME/git/ignore, then ~/.config/git/ignore. "" when none
// of those is a file.
func globalExcludesFile() string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var cands []string
	if gitAvailable() {
		cmd := exec.CommandContext(ctx, "git", "config", "--global", "--includes", "--path", "--get", "core.excludesFile")
		cmd.Dir = os.TempDir()
		cmd.Env = append(os.Environ(), gitQuietEnv...)
		if out, err := cmd.Output(); err == nil {
			if p := strings.TrimSpace(string(out)); p != "" {
				// git names the file and stops looking, even when it is
				// missing; a relative one is relative to where git runs,
				// which for the server is no place in particular.
				if !filepath.IsAbs(p) {
					return ""
				}
				cands = []string{p}
			}
		}
	}
	if cands == nil {
		if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
			cands = append(cands, filepath.Join(x, "git", "ignore"))
		} else if home, err := os.UserHomeDir(); err == nil {
			cands = append(cands, filepath.Join(home, ".config", "git", "ignore"))
		}
	}
	for _, p := range cands {
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
			return p
		}
	}
	return ""
}

// readCapped reads at most max bytes of path; a longer file is refused
// rather than cut, since half a pattern list ignores the wrong things.
func readCapped(path string, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%s is over %d bytes", path, max)
	}
	return b, nil
}

// writeIfChanged writes b to path, through a rename so git never reads half
// a file, unless path already holds exactly b.
func writeIfChanged(path string, b []byte) error {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, b) {
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// The folder sits in a shared temp directory: one someone else made, or
	// a link, is not where a list git trusts is kept.
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s is not a private folder", dir)
	}
	tmp, err := os.CreateTemp(dir, ".git-ignore-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(b)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmp.Name())
		if werr != nil {
			return werr
		}
		return cerr
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}
