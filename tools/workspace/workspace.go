// LLM-facing workspace tool. Single grouped tool covering both
// workspace lifecycle (create / use / list / pin / unpin / delete /
// info) and file/shell operations inside the active workspace
// (ls / cat / write / rm / run). Replaces the older `local` + `workspace`
// split — both layers share the same sandbox model, so one tool keeps
// the mental model tight and eliminates the "which one?" speculation
// problem.
//
// Mental model: ephemeral by default ("with TemporaryDirectory()"),
// pinned when the user wants to keep work product around. Auto-cleaned
// by the core reconciler when unpinned and idle > 24h. File ops are
// scoped to whatever workspace is currently active; switch via `use`
// or mint a fresh one via `create`.

package workspace

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/editmatch"
	"github.com/cmcoffee/gohort/core/filenotes"
	// Imported directly rather than through a core alias: the shell run needs a
	// working directory, and two more symbols in core put it over
	// TestCoreStaysUnderItsCeiling.
	"github.com/cmcoffee/gohort/core/media"
	"github.com/cmcoffee/gohort/core/safefile"
	"github.com/cmcoffee/gohort/core/sandbox"
	"github.com/cmcoffee/gohort/tools/files"
)

const (
	// runTimeout caps wall-clock time for shell commands invoked via
	// action=run. Long-running commands are killed.
	runTimeout = 90 * time.Second

	// runMaxOutput is the per-command output cap, beyond which output is
	// truncated and a notice is appended so the LLM knows to narrow.
	runMaxOutput = 10000
)

