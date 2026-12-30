package orchestrate

// Agents hand each other pictures, audio and video, both ways.
//
// They passed text and nothing else. A song a music agent made reached the
// agent that asked for it as a sentence saying it was made, and on a channel
// turn it reached nobody: the wrapper claimed it for a page there was not.
// And an agent could not give the agent it ran a photo someone had sent it.
//
// Back: what the run attached goes onto the session of the agent that ran it
// (handBack), so it leaves with that one's reply, wherever the reply goes. On
// a web turn what a page already showed live stays where it is, so nothing is
// delivered twice. A delegation has no shared session, so its run hands its
// media to a sink on its context (withMediaReturn) that the caller empties.
//
// Out: the caller names what to hand over in `attach`, by its own names for
// it (handOut), and each item arrives as the run's own inbound media, media#1
// onward, exactly as a photo a person sent would (receiveHanded). Any other
// file in its folder is copied into the run's folder, under received/: agents
// outside one family work in folders of their own (workspace_scope.go), so a
// file named in the message was a file the other agent could not open.
//
// Files: what the run's tools created comes back too, copied into the folder
// of the agent that ran it when the two work in different folders
// (handBackFiles). A song a music agent made sat in that agent's folder while
// the agent that asked for it looked in its own and found nothing.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/filenotes"
	"github.com/cmcoffee/gohort/core/safefile"
)

// handBack moves what the agent a run dispatched attached (a picture, a song,
// a file) onto the session of the agent that ran it, so it goes out with that
// one's reply wherever the reply goes, and returns the line that tells it so.
// What a page already showed live stays where it is. Before, agents passed
// each other text and nothing else: a music agent's song reached its caller
// as a sentence saying it was made.
func handBack(agent string, from, to *ToolSession) string {
	made := handBackFiles(agent, madeFiles(from), to)
	images, videos, files := from.HandOverUnflushed(to)
	var got []string
	for _, c := range []struct {
		n          int
		one, other string
	}{{images, "an image", "%d images"}, {videos, "an audio or video file", "%d audio or video files"}, {files, "a file", "%d files"}} {
		switch {
		case c.n == 1:
			got = append(got, c.one)
		case c.n > 1:
			got = append(got, fmt.Sprintf(c.other, c.n))
		}
	}
	if len(got) == 0 {
		return made
	}
	return fmt.Sprintf("\n\n[%s attached %s. It is part of your turn now and goes out with your reply: do not attach it again, and do not say it is missing.]", agent, strings.Join(got, " and ")) + made
}

// handBackFileLimit caps what one hand-back copies, so a run that wrote a
// large download does not double it on disk unasked.
var handBackFileLimit int64 = 200 << 20

// madeFiles is what a run's tools created, as absolute paths. A session
// records the names relative to its folder; a collecting session (the sink a
// delegation hands its media to) is given absolute ones (returnMadeFiles), as
// it has no folder of its own.
func madeFiles(s *ToolSession) []string { return s.StagedPaths() }

// returnMadeFiles records what run's tools created on sink, the session
// collecting what a delegation hands back, by absolute path.
func returnMadeFiles(run, sink *ToolSession) {
	if sink != nil && sink != run {
		sink.AddStagedFiles(madeFiles(run))
	}
}

