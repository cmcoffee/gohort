package temptool

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/bgrun"
	"github.com/cmcoffee/gohort/core/filenotes"
	"github.com/cmcoffee/gohort/core/pathhold"
	"github.com/cmcoffee/gohort/core/safefile"
	// Imported directly rather than through a core alias: a shell run needs a
	// working directory, and core is at its export ceiling.
	"github.com/cmcoffee/gohort/core/sandbox"
)

// DispatchTempToolDirect dispatches a TempTool directly without
// requiring it to be registered in sess.tempTools. Used by authoring
// flows (e.g. orchestrate.add_tool) that want to immediately verify a
// freshly-authored tool with example args without round-tripping
// through "register, end turn, re-load on next round, dispatch by
// name". Same dispatch surface dispatchTempTool uses internally —
// shell vs api vs pipeline routing, sandbox, response_pipe, secure-api
// allow-list, the works.
func DispatchTempToolDirect(sess *ToolSession, tt *TempTool, args map[string]any) (string, error) {
	if tt == nil {
		return "", fmt.Errorf("nil temp tool")
	}
	return dispatchTempTool(sess, tt, args)
}

// lookupArgCI looks up an arg by name with case-insensitive matching.
// First tries exact match (preserves intent when params have
// case-sensitive distinctions); falls back to case-folded lookup so
// "URL"/"url" don't trip required-arg validation against each other.
func lookupArgCI(args map[string]any, key string) (any, bool) {
	if v, ok := args[key]; ok {
		return v, true
	}
	keyLower := strings.ToLower(key)
	for k, v := range args {
		if strings.ToLower(k) == keyLower {
			return v, true
		}
	}
	return nil, false
}

// canonicalizeArgKeys rewrites case-variant keys onto the tool's
// declared parameter names. So if Required = ["url"] and the LLM
// emitted args["URL"], the returned map has args["url"]. Downstream
// template substitution and handler code see the canonical key
// regardless of what casing the LLM used.
func canonicalizeArgKeys(args map[string]any, required []string, params map[string]ToolParam) map[string]any {
	// Build the set of canonical names from required + declared params.
	canonical := map[string]string{} // lowercase → canonical
	for _, r := range required {
		canonical[strings.ToLower(r)] = r
	}
	for name := range params {
		canonical[strings.ToLower(name)] = name
	}
	if len(canonical) == 0 {
		return args
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		if can, ok := canonical[strings.ToLower(k)]; ok {
			out[can] = v
		} else {
			out[k] = v
		}
	}
	return out
}

// buildEnvArgs converts the temp tool's args map to a string env map
// suitable for shell pass-through. Scalar values (string/number/bool)
// stringify naturally; arrays/objects get JSON-encoded so the script
// can json.loads() them back. Keys with characters illegal in env
// var names (spaces, hyphens) are sanitized; unhelpful but unlikely
// since temp tools use snake_case params by convention.
func buildEnvArgs(args map[string]any) map[string]string {
	// Always return a writable map, never nil: the dispatcher writes
	// GOHORT_HOOK_PATH into this map when the tool has a sandbox hook, and
	// a param-less tool (no args) with a hook — e.g. a poll-an-endpoint
	// script that takes no arguments — would otherwise panic with
	// "assignment to entry in nil map" at that write. len(args)==0 is the
	// COMMON case for such tools, not an edge one.
	out := make(map[string]string, len(args))
	if len(args) == 0 {
		return out
	}
	var refused []string
	for k, v := range args {
		if k == "" || !isValidEnvVarName(k) {
			continue
		}
		// Whoever named the arguments named the variables: a model calling
		// the tool, or a person on a shared app's page. The framework's own
		// names and the ones a shell or interpreter runs code from are not
		// theirs to set (sandbox.CallerEnvNameRefused). GOHORT_STORES is the
		// one framework name passed as an argument (appscript sets it); it
		// only tells a script which granted folders to look in, and the
		// sandbox mounts only the folders actually granted.
		if sandbox.CallerEnvNameRefused(k) && k != "GOHORT_STORES" {
			refused = append(refused, k)
			continue
		}
		switch val := v.(type) {
		case nil:
			out[k] = ""
		case string:
			out[k] = val
		case bool:
			if val {
				out[k] = "true"
			} else {
				out[k] = "false"
			}
		case float64, float32, int, int64:
			out[k] = fmt.Sprint(val)
		default:
			// Arrays / objects — encode as JSON so the script can
			// parse if it wants structured data; degenerates to
			// "null" for unrepresentable values.
			if b, err := json.Marshal(val); err == nil {
				out[k] = string(b)
			} else {
				out[k] = fmt.Sprint(val)
			}
		}
	}
	if len(refused) > 0 {
		// By name only: the value is the caller's and may be anything.
		sort.Strings(refused)
		Log("[temptool] left out argument(s) %s: names reserved for the framework or read by a shell or interpreter", strings.Join(refused, ", "))
	}
	return out
}

// isValidEnvVarName reports whether the string is a legal POSIX env
// var name (alpha/underscore start, then alphanumerics/underscores).
// LLM-authored params follow snake_case so this almost always passes.
func isValidEnvVarName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if i == 0 {
			if !(r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
				return false
			}
			continue
		}
		if !(r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return false
		}
	}
	return true
}

