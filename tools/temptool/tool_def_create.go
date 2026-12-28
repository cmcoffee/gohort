package temptool

import (
	"fmt"
	"sort"
	"strings"

	. "github.com/cmcoffee/gohort/core"
)

// finalizeAuthoredTool routes a freshly-authored tool (currently a
// session draft written by the create path) to its durable home based
// on WHO authored it — no admin-approval queue in either path:
//
//   - Builder (sess.CanScopeGlobal): the user-wide persistent pool via
//     AdminPersistTempTool. Builder is the trusted authoring surface, so
//     re-approving its own output was pure ceremony; the tool persists
//     immediately and replace-by-name handles LLM iteration.
//
//   - every other agent: its OWN record (AgentRecord.Tools) via
//     sess.BundleTool, so a self-serve agent grows only its own kit and
//     can never write to the shared pool.
//
// The session draft stays registered in-memory so the tool is
// dispatchable THIS turn regardless of scope. Deliberate re-scoping
// (agent→global, or attaching a global tool onto an agent) is an admin
// action, not an authoring one — see the admin Tools surface.
// It returns a short, ACCURATE one-line description of where the tool landed,
// which the create path appends to its result so the LLM (and the user) get the
// truth instead of the stale "an admin must promote this" ceremony — Builder's
// tools are already the user's and persist with no approval.
func finalizeAuthoredTool(sess *ToolSession, toolName string) string {
	if sess == nil || sess.DB == nil || sess.Username == "" || sess.ChatSessionID == "" || toolName == "" {
		return ""
	}
	var draft *TempTool
	for _, d := range LoadSessionTempTools(sess.DB, sess.ChatSessionID) {
		if d.Name == toolName {
			tmp := d
			draft = &tmp
			break
		}
	}
	if draft == nil {
		return ""
	}
	// A tool of an app's own space (app_tools.go) lands there and nowhere
	// else: not the pool, not an agent's record.
	if sess.AuthoringApp != "" {
		return saveAppTool(sess, *draft)
	}
	// In-place edit redirect: an update of a tool that lives on ANOTHER of the
	// user's agents writes back to THAT agent's record, taking precedence over
	// both Builder-global pooling and self-bundle. This keeps a repair from
	// silently promoting an agent-private tool into the shared pool — Builder
	// fixes the tool where it lives, its scope unchanged. Clean up the pending
	// mirror the same way the agent-scope branch does.
	if target := strings.TrimSpace(sess.BundleAuthoredToolTo); target != "" && AttachToolToAgent != nil {
		if err := AttachToolToAgent(sess.DB, sess.Username, target, *draft); err != nil {
			Log("[temptool.scope] in-place write-back of %q to agent %s failed: %v", toolName, target, err)
			return "Available for this session; saving the edit back to the owning agent failed (see server logs)."
		}
		DequeuePendingTempTool(sess.DB, sess.Username, toolName)
		Log("[temptool.scope] wrote %q back in place to agent %s (in-place edit)", toolName, target)
		return "Saved back to the owning agent's tools: edited in place, scope unchanged."
	}
	// Global scope (Builder only): auto-persist to the user-wide pool,
	// skipping the pending-approval queue. AdminPersistTempTool replaces
	// by name (so LLM iteration updates in place), dedupes any stale
	// pending entry, and cleans redundant session drafts.
	if sess.CanScopeGlobal {
		if err := AdminPersistTempTool(sess.DB, sess.Username, *draft); err != nil {
			Log("[temptool.scope] global persist failed for %q: %v", toolName, err)
			return "Available for this session; saving it to your tools failed (see server logs)."
		}
		Log("[temptool.scope] persisted %q to the user-wide pool (Builder authoring; no approval)", toolName)
		if sess.GiveAuthoredTool != nil {
			if who := sess.GiveAuthoredTool(toolName); who != "" {
				return "Saved to your tools and given to " + who + ", the agent that asked for it. Other agents get it when it is given to them. No admin approval needed."
			}
		}
		return "Saved to your tools. An agent that takes new tools on its own has it now; to give it to one that does not, use update_agent's give_tools. No admin approval needed."
	}
	// Agent scope (every non-Builder agent): attach to the calling
	// agent's own record. On any failure (no bundle target, seed with no
	// per-user record, ownership mismatch) the tool simply stays
	// session-scoped — usable this turn, not escalated to the shared pool.
	if sess.BundleTool == nil {
		Log("[temptool.scope] %q kept session-scoped (no agent bundle target)", toolName)
		return "Available for THIS session. Promote it from the Tools modal to keep it past the session."
	}
	if err := sess.BundleTool(*draft); err != nil {
		Log("[temptool.scope] agent-scope attach failed for %q (kept session-scoped): %v", toolName, err)
		return "Available for THIS session. Promote it from the Tools modal to keep it past the session."
	}
	// Now owned by the agent record; clear any stale pending entry so the
	// same name can't linger in the admin review queue.
	DequeuePendingTempTool(sess.DB, sess.Username, toolName)
	Log("[temptool.scope] attached %q to authoring agent record (agent-scoped)", toolName)
	return "Saved to this agent's own tools (persists across sessions)."
}

// persistentToolExists reports whether a tool of this name is in the user's
// persistent pool: something that existed before this session, which a
// change asks the owner about (ToolSession.ApproveChange). Session-only
// drafts do not count: they are this session's own work.
func persistentToolExists(sess *ToolSession, name string) bool {
	if sess == nil || sess.DB == nil || sess.Username == "" || name == "" {
		return false
	}
	if sess.AuthoringApp != "" {
		_, ok := appToolRecord(sess, name)
		return ok
	}
	for _, p := range LoadPersistentTempTools(sess.DB, sess.Username) {
		if p.Tool.Name == name {
			return true
		}
	}
	return false
}