func init() {
	gt := NewGroupedTool("workspace",
		"Sandboxed space for files and shell. Lifecycle actions (create / use / list / pin / unpin / delete / info) manage the workspace itself; file actions (ls / cat / head / tail / read_lines / grep / write / rm / run) work inside it. Workspaces are ephemeral by default: auto-cleaned 24h after last use; pin to keep. For a large log, start with patterns (its kinds of line, the unusual ones first, each with a line number) and timeline (what several logs said around one moment) rather than reading or grepping it. Create a workspace only when the task needs files, code or saved work; for information lookup use web_search or fetch_url instead.")
	// Its actions are described in this code: a judge may read a call by them.
	gt.SetFrameworkWords(true)
	gt.SetFrameworkTool(true) // owns the universal attach action; auto-wired by the runner

	// ---- lifecycle actions ----

	gt.AddAction("create", &GroupedToolAction{
		Touches:         wsSwitch,
		FrameworkOutput: true,
		Description:     "Create a new workspace and switch the session's active path to it. All subsequent file-writing tools (fetch_url save_to, generate_image, workspace write, etc.) put their output here for the rest of this turn. Returns the workspace id. Optional: pin=true creates it pinned (survives session end + idle timeout); name is a human-friendly label.",
		Params: map[string]ToolParam{
			"name": {Type: "string", Description: "Human-friendly label for the workspace (snake_case recommended). Optional but useful for `list` and admin views."},
			"pin":  {Type: "boolean", Description: "If true, creates the workspace as pinned: won't be auto-cleaned. Default false (ephemeral)."},
		},
		Caps:    []Capability{CapWrite},
		Handler: handleCreate,
	})

	gt.AddAction("use", &GroupedToolAction{
		Touches:         wsSwitch,
		FrameworkOutput: true,
		Description:     "Switch the session's active workspace to an existing one. Subsequent file actions read/write here for the rest of this turn. Touches the workspace's last-used time so the cleanup reconciler doesn't reap it.",
		Params: map[string]ToolParam{
			"id": {Type: "string", Description: "Workspace ID (from list or create), or \"own\" to go back to your own folder."},
		},
		Required: []string{"id"},
		Caps:     []Capability{CapWrite},
		Handler:  handleUse,
	})

	gt.AddAction("list", &GroupedToolAction{
		Description: "List your workspaces (ephemeral + pinned). Shows id, name, pinned status, size, last-used age.",
		Params:      map[string]ToolParam{},
		Caps:        []Capability{CapRead},
		Handler:     handleList,
	})

	gt.AddAction("pin", &GroupedToolAction{
		FrameworkOutput: true,
		Description:     "Mark a workspace as pinned: survives session end and is not auto-cleaned by the idle reconciler. Use when you want to keep work product around for a future session.",
		Params: map[string]ToolParam{
			"id": {Type: "string", Description: "Workspace ID."},
		},
		Required: []string{"id"},
		Caps:     []Capability{CapWrite},
		Handler:  func(args map[string]any, sess *ToolSession) (string, error) { return setPinned(args, sess, true) },
	})

	gt.AddAction("unpin", &GroupedToolAction{
		FrameworkOutput: true,
		Description:     "Revert a workspace to ephemeral. The cleanup reconciler will reap it after 24h idle.",
		Params: map[string]ToolParam{
			"id": {Type: "string", Description: "Workspace ID."},
		},
		Required: []string{"id"},
		Caps:     []Capability{CapWrite},
		Handler:  func(args map[string]any, sess *ToolSession) (string, error) { return setPinned(args, sess, false) },
	})

	gt.AddAction("delete", &GroupedToolAction{
		Touches:         wsSwitch,
		FrameworkOutput: true,
		Description:     "Permanently delete a workspace and all its files. Irreversible. Use when you're done with a task and don't want to wait for the cleanup reconciler. To remove a single file inside the active workspace use rm instead.",
		Params: map[string]ToolParam{
			"id": {Type: "string", Description: "Workspace ID."},
		},
		Required:     []string{"id"},
		Caps:         []Capability{CapWrite},
		NeedsConfirm: true,
		Handler:      handleDelete,
	})

	gt.AddAction("info", &GroupedToolAction{
		Description: "Detailed info on one workspace: metadata, on-disk size, age. Useful before deciding whether to delete.",
		Params: map[string]ToolParam{
			"id": {Type: "string", Description: "Workspace ID."},
		},
		Required: []string{"id"},
		Caps:     []Capability{CapRead},
		Handler:  handleInfo,
	})

	// ---- file-ops actions (scoped to the active workspace) ----

	gt.AddAction("ls", &GroupedToolAction{
		Description: "List entries in the active workspace. Use \".\" for the workspace root.",
		Params: map[string]ToolParam{
			"path": {Type: "string", Description: "Workspace-relative directory path. Default \".\""},
		},
		Caps: []Capability{CapRead},
		Handler: func(args map[string]any, sess *ToolSession) (string, error) {
			return (&files.ListDirectoryTool{}).RunWithSession(args, sess)
		},
	})

	gt.AddAction("cat", &GroupedToolAction{
		Touches:     wsRead("cat"),
		Description: "Read a file from the active workspace as text. Returns up to 64 KB; longer files are truncated with a notice. For large files (logs, JSON dumps, spilled tool results) prefer the targeted query actions (head / tail / read_lines / grep / stat), which return only the slice you need rather than the whole file.",
		Params: map[string]ToolParam{
			"path": {Type: "string", Description: "Workspace-relative path to read."},
		},
		Required: []string{"path"},
		Caps:     []Capability{CapRead},
		Handler: func(args map[string]any, sess *ToolSession) (string, error) {
			return withSkimHint(sess, StringArg(args, "path"))((&files.ReadFileTool{}).RunWithSession(args, sess))
		},
	})

	gt.AddAction("head", &GroupedToolAction{
		Touches:     wsRead("head"),
		Description: "Return the first N lines of a workspace file (default 50). Cheap targeted slice: use this when you need the start of a log, the header of a CSV, or just want to see the shape of a file without reading the whole thing.",
		Params: map[string]ToolParam{
			"path":  {Type: "string", Description: "Workspace-relative path to read."},
			"lines": {Type: "integer", Description: "Number of lines to return (default 50)."},
		},
		Required: []string{"path"},
		Caps:     []Capability{CapRead},
		Handler: func(args map[string]any, sess *ToolSession) (string, error) {
			return withSkimHint(sess, StringArg(args, "path"))(files.HeadFileWS(sess, StringArg(args, "path"), intArgOr(args, "lines", 0)))
		},
	})

	gt.AddAction("tail", &GroupedToolAction{
		Touches:     wsRead("tail"),
		Description: "Return the last N lines of a workspace file (default 50). Use for log tails, recently-appended output, or the final summary of a tool spill.",
		Params: map[string]ToolParam{
			"path":  {Type: "string", Description: "Workspace-relative path to read."},
			"lines": {Type: "integer", Description: "Number of lines to return (default 50)."},
		},
		Required: []string{"path"},
		Caps:     []Capability{CapRead},
		Handler: func(args map[string]any, sess *ToolSession) (string, error) {
			return withSkimHint(sess, StringArg(args, "path"))(files.TailFileWS(sess, StringArg(args, "path"), intArgOr(args, "lines", 0)))
		},
	})

	gt.AddAction("read_lines", &GroupedToolAction{
		Touches:     wsRead("read_lines"),
		Description: "Return a specific line range from a workspace file. 1-indexed, inclusive on both ends. Use after stat / grep tells you roughly where to look; lets you pull exactly the slice you need without dragging the rest into context.",
		Params: map[string]ToolParam{
			"path":  {Type: "string", Description: "Workspace-relative path to read."},
			"start": {Type: "integer", Description: "First line to return (1-indexed)."},
			"end":   {Type: "integer", Description: "Last line to return (inclusive). Capped at start+1000."},
		},
		Required: []string{"path", "start"},
		Caps:     []Capability{CapRead},
		Handler: func(args map[string]any, sess *ToolSession) (string, error) {
			return withSkimHint(sess, StringArg(args, "path"))(files.ReadLinesWS(sess, StringArg(args, "path"), intArgOr(args, "start", 0), intArgOr(args, "end", 0)))
		},
	})

	gt.AddAction("grep", &GroupedToolAction{
		Touches:     wsRead("grep"),
		Description: "Search a workspace file for a regex pattern. Returns matching lines with line numbers; optional `context` includes lines before/after each match (max 5). Right tool for finding specific records inside a spilled log, a large JSON dump, or any text you DON'T want to read end-to-end. Pattern is RE2 (Go's regexp): no PCRE-only constructs.",
		Params: map[string]ToolParam{
			"path":        {Type: "string", Description: "Workspace-relative path to search."},
			"pattern":     {Type: "string", Description: "RE2 regex to match against each line."},
			"context":     {Type: "integer", Description: "Lines of context before and after each match (default 0, max 5)."},
			"max_matches": {Type: "integer", Description: "Stop after this many matches (default 200)."},
		},
		Required: []string{"path", "pattern"},
		Caps:     []Capability{CapRead},
		Handler: func(args map[string]any, sess *ToolSession) (string, error) {
			return withSkimHint(sess, StringArg(args, "path"))(files.GrepFileWS(sess, StringArg(args, "path"), StringArg(args, "pattern"),
				intArgOr(args, "context", 0), intArgOr(args, "max_matches", 0)))
		},
	})

	gt.AddAction("patterns", &GroupedToolAction{
		Touches:     wsRead("patterns"),
		Description: "A log's shape in one small page: its lines grouped into kinds, with what varies masked, the unusual ones first (errors, kinds that started partway, bursts, kinds that stopped, rare lines) and the steady background last. Each row gives a line number for read_lines. Start a large log here rather than reading it.",
		Params: map[string]ToolParam{
			"path":  {Type: "string", Description: "Workspace-relative path of the log."},
			"match": {Type: "string", Description: "Optional RE2 regex: count only the lines it matches."},
			"top":   {Type: "integer", Description: "Rows per section (default 25)."},
		},
		Required: []string{"path"},
		Caps:     []Capability{CapRead},
		Handler: func(args map[string]any, sess *ToolSession) (string, error) {
			return files.PatternsFileWS(sess, StringArg(args, "path"), StringArg(args, "match"), intArgOr(args, "top", 0))
		},
	})

	gt.AddAction("timeline", &GroupedToolAction{
		Touches:     wsTimeline,
		Description: "What several logs said around one moment: in time order, each with its file and line number, the lines that say something happened (errors, warnings, rare lines, kinds that start or stop in the window); then the steady background, counted. Use it once patterns or grep has shown when something happened.",
		Params: map[string]ToolParam{
			"paths":   {Type: "array", Items: &ToolParam{Type: "string"}, Description: "Workspace-relative paths of the logs."},
			"around":  {Type: "string", Description: "The moment, as the log writes it: 2026-12-06T07:40:58, Dec  6 07:40:58, 07:40:58 or 07:40."},
			"minutes": {Type: "integer", Description: "Minutes either side (default 5)."},
			"match":   {Type: "string", Description: "Optional RE2 regex: show only the lines it matches."},
		},
		Required: []string{"paths", "around"},
		Caps:     []Capability{CapRead},
		Handler: func(args map[string]any, sess *ToolSession) (string, error) {
			return files.TimelineWS(sess, timelinePaths(args), StringArg(args, "around"), intArgOr(args, "minutes", 0), StringArg(args, "match"))
		},
	})

	gt.AddAction("stat", &GroupedToolAction{
		Touches:         wsRead("stat"),
		FrameworkOutput: true,
		Description:     "Inspect a workspace file: size, mtime, line count, and a kind hint (json-like / log-lines / csv-like / html / xml-like / text / binary / empty). Call FIRST when you encounter an unfamiliar file (e.g. a spilled tool result): the kind hint tells you which query action to reach for next (json-like → grep for the field you want; log-lines → tail; csv-like → head for the header).",
		Params: map[string]ToolParam{
			"path": {Type: "string", Description: "Workspace-relative path to inspect."},
		},
		Required: []string{"path"},
		Caps:     []Capability{CapRead},
		Handler: func(args map[string]any, sess *ToolSession) (string, error) {
			return files.StatFileWS(sess, StringArg(args, "path"))
		},
	})

	gt.AddAction("write", &GroupedToolAction{
		Touches:         wsWrite,
		FrameworkOutput: true,
		Description:     "Write content to a file in the active workspace (creates or overwrites). Auto-mints a workspace on first call if none is active. Use to drop scripts you want to test via run, or to save work product you'll attach later.",
		Params: map[string]ToolParam{
			"path":    {Type: "string", Description: "Workspace-relative path."},
			"content": {Type: "string", Description: "Bytes to write."},
		},
		Required: []string{"path", "content"},
		// The file tool this forwards to still honors its mode
		// (create / overwrite / append).
		Accepts:      []string{"mode"},
		Caps:         []Capability{CapWrite},
		NeedsConfirm: true,
		Handler: func(args map[string]any, sess *ToolSession) (string, error) {
			return (&files.WriteFileTool{}).RunWithSession(args, sess)
		},
	})

	gt.AddAction("edit", &GroupedToolAction{
		Touches:         wsWrite,
		FrameworkOutput: true,
		Description:     "Change part of a file in the active workspace in place: find is the EXACT text to replace (copied from the file, whitespace included) and must appear exactly once; replace is what goes there. Use it instead of rewriting a whole file to change a few lines: re-typing a long file is how working code gets silently changed around the fix. all=true replaces every occurrence instead.",
		Params: map[string]ToolParam{
			"path":    {Type: "string", Description: "Workspace-relative path of the file."},
			"find":    {Type: "string", Description: "The exact text to replace."},
			"replace": {Type: "string", Description: "The text to put in its place (empty deletes it)."},
			"all":     {Type: "boolean", Description: "Replace every occurrence rather than requiring exactly one."},
		},
		Required:     []string{"path", "find"},
		Caps:         []Capability{CapWrite},
		NeedsConfirm: true,
		Handler:      handleEdit,
	})

	gt.AddAction("rm", &GroupedToolAction{
		Touches:         wsWrite,
		FrameworkOutput: true,
		Description:     "Delete a single file inside the active workspace. Rejects paths outside the workspace. For removing a whole workspace use delete instead.",
		Params: map[string]ToolParam{
			"path": {Type: "string", Description: "Workspace-relative path to delete."},
		},
		Required:     []string{"path"},
		Caps:         []Capability{CapWrite},
		NeedsConfirm: true,
		Handler:      handleRm,
	})

	gt.AddAction("run", &GroupedToolAction{
		Description: "Run a shell command inside the active workspace, confined by whichever sandbox this host has. The workspace is the only writable path it allows. What is READABLE outside it is NOT the same everywhere (bubblewrap hides it, the macOS backend does not), so never rely on a read outside the workspace either succeeding or failing. Auto-mints a workspace if none is active. 90s timeout, output capped at 10KB. A call stops to ask the user first when the owner has set this tool to ask, so put related steps in one command rather than many. YOUR TOOLS ARE NOT REACHABLE FROM THIS SHELL: a tool is not on PATH and not an importable Python module, so `<tool_name> ...`, `python -m <tool_name>` and `from tools import <tool_name>` all just fail. Call the tool directly by name instead, and if its schema isn't loaded yet, load_tool(names=[\"<tool_name>\"]) first. (The one exception is fetch_url / browse_page: they work here as commands and as `from gohort import ...`, when this agent's workspace may reach the network. fetch_via does NOT work here: a call with a credential runs in an app's data source or action, or a registered tool that declares fetch_via:<cred>, and to probe an endpoint call the credential's own fetch tool directly. With no network of its own the shell still reaches public addresses through gohort: curl and wget, git clone/fetch/pull (signed in where a credential covers the host; push refused), and any client that honours HTTPS_PROXY, such as pip, npm, go or Python requests, which connects only to package registries and to sites the owner has trusted: for any other site use curl, wget or fetch_url.) For just CHECKING whether a binary exists (e.g. `command -v ffmpeg`), call workspace(action=\"probe\", name=\"ffmpeg\") instead: no-confirmation, validated-input, purpose-built for that check.",
		Params: map[string]ToolParam{
			"command":  {Type: "string", Description: "Shell command to execute. Standard sh -c semantics: pipes, redirects, quoting work normally."},
			"env":      {Type: "object", Description: "Optional {\"KEY\":\"value\"} map of environment variables exposed to the command, reachable as $KEY in shell or os.environ.get(\"KEY\") in Python. Use to feed a debug script the same inputs a registered shell tool would receive as params."},
			"cwd_root": {Type: "string", Description: "Optional registered root to start the command in, as \"kind:name\" (e.g. \"files:build-logs\"). Use when a binary must RUN AT the base of a folder it reads: it resolves its own inputs relative to the working directory. The folder stays READ-ONLY: the workspace is still the only writable path, so write output there. Omit to start in the workspace, which is almost always right; a refusal lists what is registered."},
			"cwd":      {Type: "string", Description: "Folder inside cwd_root to start in, relative to that root. Omit, or pass \".\", to start at the base of the root itself."},
		},
		Required:     []string{"command"},
		Caps:         []Capability{CapExecute, CapRead, CapWrite, CapNetwork},
		NeedsConfirm: true,
		Handler: func(args map[string]any, sess *ToolSession) (string, error) {
			return withRunSkimHint(sess, StringArg(args, "command"))(handleRun(args, sess))
		},
	})

	gt.AddAction("probe", &GroupedToolAction{
		Description: "Check whether a binary is available in the shell-mode tool sandbox. Returns the path if found, or a 'not available' message if not. Use this BEFORE authoring a shell-mode tool that depends on a non-POSIX binary (ImageMagick's `convert`, `ffmpeg`, `yt-dlp`, etc.): if the probe says not available, the tool will fail at dispatch, so pivot to a different design. Safe and cheap; no user confirmation required (binary name is validated as identifier-only).",
		Params: map[string]ToolParam{
			"name": {Type: "string", Description: "Binary name to probe (e.g. \"ffmpeg\", \"convert\", \"yt-dlp\", \"python3\"). Identifier-only: letters, digits, _, -, +, ."},
		},
		Required: []string{"name"},
		Caps:     []Capability{CapRead},
		Handler:  handleProbe,
	})

	// ---- delivery + inspection actions ----

	gt.AddAction("attach", &GroupedToolAction{
		Description: "Deliver a file from the active workspace to the user as an attachment. This is the ONLY action that puts a file in front of the user: every other action just stages or inspects locally. Any file the workspace contains can be attached, regardless of which tool produced it (find_image / fetch_image / generate_image / workspace write / a Builder-authored shell tool / etc.). After this call the file ships with your reply. Cap: 20MB per file.",
		Params: map[string]ToolParam{
			"path":    {Type: "string", Description: "Workspace-relative filename to deliver (e.g. \"meme.jpg\", \"report.pdf\"), or a picture's id (image#r.7a3f9c2b, image#3, image#name) to send that exact picture."},
			"name":    {Type: "string", Description: "Optional display name shown to the user. Defaults to the filename."},
			"cleanup": {Type: "boolean", Description: "If true, deletes the file from the workspace after successful delivery. Default false (keep). Producer tools that return one-shot files (find_image, fetch_image, generate_image) recommend cleanup=true: workspace stays tidy."},
			"title":   {Type: "string", Description: "Optional: what this file is, in a few words (a song's title, what a picture shows). Kept with the file, so later turns, and other agents it is passed to, can tell it from others of a similar name. Set it when the file's name does not say what it is."},
		},
		Required: []string{"path"},
		Caps:     []Capability{CapRead, CapWrite},
		Handler:  handleAttach,
	})

	gt.AddAction("describe", &GroupedToolAction{
		Description: "Say what a file in the workspace is, in a few words (a song's title, what a picture shows), or correct what was recorded. Every file a tool makes is noted with what made it, when, and the request it answered, and listings and attach results show it; a title is what the framework cannot know. Use it when a file's name does not say what it is, so the next turn can tell it from others of a similar name.",
		Params: map[string]ToolParam{
			"path":  {Type: "string", Description: "Workspace-relative path to the file."},
			"title": {Type: "string", Description: "What it is, in a few words."},
		},
		Required: []string{"path", "title"},
		Caps:     []Capability{CapWrite},
		Handler:  handleDescribe,
	})

	gt.AddAction("view_image", &GroupedToolAction{
		Description: "Look at an image in your workspace. By default a vision model describes it and you get the description: use it to check a file before attaching it, or to pull details out of it. With show_me=true you see the image yourself on your next step instead, as you see a picture someone sends you: use it to read a screenshot, or to compare images side by side. The image must be image/* mime.",
		Params: map[string]ToolParam{
			"path":    {Type: "string", Description: "The picture: a workspace-relative path, a media#N someone sent you, or an image#N handle."},
			"prompt":  {Type: "string", Description: "Optional prompt to focus the description (e.g. 'is this a cat?'). Defaults to a neutral 'describe this image' request. Not used with show_me."},
			"show_me": {Type: "boolean", Description: "true: put the image itself in front of you on your next step, instead of a description of it."},
		},
		Required: []string{"path"},
		Caps:     []Capability{CapRead, CapNetwork},
		// The network it reaches is this deployment's OWN vision model, the
		// one already reading every turn: sess.LLM.Chat below. CapNetwork
		// stays because the DESCRIPTION is of outside content and must be
		// fenced and scanned like any fetched page. What it is not is a way
		// out, and on a turn holding an injection that distinction is the
		// difference between judging a call and judging a local file read.
		OwnModelReach: true,
		Handler:       handleViewImage,
	})

	RegisterChatTool(gt)
}