// mapKeys returns the keys of an args map sorted for stable diag
// output. Used in error messages so the operator can see exactly
// what the LLM sent vs. what the tool declared.
func mapKeys(args map[string]any) []string {
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// dispatchTempTool routes to the right execution path based on the
// tool's Mode. Shell mode runs through RunSandboxedShell. API mode
// substitutes URL/body templates and dispatches through the secure-
// API call path against the named credential.
func dispatchTempTool(sess *ToolSession, tt *TempTool, args map[string]any) (string, error) {
	if sess == nil {
		return "", fmt.Errorf("temp tool %q requires a session", tt.Name)
	}
	// Declared defaults first, so everything below (the required check, the
	// cache key, url and body substitution) sees the call the tool will
	// actually make. A toolbox declares its params per action; those are
	// filled where the action is resolved.
	args = withParamDefaults(args, tt.Params)
	// Required-arg check (applies to both modes). Case-insensitive
	// lookup: LLMs sometimes emit "URL" when the tool defines "url"
	// (or vice versa), and we'd rather accept the call than block
	// over a casing mismatch. Empty-string and nil are treated as
	// missing — those would fail at the template-substitution step
	// anyway, so reject here with a clearer error.
	for _, r := range tt.Required {
		v, ok := lookupArgCI(args, r)
		if !ok || v == nil {
			Log("[temptool] %q rejecting call: required %q missing. provided keys: %v", tt.Name, r, mapKeys(args))
			return "", fmt.Errorf("missing required arg %q (provided: %v)", r, mapKeys(args))
		}
		if s, isStr := v.(string); isStr && strings.TrimSpace(s) == "" {
			Log("[temptool] %q rejecting call: required %q is empty string", tt.Name, r)
			return "", fmt.Errorf("required arg %q is empty (provide a value, not an empty string)", r)
		}
	}
	// Canonicalize keys onto the tool's declared names so case
	// variants from the LLM ("URL" → "url") feed through to
	// template substitution + handler code without surprises.
	args = canonicalizeArgKeys(args, tt.Required, tt.Params)

	// Cache lookup, when the tool spec opted into memoization. Wraps
	// every mode (shell / api / pipeline / persistent) uniformly —
	// caching is about input→output equivalence, not the backend.
	if tt.Cache != nil {
		if hit, ok := lookupTempToolCache(sess, tt, args); ok {
			Log("[temptool] %q cache hit: skipping exec", tt.Name)
			return hit, nil
		}
	}

	result, err := dispatchTempToolUncached(sess, tt, args)
	if err == nil && tt.Cache != nil {
		storeTempToolCache(sess, tt, args, result)
	}
	return result, err
}

// dispatchTempToolUncached is the per-mode dispatch core that
// dispatchTempTool wraps with cache lookup/store. Required-arg
// validation and key canonicalization have already happened above.
// splitWorkDir pulls the tool's working directory out of the resolved args and
// out of the scoped-path list, returning both.
//
// Empty WorkDir leaves everything untouched, which is every tool that does not
// declare one.
//
// The parameter must declare a PathScope. Without one nothing resolves the
// model's value to an absolute path, so the cwd would be whatever string it
// typed — a folder NAME from a listing, interpreted against the workspace,
// which is the failure this field was added to end. Refusing here says so at
// authoring time instead of leaving every call to fail somewhere else.
func splitWorkDir(tt *TempTool, args map[string]any, scoped []string) (string, []string, error) {
	name := strings.TrimSpace(tt.WorkDir)
	if name == "" {
		return "", scoped, nil
	}
	p, ok := tt.Params[name]
	if !ok {
		return "", nil, fmt.Errorf("work_dir names %q, which this tool does not declare as a parameter", name)
	}
	if strings.TrimSpace(p.PathScope) == "" {
		return "", nil, fmt.Errorf("work_dir parameter %q declares no path_scope, so nothing resolves it to a real directory: give it one naming the registered root the folder lives in", name)
	}
	raw, present := lookupArgCI(args, name)
	if !present || strings.TrimSpace(fmt.Sprint(raw)) == "" {
		// REFUSE, rather than fall back to the workspace.
		//
		// The fallback was the first version of this and it was wrong in the
		// worst available way: a tool that declares where it must run, run
		// somewhere else without a word. The binary then reports its own
		// confusion about the workspace — "no matching nodes found in
		// .../workspaces/..." — and the reader chases a path nobody chose
		// instead of the missing argument that put it there. A command with a
		// declared working directory and no folder has nothing to do.
		return "", nil, fmt.Errorf("this command runs inside a folder and none was given: pass %q. Nothing ran", name)
	}
	dir := fmt.Sprint(raw)
	out := scoped[:0:0]
	for _, p := range scoped {
		if p != dir {
			out = append(out, p)
		}
	}
	return dir, out, nil
}

// dispatchTempToolUncached runs a temp tool: the other modes by their own
// dispatchers, a shell tool here. The run's state is shellDispatch and each
// phase is a method on it. A phase that ends the run early returns false, and
// what it handed back is parked by exit for this function to return; the
// run's cleanups go in onExit, deferred here once.
func dispatchTempToolUncached(sess *ToolSession, tt *TempTool, args map[string]any) (string, error) {
	sd := &shellDispatch{sess: sess, tt: tt, args: args}
	defer sd.onExit.run()
	if !sd.admit() {
		return sd.ret, sd.retErr
	}
	if !sd.prepareWorkspace() {
		return sd.ret, sd.retErr
	}
	if !sd.resolveCommand() {
		return sd.ret, sd.retErr
	}
	if !sd.deployScripts() {
		return sd.ret, sd.retErr
	}
	if !sd.prepareRun() {
		return sd.ret, sd.retErr
	}
	sd.execute()
	sd.finish()
	return sd.ret, sd.retErr
}

// shellDispatch is one run of a shell-mode tool, from the checks on its
// credential to the output its caller reads. Each field is a local or
// parameter of the function it was cut from; dispatchTempToolUncached is now
// the order of the phases, with the run's cleanups kept in onExit.
type shellDispatch struct {
	sess *ToolSession
	tt   *TempTool
	args map[string]any
	// The run's cleanups, registered as each thing they undo is made and run
	// in reverse when it returns, as defers would be (exitList).
	onExit exitList
	// Shell-mode dispatch path. Three shapes depending on the tool:
	//
	//  (a) Recipe non-empty: persistent tool with packaged content.
	//      Mint a fresh per-invocation sandbox, deploy the recipe
	//      into it, optionally restore state subdir, run, save state
	//      back, tear down. Each dispatch starts from the same
	//      declarative manifest — no drift between runs.
	//
	//  (b) Recipe empty + command references {workspace_dir}:
	//      ad-hoc tool created mid-session (persist=false). Use the
	//      session's current WorkspaceDir as the deploy target so the
	//      LLM's just-written script is accessible.
	//
	//  (c) Recipe empty + no {workspace_dir} reference: pure shell
	//      command (e.g. "uname -a"). Provision an ephemeral tmpdir
	//      so bwrap has SOME bind target; the command doesn't depend
	//      on its contents.
	workspaceDir string
	ephemeralDir bool
	scopedArgs   map[string]any
	scopedPaths  []string
	serr         error
	workDir      string
	werr         error
	cmdTemplate  string
	cmd          string
	err          error
	activity     *bgrun.RunActivity
	runTimeout   time.Duration
	ctx          context.Context
	cancel       context.CancelFunc
	// The workspace is where the command writes, so it is what the run's disk
	// limits watch. And a run with no end in view keeps the start and end of
	// its output, not every line of an hour of logging.
	keepOutput int64
	envArgs    map[string]string
	byFile     []fileArg
	fileErr    error
	hook       *SandboxHook
	hookErr    error
	tExec      time.Time
	res        sandbox.SandboxedShellResult
	output     string
	// ret and retErr are what the run hands back, parked by exit.
	ret    string
	retErr error
	// parsed marks a run whose output its caller parses (WithParsedOutput):
	// kept whole up to ParsedOutputMax, never trimmed for a model's view.
	parsed bool
}

// exit records what an early return hands back and tells the driver to take
// it.
func (sd *shellDispatch) exit(out string, err error) bool {
	sd.ret, sd.retErr = out, err
	return false
}

func (sd *shellDispatch) admit() bool {
	sess := sd.sess
	tt := sd.tt
	// Secured-credential binding enforcement for the credential-dispatching modes
	// (api / toolbox dispatch through tt.Credential). Only APPROVED tools may reach
	// a secured cred; a legacy declaring tool is grandfathered, a revoked one
	// refused; open creds pass. Shell-mode fetch_via is enforced in the sandbox
	// hook (it dispatches per-call, not here). See docs/design/secured-credential-tool-binding.md.
	//
	// Through the session, as the dispatch below resolves the credential: an
	// app run is checked against the key it would actually use, the person's
	// own or one lent to the app, not the owner's own reach.
	if (tt.Mode == TempToolModeAPI || tt.Mode == TempToolModeToolbox) && strings.TrimSpace(tt.Credential) != "" {
		var err error
		if sess != nil {
			err = Secure().EnforceSecuredBindingFor(sess, tt.Credential, tt.Name)
		} else {
			err = Secure().EnforceSecuredBinding(tt.Credential, tt.Name, "")
		}
		if err != nil {
			return sd.exit("", err)
		}
	}
	if tt.Mode == TempToolModeAPI {
		return sd.exit(dispatchAPIModeTempTool(sess, tt, sd.args))
	}
	if tt.Mode == TempToolModePipeline {
		return sd.exit(dispatchPipelineModeTempTool(sess, tt, sd.args))
	}
	if tt.Mode == TempToolModePersistent {
		return sd.exit(dispatchPersistentShellTempTool(sess, tt, sd.args))
	}
	if tt.Mode == TempToolModeToolbox {
		return sd.exit(dispatchToolboxModeTempTool(sess, tt, sd.args))
	}
	return true
}

func (sd *shellDispatch) prepareWorkspace() bool {
	sess := sd.sess
	tt := sd.tt
	if len(tt.Recipe) > 0 {
		tmp, err := MintToolDispatchDir("tooldispatch-")
		if err != nil {
			return sd.exit("", fmt.Errorf("mkdtemp: %w", err))
		}
		sd.onExit.add(func() { _ = os.RemoveAll(tmp) })
		sd.ephemeralDir = true
		if err := DeployRecipe(tt.Recipe, tmp); err != nil {
			return sd.exit("", fmt.Errorf("deploy recipe: %w", err))
		}
		// Restore persistent state for stateful tools.
		if tt.StatePath != "" {
			// The gohort process does this copy, not the sandbox, so the
			// path must stay inside the run dir: no absolute path, no "..",
			// no symlink along the way (a recipe or a prior run can plant
			// one). StatePath travels in imported recipes.
			stateTarget, err := ResolveWorkspacePath(tmp, tt.StatePath)
			if err != nil {
				return sd.exit("", fmt.Errorf("state_path: %w", err))
			}
			if err := os.MkdirAll(stateTarget, 0700); err != nil {
				return sd.exit("", fmt.Errorf("mkdir state target: %w", err))
			}
			if err := CopyToolStateInto(sess.Username, tt.Name, stateTarget); err != nil {
				return sd.exit("", fmt.Errorf("restore state: %w", err))
			}
		}
		sd.workspaceDir = tmp
	} else {
		sd.workspaceDir = sess.WorkspaceDir
	}
	if sd.workspaceDir == "" {
		// Recipe-less, no session workspace. The bwrap bind still
		// needs a path, but the command doesn't depend on its
		// contents — provision an ephemeral tmpdir for this
		// invocation only. Without this, stateless shell tools like
		// "echo '{text}' | rev" can't dispatch when the session has
		// no workspace.
		if strings.Contains(tt.CommandTemplate, "{workspace_dir}") {
			return sd.exit("", fmt.Errorf("temp tool %q references {workspace_dir} but has no recipe and the session has no sandbox", tt.Name))
		}
		tmp, err := MintToolDispatchDir("tooldispatch-stateless-")
		if err != nil {
			return sd.exit("", fmt.Errorf("mkdtemp for stateless dispatch: %w", err))
		}
		sd.onExit.add(func() { _ = os.RemoveAll(tmp) })
		sd.workspaceDir = tmp
	}
	_ = sd.ephemeralDir
	return true
}

func (sd *shellDispatch) resolveCommand() bool {
	sess := sd.sess
	tt := sd.tt
	// Path scopes, BEFORE substitution. A parameter declaring
	// path_scope: "files:<store>" has to be proved to land inside that
	// registered root, and the value substituted is the absolute path it
	// resolved to.
	//
	// This ran nowhere on this path until v0.6.241 — only servitor's
	// appliance dispatch checked it — so the declaration was decoration
	// on a value that had been shell-quoted and nothing more. Quoting
	// stops a value contributing SYNTAX and says nothing about it
	// pointing somewhere else, which core/path_scope.go opens by warning
	// about: "../../var/lib/something" is a perfectly well-formed single
	// argument.
	sd.scopedArgs, sd.scopedPaths, sd.serr = ResolveScopedArgs(sess.Username, sess.StorePerson, sess.AgentID, tt.Params, sd.args, tt.AdminMapped)
	if sd.serr != nil {
		// Refuse. A scope that fails open is not a scope, and the model
		// gets a message it can act on: the root it may name, and what
		// it asked for.
		Log("[temptool] %q refused: %v", tt.Name, sd.serr)
		return sd.exit("", fmt.Errorf("%s: %w", tt.Name, sd.serr))
	}
	sd.args = sd.scopedArgs
	// The working directory, when this tool declares one. Its parameter was
	// resolved by ResolveScopedArgs above, so what comes back is an absolute
	// path already proved inside a registered root.
	//
	// It is then REMOVED from scopedPaths, and that is the point of the field
	// rather than an oversight. A scoped path is a promise that reads are
	// confined to it, which RunSandboxedShellScoped refuses to pretend to keep
	// on a backend that cannot scope a read — Seatbelt cannot, so leaving the
	// working directory in that list would refuse every mapped command on
	// macOS. A cwd needs the folder REACHABLE, not everything else
	// unreachable, and ShellRun.WorkDir carries exactly that much: bubblewrap
	// binds it read-only so the chdir resolves, Seatbelt needs nothing.
	sd.workDir, sd.scopedPaths, sd.werr = splitWorkDir(tt, sd.args, sd.scopedPaths)
	if sd.werr != nil {
		Log("[temptool] %q refused: %v", tt.Name, sd.werr)
		return sd.exit("", fmt.Errorf("%s: %w", tt.Name, sd.werr))
	}
	// The store folders this run reads are in use until it ends, so a
	// temporary store's sweep cannot remove one mid-run.
	sd.onExit.add(pathhold.HoldAll(append(append(append([]string{sd.workDir}, sd.scopedPaths...), tt.GrantRead...), tt.GrantWrite...)...))
	sd.cmdTemplate = strings.ReplaceAll(tt.CommandTemplate, "{workspace_dir}", shellQuote(sd.workspaceDir))
	sd.cmd, sd.err = substitute(sd.cmdTemplate, tt.Params, sd.args)
	if sd.err != nil {
		Log("[temptool] %q substitute failed: %v (template=%q args=%v)", tt.Name, sd.err, sd.cmdTemplate, mapKeys(sd.args))
		return sd.exit("", sd.err)
	}
	// Log the rendered command so authors can see whether args
	// actually made it into the command line. If the LLM passed
	// first_name but the template lacks {first_name}, the rendered
	// command will be obviously missing the value — and the script
	// will (correctly) reject it as "first_name is required".
	Log("[temptool] %q rendered command: %s", tt.Name, sd.cmd)
	// Deployment state at dispatch time — answers "did the LLM author
	// this with script_body?" and "does the workspace have the file
	// the command_template expects?" before we even look at exec.
	// Critical when a tool hangs / errors and we need to know if the
	// redeploy block (next) will fire and where it'll write.
	Debug("[temptool] %q deploy state: script_body=%dB script_name=%q canonical=%q workspace=%s",
		tt.Name, len(tt.ScriptBody), tt.ScriptName, tt.CanonicalScriptName, sd.workspaceDir)
	return true
}

// currentScriptRef points a command that names one of its tool's earlier
// script files (<tool>_<hash>.<ext>, the name a previous script body was
// deployed under) at the current one. A command template written with the
// hashed name instead of script_name kept running that version: every later
// edit was deployed beside it and never ran, and a test of the edit ran the
// old script too and passed.
func currentScriptRef(cmd, canonical string) string {
	i := strings.LastIndexByte(canonical, '_')
	if i <= 0 {
		return cmd
	}
	re, err := regexp.Compile(`\b` + regexp.QuoteMeta(canonical[:i]) + `_[0-9a-f]{8}\.[A-Za-z]+\b`)
	if err != nil {
		return cmd
	}
	return re.ReplaceAllLiteralString(cmd, canonical)
}

func (sd *shellDispatch) deployScripts() bool {
	tt := sd.tt
	// Redeploy ScriptBody to {workspace_dir}/<CanonicalScriptName>
	// if missing or stale. Survives workspace wipes — the script
	// content lives on the tool's DB record, so the very first
	// dispatch into a fresh workspace rewrites it. Idempotent: if
	// the file already exists with matching content, no-op.
	//
	// We deploy under CanonicalScriptName (the framework's collision-
	// proof filename) but translate the command's references from
	// ScriptName (LLM-facing) to CanonicalScriptName afterward, so
	// the actual shell command resolves to the right file.
	if tt.ScriptBody != "" {
		onDiskName := tt.CanonicalScriptName
		if onDiskName == "" {
			// Legacy tools authored before canonicalization fall back
			// to ScriptName as the on-disk filename. Backfill will
			// populate CanonicalScriptName for them eventually.
			onDiskName = tt.ScriptName
		}
		if onDiskName == "" {
			return sd.exit("", fmt.Errorf("tool %q has script_body but no script_name: record is malformed", tt.Name))
		}
		if strings.ContainsAny(onDiskName, "/\\") {
			return sd.exit("", fmt.Errorf("invalid script filename %q on tool %q (no path separators allowed)", onDiskName, tt.Name))
		}
		scriptPath := filepath.Join(sd.workspaceDir, onDiskName)
		// A tool saved before its escaped script was caught still runs: the
		// file gets the restored lines, the record keeps what was sent.
		body := tt.ScriptBody
		if fixed, ok := NormalizeScriptBody(body); ok {
			body = fixed
		}
		needWrite := true
		if existing, err := safefile.ReadFile(scriptPath); err == nil {
			if string(existing) == body {
				needWrite = false
			}
		}
		Debug("[temptool] %q redeploy check: path=%s needWrite=%v", tt.Name, scriptPath, needWrite)
		if needWrite {
			if err := os.MkdirAll(filepath.Dir(scriptPath), 0700); err != nil {
				return sd.exit("", fmt.Errorf("create parent dir for script %q on tool %q: %w", onDiskName, tt.Name, err))
			}
			if err := safefile.ReplaceFile(scriptPath, []byte(body), 0700); err != nil {
				return sd.exit("", fmt.Errorf("redeploy script %q for tool %q: %w", onDiskName, tt.Name, err))
			}
			Debug("[temptool] redeployed script_body to %s for tool %q (%dB)", scriptPath, tt.Name, len(body))
		}
		// Translate every LLM-facing script_name reference in the
		// final command to the canonical on-disk filename. Last-
		// mile rewrite so the shell sees the right path while the
		// LLM's view of the tool record stays clean.
		if tt.CanonicalScriptName != "" && tt.ScriptName != "" && tt.CanonicalScriptName != tt.ScriptName {
			sd.cmd = strings.ReplaceAll(sd.cmd, tt.ScriptName, tt.CanonicalScriptName)
		}
		sd.cmd = currentScriptRef(sd.cmd, tt.CanonicalScriptName)
	}

	// Redeploy bundled helper files (imported modules, sourced scripts)
	// alongside the entry script — same survives-a-wipe idempotent write
	// as ScriptBody, but under each file's LITERAL path because the entry
	// script pulls them in by that exact name (`import helper` -> helper.py,
	// `source lib.sh`). No canonical rename, no command translation. Skips
	// any path that isn't a plain in-workspace filename (defense against a
	// crafted imported record).
	for _, wf := range tt.WorkspaceFiles {
		rel := strings.TrimSpace(wf.Path)
		if rel == "" || strings.ContainsAny(rel, "/\\") || rel == ".." {
			Debug("[temptool] %q: skipping workspace_file with unsafe path %q", tt.Name, wf.Path)
			continue
		}
		mode := os.FileMode(wf.Mode)
		if mode == 0 {
			mode = 0700
		}
		filePath := filepath.Join(sd.workspaceDir, rel)
		if existing, err := safefile.ReadFile(filePath); err == nil && string(existing) == wf.Content {
			continue // already present with matching content — no-op
		}
		if err := safefile.ReplaceFile(filePath, []byte(wf.Content), mode); err != nil {
			return sd.exit("", fmt.Errorf("redeploy workspace file %q for tool %q: %w", rel, tt.Name, err))
		}
		Debug("[temptool] redeployed workspace file %s for tool %q (%dB)", filePath, tt.Name, len(wf.Content))
	}

	// Pre-exec validation for legacy tools: when ScriptBody is empty,
	// the redeploy block above doesn't fire — so a command_template
	// that references {workspace_dir}/<script>.py relies on the file
	// already being on disk (either left over from a prior local(write)
	// or... missing). Without this check the dispatch runs `python3
	// .../foo.py`, python exits with "can't open file" within ms, and
	// the agent-loop's retry behavior + SSE buffering make it look
	// like a hang. Surface the missing script as a directive error
	// the LLM (or admin) can act on. ScriptBody-bearing tools skip
	// this — they just redeployed the canonical script above and the
	// final cmd is translated to its name at line ~957.
	if tt.ScriptBody == "" {
		missing := missingWorkspaceScriptRefs(tt.CommandTemplate, sd.workspaceDir)
		Debug("[temptool] %q missing-script validation: missing=%v", tt.Name, missing)
		if len(missing) > 0 {
			// State the CONDITION, not a guess at the cause. This used to assert
			// "a legacy tool authored before deploy-time validation existed",
			// which is a claim the check can't support: it fires for any record
			// with no script_body, including one authored seconds ago (an
			// authoring surface that dropped script_body) and the framework's own
			// documented local(write) path after a workspace wipe. A confidently
			// wrong diagnosis is worse than none — it sent an authoring model
			// chasing the wrong fix instead of the real one.
			return sd.exit("", fmt.Errorf("tool %q references script(s) %v under {workspace_dir} that aren't on disk, and the tool record carries no script_body to redeploy them. Either the script was written into the workspace separately and the workspace has since been wiped, or the tool was authored without shipping its script. Fix: re-author with script_body=\"...\" so the script travels WITH the tool record (preferred, survives workspace wipes and export/import), or call local(action=\"write\", path=\"<exact-filename>\", content=\"...\") with a filename matching what command_template expects before each dispatch", tt.Name, missing))
		}
	}
	return true
}

func (sd *shellDispatch) prepareRun() bool {
	sess := sd.sess
	tt := sd.tt
	// The TURN's context, not Background: the timeout is the ceiling, the
	// parent is what makes a Stop reach a command already running. The loop
	// tests its own context only between rounds, so a handler that ignores
	// cancellation is a handler the user cannot stop.
	//
	// Under a background-capable run (core/bgrun) the fixed limit
	// gives way: the run is stopped when it goes quiet, not at a set time, and
	// its output is copied to the run's activity as it is produced so that
	// silence can be seen. A tool's own declared timeout still holds.
	sd.activity = bgrun.RunActivityFrom(sess.Context())
	sd.runTimeout = shellRunTimeout(tt)
	sd.ctx, sd.cancel = context.WithTimeout(sess.Context(), sd.runTimeout)
	if sd.activity != nil && tt.TimeoutSec <= 0 {
		sd.cancel()
		sd.ctx, sd.cancel = context.WithCancel(sess.Context())
	}
	sd.onExit.add(sd.cancel)
	if sd.activity != nil {
		sd.activity.WatchDir(sd.workspaceDir)
		for _, d := range tt.GrantWrite {
			sd.activity.WatchDir(d)
		}
		sd.keepOutput = backgroundOutputKeep
	}
	if sd.parsed = parsedOutput(sess.Context()); sd.parsed {
		sd.keepOutput = ParsedOutputMax
	}
	// Wrap with the session's network connector so the sandbox
	// applies --unshare-net when the calling turn is in private
	// mode. No-op when sess has no connector.
	sd.ctx = sess.ContextWithNetworkConnector(sd.ctx)
	sd.ctx = sess.ContextWithSandboxCaller(sd.ctx)
	// Tool-level network policy: shell-mode tools default to
	// --unshare-net regardless of session policy. Raw network is
	// granted only when the tool record explicitly opts in with
	// RawNetwork=true (the documented escape hatch for persistent-
	// mode REPLs and legacy tools). For everything else, the
	// authoring contract is: declare hook_capabilities=["fetch"]
	// and call gohort.fetch(...). Override layers DOWNWARD only —
	// if the session connector is already blocking, this can't
	// undo that.
	if !tt.RawNetwork {
		sd.ctx = WithNetworkConnector(sd.ctx, NewNetworkConnector(true))
	}

	// Pass every declared arg as an env var so scripts can read them
	// via $name (shell) or os.environ.get("name") (Python) — second
	// path alongside the {name} command-template substitution. Many
	// LLM-authored tools use shell-var conventions (`$first_name`),
	// which used to silently fail because the framework only did
	// {name} substitution. Both paths now coexist; tools authored
	// either way work.
	sd.envArgs = buildEnvArgs(sd.args)
	// A value too big to be an environment variable goes by file; see
	// passLargeArgs. The files are this run's alone.
	sd.byFile, sd.fileErr = passLargeArgs(tt, sd.args, sd.envArgs, sess, sd.workspaceDir)
	sd.onExit.add(func() {
		for _, f := range sd.byFile {
			os.Remove(f.path)
		}
	})
	if sd.fileErr != nil {
		return sd.exit("", sd.fileErr)
	}

	// SandboxHook: when the tool declared HookCapabilities, start a
	// per-dispatch UDS server inside the workspace, deploy the Python
	// helper module (`gohort.py`) so scripts can `from gohort import
	// fetch`, and expose the socket path via GOHORT_HOOK_PATH in the
	// sandbox env. The hook lets the script call back into gohort
	// for narrow capabilities (HTTP fetch, log, secret, fetch_via)
	// WITHOUT opening the sandbox's network namespace — gohort
	// proxies on its behalf. Empty HookCapabilities ⇒ no hook
	// started, no env var set, zero extra surface area.
	sd.hook, sd.hookErr = NewSandboxHook(sd.workspaceDir, tt.HookCapabilities, sess)
	if sd.hookErr != nil {
		return sd.exit("", fmt.Errorf("start sandbox hook: %w", sd.hookErr))
	}
	if sd.hook != nil {
		sd.onExit.add(func() { sd.hook.Close() })
		// Identify the tool to the hook for secured-credential binding
		// enforcement on fetch_via. Set before the sandbox runs (below).
		sd.hook.ToolName = tt.Name
		// A tool already in the owner's pool may reach the network through
		// this broker even when the agent's workspace may not dial out on its
		// own. The grant is the point: somebody approved this tool, and gohort
		// does the dialling rather than the sandbox. A draft the agent wrote
		// this turn gets no such lift, or tool_def would be the way around the
		// ceiling. See SandboxHook.WorkspaceNetExempt.
		sd.hook.WorkspaceNetExempt = toolIsGranted(sess, tt)
		// Somebody else's tool (adopted from their pool) is not handed the
		// runner's raw keys: see SandboxHook.ForeignTool.
		sd.hook.ForeignTool = toolIsForeign(sess, tt)
		for k, v := range sd.hook.RunEnv() {
			sd.envArgs[k] = v
		}
		// The gohort helper package is bind-mounted RO into the
		// sandbox from a host-side library dir (see
		// EnsureGohortLibDir, wired in bwrapArgv). Nothing to deploy
		// into the workspace.
		Debug("[temptool] %q hook attached: %s caps=%v", tt.Name, sd.hook.SocketPath, tt.HookCapabilities)
	}
	return true
}

func (sd *shellDispatch) execute() {
	tt := sd.tt
	// Entry/exit breadcrumb around the sandbox call. The inner
	// [sandbox] spawn/exit lines bracket the actual exec; the outer
	// pair here catches anything wedged in argv setup / network
	// connector application / etc. between them. If you see this
	// "enter" but never the next "exit", the hang is inside the
	// sandbox call itself; if you don't see this "enter", the hang
	// is upstream (redeploy or missing-script validation).
	Debug("[temptool] %q sandbox enter (envArgs=%d hook=%v)", tt.Name, len(sd.envArgs), sd.hook != nil)
	sd.tExec = time.Now()
	// Scoped paths are bound READ-ONLY into the sandbox, at the same path
	// they have outside. Without this the check passes and the script
	// still cannot open the file, which reads as the check being wrong.
	// RunSandboxedShellScoped REFUSES when the host has no sandbox rather
	// than running with the daemon's own view of the filesystem, where
	// "this path only" would not apply.
	// scopedPaths travel as Reach, NOT ReadOnly.
	//
	// A path scope proves a caller-supplied name landed inside a registered
	// root — validation, so the model cannot point this tool at ~/.ssh. It
	// does not promise the command reads that path and nothing else, and the
	// sandbox refused every path-scoped run on a backend that could not
	// guarantee the promise nobody made. On this deployment that was all of
	// them: a correctly mapped command (cap -l {logs}) was refused for being
	// correctly mapped, and the agent fell back to reading the folder through
	// the filestore tools, which reach the same directory server-side with no
	// sandbox in the way at all.
	//
	// The value is still scope-checked, the command line is still the
	// author's, and under bubblewrap the binding still exposes only what was
	// named. What is gone is a refusal that protected none of that.
	// Folders granted to whoever runs the tool (an app's stores) are reached
	// the same way as a scoped path: opened where they are, read-only.
	sd.scopedPaths = append(sd.scopedPaths, tt.GrantRead...)
	// What the run writes into the session's own folder is this turn's, as a
	// built-in tool's is (core.WatchWorkspaceWrites): offered to attach
	// without the "not made this turn" warning, and copied back to the agent
	// that ran this one. A recipe's run folder is its own and thrown away.
	var writes func() []string
	if sd.sess != nil && sd.sess.WorkspaceDir != "" && sd.workspaceDir == sd.sess.WorkspaceDir {
		writes = WatchWorkspaceWrites(sd.sess)
	}
	sd.res = sandbox.RunSandboxedShellIn(sd.ctx, sandbox.ShellRun{
		Command: sd.cmd, WorkspaceDir: sd.workspaceDir, WorkDir: sd.workDir,
		Env: sd.envArgs, Reach: sd.scopedPaths, Writable: tt.GrantWrite,
		Tee: teeTo(sd.activity), MaxOutput: sd.keepOutput,
		// The tool's own declaration that it needs raw TCP. Consulted only
		// once the deployment closes the default; until then every command
		// keeps the host's namespace, which is what has always happened.
		RawNetwork: tt.RawNetwork,
		// A tool that declared the proxy grant gets an HTTPS_PROXY through
		// the run's relay (core/sandbox relay.go).
		Proxy: slices.Contains(tt.HookCapabilities, "proxy"),
	})
	Debug("[temptool] %q sandbox exit: dur=%s err=%v timedOut=%v outBytes=%d",
		tt.Name, time.Since(sd.tExec), sd.res.Err, sd.res.TimedOut, len(sd.res.Output))
	if writes != nil {
		if made := writes(); len(made) > 0 {
			sd.sess.AddStagedFiles(made)
			for _, f := range made {
				filenotes.Record(sd.sess.WorkspaceDir, filepath.Join(sd.sess.WorkspaceDir, f), filenotes.Note{By: tt.Name, Request: sd.sess.Request})
			}
			Debug("[temptool] %q wrote %v", tt.Name, made)
		}
	}
	// A raw key handed to the script (secret:) does not come back out in what
	// it printed: a traceback or a debug line quoting its own request is the
	// usual way, and this output goes to the model and the session.
	if sd.hook != nil {
		sd.res.Output = sd.hook.ScrubHandedOut(sd.res.Output)
	}
	sd.output = strings.TrimSpace(sd.res.Output)
}

func (sd *shellDispatch) finish() bool {
	sess := sd.sess
	tt := sd.tt
	// Extract attachment markers from stdout and route them to the
	// session's image/video channels. Lets shell-mode tools emit
	// binary attachments (e.g. fetch + convert an image, return it
	// as an attachment) — without the marker, shell tools can only
	// emit text, which makes use cases like "fetch a meme + convert
	// to PNG" impossible to express. See extractAttachmentMarkers.
	sd.output = extractAttachmentMarkers(sd.output, sess)
	sd.output = extractFileAttachMarkers(sd.output, sess, sd.workspaceDir)

	// Save state back AFTER successful (or failed — preserve state
	// either way so state changes during partial runs aren't lost)
	// dispatch. Best-effort: state-save errors are logged but don't
	// fail the dispatch itself.
	if len(tt.Recipe) > 0 && tt.StatePath != "" {
		// Re-resolved rather than reused: the script has just run and may
		// have replaced a path component with a symlink out of the run dir.
		if stateTarget, err := ResolveWorkspacePath(sd.workspaceDir, tt.StatePath); err != nil {
			Log("[temptool] state save refused for %s: %v", tt.Name, err)
		} else if err := CopyToolStateBack(sess.Username, tt.Name, stateTarget); err != nil {
			Debug("[temptool] state save failed for %s: %v", tt.Name, err)
		}
	}

	// Telemetry: bump LastUsedAt on the persistent record (if this is
	// a persistent tool). Best-effort — no-op when the tool isn't
	// persisted or the session lacks DB/Username.
	if sess.DB != nil && sess.Username != "" {
		TouchPersistentTempTool(sess.DB, sess.Username, tt.Name)
	}

	if sd.parsed && sd.res.Total > ParsedOutputMax {
		return sd.exit("", tooMuchParsedOutput(sd.res.Total))
	}
	if len(sd.output) > maxOutput && !sd.parsed {
		totalLines := strings.Count(sd.output, "\n") + 1
		truncated := sd.output[:maxOutput]
		shown := strings.Count(truncated, "\n") + 1
		sd.output = truncated + fmt.Sprintf(
			"\n... [TRUNCATED: showing lines 1–%d of %d total (%d chars).]",
			shown, totalLines, len(sd.output))
	}

	if sd.res.TimedOut {
		notice := fmt.Sprintf("\n[TIMED OUT after %s: command killed.]", sd.runTimeout)
		if sd.hook != nil && sd.hook.Calls.Load() == 0 {
			// Observed: a script that re-executed itself forever was tested
			// again and again with a longer timeout each time, five minutes
			// and a full model round per try, while it never once called out.
			// Not "stuck", though: an app's data source that walked a growing
			// folder file by file timed out the same way, and "stuck before
			// the first request" sent the search for a bad record.
			notice = fmt.Sprintf("\n[TIMED OUT after %s: command killed. It made no gohort call (fetch_via, fetch_url, log) in that time, so the whole time went in its own code: slow work over files or data, an endless loop, a wait on input, or a script that cannot start. Log its progress (log) to see which before giving it longer.]", sd.runTimeout)
		}
		if sd.output == "" {
			return sd.exit(strings.TrimPrefix(notice, "\n"), nil)
		}
		return sd.exit(sd.output+notice, nil)
	}
	if sd.res.Err != nil {
		if sd.output == "" {
			return sd.exit(fmt.Sprintf("[exit: %v, no output]", sd.res.Err)+fileArgsNote(sd.byFile), nil)
		}
		return sd.exit(sd.output+fmt.Sprintf("\n[exit: %v]", sd.res.Err)+fileArgsNote(sd.byFile), nil)
	}
	return sd.exit(sd.output, nil)
}

// extractAttachmentMarkers scans the tool's stdout for attachment-
// emit markers and routes each found block to the appropriate session
// channel (Images / Videos). The markers are stripped from the
// returned text so the LLM doesn't see (and try to repeat) the raw
// base64 in its context. Returns the cleaned stdout.
//
// Marker format (designed to survive base64 / non-binary stdout):
//
//	<<<ATTACH:image/png
//	<base64 data, can span multiple lines>
//	ATTACH_END>>>
//
// Supported mime prefixes: image/*, video/*, audio/*. Anything else
// is left in the output as-is (the LLM sees it as text). Multiple
// markers per stdout are supported; each becomes one attachment.
//
// The marker is intentionally verbose to avoid colliding with normal
// tool output. A script that wanted to LITERALLY print
// "<<<ATTACH:..." (e.g. discussing the marker syntax in its own
// stdout) would have to avoid the exact opening sequence — rare
// enough that we don't bother with escaping.
func extractAttachmentMarkers(output string, sess *ToolSession) string {
	const openMarker = "<<<ATTACH:"
	const closeMarker = "ATTACH_END>>>"
	if !strings.Contains(output, openMarker) || !strings.Contains(output, closeMarker) {
		return output
	}
	var result strings.Builder
	remaining := output
	for {
		openIdx := strings.Index(remaining, openMarker)
		if openIdx < 0 {
			result.WriteString(remaining)
			break
		}
		// Emit everything before the marker as-is.
		result.WriteString(remaining[:openIdx])
		// Find the close marker.
		afterOpen := remaining[openIdx+len(openMarker):]
		closeIdx := strings.Index(afterOpen, closeMarker)
		if closeIdx < 0 {
			// Unterminated marker — emit the rest as-is, don't try
			// to interpret. Bad authoring, but don't silently swallow.
			result.WriteString(remaining[openIdx:])
			break
		}
		block := afterOpen[:closeIdx]
		// Block format: "mime/type\n<base64>\n" (mime ends at first newline).
		nl := strings.IndexByte(block, '\n')
		if nl < 0 {
			// No body — skip silently.
			remaining = afterOpen[closeIdx+len(closeMarker):]
			continue
		}
		mime := strings.TrimSpace(block[:nl])
		b64 := strings.TrimSpace(block[nl+1:])
		// Strip whitespace inside the base64 (multi-line OK).
		var clean strings.Builder
		for _, r := range b64 {
			if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
				continue
			}
			clean.WriteRune(r)
		}
		b64 = clean.String()
		if b64 != "" && sess != nil {
			switch {
			case strings.HasPrefix(mime, "image/"):
				sess.AppendImage(b64)
				Log("[temptool.attach] image attached via marker (mime=%s, b64_chars=%d)", mime, len(b64))
			case strings.HasPrefix(mime, "video/"), strings.HasPrefix(mime, "audio/"):
				sess.AppendVideo(b64)
				Log("[temptool.attach] media attached via marker (mime=%s, b64_chars=%d)", mime, len(b64))
			default:
				Log("[temptool.attach] unsupported marker mime %q: discarding block", mime)
			}
		}
		remaining = afterOpen[closeIdx+len(closeMarker):]
	}
	return strings.TrimSpace(result.String())
}