// toolChangeRefused asks the session whether this change to a tool may go
// ahead (ToolSession.ApproveChange). "" lets it. deletes marks a deletion,
// which asks even where a change would not; either is the session's own work
// when the tool is only a draft of this session.
func toolChangeRefused(sess *ToolSession, name, detail string, deletes bool) string {
	if sess == nil || sess.ApproveChange == nil || name == "" {
		return ""
	}
	op := ChangeNew
	if persistentToolExists(sess, name) {
		op = ChangeEdit
		if deletes {
			op = ChangeDelete
		}
	}
	return sess.ApproveChange("tool", name, detail, op)
}

// toolEditRefused asks the session whether this call may write the tool at
// all, once for the tool and once for each credential the new definition
// names (credential=, or a script's fetch_via:/secret: capability). "" lets it
// go ahead. See ToolSession.ToolEditRefusal.
func toolEditRefused(sess *ToolSession, name string, args map[string]any) string {
	if sess == nil || sess.ToolEditRefusal == nil || name == "" {
		return ""
	}
	creds := []string{""}
	if c := strings.TrimSpace(StringArg(args, "credential")); c != "" {
		creds = append(creds, c)
	}
	for _, c := range stringSliceArg(args["hook_capabilities"]) {
		if i := strings.IndexByte(c, ':'); i >= 0 {
			switch strings.ToLower(strings.TrimSpace(c[:i])) {
			case "fetch_via", "secret":
				creds = append(creds, strings.TrimSpace(c[i+1:]))
			}
		}
	}
	for _, c := range creds {
		if msg := sess.ToolEditRefusal(name, c); msg != "" {
			return msg
		}
	}
	return ""
}

// toolChangeDetail says what a create or update call would change, for the
// owner's approval card: the fields it sets.
func toolChangeDetail(verb string, args map[string]any) string {
	var fields []string
	for k := range args {
		switch k {
		case "name", "action", "test_args", "cases":
			continue
		}
		fields = append(fields, k)
	}
	sort.Strings(fields)
	if len(fields) == 0 {
		return verb + "."
	}
	return verb + ": " + strings.Join(fields, ", ") + "."
}

// createGrouped dispatches between create_temp_tool (shell) and
// create_api_tool (api) based on the mode arg.
func createGrouped(args map[string]any, sess *ToolSession) (string, error) {
	files, err := workspaceFilesArg(args["workspace_files"])
	if err != nil {
		return "", err
	}
	res, err := createGroupedMode(args, sess)
	if err != nil {
		return res, err
	}
	carried, _ := workspaceFilesArg(args[carriedWorkspaceFiles])
	applyToolExtras(sess, strings.TrimSpace(StringArg(args, "name")), args, files, carried)
	// A create notes its marks; an update re-runs this path with the whole
	// merged toolbox, and notes only what it set itself (updateGrouped).
	if updating, _ := args[updatingArg].(bool); !updating {
		noteToolboxReadCalls(sess, strings.TrimSpace(StringArg(args, "name")), args)
	}
	return res, nil
}