// ----------------------------------------------------------------------
// handlers
// ----------------------------------------------------------------------

func handleCreate(args map[string]any, sess *ToolSession) (string, error) {
	owner := ownerFor(sess)
	if owner == "" {
		return "", fmt.Errorf("managed workspaces require an authenticated session (no owner)")
	}
	name := strings.TrimSpace(StringArg(args, "name"))
	pin := boolArg(args, "pin")
	w, dir, err := CreateManagedWorkspace(name, owner, sessionIDFor(sess), pin)
	if err != nil {
		return "", err
	}
	// The agent family that made it is the only one that may switch into it.
	w = w.ClaimFor(sess)
	prior := ""
	if sess != nil {
		prior = sess.WorkspaceDir
	}
	// Switch the session's active workspace dir to the new one for
	// the remainder of this turn. Tools that resolve paths against
	// sess.WorkspaceDir will land here automatically. WorkspaceID is
	// captured so tool_def(persist=true) can bind the tool to this
	// workspace at create time.
	if sess != nil {
		sess.WorkspaceDir = dir
		sess.WorkspaceID = w.ID
	}
	pinNote := ""
	if w.Pinned {
		pinNote = " (PINNED: survives session end)"
	}
	return fmt.Sprintf("Workspace created (id=%s, name=%q)%s. Active for this session: file-writing tools will land here. Path: %s",
		w.ID, w.Name, pinNote, dir) + setAsideNote(sess, prior), nil
}

func handleUse(args map[string]any, sess *ToolSession) (string, error) {
	id := strings.TrimSpace(StringArg(args, "id"))
	if id == ownFolderID {
		dir, ok := ownFolder(sess)
		if !ok {
			return "", fmt.Errorf("this session has no folder of its own")
		}
		sess.WorkspaceDir = dir
		sess.WorkspaceID = ""
		return "Switched back to your own folder (path=" + dir + ").", nil
	}
	w, ok := LoadManagedWorkspace(id)
	if !ok {
		return "", fmt.Errorf("workspace %q not found", id)
	}
	if w.Owner != ownerFor(sess) || !w.ReachableBy(sess) {
		return "", fmt.Errorf("workspace %q is not yours", id)
	}
	dir, err := ManagedWorkspaceDir(w.Owner, w.ID)
	if err != nil {
		return "", err
	}
	if sess != nil {
		sess.WorkspaceDir = dir
		sess.WorkspaceID = w.ID
	}
	TouchManagedWorkspace(id)
	return fmt.Sprintf("Switched active workspace to %q (id=%s, path=%s).", w.Name, w.ID, dir), nil
}

func handleList(args map[string]any, sess *ToolSession) (string, error) {
	owner := ownerFor(sess)
	if owner == "" {
		return "", fmt.Errorf("workspaces require an authenticated session")
	}
	// Another agent family's workspaces are not listed: they cannot be used
	// from here, and their names say what that family is working on.
	var ws []ManagedWorkspace
	for _, w := range ListManagedWorkspaces(owner) {
		if w.ReachableBy(sess) {
			ws = append(ws, w)
		}
	}
	var b strings.Builder
	b.WriteString(ownFolderLine(sess))
	if len(ws) == 0 {
		b.WriteString("No other workspaces.")
		return b.String(), nil
	}
	sort.Slice(ws, func(i, j int) bool {
		// Pinned first, then most-recently-used.
		if ws[i].Pinned != ws[j].Pinned {
			return ws[i].Pinned
		}
		return ws[i].LastUsedAt.After(ws[j].LastUsedAt)
	})
	for _, w := range ws {
		size := ManagedWorkspaceSize(w.Owner, w.ID)
		state := "ephemeral"
		if w.Pinned {
			state = "PINNED"
		}
		idle := time.Since(w.LastUsedAt).Round(time.Minute)
		fmt.Fprintf(&b, "- id=%s  name=%q  %s  size=%dKB  idle=%s\n",
			w.ID, w.Name, state, size/1024, idle)
	}
	return b.String(), nil
}

func setPinned(args map[string]any, sess *ToolSession, pinned bool) (string, error) {
	id := strings.TrimSpace(StringArg(args, "id"))
	w, ok := LoadManagedWorkspace(id)
	if !ok {
		return "", fmt.Errorf("workspace %q not found", id)
	}
	if w.Owner != ownerFor(sess) || !w.ReachableBy(sess) {
		return "", fmt.Errorf("workspace %q is not yours", id)
	}
	if err := SetManagedWorkspacePinned(id, pinned); err != nil {
		return "", err
	}
	state := "ephemeral"
	if pinned {
		state = "pinned"
	}
	return fmt.Sprintf("Workspace %q is now %s.", w.Name, state), nil
}

func handleDelete(args map[string]any, sess *ToolSession) (string, error) {
	id := strings.TrimSpace(StringArg(args, "id"))
	w, ok := LoadManagedWorkspace(id)
	if !ok {
		return "", fmt.Errorf("workspace %q not found", id)
	}
	if w.Owner != ownerFor(sess) || !w.ReachableBy(sess) {
		return "", fmt.Errorf("workspace %q is not yours", id)
	}
	if err := DeleteManagedWorkspace(id); err != nil {
		return "", err
	}
	// If the deleted workspace was the session's active path, blank it
	// so subsequent tool calls don't try to write into a missing dir.
	dir, _ := ManagedWorkspaceDir(w.Owner, w.ID)
	if sess != nil && sess.WorkspaceDir == dir {
		sess.WorkspaceDir = ""
	}
	return fmt.Sprintf("Workspace %q deleted.", w.Name), nil
}