// fileAttachMarker is the file form of the attachment marker: a script that
// wrote its result into its working directory names the file instead of
// pushing the whole of it through stdout as base64.
//
//	<<<ATTACH_FILE:generated_music.mp3>>>
var fileAttachMarker = regexp.MustCompile(`<<<ATTACH_FILE:([^>\n]+)>>>`)

// maxAttachFileBytes bounds one file named by an ATTACH_FILE marker.
const maxAttachFileBytes = 50 << 20

// extractFileAttachMarkers attaches each file an ATTACH_FILE marker names. The
// path is resolved inside the run's directory and refused if it leaves it, and
// the kind comes from the extension: images attach as images, audio and video
// as video, the same as the base64 marker. Each marker is replaced by a line
// saying what happened, so the model knows the file is attached and does not
// attach it again, or knows why it was not.
//
// It exists because a script that saves its result has no other way to hand it
// over. A music tool saved the song, printed the path, and the song never
// reached anyone: run in the background, it came back with nothing attached.
func extractFileAttachMarkers(output string, sess *ToolSession, workspaceDir string) string {
	if sess == nil || !strings.Contains(output, "<<<ATTACH_FILE:") {
		return output
	}
	return fileAttachMarker.ReplaceAllStringFunc(output, func(m string) string {
		rel := strings.TrimSpace(fileAttachMarker.FindStringSubmatch(m)[1])
		path, err := ResolveWorkspacePath(workspaceDir, rel)
		if err != nil {
			return fmt.Sprintf("[not attached: %s: %v]", rel, err)
		}
		var attach func(string)
		switch strings.ToLower(filepath.Ext(path)) {
		case ".png", ".jpg", ".jpeg", ".gif", ".webp":
			attach = sess.AppendImage
		case ".mp3", ".wav", ".m4a", ".ogg", ".mp4", ".webm", ".mov":
			attach = sess.AppendVideo
		default:
			return fmt.Sprintf("[not attached: %s is not an image, audio or video file]", rel)
		}
		// Opened through the working directory as a root, and read from
		// what was opened: the run writes this folder, and a link it left
		// (or swapped in after a check) would hand over a file of the
		// server's own.
		f, err := safefile.OpenIn(workspaceDir, path)
		if err != nil {
			return fmt.Sprintf("[not attached: %s is not a file in the working directory]", rel)
		}
		defer f.Close()
		if info, err := f.Stat(); err != nil || info.Size() > maxAttachFileBytes {
			if err != nil {
				return fmt.Sprintf("[not attached: %s: %v]", rel, err)
			}
			return fmt.Sprintf("[not attached: %s is %d MB, over the %d MB limit]", rel, info.Size()>>20, maxAttachFileBytes>>20)
		}
		data, err := io.ReadAll(io.LimitReader(f, maxAttachFileBytes+1))
		if err != nil || int64(len(data)) > maxAttachFileBytes {
			return fmt.Sprintf("[not attached: %s could not be read whole within the %d MB limit]", rel, maxAttachFileBytes>>20)
		}
		attach(base64.StdEncoding.EncodeToString(data))
		Log("[temptool.attach] attached %s from the working directory (%d bytes)", rel, len(data))
		return fmt.Sprintf("[attached %s]", filepath.Base(path))
	})
}