// createGroupedMode is the create itself, mode by mode.
func createGroupedMode(args map[string]any, sess *ToolSession) (string, error) {
	if name := strings.TrimSpace(StringArg(args, "name")); name != "" {
		if msg := toolChangeRefused(sess, name, toolChangeDetail("Replace it with a new definition", args), false); msg != "" {
			return msg, nil
		}
	}
	if msg := toolEditRefused(sess, strings.TrimSpace(StringArg(args, "name")), args); msg != "" {
		return msg, nil
	}
	mode := strings.TrimSpace(StringArg(args, "mode"))
	// Only a toolbox reads actions. The other modes dropped them without a
	// word: actions=[...] with no mode answered "Created api tool", and the
	// author went on to call actions that did not exist.
	if mode != TempToolModeToolbox && hasActions(args["actions"]) {
		shown := mode
		if shown == "" {
			shown = "shell (the default)"
		}
		return "", fmt.Errorf("actions are for mode=\"toolbox\", and this call's mode is %s, so they would be dropped. Pass mode=\"toolbox\" to build the actions, or leave actions out for a single %s tool. Nothing was created", shown, strings.TrimSuffix(shown, " (the default)"))
	}
	switch mode {
	case "", TempToolModeShell:
		// A shell tool has no credential to hold, and the field used to vanish
		// without a word: an update carrying one reported "did not land", and
		// the author deleted and recreated the tool five times over it.
		if cred := strings.TrimSpace(StringArg(args, "credential")); cred != "" {
			return "", fmt.Errorf("credential applies to api and toolbox tools only: a shell tool has no credential, so %q would be dropped. A script reaches a credential from inside: fetch_url(url) on the credential's own host is routed through it automatically, or fetch_via(%q, url, ...) with hook_capabilities [\"fetch_via:%s\"] names it explicitly (the only way for a Secured credential). If gohort should make the call itself, use mode=\"api\" with credential=%q", cred, cred, cred, cred)
		}
		// Shell mode — call the existing CreateTempToolTool path by
		// reconstructing its expected args.
		shellArgs := map[string]any{
			"name":             args["name"],
			"description":      args["description"],
			"params":           args["params"],
			"command_template": args["command_template"],
			"category":         args["category"],
		}
		if r, ok := args["required"]; ok {
			shellArgs["required"] = r
		}
		if v, ok := args["state_path"]; ok {
			shellArgs["state_path"] = v
		}
		if v, ok := args["script_body"]; ok {
			shellArgs["script_body"] = v
		}
		if v, ok := args["script_name"]; ok {
			shellArgs["script_name"] = v
		}
		if v, ok := args["cache"]; ok {
			shellArgs["cache"] = v
		}
		if v, ok := args["hook_capabilities"]; ok {
			shellArgs["hook_capabilities"] = v
		}
		if v, ok := args["raw_network"]; ok {
			shellArgs["raw_network"] = v
		}
		if v, ok := args["confirm_in_chat"]; ok {
			shellArgs["confirm_in_chat"] = v
		}
		if v, ok := args["timeout_sec"]; ok {
			shellArgs["timeout_sec"] = v
		}
		t := &CreateTempToolTool{}
		Debug("[tool_def] create(shell) %q: RunWithSession start", StringArg(args, "name"))
		res, err := t.RunWithSession(shellArgs, sess)
		Debug("[tool_def] create(shell) %q: RunWithSession done (err=%v)", StringArg(args, "name"), err)
		if err == nil {
			// finalizeAuthoredTool routes the write-back (agent attach vs
			// bundle vs pool), which is where the shared tool mutex is taken.
			Debug("[tool_def] create(shell) %q: finalize start", StringArg(args, "name"))
			if scope := finalizeAuthoredTool(sess, strings.TrimSpace(StringArg(args, "name"))); scope != "" {
				res = strings.TrimRight(res, " ") + " " + scope
			}
			Debug("[tool_def] create(shell) %q: finalize done", StringArg(args, "name"))
		}
		return res, err
	case TempToolModeAPI:
		apiArgs := map[string]any{
			"name":         args["name"],
			"description":  args["description"],
			"params":       args["params"],
			"credential":   args["credential"],
			"url_template": args["url_template"],
			"category":     args["category"],
		}
		if v, ok := args["method"]; ok {
			apiArgs["method"] = v
		}
		if v, ok := args["body_template"]; ok {
			apiArgs["body_template"] = v
		}
		if v, ok := args["content_type"]; ok {
			apiArgs["content_type"] = v
		}
		if v, ok := args["headers"]; ok {
			apiArgs["headers"] = v
		}
		if v, ok := args["response_pipe"]; ok {
			apiArgs["response_pipe"] = v
		}
		if v, ok := args["timeout_sec"]; ok {
			apiArgs["timeout_sec"] = v
		}
		if v, ok := args["response_extract"]; ok {
			apiArgs["response_extract"] = v
		}
		if v, ok := args["job"]; ok {
			apiArgs["job"] = v
		}
		if v, ok := args["required"]; ok {
			apiArgs["required"] = v
		}
		t := &CreateAPIToolTool{}
		res, err := t.RunWithSession(apiArgs, sess)
		if err == nil {
			if scope := finalizeAuthoredTool(sess, strings.TrimSpace(StringArg(args, "name"))); scope != "" {
				res = strings.TrimRight(res, " ") + " " + scope
			}
		}
		return res, err
	case TempToolModePipeline:
		res, fold, err := createPipelineGrouped(args, sess)
		if err == nil {
			if scope := finalizeAuthoredTool(sess, strings.TrimSpace(StringArg(args, "name"))); scope != "" {
				res = strings.TrimRight(res, " ") + " " + scope
			}
			// The original goes only once the tool holding its copy is saved.
			if fold != nil {
				res = strings.TrimRight(res, " ") + " " + fold()
			}
		}
		return res, err
	case TempToolModeToolbox:
		res, err := createToolboxGrouped(args, sess)
		if err == nil {
			if scope := finalizeAuthoredTool(sess, strings.TrimSpace(StringArg(args, "name"))); scope != "" {
				res = strings.TrimRight(res, " ") + " " + scope
			}
		}
		return res, err
	default:
		return "", fmt.Errorf("mode must be \"shell\", \"api\", \"pipeline\", or \"toolbox\" (got %q)", mode)
	}
}