func handleInfo(args map[string]any, sess *ToolSession) (string, error) {
	id := strings.TrimSpace(StringArg(args, "id"))
	w, ok := LoadManagedWorkspace(id)
	if !ok {
		return "", fmt.Errorf("workspace %q not found", id)
	}
	if w.Owner != ownerFor(sess) || !w.ReachableBy(sess) {
		return "", fmt.Errorf("workspace %q is not yours", id)
	}
	size := ManagedWorkspaceSize(w.Owner, w.ID)
	dir, _ := ManagedWorkspaceDir(w.Owner, w.ID)
	out, _ := json.MarshalIndent(map[string]any{
		"id":           w.ID,
		"name":         w.Name,
		"owner":        w.Owner,
		"pinned":       w.Pinned,
		"session_id":   w.SessionID,
		"created_at":   w.CreatedAt.UTC().Format(time.RFC3339),
		"last_used_at": w.LastUsedAt.UTC().Format(time.RFC3339),
		"size_bytes":   size,
		"path":         dir,
	}, "", "  ")
	return string(out), nil
}

// ----------------------------------------------------------------------
// helpers
// ----------------------------------------------------------------------

func ownerFor(sess *ToolSession) string {
	if sess == nil {
		return ""
	}
	return sess.Username
}

// sessionIDFor extracts a stable session identifier from the ToolSession.
// Prefers ChatSessionID (chat app) then RoutingTarget (for phantom convs);
// returns empty when neither is set, in which case the workspace is
// treated as cross-session by default.
func sessionIDFor(sess *ToolSession) string {
	if sess == nil {
		return ""
	}
	if sess.ChatSessionID != "" {
		return "chat:" + sess.ChatSessionID
	}
	if sess.RoutingTarget != "" {
		return sess.RoutingTarget
	}
	return ""
}

// intArgOr extracts an integer-valued arg, accepting the common
// shapes LLMs emit (real int, JSON-decoded float64, stringified
// digits). Returns def on missing/invalid input.
func intArgOr(args map[string]any, key string, def int) int {
	v, ok := args[key]
	if !ok || v == nil {
		return def
	}
	switch t := v.(type) {
	case int:
		return t
	case int64:
		return int(t)
	case float64:
		return int(t)
	case string:
		var n int
		if _, err := fmt.Sscanf(strings.TrimSpace(t), "%d", &n); err == nil {
			return n
		}
	}
	return def
}

func boolArg(args map[string]any, key string) bool {
	v, ok := args[key]
	if !ok || v == nil {
		return false
	}
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return strings.EqualFold(strings.TrimSpace(t), "true")
	}
	return false
}

// ----------------------------------------------------------------------
// file-op handlers (rm / run)
// ----------------------------------------------------------------------