// exitList is a function's defers kept as a list, for a function whose steps
// are methods: a defer in a method runs when that method returns, not the
// function. Each add is a defer; run, deferred once by the function, runs them
// in reverse, and each still runs if one before it panics.
type exitList []func()

func (l *exitList) add(f func()) { *l = append(*l, f) }

func (l *exitList) run() {
	for _, f := range *l {
		defer f()
	}
}

// toolIsGranted reports whether this tool is in the owner's persisted pool, as
// opposed to a draft authored during this chat session.
//
// Asked of the store rather than inferred from the record, because a TempTool
// carries no marker for where it came from and anything derived from its
// fields would be a guess. The namespace is flat - one row per (user, name) -
// so a single pass answers it for shared and agent-scoped rows alike.
//
// Unresolvable means NOT granted: no session, no store, or a name that is not
// there all read as a draft. The lift is a privilege, and a privilege handed
// out when the answer could not be determined is not a privilege, it is a
// hole.
func toolIsGranted(sess *ToolSession, tt *TempTool) bool {
	if sess == nil || tt == nil || strings.TrimSpace(tt.Name) == "" {
		return false
	}
	for _, p := range LoadPersistentTempTools(sess.DB, sess.Username) {
		if p.Tool.Name == tt.Name {
			return true
		}
	}
	return false
}