// createToolboxGrouped builds a toolbox-mode TempTool from the
// grouped-action arg map. A toolbox bundles multiple api-mode
// endpoints under one tool name + one shared credential, surfacing
// in the catalog as a single GroupedTool with action="<sub>"
// dispatch (same UX as the framework's built-in grouped tools).
// Use when wrapping an API with several related endpoints (GitHub:
// get_user / get_repo / list_issues) so the catalog stays clean and
// the credential is declared once.
func createToolboxGrouped(args map[string]any, sess *ToolSession) (string, error) {
	if sess == nil {
		return "", fmt.Errorf("requires a session")
	}
	name := strings.TrimSpace(StringArg(args, "name"))
	if name == "" {
		return "", fmt.Errorf("name is required")
	}
	if !validToolName(name) {
		return "", fmt.Errorf("name must be lowercase letters / digits / underscores only (got %q)", name)
	}
	for _, ct := range RegisteredChatTools() {
		if ct.Name() == name {
			return "", fmt.Errorf("name %q collides with a registered tool: pick another", name)
		}
	}
	if IsReservedToolName(name) {
		return "", fmt.Errorf("name %q is a built-in tool (channel/operator): pick another; don't recreate it", name)
	}
	desc := strings.TrimSpace(StringArg(args, "description"))
	if desc == "" {
		return "", fmt.Errorf("description is required")
	}
	credential := strings.TrimSpace(StringArg(args, "credential"))
	if credential == "" {
		// Default to no_auth for toolbox mode the same way api mode
		// does — public APIs are the common case. Admin scopes via
		// no_auth's AllowedURLPattern if needed.
		credential = "no_auth"
	}
	// Secured-credential binding is AUTO-RESOLVED: a toolbox that declares a
	// secured cred is bound to it (its actions dispatch server-side). Exception: an
	// admin's explicit REVOKE is a durable deny. See docs/design/secured-credential-tool-binding.md.
	if cr, ok := Secure().Load(credential); ok && cr.Secured {
		if Secure().ToolBindingRevoked(credential, name) {
			return "", fmt.Errorf("credential %q is SECURED and toolbox %q's binding was REVOKED by an admin: ask them to restore it in Administrator > Integrations > API Credentials", credential, name)
		}
		_ = Secure().ApproveToolBinding(credential, name)
	}
	rawActions, ok := args["actions"]
	if !ok || rawActions == nil {
		return "", fmt.Errorf("actions is required for toolbox mode: provide an array of {name, description, url_template, params, ...} sub-action objects")
	}
	actionsList, ok := rawActions.([]any)
	if !ok {
		return "", fmt.Errorf("actions must be an array (got %T)", rawActions)
	}
	if len(actionsList) == 0 {
		return "", fmt.Errorf("actions must contain at least one sub-action (a toolbox with no actions is just an unbuilt api tool: use mode=\"api\" instead)")
	}
	shared, err := readToolboxShared(args)
	if err != nil {
		return "", err
	}
	// Names the top-level required list matched in at least one action, so
	// a name that matched none is refused rather than dropped.
	sharedRequiredUsed := map[string]bool{}
	actions := make([]TempToolAction, 0, len(actionsList))
	seen := make(map[string]bool, len(actionsList))
	var scaffoldedActions []string // write actions we auto-gave a body_template
	hasCommand := false            // an action runs a command, so the toolbox's script has a use
	for i, raw := range actionsList {
		m, ok := raw.(map[string]any)
		if !ok {
			return "", fmt.Errorf("actions[%d]: must be an object (got %T)", i, raw)
		}
		actName := strings.TrimSpace(StringArg(m, "name"))
		if actName == "" {
			return "", fmt.Errorf("actions[%d]: name is required", i)
		}
		if !validToolName(actName) {
			return "", fmt.Errorf("actions[%d].name %q: must be lowercase letters / digits / underscores only", i, actName)
		}
		if seen[actName] {
			return "", fmt.Errorf("actions[%d]: duplicate action name %q (each action must be uniquely named within the toolbox)", i, actName)
		}
		seen[actName] = true
		// The script and what it may reach are the toolbox's, not an action's.
		// Set on an action they used to be dropped without a word, and the
		// action kept running as the HTTP call it was.
		for _, f := range []string{"script_body", "script_name", "hook_capabilities"} {
			if _, present := m[f]; present {
				return "", fmt.Errorf("actions[%d] (%q): %s belongs on the toolbox, beside name and mode, not inside an action: a toolbox has one script, and each command action runs it with its own arguments via command_template", i, actName, f)
			}
		}
		urlTpl := strings.TrimSpace(StringArg(m, "url_template"))
		cmdTpl := strings.TrimSpace(StringArg(m, "command_template"))
		switch {
		case urlTpl != "" && cmdTpl != "":
			return "", fmt.Errorf("actions[%d] (%q): give url_template (an HTTP call) or command_template (a command run in the sandbox), not both", i, actName)
		case urlTpl == "" && cmdTpl == "":
			return "", fmt.Errorf("actions[%d] (%q): url_template (an HTTP call) or command_template (a command run in the sandbox) is required", i, actName)
		}
		actDesc := strings.TrimSpace(StringArg(m, "description"))
		actParams, err := parseParamsArg(m["params"])
		if err != nil {
			return "", fmt.Errorf("actions[%d] (%q): params: %w", i, actName, err)
		}
		if cmdTpl != "" {
			act, err := toolboxCommandAction(i, actName, actDesc, cmdTpl, m, shared.paramsFor(actName, actParams))
			if err != nil {
				return "", err
			}
			actions = append(actions, act)
			hasCommand = true
			continue
		}
		ownParams := actParams
		actParams = shared.paramsFor(actName, actParams)
		// Distinguish "required omitted" (fall back to what the framework can
		// PROVE is required — see defaultRequiredParams) from an EXPLICIT empty
		// array (nothing required at all): a non-nil value under "required"
		// means the author specified it: honor even [].
		// Without this, `required: []` silently became "all required", which
		// made optional params impossible (observed: a full 100-second thrash
		// trying to make feed's limit/sort optional).
		actRequired, explicit, err := readRequired(m, actParams)
		if err != nil {
			return "", fmt.Errorf("actions[%d] (%q): %w", i, actName, err)
		}
		if !explicit {
			actRequired = defaultRequiredParams(urlTpl, actParams)
			// A top-level required list is shared like the other top-level
			// fields: an action that sets none takes the names it has.
			for _, r := range shared.requiredFor(actName, actParams) {
				sharedRequiredUsed[r] = true
				actRequired = unionNames(actRequired, []string{r})
			}
		}
		// required: true inside a param's own object, on the action's params
		// or on a top-level param the action inherited.
		actRequired = unionNames(actRequired, markedRequired(m["params"]))
		actRequired = unionNames(actRequired, shared.markedFor(ownParams))
		method := shared.methodFor(actName, strings.TrimSpace(StringArg(m, "method")))
		if method == "" {
			method = "GET"
		}
		bodyTpl := strings.TrimSpace(StringArg(m, "body_template"))
		// Write action whose required param lands in neither url_template nor
		// body_template would send it NOWHERE — the API 400s at RUN time. The
		// old behavior REJECTED this, but models (esp. small local workers) then
		// loop re-submitting the same POST without ever hand-writing a
		// body_template (observed: a whole conversation burned, then a false
		// "Done, I fixed it"). Instead:
		//   - no body_template at all → AUTO-SCAFFOLD one carrying the unsent
		//     params as a flat JSON body ({"p": {p}}). The obvious right shape;
		//     ends the loop and the write actually works.
		//   - a body_template exists but still misses them → a real key mismatch;
		//     keep the actionable error so the author fixes the keys.
		// The url's placeholders are checked before the path gate: a {branch}
		// that is not declared at all was reported as "not required", which
		// sent the author adding it to required, where it then failed as "not
		// in params". Name the real problem first.
		if err := validateTemplate(urlTpl, actParams); err != nil {
			return "", fmt.Errorf("actions[%d] (%q): url_template: %w, every {placeholder} must name a declared param. If you removed a param, update the template in the same call", i, actName, err)
		}
		if err := urlActionFieldError(urlTpl); err != nil {
			return "", fmt.Errorf("actions[%d] (%q): url_template: %w", i, actName, err)
		}
		if missing := pathPlaceholderParams(urlTpl, actRequired); len(missing) > 0 {
			return "", fmt.Errorf("action %q: "+pathPlaceholderMsg, actName, missing, missing[0], missing[0])
		}
		// Scaffold from every non-URL param, not just the required ones: since
		// required now means "the URL can't be built without it", the body's
		// contents are precisely the params that are NOT required. See
		// writeBodyParams. The MISMATCH error below still keys on required — an
		// optional field the author left out of their own body_template is their
		// call to make, not a mistake to reject.
		scaffoldFrom := actRequired
		if bodyTpl == "" {
			scaffoldFrom = writeBodyParams(urlTpl, actParams)
		}
		if unsent := unsentWriteParams(method, urlTpl, bodyTpl, scaffoldFrom); len(unsent) > 0 {
			if bodyTpl != "" {
				return "", fmt.Errorf("actions[%d] (%q): required param(s) %v are sent NOWHERE, this %s action's body_template doesn't reference them, so the API never receives them (the cause of a 400 like \"content must be a string\"). Add them to the body_template, e.g. {\"content\": {content}}", i, actName, unsent, method)
			}
			bodyTpl = scaffoldBodyTemplate(unsent)
			scaffoldedActions = append(scaffoldedActions, actName)
		}
		// Every identifier-shaped {placeholder} in the templates must name a
		// declared param — the same gate the standalone api create has had all
		// along, previously MISSING here. Without it, dropping a param while a
		// template still references it passed authoring and died at DISPATCH
		// ("body template substitution produced invalid JSON: ... {comment_id} ..."
		// — the Moltbook reply_to_comment regression); worse, a raw
		// content_type body would send the unresolved placeholder to the API
		// verbatim. Validated AFTER scaffolding so the auto-built body is
		// covered too.
		if bodyTpl != "" {
			if err := validateTemplate(bodyTpl, actParams); err != nil {
				return "", fmt.Errorf("actions[%d] (%q): body_template: %w, every {placeholder} must name a declared param. If you removed a param, update the body_template in the same call (otherwise dispatch dies substituting the template)", i, actName, err)
			}
		}
		actions = append(actions, TempToolAction{
			Name:            actName,
			Description:     actDesc,
			Params:          actParams,
			Required:        actRequired,
			URLTemplate:     urlTpl,
			Method:          method,
			BodyTemplate:    bodyTpl,
			ContentType:     shared.contentTypeFor(actName, strings.TrimSpace(StringArg(m, "content_type"))),
			Headers:         shared.headersFor(actName, stringMapArg(m, "headers")),
			ResponsePipe:    strings.TrimSpace(StringArg(m, "response_pipe")),
			ResponseExtract: ParseExtractSpec(m["response_extract"]),
			Disabled:        BoolArg(m, "disabled"),
			Reads:           BoolArg(m, "reads"),
			FollowUps:       followUpNames(m["follow_ups"]),
		})
	}
	if err := validateFollowUps(actions, followUpNames(args["follow_ups_from_any"])); err != nil {
		return "", err
	}
	for _, r := range shared.required {
		if _, top := shared.params[r]; !top && !sharedRequiredUsed[r] {
			return "", fmt.Errorf("required (top level) lists %q, which is not a param of any action that sets no required list of its own. Declare it in params, or put required inside the action that has it", r)
		}
	}
	// Every action mints a "<toolbox>_<action>" catalog name, so the collision
	// check waits until the action list is final and tests all of them at once.
	if err := CheckCatalogNameCollision(sess, name, actions); err != nil {
		return "", err
	}
	script, err := toolboxScript(args, sess, name, hasCommand)
	if err != nil {
		return "", err
	}
	tool := &TempTool{
		Name:                name,
		Description:         desc,
		Mode:                TempToolModeToolbox,
		Credential:          credential,
		Actions:             actions,
		ScriptBody:          script.body,
		ScriptName:          script.name,
		CanonicalScriptName: script.canonical,
		HookCapabilities:    script.caps,
		Expand:              BoolArg(args, "expand"),
		// What any of its replies may ask for.
		FollowUpsFromAny: followUpNames(args["follow_ups_from_any"]),
		Category:         strings.TrimSpace(StringArg(args, "category")),
		TimeoutSec:       timeoutSecArg(args),
	}
	sess.RemoveTempTool(tool.Name)
	if err := sess.AppendTempTool(tool); err != nil {
		return "", err
	}
	// Durable home for the unapproved toolbox — see persistUnapprovedTool.
	persistUnapprovedTool(sess, tool)
	msg := fmt.Sprintf("Created toolbox tool %q with %d action(s): %v. Call as %s(action=\"<sub-action>\", ...).",
		name, len(actions), actionNames(actions), name)
	if BoolArg(args, updatingArg) {
		msg = fmt.Sprintf("Updated toolbox %q in place with %d action(s): %v. Call as %s(action=\"<sub-action>\", ...).",
			name, len(actions), actionNames(actions), name)
	}
	if line := shared.report(); line != "" {
		msg += " " + line
	}
	if len(scaffoldedActions) > 0 {
		msg += fmt.Sprintf(" NOTE: for write action(s) %v I auto-added a body_template whose JSON keys are your PARAM NAMES, that is a GUESS at the API's body schema, not a verified fact. If the API expects different field names (a common case: it wants \"parent_id\" for a comment_id value), the live call will 4xx. Override with an explicit body_template via action=\"update\", mapping each value with its {param} placeholder: e.g. body_template={\"parent_id\": {comment_id}, \"content\": {content}}. Verify the field names against the API docs before relying on these actions.", scaffoldedActions)
	}
	return msg, nil
}