// handBackFiles copies the files a run made into the folder of the session it
// is handing back to, and returns the line that tells that agent so. A file
// already in that folder (a sub-agent shares its parent's) is left alone, and
// so is one the run removed again (an attach with cleanup). A name the folder
// already holds is kept and the copy takes the next free name.
func handBackFiles(agent string, made []string, to *ToolSession) string {
	if to == nil || strings.TrimSpace(to.WorkspaceDir) == "" || len(made) == 0 {
		return ""
	}
	dir := to.WorkspaceDir
	var copied, renamed, tooBig []string
	var total int64
	for _, src := range made {
		if filepath.Dir(src) == filepath.Clean(dir) {
			continue
		}
		info, ok := handable(src)
		if !ok {
			continue
		}
		if total+info.Size() > handBackFileLimit {
			tooBig = append(tooBig, filepath.Base(src))
			continue
		}
		name := freeFileName(dir, filepath.Base(src))
		if err := copyFileTo(src, dir, filepath.Join(dir, name)); err != nil {
			Log("[agent_media] hand-back of %s from %s: %v", src, agent, err)
			continue
		}
		total += info.Size()
		// The copy is the same thing under maybe another name: its note
		// comes with it, marked as from this agent (core/filenotes).
		srcRoot, _ := handSourceRoot(src)
		if _, ok := filenotes.Get(srcRoot, src); ok {
			filenotes.Copy(srcRoot, src, dir, filepath.Join(dir, name), agent)
		} else {
			filenotes.Record(dir, filepath.Join(dir, name), filenotes.Note{From: agent, Made: info.ModTime()})
		}
		copied = append(copied, name)
		if base := filepath.Base(src); name != base {
			renamed = append(renamed, fmt.Sprintf("%s is %s in your folder", base, name))
		}
	}
	to.AddStagedFiles(copied)
	var b strings.Builder
	if len(copied) > 0 {
		fmt.Fprintf(&b, "\n\n[%s created %s. Copied into your working folder: attach any you mean to send.]",
			agent, strings.Join(describedNames(dir, copied), ", "))
	}
	// Said outright: a copy that had to take another name is the new file,
	// and the agent's own file under the old name is something older. The
	// other agent's reply names the file as it saved it, so an agent going
	// by that name attaches the wrong one.
	if len(renamed) > 0 {
		fmt.Fprintf(&b, "\n\n[You already had files by those names, so the copies were renamed: %s. Attach the renamed copy: the file under the original name in your folder is an older one.]",
			strings.Join(renamed, "; "))
	}
	if len(tooBig) > 0 {
		fmt.Fprintf(&b, "\n\n[%s also created %s, too large to copy to you; it stays in that agent's own folder.]",
			agent, strings.Join(tooBig, ", "))
	}
	return b.String()
}

// handToScript writes what an app script's agent run made and attached into
// dir, a folder of the script's, and returns their names there. A file the
// run's tools wrote is copied; a picture, sound or file it attached is
// written out, unless it is one of those files again (a tool that wrote a
// song and attached it). Bounded by handBackFileLimit, as a hand-back is.
//
// dir is in the script's own workspace, which the script writes, so every
// write goes through that workspace as a root (handSourceRoot, above
// anything a script can write): a folder on the way swapped for a link
// cannot have the files written wherever it led.
func handToScript(agent string, returned *ToolSession, dir string) []string {
	if returned == nil || strings.TrimSpace(dir) == "" {
		return nil
	}
	// Asked of a name in dir, since dir may be the owner's folder itself,
	// which handSourceRoot (for files) does not take.
	root, ok := handSourceRoot(filepath.Join(dir, "_"))
	if !ok {
		Log("[agent_media] the app script's folder %s is not in a workspace", dir)
		return nil
	}
	var names []string
	var total int64
	seen := map[[sha256.Size]byte]bool{}
	ready := false
	place := func(name string, size int64, write func(dst string) error) {
		if total+size > handBackFileLimit {
			Log("[agent_media] %s made %s, too large to hand to the app's script", agent, name)
			return
		}
		if !ready {
			if err := safefile.MkdirAllIn(root, dir, 0700); err != nil {
				Log("[agent_media] the app script's folder %s: %v", dir, err)
				return
			}
			ready = true
		}
		name = freeFileName(dir, name)
		if err := write(filepath.Join(dir, name)); err != nil {
			Log("[agent_media] %s for the app's script: %v", name, err)
			return
		}
		total += size
		names = append(names, name)
	}
	for _, src := range madeFiles(returned) {
		info, ok := handable(src)
		if !ok {
			continue
		}
		if sum, err := fileSum(src); err == nil {
			seen[sum] = true
		}
		place(filepath.Base(src), info.Size(), func(dst string) error {
			if err := copyFileTo(src, root, dst); err != nil {
				return err
			}
			srcRoot, _ := handSourceRoot(src)
			if _, ok := filenotes.Get(srcRoot, src); ok {
				filenotes.Copy(srcRoot, src, root, dst, agent)
			}
			return nil
		})
	}
	attached := func(b64, name string) {
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(raw) == 0 {
			return
		}
		sum := sha256.Sum256(raw)
		if seen[sum] {
			return
		}
		seen[sum] = true
		if name == "" {
			name = "attached" + attachedExt(raw)
		}
		place(filepath.Base(name), int64(len(raw)), func(dst string) error {
			// New only: a link waiting at a free-looking name (dangling, so
			// os.Stat called it free) is not written through.
			out, err := safefile.OpenFileIn(root, dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				return err
			}
			if _, err := out.Write(raw); err != nil {
				out.Close()
				safefile.RemoveIn(root, dst)
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
			filenotes.Record(root, dst, filenotes.Note{From: agent, Made: time.Now()})
			return nil
		})
	}
	for _, b := range returned.ClaimUnflushedImages() {
		attached(b, "")
	}
	for _, b := range returned.ClaimUnflushedVideos() {
		attached(b, "")
	}
	for _, f := range returned.ClaimUnflushedFiles() {
		attached(f.Data, f.Name)
	}
	return names
}

// fileSum is the SHA-256 of the file at path.
func fileSum(path string) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	f, err := os.Open(path)
	if err != nil {
		return sum, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return sum, err
	}
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

// attachedExt is the extension for attached media by its first bytes, which
// is all an attachment carries of what it is.
func attachedExt(raw []byte) string {
	switch {
	case len(raw) > 4 && string(raw[:4]) == "fLaC":
		return ".flac"
	case len(raw) > 2 && raw[0] == 0xFF && raw[1]&0xE0 == 0xE0:
		return ".mp3" // an MPEG audio frame with no ID3 tag before it
	}
	switch t := http.DetectContentType(raw); {
	case t == "audio/mpeg":
		return ".mp3"
	case t == "audio/wave":
		return ".wav"
	case t == "audio/ogg", t == "application/ogg":
		return ".ogg"
	case t == "video/mp4":
		return ".mp4"
	case t == "video/webm":
		return ".webm"
	case t == "image/png":
		return ".png"
	case t == "image/jpeg":
		return ".jpg"
	case t == "image/gif":
		return ".gif"
	case t == "image/webp":
		return ".webp"
	case t == "application/pdf":
		return ".pdf"
	}
	return ".bin"
}

// describedNames are names in dir, each with what its note says it is
// ("song.mp3 (\"Gas Prices Are Too High\", made by generate_music ...)"),
// so a list of generated names says which is which.
func describedNames(dir string, names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = n
		if line := filenotes.LineFor(dir, filepath.Join(dir, n)); line != "" {
			out[i] = n + " (" + line + ")"
		}
	}
	return out
}