func handleRm(args map[string]any, sess *ToolSession) (string, error) {
	if sess == nil || sess.WorkspaceDir == "" {
		return "", fmt.Errorf("rm requires an active workspace (call workspace(action=create) first or workspace(action=use, id=...))")
	}
	rel := strings.TrimSpace(StringArg(args, "path"))
	if rel == "" {
		return "", fmt.Errorf("path is required")
	}
	abs, err := ResolveWorkspacePath(sess.WorkspaceDir, rel)
	if err != nil {
		return "", fmt.Errorf("resolve path: %w", err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("stat %q: %w", rel, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%q is a directory; use run with `rm -r` if you really need to remove a directory", rel)
	}
	if err := safefile.RemoveIn(sess.WorkspaceDir, abs); err != nil {
		return "", fmt.Errorf("remove %q: %w", rel, err)
	}
	return fmt.Sprintf("Deleted %s.", filepath.Base(rel)), nil
}

// resolveRunCwd turns the cwd_root / cwd pair into an absolute directory the
// command may start in, or "" when the caller named none.
//
// The refusal LISTS the registered roots rather than saying the one supplied is
// wrong. A model that guessed cannot discover the right answer from "unknown
// root", and the roots are a short, per-user list that this package can read
// directly — so the cheapest fix for a wrong guess is to print the choices at
// the moment the guess fails.
func resolveRunCwd(args map[string]any, sess *ToolSession) (string, error) {
	ref := strings.TrimSpace(StringArg(args, "cwd_root"))
	rel := strings.TrimSpace(StringArg(args, "cwd"))
	// "workspace" is where a command starts anyway, and the guess a model makes
	// for "start where you normally do". Read it as no root rather than as a
	// root nobody registered, which answered with a refusal that contradicted
	// itself (a constraint naming a missing source, then "omit it").
	if strings.EqualFold(ref, "workspace") || ref == "." {
		if rel != "" && rel != "." {
			return "", fmt.Errorf("the command already starts in the workspace, so cwd_root %q is not needed; to start in a folder inside it, begin the command with cd %s && . Nothing ran.", ref, rel)
		}
		return "", nil
	}
	if ref == "" {
		// A cwd without a root is the mistake worth naming: silently starting in
		// the workspace would look like the folder was empty.
		if rel != "" {
			return "", fmt.Errorf("cwd needs cwd_root to say which registered root it is relative to. Nothing ran.%s", knownRootsSuffix(sess))
		}
		return "", nil
	}
	if rel == "" {
		// The root itself, which a scope names as ".". Defaulting rather than
		// refusing because "start in this root" is the ordinary request for a
		// binary that runs at the base of a tree, and making it type the spelling
		// would be ceremony over a value with one sensible meaning.
		rel = "."
	}
	user, person, agentID := "", "", ""
	if sess != nil {
		user, person, agentID = sess.Username, sess.StorePerson, sess.AgentID
	}
	// Never trusted: a command run here is whatever the model wrote, so a
	// root that only admin-built tools may reach (a file store) refuses it.
	abs, err := ResolvePathScope(user, person, agentID, ref, rel, false)
	if err != nil {
		if !rootRegistered(user, ref) {
			return "", fmt.Errorf("cwd_root %q is not a registered root. Nothing ran.%s", ref, knownRootsSuffix(sess))
		}
		return "", fmt.Errorf("%w%s", err, knownRootsSuffix(sess))
	}
	return abs, nil
}

// rootRegistered reports whether ref names one of the user's registered roots.
func rootRegistered(user, ref string) bool {
	for _, r := range PathScopeRoots(user) {
		if r.Ref == ref {
			return true
		}
	}
	return false
}

// knownRootsSuffix names what IS registered, or says plainly that nothing is.
func knownRootsSuffix(sess *ToolSession) string {
	user := ""
	if sess != nil {
		user = sess.Username
	}
	roots := PathScopeRoots(user)
	if len(roots) == 0 {
		return " No roots are registered in this deployment, so cwd_root cannot be used here; omit it and the command runs in the workspace."
	}
	refs := make([]string, 0, len(roots))
	for _, r := range roots {
		refs = append(refs, strconv.Quote(r.Ref))
	}
	return " Registered roots: " + strings.Join(refs, ", ") + "."
}

func handleRun(args map[string]any, sess *ToolSession) (string, error) {
	if _, err := EnsureSessionWorkspace(sess); err != nil {
		return "", fmt.Errorf("run: %w", err)
	}
	cmd := strings.TrimSpace(StringArg(args, "command"))
	if cmd == "" {
		return "", fmt.Errorf("command is required")
	}
	if msg := flagToolInvocation(cmd, sess); msg != "" {
		return "", fmt.Errorf("%s", msg)
	}
	// Optional env: {"KEY":"val"} exposed to the command as $KEY / os.environ —
	// so a debug run can supply the same variables a registered shell tool gets,
	// and only those: the names refused to a tool's caller (the framework's
	// GOHORT_*, and what a shell or interpreter reads for code to run) are
	// refused here too, naming the key.
	var extraEnv map[string]string
	if raw, ok := args["env"].(map[string]any); ok && len(raw) > 0 {
		extraEnv = make(map[string]string, len(raw))
		for k, v := range raw {
			k = strings.TrimSpace(k)
			if sandbox.CallerEnvNameRefused(k) {
				Log("[workspace] refused env %s on a run: a name a caller may not set", k)
				return "", fmt.Errorf("env %s cannot be set: it is one the framework or a shell reads for what to run", k)
			}
			extraEnv[k] = fmt.Sprint(v)
		}
	}
	// Optional working directory. It is a SCOPED reference, never a free path:
	// under bubblewrap the sandbox bind-mounts the directory to make it
	// reachable at all, so a cwd the model could name outright would be a read
	// escape from the workspace — the exact hole the workspace exists to close.
	// Resolving through the registered roots means the folder was put there by
	// an admin and proved to be inside one, traversal and symlinks included.
	//
	// Under Seatbelt this buys no extra reading (that backend allows reads
	// filesystem-wide already, see scopesReads) and the gate still applies,
	// because a check that holds on one backend and not the other is a check
	// nobody can reason about.
	workDir, err := resolveRunCwd(args, sess)
	if err != nil {
		return "", err
	}

	// The TURN's context, not Background, for the reason temptool dispatch
	// gives and one more. Background drops every value on the way to the
	// sandbox: the privacy connector AND the workspace's own reach ceiling.
	// Both default to "allowed" when absent, so losing them does not fail
	// safe, it fails OPEN. That is how an agent told "your workspace may not
	// open connections" by the fetch hook got out anyway on the next call by
	// running python urllib: the hook read the ceiling off the session and
	// refused, the namespace never saw it and stayed on the host's network.
	ctx, cancel := context.WithTimeout(sess.Context(), runTimeout)
	defer cancel()
	ctx = sess.ContextWithNetworkConnector(ctx)
	ctx = sess.ContextWithSandboxCaller(ctx)
	// Run with the iterate-and-test hook attached so `from gohort
	// import fetch` works exactly as it does when this same script
	// gets dispatched later as a registered shell-mode tool. Without
	// this the script would raise HookError("GOHORT_HOOK_PATH not
	// set"), Builder would conclude fetch doesn't work in the shell,
	// and rewrite the tool wrongly. Capabilities: fetch / log /
	// browse_page — the common probe surface. secret:* and fetch_via:*
	// stay explicit so a tool that needs credentials still has to
	// declare them in its tool record.
	res := sandbox.RunSandboxedShellIn(ctx, sandbox.ShellRun{
		Command:      cmd,
		WorkspaceDir: sess.WorkspaceDir,
		WorkDir:      workDir,
		Env:          extraEnv,
		// fetch / log / browse_page — the common probe surface. secret:* and
		// fetch_via:* stay explicit so a tool that needs credentials still has
		// to declare them in its tool record.
		HookCapabilities: []string{"fetch", "log", "browse_page", "proxy"},
		HookSession:      sess,
		// An ordinary HTTP client (pip, npm, requests) reaches out through
		// the run's relay, as curl and git already do (core/sandbox
		// relay.go).
		Proxy: true,
	})
	output := strings.TrimSpace(res.Output)
	if len(output) > runMaxOutput {
		totalLines := strings.Count(output, "\n") + 1
		truncated := output[:runMaxOutput]
		shown := strings.Count(truncated, "\n") + 1
		output = truncated + fmt.Sprintf(
			"\n... [TRUNCATED: showing lines 1–%d of %d total (%d chars).]",
			shown, totalLines, len(output))
	}
	// A credential is never granted here (see HookCapabilities above), and
	// the hook's refusal says only that. Observed: Builder probed an LLM
	// endpoint with `from gohort import fetch_via`, got "not granted", and
	// had to work out by trial where a credentialed call does run.
	if strings.Contains(output, `"fetch_via" not granted`) {
		output += "\n[fetch_via is not available in the workspace shell. Probe the endpoint with the credential's own fetch tool, or put the call in an app data source/action or a registered tool that declares fetch_via:<cred>.]"
	}
	if res.TimedOut {
		notice := fmt.Sprintf("\n[TIMED OUT after %s: command killed.]", runTimeout)
		if output == "" {
			return strings.TrimPrefix(notice, "\n"), nil
		}
		return output + notice, nil
	}
	if res.Err != nil {
		if output == "" {
			return fmt.Sprintf("[exit: %v, no output]", res.Err), nil
		}
		return output + fmt.Sprintf("\n[exit: %v]", res.Err), nil
	}
	return output, nil
}

// cmdIdent matches identifier-shaped tokens in a shell command. Tool names are
// verb_noun by convention, so requiring an underscore below keeps bare words
// (`workspace`, `date`, `image`) from ever being mistaken for a tool.
var cmdIdent = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

// flagToolInvocation returns a corrective message when a command tries to
// reach a gohort TOOL as though it were a shell binary or a Python module,
// and "" when the command is ordinary shell.
//
// Observed twice, once with the tool absent from the catalog and once with it
// present: `python -c "from tools import get_top_stories"`, then
// `python3 -c "subprocess.run([sys.executable, '-m', 'get_top_stories'])"`.
// Tools are not on PATH and are not importable, so both spend a
// confirmation-gated round to arrive at ENOENT. The model then has to infer
// what went wrong from a Python traceback, which says nothing about tools.
//
// The belief is not baseless: this IS the sandbox that shell-mode tools run
// in, and their bodies ARE Python. Only the last step is wrong. So the answer
// is to say which door to use, not to pretend the resemblance isn't there.
func flagToolInvocation(cmd string, sess *ToolSession) string {
	if sess == nil {
		return ""
	}
	custom := map[string]bool{}
	for _, t := range sess.CopyTempTools() {
		custom[t.Name] = true
	}
	reachable := SandboxReachableNames()
	for _, loc := range cmdIdent.FindAllStringIndex(cmd, -1) {
		name := cmd[loc[0]:loc[1]]
		if !strings.Contains(name, "_") || reachable[name] {
			continue
		}
		// A token that continues into a path or a filename is data, not an
		// invocation — `cat get_top_stories.py` stays a legal thing to run.
		if loc[1] < len(cmd) && (cmd[loc[1]] == '.' || cmd[loc[1]] == '/') {
			continue
		}
		if loc[0] > 0 && (cmd[loc[0]-1] == '/' || cmd[loc[0]-1] == '.') {
			continue
		}
		// Nor is one running into a glob: `find . -name 'some_tool*'` looks
		// for files named after the tool, which is the right way to find a
		// tool's script, and was refused twice in one Builder session.
		if (loc[1] < len(cmd) && strings.ContainsRune("*?[", rune(cmd[loc[1]]))) || (loc[0] > 0 && cmd[loc[0]-1] == '*') {
			continue
		}
		switch {
		case custom[name] && !sess.HasTool(name):
			// The lazy-schema split: the model was shown this tool by name and
			// description with no callable schema, which is the exact condition
			// that produces this workaround. Name the one call that fixes it.
			// Said as a condition: the session's tool list is the catalog the
			// turn began with, which a custom tool added later and a load_tool
			// since are not in, so "not loaded" here may be untrue.
			return fmt.Sprintf("%q is one of your custom tools, not a shell command: it is not on PATH and not an importable module, so this would only fail. Call %s({...}) directly; if its schema is not loaded, call load_tool(names=[%q]) first. Do not try to reach it through the shell.",
				name, name, name)
		case custom[name] || sess.HasTool(name):
			return fmt.Sprintf("%q is a tool you already have, not a shell command: it is not on PATH and not an importable module. Call %s({...}) directly instead of going through the shell.",
				name, name)
		}
	}
	return ""
}

// validProbeName: letters/digits/underscore/dash/dot/plus, length 1-64.
// Mirrors typical Unix binary naming and rejects anything that could
// inject shell metachars into the `command -v` invocation below.
var validProbeName = regexp.MustCompile(`^[a-zA-Z0-9_\-+.]{1,64}$`)

// handleProbe answers "is binary X installed in the sandbox?" without
// exposing arbitrary shell execution. Runs `command -v <validated>` in
// the same bubblewrap sandbox temp-tool dispatch uses, so what this
// reports matches what an authored tool would see at dispatch time.
// Safe to call without user confirmation: name is validated to
// identifier characters before reaching the shell.
//
// Replaces the standalone sandbox_probe tool — same logic, folded
// into workspace so the LLM's catalog has one fewer top-level entry.
func handleProbe(args map[string]any, sess *ToolSession) (string, error) {
	name := strings.TrimSpace(StringArg(args, "name"))
	if name == "" {
		return "", fmt.Errorf("name is required")
	}
	if !validProbeName.MatchString(name) {
		return "", fmt.Errorf("invalid binary name %q: must be identifier characters only (letters, digits, _, -, +, .)", name)
	}
	// Same reason as handleRun: Background would hand a probe the host's
	// network because the ceilings ride the context and both default open.
	ctx, cancel := context.WithTimeout(sess.Context(), 5*time.Second)
	defer cancel()
	cmd := "command -v " + name + " 2>/dev/null || true"
	ctx = sess.ContextWithNetworkConnector(ctx)
	ctx = sess.ContextWithSandboxCaller(ctx)
	res := RunSandboxedShellPipe(ctx, cmd, "")
	// A probe that could not RUN has learned nothing about the binary. Reading
	// its empty output as "not available" is the worst possible answer: it is
	// confident, specific, and wrong, and it sends the model off redesigning a
	// tool around a missing dependency that is not missing. Since confinement
	// became mandatory this is a reachable state on any host with no backend,
	// where every probe would otherwise report every binary absent.
	if res.Err != nil {
		return fmt.Sprintf("The probe for %q could not run, so nothing is known about whether it exists: %v "+
			"This is a fault in the execution path, not an answer about the binary: do not redesign the tool around it.",
			name, res.Err), nil
	}
	output := strings.TrimSpace(res.Output)
	if output == "" {
		return fmt.Sprintf("%q is NOT available in the sandbox. Pivot your design: either use a different binary or switch the tool's mode (api / pipeline / different shell tool).", name), nil
	}
	return fmt.Sprintf("%q is available at %s. Safe to use in shell-mode tools.", name, output), nil
}

// handleAttach delivers a workspace file to the user as an
// attachment. Routes by mime: image/* → sess.Images (inline-rendered
// in chat, bridged in phantom), audio/video → sess.Videos, anything
// else → sess.Files (download link in chat). Optional cleanup=true
// removes the file from the workspace after successful delivery —
// matches the one-shot lifecycle of producer-tool outputs (find /
// fetch / generate) where the file is no longer needed.
// AttachWorkspaceFile reads a file from the active session workspace,
// validates it, queues it onto the appropriate delivery channel
// (sess.Images / sess.Videos / sess.Files based on detected MIME), and
// optionally deletes the source after a successful queue. Returns a
// human-readable summary suitable for display in a tool result OR a log
// line.
//
// Shared between workspace(action="attach") and any reply-marker path
// (e.g. phantom's `[ATTACH: filename]` parser) so the plumbing — size
// cap, MIME routing, base64 encoding, cleanup semantics — is identical
// regardless of which surface invoked the attach.
func AttachWorkspaceFile(sess *ToolSession, relPath, displayName string, cleanup bool) (string, error) {
	if sess == nil {
		return "", fmt.Errorf("attach requires a session")
	}
	// Ensures the session HAS a workspace (auto-minting one when it doesn't).
	if _, err := EnsureSessionWorkspace(sess); err != nil {
		return "", fmt.Errorf("session workspace unavailable: %w", err)
	}
	relPath = strings.TrimSpace(relPath)
	if relPath == "" {
		return "", fmt.Errorf("path is required")
	}
	// A kept image id, not a file. The library lives outside the workspace by
	// design, so every attempt to attach one stat'd a path that was never going
	// to exist — and a kept picture could be RENDERED FROM but never SENT.
	//
	// That asymmetry cost a real session: asked for three reference photos the
	// agent read them straight off its own manifest, failed to attach each one,
	// invented a plausible storage URL and 404'd on it, and finally offered to
	// GENERATE fresh versions "so they become deliverable" — which would have
	// handed over three different faces as the references for three real people.
	// The one thing the whole provenance model exists to prevent, proposed as a
	// workaround for a missing verb.
	//
	// Every image id, not only a kept name: a recent picture's stable id
	// (image#r.7a3f9c2b) and its position (image#3) are what a render's
	// sources are named by, and attaching those failed the same way. Asked to
	// show the two pictures a blend was made from, the agent could not send
	// them by the ids it had, went looking by filename, and sent the right two
	// files under each other's names.
	if data, ok := ResolveRecentImage(sess, relPath); ok && len(data) > 0 {
		return attachBytes(sess, data, keptDisplayName(relPath, displayName)) + pictureShows(sess, data), nil
	}
	// An id for media that came in with this turn (media#1), not a file. Not
	// attached here: attach ships with the reply, and the reply goes back where
	// the media came from, so a contact's photo would be posted straight back to
	// them. Passing it on is send_message's, and the bare "stat media#1: no
	// such file" this used to say sent a meme handed over to post out as its
	// caption alone.
	if _, kind, ok := sess.ResolveInboundMedia(relPath); ok {
		if kind == "" {
			kind = "image"
		}
		return "", fmt.Errorf("%s is %s that came in with this turn, not a file in your workspace: to send it to a chat, put it in send_message attachments [%q]. attach only delivers workspace files with your reply", relPath, mediaKindWords(kind), relPath)
	}
	// The agent's own workspace, and nowhere else: a file another agent holds
	// is not this one's to send (core/workspace_agent.go).
	abs, err := ResolveWorkspacePath(sess.WorkspaceDir, relPath)
	if err != nil {
		return "", fmt.Errorf("resolve path: %w", err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("stat %q: %w", relPath, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%q is a directory, not a file", relPath)
	}
	if newer := renamedCopyThisTurn(sess, relPath); newer != "" {
		return "", fmt.Errorf("not attached: %q is an older file. This turn made a new file under the same name, and it is in your folder as %q because the name was taken: attach %q. "+
			"If the person really asked for the earlier %q, it can be sent on a later turn", relPath, newer, newer, relPath)
	}
	const maxAttach = 20 * 1024 * 1024
	if info.Size() > maxAttach {
		return "", fmt.Errorf("file too large: %d bytes (cap %d)", info.Size(), maxAttach)
	}
	// Read inside the workspace root, and held to the size checked above:
	// what is read is the file opened, whatever the path became meanwhile.
	data, err := readWorkspaceFile(sess.WorkspaceDir, abs, maxAttach)
	if err != nil {
		return "", fmt.Errorf("read %q: %w", relPath, err)
	}
	mime := media.ZipDocumentType(http.DetectContentType(data), relPath)
	// What it is, read before a cleanup removes it and its note.
	var what string
	if line := filenotes.LineFor(sess.WorkspaceDir, abs); line != "" {
		what = " It is " + line + "."
	}
	// A song's title goes in the file: a messaging connector names the clip
	// from it, since nothing else carries a name that far.
	if n, ok := filenotes.Get(sess.WorkspaceDir, abs); ok && n.Title != "" {
		data = media.WithID3Title(data, n.Title)
	}
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		displayName = filepath.Base(relPath)
	}
	channel := attachOn(sess, data, mime, relPath, displayName)
	var suffix string
	if cleanup {
		if err := safefile.RemoveIn(sess.WorkspaceDir, abs); err != nil {
			suffix = fmt.Sprintf(" (cleanup failed: %v)", err)
		} else {
			suffix = " (cleaned up from workspace)"
		}
	}
	return fmt.Sprintf("Attached %q (%s, %s) via %s channel.%s%s%s",
		displayName, mime, humanSize(info.Size()), channel, what, suffix, staleAttachWarning(sess, relPath, info)), nil
}

// staleAttachAge is how old a file attached on a turn that made nothing has
// to be before the attach says its age.
const staleAttachAge = 10 * time.Minute

// staleAttachWarning names a file that this turn did NOT produce.
//
// The workspace root is per user and shared by every session, agent and turn,
// so "a plausible-looking file in it" and "what I just made" are different
// questions — and the attach path could not tell them apart. What that looked
// like live: a render never happened, the agent listed the workspace, picked
// two gen-*.png from an earlier session, attached them, and presented them as
// the variations it had just been asked for. Both calls returned "Attached",
// because both were.
//
// A warning rather than a refusal: re-sending an older picture is a real and
// ordinary request ("send me that one again"). What must not happen is it
// passing SILENTLY as this turn's work.
func staleAttachWarning(sess *ToolSession, relPath string, info os.FileInfo) string {
	if sess == nil || sess.Detached {
		return "" // a detached call has no turn to have staged anything in
	}
	staged := sess.StagedFiles()
	if len(staged) == 0 {
		// Nothing made this turn, so nothing of this turn's to confuse it
		// with. But something made a minute ago, by an agent this one ran or
		// a task that finished, is easily taken for it: "send the attachment"
		// went out as a song nine days old under the new song's name. So an
		// old file still says how old it is.
		if age := time.Since(info.ModTime()); age > staleAttachAge {
			return fmt.Sprintf(" NOTE: this file was last written %s ago, and nothing was made this turn. If the person asked for something just made, this is not it: say so rather than send it as new.", humanAge(age))
		}
		return ""
	}
	base := filepath.Base(relPath)
	for _, name := range staged {
		if name == relPath || filepath.Base(name) == base {
			return ""
		}
	}
	return fmt.Sprintf(" NOTE: this file is NOT one your tools produced this turn (it was already in the workspace, last written %s ago). This turn produced: %s."+
		" If you meant to send what you just made, attach one of those instead: do not describe this one as something you have just created.",
		humanAge(time.Since(info.ModTime())), strings.Join(staged, ", "))
}

// renamedCopyThisTurn is the copy this turn made of relPath under a numbered
// name ("song-2.mp3" for "song.mp3"), when relPath itself is not this turn's,
// or "". A file another agent made and handed back takes the next free name
// when the folder already holds one (freeFileName in orchestrate), and the
// other agent's reply calls it by the name it saved: an agent going by that
// name attached its own older file, of any kind, and sent it as the new one.
// Refused rather than warned: the warning comes after the old file is already
// on its way.
func renamedCopyThisTurn(sess *ToolSession, relPath string) string {
	if sess == nil || sess.Detached {
		return ""
	}
	staged := sess.StagedFiles()
	base := filepath.Base(relPath)
	for _, name := range staged {
		if name == relPath || filepath.Base(name) == base {
			return ""
		}
	}
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for _, name := range staged {
		b := filepath.Base(name)
		if filepath.Ext(b) != ext || !strings.HasPrefix(b, stem+"-") {
			continue
		}
		n := strings.TrimSuffix(strings.TrimPrefix(b, stem+"-"), ext)
		if n != "" && strings.Trim(n, "0123456789") == "" {
			return name
		}
	}
	return ""
}

// humanAge renders a file's age the way the warning needs to read it: coarse,
// and never in a unit that invites the model to quote it at the user.
func humanAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "under a minute"
	case d < time.Hour:
		return fmt.Sprintf("%d minutes", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d hours", int(d.Hours()))
	default:
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	}
}

// attachOn queues data on the channel its type calls for and names it:
// image, audio/video, or file. By what the bytes are, and for audio the
// sniffer cannot place (an untagged MP3, Ogg, Opus, FLAC, raw AAC) by the
// file's name, since a song queued as a file never reaches a messaging
// channel.
func attachOn(sess *ToolSession, data []byte, mime, name, displayName string) string {
	switch {
	case strings.HasPrefix(mime, "image/"):
		sess.AppendImage(base64.StdEncoding.EncodeToString(data))
		return "image"
	case strings.HasPrefix(mime, "audio/"), strings.HasPrefix(mime, "video/"), media.IsUnsniffedAudio(mime, name):
		sess.AppendVideo(base64.StdEncoding.EncodeToString(data))
		return "audio/video"
	}
	sess.AppendFile(FileAttachment{
		Name: displayName, MimeType: mime,
		Data: base64.StdEncoding.EncodeToString(data), Size: len(data),
	})
	return "file"
}

// attachBytes delivers already-resolved bytes on the channel their type calls
// for. Split out of AttachWorkspaceFile so a kept image takes exactly the same
// route to the user as a file does — a second delivery path is how one of them
// ends up quietly not supporting video, or not reporting its size.
func attachBytes(sess *ToolSession, data []byte, displayName string) string {
	mime := media.ZipDocumentType(http.DetectContentType(data), displayName)
	channel := attachOn(sess, data, mime, displayName, displayName)
	// No cleanup clause: a kept image is deliberately durable, and sending a
	// copy must never consume the library entry.
	return fmt.Sprintf("Attached %q (%s, %s) via %s channel. The kept image is unchanged and still available under that id.",
		displayName, mime, humanSize(int64(len(data))), channel)
}

// pictureShows is what an attached picture shows, from the record kept when it
// was saved, so the line the agent writes about it comes from the picture and
// not from the agent's memory of which was which.
func pictureShows(sess *ToolSession, data []byte) string {
	if about := strings.TrimSpace(sess.RecentImageAbout(data)); about != "" {
		return " It shows: " + about + ". Describe it as that."
	}
	return ""
}

// keptDisplayName gives an attached kept image a filename a person can read.
// The id itself ("image#dale_ref") carries a character no filesystem wants and
// means nothing to whoever receives it.
func keptDisplayName(ref, displayName string) string {
	if n := strings.TrimSpace(displayName); n != "" {
		return n
	}
	name := ref
	if i := strings.Index(ref, "#"); i >= 0 {
		name = ref[i+1:]
	}
	if name = strings.TrimSpace(name); name == "" {
		name = "image"
	}
	return name + ".png"
}

func handleAttach(args map[string]any, sess *ToolSession) (string, error) {
	if title := strings.TrimSpace(StringArg(args, "title")); title != "" && sess != nil {
		if abs, err := ResolveWorkspacePath(sess.WorkspaceDir, StringArg(args, "path")); err == nil {
			if info, err := os.Stat(abs); err == nil && !info.IsDir() {
				filenotes.SetTitle(sess.WorkspaceDir, abs, title)
			}
		}
	}
	return AttachWorkspaceFile(sess,
		StringArg(args, "path"),
		StringArg(args, "name"),
		boolArg(args, "cleanup"))
}

// handleDescribe names a workspace file (core/filenotes): what it is, kept
// with it, shown wherever it is listed or attached.
func handleDescribe(args map[string]any, sess *ToolSession) (string, error) {
	if sess == nil {
		return "", fmt.Errorf("describe requires a session")
	}
	if _, err := EnsureSessionWorkspace(sess); err != nil {
		return "", fmt.Errorf("session workspace unavailable: %w", err)
	}
	rel := strings.TrimSpace(StringArg(args, "path"))
	title := strings.TrimSpace(StringArg(args, "title"))
	if rel == "" || title == "" {
		return "", fmt.Errorf("describe needs path and title")
	}
	abs, err := ResolveWorkspacePath(sess.WorkspaceDir, rel)
	if err != nil {
		return "", fmt.Errorf("resolve path: %w", err)
	}
	if info, err := os.Stat(abs); err != nil || info.IsDir() {
		return "", fmt.Errorf("%q is not a file in the workspace", rel)
	}
	filenotes.SetTitle(sess.WorkspaceDir, abs, title)
	return fmt.Sprintf("Noted: %s is %s.", rel, filenotes.LineFor(sess.WorkspaceDir, abs)), nil
}

// handleViewImage runs the session LLM with vision on a workspace
// image file and returns its description. Used by the LLM to inspect
// a candidate before deciding to attach.
func handleViewImage(args map[string]any, sess *ToolSession) (string, error) {
	if sess == nil {
		return "", fmt.Errorf("view_image requires a session")
	}
	if _, err := EnsureSessionWorkspace(sess); err != nil {
		return "", fmt.Errorf("session workspace unavailable: %w", err)
	}
	rel := strings.TrimSpace(StringArg(args, "path"))
	if rel == "" {
		return "", fmt.Errorf("path is required")
	}
	data, err := viewableImage(sess, rel)
	if err != nil {
		return "", err
	}
	mime := http.DetectContentType(data)
	if !strings.HasPrefix(mime, "image/") {
		return "", fmt.Errorf("%q is %s, not an image: use cat for text", rel, mime)
	}
	// No model here reads images: neither form can work, and asking one to
	// describe a picture it is shown only a note about invites an invented
	// answer. Say so, so the agent tells the person rather than guessing.
	if !ImagesReadable() {
		return "", fmt.Errorf("no model on this deployment reads images (every configured model has \"Reads images\" off), so %s cannot be looked at. Tell the person: an administrator can turn \"Reads images\" on for a model that supports pictures, in Admin > Models", rel)
	}
	// The image itself, for the model's next step: a description is a second
	// model's reading, and a screenshot's small print or two pictures compared
	// side by side need the pixels. The same queue the image tools use to
	// show a model what it just made.
	if BoolArg(args, "show_me") {
		sess.AppendViewImageAs(data, "the workspace image "+rel)
		return fmt.Sprintf("%s is in front of you on your next step (%s).", rel, humanSize(int64(len(data)))), nil
	}
	if sess.LLM == nil {
		return "", fmt.Errorf("view_image requires an LLM bound to the session")
	}
	prompt := strings.TrimSpace(StringArg(args, "prompt"))
	if prompt == "" {
		prompt = "Describe what's in this image briefly (1-2 sentences). Focus on subject, scene, anything notable."
	}
	resp, err := sess.LLM.Chat(context.Background(),
		[]Message{{Role: "user", Content: prompt, Images: [][]byte{data}}},
		WithCaller("workspace/view_image"),
		WithMaxRetries(0),
		WithThink(false),
	)
	if err != nil {
		return "", fmt.Errorf("vision-LLM call: %w", err)
	}
	if resp == nil || strings.TrimSpace(resp.Content) == "" {
		return "(no response from vision-LLM)", nil
	}
	return strings.TrimSpace(resp.Content), nil
}

// viewableImage is the picture ref names: something sent to the agent
// (media#N), a picture in its recent or kept images (image#..., which holds a
// photo the person just sent), or a workspace path. Looking is not sending, so
// the echo rules that keep a person's photo from being posted back to them do
// not apply. A picture handed to a model that does not read images reaches it
// as a description that names these references (the image gate), and this is
// how that model asks about what the description left out.
func viewableImage(sess *ToolSession, ref string) ([]byte, error) {
	if b64, kind, ok := sess.ResolveInboundMedia(ref); ok {
		if kind != "" && kind != "image" {
			return nil, fmt.Errorf("%s is a %s, not a picture", ref, kind)
		}
		data, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, fmt.Errorf("%s could not be read: %w", ref, err)
		}
		return data, nil
	}
	if strings.HasPrefix(strings.ToLower(ref), "image#") {
		if data, ok := ResolveRecentImage(sess, ref); ok && len(data) > 0 {
			return data, nil
		}
		if data, ok := ResolveKeptImage(sess, ref); ok && len(data) > 0 {
			return data, nil
		}
		return nil, fmt.Errorf("no picture %s here. %s", ref, viewableList(sess))
	}
	abs, err := ResolveWorkspacePath(sess.WorkspaceDir, ref)
	if err != nil {
		return nil, fmt.Errorf("resolve path: %w", err)
	}
	data, err := safefile.ReadFileIn(sess.WorkspaceDir, abs)
	if err != nil {
		return nil, fmt.Errorf("read %q: %w. %s", ref, err, viewableList(sess))
	}
	return data, nil
}

// viewableList says what pictures a reference can name, for a miss.
func viewableList(sess *ToolSession) string {
	var parts []string
	if n := sess.InboundMediaCount(); n > 0 {
		parts = append(parts, fmt.Sprintf("Sent to you: media#1 to media#%d.", n))
	}
	if m := strings.TrimSpace(RecentImageManifest(sess)); m != "" {
		parts = append(parts, "Your images:\n"+m)
	}
	if len(parts) == 0 {
		return "path can also be a media#N someone sent you or an image#N handle."
	}
	return strings.Join(parts, " ")
}

// humanSize formats bytes for human-readable display in tool results.
func humanSize(n int64) string {
	const (
		kb = int64(1024)
		mb = kb * 1024
	)
	switch {
	case n >= mb:
		return fmt.Sprintf("%.1f MB", float64(n)/float64(mb))
	case n >= kb:
		return fmt.Sprintf("%.1f KB", float64(n)/float64(kb))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// handleEdit replaces text inside one workspace file. Exactly one match
// unless all is set: a find that matches nothing is aimed at a version the
// file no longer has, and one that matches several places cannot say which.
func handleEdit(args map[string]any, sess *ToolSession) (string, error) {
	if _, err := EnsureSessionWorkspace(sess); err != nil {
		return "", fmt.Errorf("edit: %w", err)
	}
	rel, _ := args["path"].(string)
	find, _ := args["find"].(string)
	replace, _ := args["replace"].(string)
	all, _ := args["all"].(bool)
	if strings.TrimSpace(rel) == "" || find == "" {
		return "", fmt.Errorf("edit needs path and find")
	}
	abs, err := ResolveWorkspacePath(sess.WorkspaceDir, rel)
	if err != nil {
		return "", err
	}
	data, err := safefile.ReadFileIn(sess.WorkspaceDir, abs)
	if err != nil {
		return "", fmt.Errorf("no file %q in the workspace", rel)
	}
	// Matched as Anvil's edit_file and Builder's app patches are
	// (core/editmatch): CRLF line endings, curly quotes and dashes, and
	// spaces at line ends do not make a find miss, and a miss says where its
	// lines really are.
	text := string(data)
	m := editmatch.Find(text, find, replace)
	switch n := len(m.Spans); {
	case n == 0 && editmatch.AlreadyApplied(text, replace):
		return "", fmt.Errorf("that text does not appear in %s, but the replacement is already there, so this edit may have been made already. Read the file (workspace cat) to check before editing again", rel)
	case n == 0:
		return "", fmt.Errorf("that text does not appear in %s.%s", rel, editmatch.Hint(text, find))
	case n > 1 && !all:
		return "", fmt.Errorf("that text appears %d times in %s: extend find with the surrounding lines until it is unique, or pass all=true to replace every one", n, rel)
	}
	text = m.Apply(text)
	if err := safefile.WriteFileIn(sess.WorkspaceDir, abs, []byte(text), 0600); err != nil {
		return "", fmt.Errorf("write %s: %w", rel, err)
	}
	if all {
		return fmt.Sprintf("Replaced %d occurrence(s) in %s.%s", len(m.Spans), rel, m.Tier.Note()), nil
	}
	return fmt.Sprintf("Replaced 1 occurrence in %s (%d bytes now).%s", rel, len(text), m.Tier.Note()), nil
}

// What a workspace call reads or writes, so the agent loop can drop a result
// a later call made stale (core's dropSupersededResults). Files are keyed
// "file|<path>"; a read adds how it read ("|cat", "|grep:{...}"), so a write
// to the path makes every earlier read of it stale and only an identical read
// replaces another. Switching or removing a workspace re-points every path:
// it writes "file", which is under all of them. run declares nothing: what a
// command changed is unknown, and keeping a result is the safe side.
func wsPath(args map[string]any) string {
	p := strings.TrimSpace(StringArg(args, "path"))
	if p == "" {
		return ""
	}
	return filepath.ToSlash(filepath.Clean(strings.TrimPrefix(p, "./")))
}

func wsRead(action string) func(map[string]any) (string, bool) {
	return func(args map[string]any) (string, bool) {
		p := wsPath(args)
		if p == "" {
			return "", false
		}
		rest := map[string]any{}
		for k, v := range args {
			if k != "action" && k != "path" {
				rest[k] = v
			}
		}
		how := action
		if len(rest) > 0 {
			b, _ := json.Marshal(rest) // map keys marshal sorted
			how += ":" + string(b)
		}
		return "file|" + p + "|" + how, false
	}
}

// timelinePaths reads timeline's paths: a list, or one path given as a
// string.
func timelinePaths(args map[string]any) []string {
	var out []string
	switch v := args["paths"].(type) {
	case []any:
		for _, p := range v {
			if s, ok := p.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
	case []string:
		out = append(out, v...)
	case string:
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

// wsTimeline is what a timeline call reads: every file it names.
func wsTimeline(args map[string]any) (string, bool) {
	paths := timelinePaths(args)
	if len(paths) == 0 {
		return "", false
	}
	sort.Strings(paths)
	rest := map[string]any{}
	for k, v := range args {
		if k != "action" && k != "paths" {
			rest[k] = v
		}
	}
	b, _ := json.Marshal(rest)
	return "file|" + strings.Join(paths, ",") + "|timeline:" + string(b), false
}

func wsWrite(args map[string]any) (string, bool) {
	if p := wsPath(args); p != "" {
		return "file|" + p, true
	}
	return "", false
}

func wsSwitch(map[string]any) (string, bool) { return "file", true }

// readWorkspaceFile reads a file under root through no link out of it, and
// refuses one over max bytes by the size of the file it opened.
func readWorkspaceFile(root, path string, max int64) ([]byte, error) {
	f, err := safefile.OpenIn(root, path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Size() > max {
		return nil, fmt.Errorf("file too large: %d bytes (cap %d)", info.Size(), max)
	}
	return io.ReadAll(io.LimitReader(f, max+1))
}

// --- the skim hint ----------------------------------------------------------

// skimHintBytes is the size past which a file read line by line gets the
// skim hint: a log this big is not read, it is skimmed.
const skimHintBytes = 5 << 20

// skimHinted remembers, per session, the files that have had the hint, so it
// is said once a file and not on every grep of it. Cleared whole when it
// grows past a bound: a session that outlives that only hears it again.
var skimHinted = struct {
	sync.Mutex
	seen map[string]bool
}{seen: map[string]bool{}}

// withSkimHint adds, to a read of a large file, one line saying patterns and
// timeline exist. A model reaches for head and grep because it knows them;
// patterns is a name in a list of actions until it is said at the moment
// the agent is doing the slow thing. Said once per file per session, and only
// on a read that worked.
func withSkimHint(sess *ToolSession, rel string) func(string, error) (string, error) {
	return func(out string, err error) (string, error) {
		if err != nil || sess == nil || strings.TrimSpace(rel) == "" {
			return out, err
		}
		abs, rerr := ResolveWorkspacePath(sess.WorkspaceDir, rel)
		if rerr != nil {
			return out, err
		}
		fi, serr := os.Stat(abs)
		if serr != nil || fi.IsDir() || fi.Size() < skimHintBytes {
			return out, err
		}
		if !firstSkim(sess, abs) {
			return out, err
		}
		return skimLine([]string{rel + " is " + humanBytes(fi.Size())}) + out, err
	}
}

// firstSkim marks abs as told to sess, and reports whether this is the first
// time.
func firstSkim(sess *ToolSession, abs string) bool {
	key := fmt.Sprintf("%p|%s", sess, abs)
	skimHinted.Lock()
	defer skimHinted.Unlock()
	if skimHinted.seen[key] {
		return false
	}
	if len(skimHinted.seen) > 10000 {
		skimHinted.seen = map[string]bool{}
	}
	skimHinted.seen[key] = true
	return true
}

// skimLine is the hint, for files named with their sizes ("logs/app.log is
// 40 MB). It goes in front of the result: at the end it was the first thing
// cut when a small context window held a result to 4KB.
func skimLine(sized []string) string {
	return "[" + strings.Join(sized, ", ") + ": rather than reading a large log a slice at a time, workspace patterns gives its shape in one page (its kinds of line, the unusual ones first, each with a line number), and timeline shows what several logs said around one moment.]\n\n"
}

// withRunSkimHint is the hint for a shell command: the large files in the
// workspace the command names, by path, by file name, or by a folder they
// are in ("cd logs && grep ... *" names everything in logs/). An agent
// working through run never touched the read actions, so never heard of
// patterns. Said once per file per session, and only when the command ran.
func withRunSkimHint(sess *ToolSession, command string) func(string, error) (string, error) {
	return func(out string, err error) (string, error) {
		if err != nil || sess == nil || sess.WorkspaceDir == "" || strings.TrimSpace(command) == "" {
			return out, err
		}
		words := map[string]bool{}
		for _, w := range strings.FieldsFunc(command, func(r rune) bool {
			return strings.ContainsRune(" \t\n;&|<>()'\"=`$", r)
		}) {
			words[strings.Trim(strings.TrimPrefix(w, "./"), "/")] = true
		}
		var sized []string
		seen := 0
		filepath.WalkDir(sess.WorkspaceDir, func(path string, d os.DirEntry, werr error) error {
			if werr != nil || seen > 2000 {
				return filepath.SkipDir
			}
			seen++
			rel, _ := filepath.Rel(sess.WorkspaceDir, path)
			if d.IsDir() {
				if rel != "." && (strings.HasPrefix(d.Name(), ".") || strings.Count(rel, string(filepath.Separator)) >= 3) {
					return filepath.SkipDir
				}
				return nil
			}
			if !runNames(words, rel) {
				return nil
			}
			fi, ierr := d.Info()
			if ierr != nil || fi.Size() < skimHintBytes || !firstSkim(sess, path) {
				return nil
			}
			sized = append(sized, rel+" is "+humanBytes(fi.Size()))
			return nil
		})
		if len(sized) == 0 {
			return out, err
		}
		return skimLine(sized) + out, err
	}
}

// runNames is whether a command's words name a workspace file: its path, its
// name, or one of the folders it is in.
func runNames(words map[string]bool, rel string) bool {
	if words[rel] || words[filepath.Base(rel)] {
		return true
	}
	for dir := filepath.Dir(rel); dir != "." && dir != "/"; dir = filepath.Dir(dir) {
		if words[dir] {
			return true
		}
	}
	return false
}

// humanBytes is 42 MB, 1.3 GB.
func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%d MB", n>>20)
	}
	return fmt.Sprintf("%d KB", n>>10)
}

// --- the agent's own folder ---------------------------------------------------

// ownFolderID is what workspace use takes to go back to the agent's own
// folder after switching away from it.
const ownFolderID = "own"

// ownFolder is the folder an agent's turns run in when no workspace has been
// switched to: its family's (core/workspace_agent.go). None for a session
// working for no agent.
func ownFolder(sess *ToolSession) (string, bool) {
	if sess == nil || strings.TrimSpace(sess.Username) == "" {
		return "", false
	}
	f := sess.WorkspaceFamily()
	if f == "" {
		return "", false
	}
	dir, err := EnsureAgentWorkspaceDir(sess.Username, f)
	if err != nil {
		return "", false
	}
	return dir, true
}

// ownFolderLine is the first line of list: the agent's own folder, whether
// it is the active one, and what is in it. list used to say "No workspaces:
// use action=create" while the agent's own folder held the files it was
// asked about; the agent made a new, empty workspace, switched into it, and
// went looking for the files across the whole machine.
func ownFolderLine(sess *ToolSession) string {
	dir, ok := ownFolder(sess)
	if !ok {
		return ""
	}
	state := "not active: use id=own goes back to it"
	if filepath.Clean(sess.WorkspaceDir) == filepath.Clean(dir) {
		state = "active now"
	}
	return fmt.Sprintf("- id=own  your own folder (%s)  holds: %s\n", state, folderContents(dir))
}

// setAsideNote is added to create's result when switching away left files
// behind in the folder the agent was working in: they are not visible from
// the new workspace.
func setAsideNote(sess *ToolSession, prior string) string {
	dir, ok := ownFolder(sess)
	if !ok || filepath.Clean(prior) != filepath.Clean(dir) {
		return ""
	}
	if got := folderContents(dir); got != "nothing" {
		return " Your own folder, which holds " + got + ", is not visible from here; workspace use id=own goes back to it."
	}
	return ""
}

// folderContents names the top of a folder: "logs/ (4 files), notes.md", or
// "nothing". Ten entries at most, folders first.
func folderContents(dir string) string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return "nothing"
	}
	var dirs, files []string
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if e.IsDir() {
			n := 0
			if sub, err := os.ReadDir(filepath.Join(dir, e.Name())); err == nil {
				n = len(sub)
			}
			dirs = append(dirs, fmt.Sprintf("%s/ (%d entries)", e.Name(), n))
			continue
		}
		files = append(files, e.Name())
	}
	all := append(dirs, files...)
	if len(all) == 0 {
		return "nothing"
	}
	more := ""
	if len(all) > 10 {
		more = fmt.Sprintf(" and %d more", len(all)-10)
		all = all[:10]
	}
	return strings.Join(all, ", ") + more
}

// mediaKindWords is an inbound media kind as words: "a picture", "a clip".
func mediaKindWords(kind string) string {
	if kind == "video" {
		return "a clip"
	}
	return "a picture"
}