// updatingArg marks a create that is really update re-running the create
// path, so the result says "Updated" and not "Created". Underscored like the
// other internal keys, so no declared param collides.
const updatingArg = "__updating"

// toolboxShared is what a toolbox call put at the TOP level that belongs to
// its actions: params, method, content_type and headers.
//
// Those were read per action only, so a model that declared params once at
// the top, the way the tool's own create schema lists them, got
// `url_template: placeholder {q} not in params` on every action, and rebuilt
// the same call five to eleven times a build without learning why. A
// top-level value is now shared: every action that does not set its own
// takes it, and an action's own param or header of the same name wins.
//
// took records which actions took what, so the result can say so: an update
// whose top-level value every action already overrides changes nothing, and
// has to say that rather than look like it landed.
type toolboxShared struct {
	params      map[string]ToolParam
	method      string
	contentType string
	headers     map[string]string
	// required is the top-level required list, shared with every action that
	// sets none of its own; marked is the top-level params marked
	// required: true, which travel with the param to whichever action takes it.
	required []string
	marked   []string
	took     map[string][]string // field -> actions that took it
}

// readToolboxShared reads the top-level shared fields of a toolbox call.
func readToolboxShared(args map[string]any) (*toolboxShared, error) {
	params, err := parseParamsArg(args["params"])
	if err != nil {
		return nil, fmt.Errorf("params (top level, shared by every action): %w", err)
	}
	required, err := requiredListArg(args["required"])
	if err != nil {
		return nil, fmt.Errorf("required (top level, shared by every action that sets none): %w", err)
	}
	return &toolboxShared{
		params:      params,
		method:      strings.TrimSpace(StringArg(args, "method")),
		contentType: strings.TrimSpace(StringArg(args, "content_type")),
		headers:     stringMapArg(args, "headers"),
		required:    required,
		marked:      markedRequired(args["params"]),
		took:        map[string][]string{},
	}, nil
}