// freeFileName is name, or name with the first free number before its
// extension when dir already holds one by that name.
func freeFileName(dir, name string) string {
	if _, err := os.Stat(filepath.Join(dir, name)); os.IsNotExist(err) {
		return name
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 2; ; i++ {
		alt := fmt.Sprintf("%s-%d%s", stem, i, ext)
		if _, err := os.Stat(filepath.Join(dir, alt)); os.IsNotExist(err) {
			return alt
		}
	}
}

// openHandedSource opens a file another agent made, for copying, held inside
// its owner's part of the workspaces as it is opened (handSourceRoot):
// handable checked the path, and a script still running where the file is can
// swap a folder on it for a link after that, to the server's own data or to
// another person's workspace.
func openHandedSource(src string) (*os.File, error) {
	root, ok := handSourceRoot(src)
	if !ok {
		return nil, fmt.Errorf("%s is not in a workspace", filepath.Base(src))
	}
	return safefile.OpenIn(root, src)
}

// handSourceRoot is the part of the workspaces src's owner has, the bound a
// hand-off reads it within: the folder named for the owner at the top
// (alice, app:servitor:<id>), or the owner's within a framework folder there,
// which is named with a leading "." or "_" (.agents/alice, _flows/<run>).
// The server makes these folders, above anywhere a sandboxed script can
// write, so a script cannot move the bound itself; within it are only the
// owner's own files.
func handSourceRoot(src string) (string, bool) {
	base := WorkspacesDir()
	if base == "" {
		return "", false
	}
	rel, err := filepath.Rel(base, src)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	n := 1
	if strings.HasPrefix(parts[0], ".") || strings.HasPrefix(parts[0], "_") {
		n = 2
	}
	if len(parts) <= n {
		return "", false // the owner's folder itself, or a framework folder, is not a file in one
	}
	return filepath.Join(append([]string{base}, parts[:n]...)...), true
}

// copyFileTo copies a file another agent made into dst, a name directly in a
// folder of the receiver's, never over a file already there.
func copyFileTo(src, dstRoot, dst string) error {
	in, err := openHandedSource(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := safefile.OpenFileIn(dstRoot, dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		safefile.RemoveIn(dstRoot, dst)
		return err
	}
	return out.Close()
}

type mediaReturnKey struct{}

// withMediaReturn is ctx for a run whose attachments go to sink when it ends:
// a delegation, whose result is otherwise text alone. The caller then hands
// them on (handBack).
func withMediaReturn(ctx context.Context, sink *ToolSession) context.Context {
	return context.WithValue(ctx, mediaReturnKey{}, sink)
}

// mediaReturnFrom is the session a run's attachments go back to, or nil.
func mediaReturnFrom(ctx context.Context) *ToolSession {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(mediaReturnKey{}).(*ToolSession)
	return s
}

// handedItem is one attachment an agent hands the agent it runs.
type handedItem struct {
	kind string // "image", "video" (audio rides video, as everywhere) or "file"
	raw  []byte // the media; empty for a file
	path string // a file's absolute path in the caller's folder; empty for media
	was  string // what the caller called it
	from string // the agent that handed it over
}

// handedFilesDir is where a handed file lands in the receiving agent's folder.
// A folder of its own, so the note that names a file can say exactly where it
// is before the receiving folder is known, and a handed file never lands on
// one of the receiver's own.
const handedFilesDir = "received"

type handedMediaKey struct{}

// withHandedMedia is ctx for a run that receives items as its inbound media,
// for the paths that build the run's session out of the caller's sight (a
// delegation, a handed-off run).
func withHandedMedia(ctx context.Context, items []handedItem) context.Context {
	if len(items) == 0 {
		return ctx
	}
	return context.WithValue(ctx, handedMediaKey{}, items)
}

// handedMediaFrom is what ctx hands the run it starts, or nil.
func handedMediaFrom(ctx context.Context) []handedItem {
	if ctx == nil {
		return nil
	}
	items, _ := ctx.Value(handedMediaKey{}).([]handedItem)
	return items
}

// handOut resolves the attachments an agent names for the agent it runs,
// against its own session: something sent to it (media#N), an image it kept,
// a picture, audio or video file, or any other file in its working folder. It
// returns them with the line that tells the receiving agent what it was
// handed. A name that resolves to nothing is refused, so the caller hears it
// rather than the run going out without it, and so is a set of files too
// large to copy.
func handOut(caller *ToolSession, from string, refs []string) ([]handedItem, string, error) {
	var items []handedItem
	var missing, lines []string
	media := 0
	var fileBytes int64
	for _, ref := range refs {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		// A file in the caller's folder that is not a picture, audio or video
		// goes over as a file. Checked first: the media resolver takes any
		// file it is pointed at, and handed a text file as a broken picture.
		if path, size, isFile := handableFile(caller, ref); isFile && fileMediaKind(path) == "" {
			if fileBytes += size; fileBytes > handBackFileLimit {
				return nil, "", fmt.Errorf("nothing was sent: the files to hand over come to more than %d MB, too large to copy. Hand over fewer, or put what the agent needs in the message", handBackFileLimit>>20)
			}
			items = append(items, handedItem{kind: "file", path: path, was: ref, from: from})
			lines = append(lines, fmt.Sprintf("%s/%s (a file, which %s called %s, now in your working folder)", handedFilesDir, filepath.Base(path), from, ref))
			continue
		}
		b64, kind, ok := resolveAttachmentRef(caller, ref, true)
		raw, err := base64.StdEncoding.DecodeString(b64)
		if !ok || err != nil || len(raw) == 0 {
			missing = append(missing, ref)
			continue
		}
		if kind != "video" {
			kind = "image"
		}
		items = append(items, handedItem{kind: kind, raw: raw, was: ref, from: from})
		media++
		what := "an image"
		if kind == "video" {
			what = "an audio or video file"
		}
		lines = append(lines, fmt.Sprintf("media#%d (%s, which %s called %s)", media, what, from, ref))
	}
	if len(missing) > 0 {
		return nil, "", fmt.Errorf("nothing was sent: %s is not something you can hand over. attach takes media#N (something sent to you), an image you kept, or a file in your working folder", strings.Join(missing, ", "))
	}
	if len(items) == 0 {
		return nil, "", nil
	}
	return items, fmt.Sprintf("\n\n[%s handed you, with this request: %s. Use media by its id, as you would something a person sent you, and a file by its path.]", from, strings.Join(lines, "; ")), nil
}

// fileMediaKind is "image" or "video" (audio rides video) for a picture, sound
// or video file, by its extension or, without a known one, its first bytes;
// "" for anything else.
func fileMediaKind(path string) string {
	t := mime.TypeByExtension(strings.ToLower(filepath.Ext(path)))
	if t == "" {
		if f, err := os.Open(path); err == nil {
			head := make([]byte, 512)
			n, _ := f.Read(head)
			f.Close()
			t = http.DetectContentType(head[:n])
		}
	}
	switch {
	case strings.HasPrefix(t, "image/"):
		return "image"
	case strings.HasPrefix(t, "video/"), strings.HasPrefix(t, "audio/"):
		return "video"
	}
	return ""
}

// handableFile is ref as a file in the caller's own folder: its absolute path
// and size. A folder, a path outside it, or nothing there is not one.
func handableFile(caller *ToolSession, ref string) (string, int64, bool) {
	if caller == nil || strings.TrimSpace(caller.WorkspaceDir) == "" {
		return "", 0, false
	}
	path, err := ResolveWorkspacePath(caller.WorkspaceDir, ref)
	if err != nil {
		return "", 0, false
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", 0, false
	}
	return path, info.Size(), true
}

// receiveHanded makes what an agent was handed its own inbound media, in the
// order handOut numbered them.
//
// A file is copied into the run's folder under received/, by its own name: a
// copy from the same sender replaces the one it sent before. Copied even when
// the two share a folder (a sub-agent and its parent), so the path the note
// gave is right either way.
func receiveHanded(sess *ToolSession, items []handedItem) {
	for _, it := range items {
		if it.kind != "file" {
			sess.RegisterHandedMedia(it.kind, it.raw, it.from)
			continue
		}
		if err := receiveHandedFile(sess, it.path); err != nil {
			Log("[agent_media] %s handed %s: not copied: %v", it.from, it.was, err)
		}
	}
}

func receiveHandedFile(sess *ToolSession, src string) error {
	if sess == nil || strings.TrimSpace(sess.WorkspaceDir) == "" {
		return fmt.Errorf("the run has no working folder")
	}
	// received/ is a folder the run's own scripts can swap for a link, so
	// the copy is held inside the run's folder as it is made.
	ws := sess.WorkspaceDir
	dir := filepath.Join(ws, handedFilesDir)
	if err := safefile.MkdirAllIn(ws, dir, 0700); err != nil {
		return err
	}
	dst := filepath.Join(dir, filepath.Base(src))
	if dst == src {
		return nil
	}
	if _, ok := handable(src); !ok {
		return fmt.Errorf("%s is not a plain file in a working folder", filepath.Base(src))
	}
	safefile.RemoveIn(ws, dst)
	in, err := openHandedSource(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := safefile.CreateIn(ws, dst, 0600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		safefile.RemoveIn(ws, dst)
		return err
	}
	return out.Close()
}

// handable is src's details when it is a file one run may hand to another: a
// regular file under the workspaces, with no link anywhere on its path below
// them. The server makes the copy, and the server is not sandboxed: a link a
// script left in its folder had the copy read wherever it pointed, another
// person's workspace or the server's own data, and hand that over instead.
// Gohort makes no links in a workspace, so a link there is a script's.
func handable(src string) (os.FileInfo, bool) {
	root := WorkspacesDir()
	if root == "" {
		return nil, false
	}
	rel, err := filepath.Rel(root, src)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, false
	}
	if _, err := ResolveWorkspacePath(root, rel); err != nil {
		return nil, false
	}
	info, err := os.Lstat(src)
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	return info, true
}

// takeHandedMedia gives sess what ctx hands the run, and returns ctx without
// it: handed to this run only, not to one it starts in turn.
func takeHandedMedia(ctx context.Context, sess *ToolSession) context.Context {
	items := handedMediaFrom(ctx)
	if len(items) == 0 {
		return ctx
	}
	receiveHanded(sess, items)
	return context.WithValue(ctx, handedMediaKey{}, []handedItem(nil))
}

// handerName is the agent that delegates, by name, for the line that tells
// the receiving agent who handed it something.
func handerName(owner, agentID string) string {
	if rec, ok := findAgentByNameOrID(UserDB(orchestrateBaseDB, owner), owner, agentID); ok && strings.TrimSpace(rec.Name) != "" {
		return rec.Name
	}
	return chFirst(strings.TrimSpace(agentID), "the agent that asked")
}