// toolIsForeign reports whether tt runs from another user's pool: adopted
// from a colleague, not in the session user's own tools and not a draft
// written this session.
func toolIsForeign(sess *ToolSession, tt *TempTool) bool {
	if sess == nil || tt == nil || toolIsGranted(sess, tt) {
		return false
	}
	for _, lt := range AdoptedToolsFor(sess.DB, sess.Username) {
		if lt.Tool.Name == tt.Name {
			return true
		}
	}
	return false
}

// backgroundOutputKeep is how much of a background-capable run's output is kept
// in memory: far more than the model is ever shown (maxOutput), so what it
// sees is unchanged, and far less than an hour of logging.
const backgroundOutputKeep = 8 << 20

// teeTo is the run activity as a ShellRun.Tee, or nil when there is none: a
// typed nil in an interface would not compare equal to nil and the sandbox
// would write into it.
func teeTo(a *bgrun.RunActivity) io.Writer {
	if a == nil {
		return nil
	}
	return a
}

// shellRunTimeout is how long a shell tool's command may run: the general cap,
// or the tool's own timeout_sec when that is longer. timeout_sec was accepted
// on a shell tool and ignored, so an author who set it to wait out a slow call
// saw the script killed at the general cap anyway.
func shellRunTimeout(tt *TempTool) time.Duration {
	if own := time.Duration(tt.TimeoutSec) * time.Second; own > commandTimeout {
		return own
	}
	return commandTimeout
}