// requiredFor is the part of the top-level required list this action has a
// param for. Called only for an action that sets no required list itself.
func (ts *toolboxShared) requiredFor(action string, params map[string]ToolParam) []string {
	var out []string
	for _, r := range ts.required {
		if _, ok := params[r]; ok {
			out = append(out, r)
		}
	}
	if len(out) > 0 {
		ts.note("required", action)
	}
	return out
}

// markedFor is the top-level params marked required: true that the action
// inherited, which is every one it does not declare itself.
func (ts *toolboxShared) markedFor(own map[string]ToolParam) []string {
	var out []string
	for _, r := range ts.marked {
		if _, mine := own[r]; !mine {
			out = append(out, r)
		}
	}
	return out
}

func (ts *toolboxShared) note(field, action string) {
	ts.took[field] = append(ts.took[field], action)
}

// paramsFor adds the shared params the action does not declare itself.
func (ts *toolboxShared) paramsFor(action string, own map[string]ToolParam) map[string]ToolParam {
	if len(ts.params) == 0 {
		return own
	}
	out := make(map[string]ToolParam, len(own)+len(ts.params))
	added := false
	for name, p := range ts.params {
		if _, mine := own[name]; !mine {
			out[name] = p
			added = true
		}
	}
	for name, p := range own {
		out[name] = p
	}
	if added {
		ts.note("params", action)
	}
	return out
}

func (ts *toolboxShared) methodFor(action, own string) string {
	if own != "" || ts.method == "" {
		return own
	}
	ts.note("method", action)
	return ts.method
}

func (ts *toolboxShared) contentTypeFor(action, own string) string {
	if own != "" || ts.contentType == "" {
		return own
	}
	ts.note("content_type", action)
	return ts.contentType
}

// headersFor adds the shared headers the action does not set itself.
func (ts *toolboxShared) headersFor(action string, own map[string]string) map[string]string {
	if len(ts.headers) == 0 {
		return own
	}
	out := make(map[string]string, len(own)+len(ts.headers))
	added := false
	for k, v := range ts.headers {
		if _, mine := own[k]; !mine {
			out[k] = v
			added = true
		}
	}
	for k, v := range own {
		out[k] = v
	}
	if added {
		ts.note("headers", action)
	}
	return out
}

// report is the one line the create result carries about the shared fields,
// or "" when the call set none.
func (ts *toolboxShared) report() string {
	given := map[string]bool{
		"params":       len(ts.params) > 0,
		"method":       ts.method != "",
		"content_type": ts.contentType != "",
		"headers":      len(ts.headers) > 0,
		"required":     len(ts.required) > 0,
	}
	var applied, unused []string
	for _, f := range []string{"params", "method", "content_type", "headers", "required"} {
		switch {
		case !given[f]:
		case len(ts.took[f]) > 0:
			applied = append(applied, fmt.Sprintf("%s to %s", f, strings.Join(ts.took[f], ", ")))
		default:
			unused = append(unused, f)
		}
	}
	var parts []string
	if len(applied) > 0 {
		parts = append(parts, "Top-level values are shared by every action that does not set its own: applied "+strings.Join(applied, "; ")+".")
	}
	if len(unused) > 0 {
		parts = append(parts, fmt.Sprintf("Top-level %s changed no action: every action sets its own. To change one action, pass actions=[{name, ...}].", strings.Join(unused, ", ")))
	}
	return strings.Join(parts, " ")
}

// scaffoldBodyTemplate builds a flat JSON body template carrying each param as
// {"name": {name}} — the obvious shape for a write action whose params are just
// a JSON body. Auto-generated when a POST/PUT/PATCH action declares required
// params but no body_template, so the fields reach the API instead of the author
// looping. Empty in → "" (nothing to carry).
// defaultRequiredParams answers "which of these params can this action not run
// without?" for an author who didn't say.
//
// The old answer was ALL of them, and it is the single largest source of tool
// errors in production: 371 in two days on one toolbox, ~360 of them a model
// bounced for omitting "cursor", "limit" or "sort" on a feed read. A cursor is
// the handle for the NEXT page — on a first call it cannot exist — so requiring
// it makes the action uncallable by construction, and the model has no way to
// learn that except by failing. It failed 260 times on one action.
//
// The new answer is the set the framework can PROVE: a param that fills a
// {placeholder} in the URL path. Without it there is no URL to request, so it
// is required whatever the endpoint thinks. Everything else is a query value or
// a body field that only the endpoint can rule on, and guessing on the author's
// behalf is what produced the loop. An author who knows better still says so
// explicitly, and an explicit list is still honoured exactly as written.
//
// Only DECLARED params count: a placeholder naming something else (a value
// spliced in from elsewhere) was never the caller's to supply.
func defaultRequiredParams(urlTpl string, params map[string]ToolParam) []string {
	var out []string
	for _, name := range pathPlaceholderParams(urlTpl, nil) {
		if _, declared := params[name]; declared {
			out = append(out, name)
		}
	}
	return out
}

// liveRequired is defaultRequiredParams applied to a toolbox action ALREADY IN
// STORAGE, at the moment it is registered.
//
// Authoring-time defaults only help tools authored from now on. The tools doing
// the damage are the ones already saved: every toolbox written before this
// carries required == all-its-params, because that was the default, and it
// keeps bouncing every call that omits a page cursor. Repairing here rather
// than migrating the records means nothing rewrites a user's tool behind their
// back, a restart is all it takes, and an author who later says what they mean
// still wins.
//
// Scoped to that exact fingerprint — required naming EVERY declared param, with
// something in there that the URL path does not need. An explicit list, a
// partial list, and a list that is all path placeholders anyway are all left
// alone, so this only touches definitions that could not have been deliberate:
// an author who wants a cursor mandatory can still say so, and gets it.
func liveRequired(act TempToolAction) []string {
	// A SHELL action keeps the author's list, untouched.
	//
	// Everything below asks which parameters are URL PATH placeholders, which
	// is a question a command line has no answer to: defaultRequiredParams
	// reads act.URLTemplate, a shell action's is empty, so the narrowing found
	// zero and reported EVERY parameter optional. The model was then told it
	// could omit the argument the command cannot run without, while the
	// dispatcher went on enforcing the stored list — help says optional,
	// dispatch demands it, which is the loop prune_required_test.go was
	// written about, running the other way.
	//
	// Worse for a work_dir parameter, which is deliberately absent from the
	// command line: narrowing against the command's own placeholders would
	// drop it too. The author said what is required; nothing here knows
	// better.
	if strings.TrimSpace(act.CommandTemplate) != "" && strings.TrimSpace(act.URLTemplate) == "" {
		return act.Required
	}
	if len(act.Required) == 0 || len(act.Required) != len(act.Params) {
		return act.Required // explicit, partial, or nothing to do
	}
	for _, r := range act.Required {
		if _, ok := act.Params[r]; !ok {
			return act.Required // doesn't match the shape the old default produced
		}
	}
	repaired := liveRepairedRequired(act)
	if len(repaired) == len(act.Required) {
		return act.Required // every param really is load-bearing
	}
	Debug("[temptool] action %q: required %v was every declared param, narrowed to the %d the URL actually needs (%v); the rest are now optional",
		act.Name, act.Required, len(repaired), repaired)
	return repaired
}

// liveRepairedRequired is the narrowed list: the params this action genuinely
// cannot run without.
//
// A URL PATH placeholder is one — substitution has nothing to put there. So is
// a param the BODY template spells, and leaving that out was the defect this
// function exists to correct.
//
// The old narrowing asked only which params the URL needs, on the stated
// ground that required "now means the URL can't be built without it". For a
// GET that is the whole story. For a POST it is exactly half of it: the body
// is where a write action carries what it is writing, and calling that
// optional says the content of a comment is a detail the caller may omit.
//
// It broke both ways at once, which is why it stayed hidden. The schema
// advertised the content field as optional, so the model left it out; the
// dispatcher went on enforcing the author's stored list and refused the call
// with `missing required arg "content"` — an error the model cannot act on,
// because the schema it was reading says that argument is optional. Observed
// as a standing agent failing the same write dozens of times a day. And had
// the two sides been reconciled the other way, substituteJSON would have
// dropped the absent optional field and posted an empty body instead, turning
// a loud failure into a silent one.
//
// Reads are left alone: a GET's body is rarely load-bearing, and the "_"
// dummy-placeholder pattern that satisfies an API demanding some query arg
// must not be promoted to required.
func liveRepairedRequired(act TempToolAction) []string {
	repaired := defaultRequiredParams(act.URLTemplate, act.Params)
	switch strings.ToUpper(strings.TrimSpace(act.Method)) {
	case "POST", "PUT", "PATCH":
	default:
		return repaired
	}
	body := strings.TrimSpace(act.BodyTemplate)
	if body == "" {
		return repaired
	}
	have := make(map[string]bool, len(repaired))
	for _, r := range repaired {
		have[r] = true
	}
	// The author's own ordering is not meaningful here (the list being
	// repaired named every param), so sort for a stable result: this list
	// reaches a tool schema, and a schema that reshuffles between restarts
	// invalidates a prompt cache for nothing.
	var extra []string
	for name := range act.Params {
		if !have[name] && templateReferences(body, name) {
			extra = append(extra, name)
		}
	}
	sort.Strings(extra)
	return append(repaired, extra...)
}

// writeBodyParams returns the params a write action has to carry in its BODY:
// every declared param that the URL template doesn't already spell. Sorted, so
// a scaffolded template is byte-identical between runs.
//
// Keyed on all params rather than the required ones, because "required" now
// means "the URL can't be built without it" — which is the exact complement of
// what belongs in a body. Scaffolding from required would produce a body
// holding the path ids and leave the content behind. Optional fields drop out
// cleanly when the caller omits them (see substituteJSON), so carrying them all
// costs nothing.
func writeBodyParams(urlTpl string, params map[string]ToolParam) []string {
	out := make([]string, 0, len(params))
	for name := range params {
		if !templateReferences(urlTpl, name) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func scaffoldBodyTemplate(params []string) string {
	if len(params) == 0 {
		return ""
	}
	parts := make([]string, 0, len(params))
	for _, p := range params {
		parts = append(parts, fmt.Sprintf("%q: {%s}", p, p))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// actionNames returns the sub-action names of a toolbox for log /
// success-message formatting.
func actionNames(actions []TempToolAction) []string {
	out := make([]string, 0, len(actions))
	for _, a := range actions {
		out = append(out, a.Name)
	}
	return out
}

// hasActions reports whether a call carries any actions at all: a non-empty
// list, or anything else that is not plainly empty.
func hasActions(v any) bool {
	switch a := v.(type) {
	case nil:
		return false
	case []any:
		return len(a) > 0
	case string:
		t := strings.TrimSpace(a)
		return t != "" && t != "[]"
	}
	return true
}

// followUpNames is an action's follow_ups as given, trimmed and without
// repeats.
func followUpNames(v any) []string {
	var out []string
	seen := map[string]bool{}
	for _, n := range stringSliceArg(v) {
		if n = strings.TrimSpace(n); n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

// validateFollowUps holds each action's follow_ups to the other actions of the
// same toolbox (TempToolAction.FollowUps): a follow-up is another call on the
// same service, so a name that is not one of them cannot be what the
// service's reply asks for, and an action is not its own follow-up. fromAny is
// the toolbox's follow_ups_from_any, held to the same actions.
func validateFollowUps(actions []TempToolAction, fromAny []string) error {
	names := map[string]bool{}
	for _, a := range actions {
		names[a.Name] = true
	}
	for _, f := range fromAny {
		if !names[f] {
			return fmt.Errorf("follow_ups_from_any names %q, which is not an action of this toolbox. It lists the actions of this toolbox that any of its replies may ask for", f)
		}
	}
	for i, a := range actions {
		for _, f := range a.FollowUps {
			switch {
			case f == a.Name:
				return fmt.Errorf("actions[%d] (%q): follow_ups names the action itself. A follow-up is another action of this toolbox that this one's reply asks for", i, a.Name)
			case !names[f]:
				return fmt.Errorf("actions[%d] (%q): follow_ups names %q, which is not an action of this toolbox. A follow-up is another action of the same toolbox, the call this action's reply asks for", i, a.Name, f)
			}
		}
	}
	return nil
}

// toolboxCommandAction is an action that runs a command in the sandbox rather
// than calling a URL, as a shell tool does: the same {placeholder} check, and
// every param required unless the action says otherwise. The HTTP fields do
// not apply to it, so setting one is refused rather than ignored.
func toolboxCommandAction(i int, actName, actDesc, cmdTpl string, m map[string]any, params map[string]ToolParam) (TempToolAction, error) {
	for _, f := range []string{"method", "body_template", "content_type", "headers", "response_pipe", "response_extract"} {
		if _, present := m[f]; present {
			return TempToolAction{}, fmt.Errorf("actions[%d] (%q): %s is for an HTTP action (url_template); a command action has none", i, actName, f)
		}
	}
	if err := validateTemplate(cmdTpl, params); err != nil {
		return TempToolAction{}, fmt.Errorf("actions[%d] (%q): command_template: %w, every {placeholder} must name a declared param", i, actName, err)
	}
	required, explicit, err := readRequired(m, params)
	if err != nil {
		return TempToolAction{}, fmt.Errorf("actions[%d] (%q): %w", i, actName, err)
	}
	if !explicit {
		for k := range params {
			required = append(required, k)
		}
		sort.Strings(required)
	}
	required = unionNames(required, markedRequired(m["params"]))
	return TempToolAction{
		Name:            actName,
		Description:     actDesc,
		Params:          params,
		Required:        required,
		CommandTemplate: cmdTpl,
		Disabled:        BoolArg(m, "disabled"),
		Reads:           BoolArg(m, "reads"),
		FollowUps:       followUpNames(m["follow_ups"]),
	}, nil
}

// toolboxScriptParts is a toolbox's one script and what it may reach.
type toolboxScriptParts struct {
	body, name, canonical string
	caps                  []string
}

// toolboxScript reads a toolbox's script_body, script_name and
// hook_capabilities, held to the same checks as a shell tool's, and deploys
// the script. Each command action runs it with its own arguments
// (dispatchToolboxModeTempTool hands it the script and the capabilities). A
// script or capabilities with no command action to use them are refused: the
// HTTP actions would never run them.
func toolboxScript(args map[string]any, sess *ToolSession, name string, hasCommand bool) (toolboxScriptParts, error) {
	var p toolboxScriptParts
	p.body = StringArg(args, "script_body")
	if fixed, ok := NormalizeScriptBody(p.body); ok {
		p.body = fixed
	}
	caps, err := parseHookCapabilities(args, name)
	if err != nil {
		return p, err
	}
	p.caps = caps
	if strings.TrimSpace(p.body) == "" && len(caps) == 0 {
		return p, nil
	}
	if !hasCommand {
		return p, fmt.Errorf("script_body and hook_capabilities are for a toolbox's command actions, and this toolbox has none: give the action that runs the script a command_template (e.g. python3 {workspace_dir}/script.py save {issue_key})")
	}
	if strings.TrimSpace(p.body) == "" {
		return p, nil
	}
	if why := callsOwnTools(p.body); why != "" {
		return p, fmt.Errorf("%s", why)
	}
	p.name = strings.TrimSpace(StringArg(args, "script_name"))
	if p.name == "" {
		p.name = "script.py"
	}
	if strings.ContainsAny(p.name, "/\\") {
		return p, fmt.Errorf("script_name must be a single filename (no path separators)")
	}
	if p.caps, err = scriptHookChecks(p.body, p.caps); err != nil {
		return p, err
	}
	if p.canonical, _, err = deployScriptBody(sess, name, p.name, p.body); err != nil {
		return p, err
	}
	return p, nil
}
