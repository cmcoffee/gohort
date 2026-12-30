package customapps

// POST ask: an app's page asks the app's agent one question. And the caps
// every model call an app makes is held to (appModelCall).
//
// {"prompt": "...", "json": true?} -> {"text": "..."}. Answered by the
// owner's app agent with no tools (orchestrate.AppAgentAsk), so the owner
// pays, and every ask is bounded before it is made: a daily spend cap for the
// whole app and one per user, plus a daily count per user, because a local
// worker costs nothing and its GPU is still finite.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/safefile"
	"github.com/cmcoffee/gohort/tools/appscript"
)

const (
	askDefaultDailyUSD     = 2.00
	askDefaultUserDailyUSD = 0.50
	askUserDailyCalls      = 200
)

// appPromptMaxBytes bounds what one model call an app makes may send (an ask,
// a script's run_agent or run_pipeline): a guard against a runaway script
// posting something huge, far above what any model reads. Below it the model
// decides, as it does for a chat message: a prompt too long for it comes back
// with the model's own error. What bounds an app's model use is the daily caps
// above. It was 8000 characters for an ask and 32000 for the other two, so an
// app that sent its agent a document failed where a chat with it would not.
const appPromptMaxBytes = 1 << 20

// appPromptTooLong is why a prompt over appPromptMaxBytes is refused.
var appPromptTooLong = fmt.Errorf("the prompt is over %s: send less, or summarize it first", HumanSize(appPromptMaxBytes))

const askSpendTable = "custom_ask_spend"

type askSpend struct {
	USD   float64 `json:"usd"`
	Calls int     `json:"calls"`
}

var askMu sync.Mutex

// appAgentAsk asks the app's agent; a test replaces it.
var appAgentAsk = func(ctx context.Context, owner, user, agentID, prompt string, jsonMode bool) (string, float64, error) {
	orch := agenthost.Get()
	if orch == nil {
		return "", 0, fmt.Errorf("agents are not available on this deployment")
	}
	return orch.AppAgentAsk(ctx, owner, user, agentID, prompt, jsonMode)
}

func askKeys(slug, user string, now time.Time) (app, mine string) {
	day := now.UTC().Format("2006-01-02")
	return slug + "\x00" + day, slug + "\x00" + day + "\x00" + user
}

func askCaps(spec AppSpec) (app, user float64) {
	app, user = spec.AskDailyUSD, spec.AskUserDailyUSD
	if app <= 0 {
		app = askDefaultDailyUSD
	}
	if user <= 0 {
		user = askDefaultUserDailyUSD
	}
	return app, user
}

// handleAsk is POST ask, for any user who can open the app.
func (T *CustomApps) handleAsk(w http.ResponseWriter, r *http.Request, ownerDB Database, owner, user string, spec AppSpec) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed: POST {\"prompt\": ...}", http.StatusMethodNotAllowed)
		return
	}
	if strings.TrimSpace(spec.AgentID) == "" {
		http.Error(w, "this app has no agent to ask: its owner sets agent_id", http.StatusBadRequest)
		return
	}
	var body struct {
		Prompt string `json:"prompt"`
		JSON   bool   `json:"json"`
	}
	// Room for appPromptMaxBytes of any script, escaped: JSON can write a
	// character three times the size it has as text (a \u pair for four bytes).
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 3*appPromptMaxBytes+4<<10)).Decode(&body); err != nil || strings.TrimSpace(body.Prompt) == "" {
		http.Error(w, "send {\"prompt\": \"...\"}", http.StatusBadRequest)
		return
	}
	if len(body.Prompt) > appPromptMaxBytes {
		http.Error(w, appPromptTooLong.Error(), http.StatusRequestEntityTooLarge)
		return
	}
	// A job, like an action: it runs on its own context, so leaving the page
	// does not stop it, and its answer waits (action_jobs.go). The request
	// answers with the text when it comes soon enough, and otherwise that it
	// is running, for the page to follow; a page reopened finds it in work.
	// A page's ask is a person waiting: their lane, so background work gives
	// way to it. In the live pill while it runs, so it can be stopped from
	// anywhere.
	inputs, _ := json.Marshal(body)
	live := liveUse(r, user, spec.Slug)
	var status int
	job, _ := startOrJoinJob(actionJobKey(owner, spec.Slug, user, "_ask"), "ask", string(inputs),
		appWork{UID: user, Slug: spec.Slug, AppName: spec.Name, What: "asking its agent", Kind: "ask", Owner: owner, Tell: true},
		func(ctx context.Context, _ func(string)) (actionOutcome, error) {
			text, st, err := askAppAgent(WithRunLane(ctx, LaneInteractive), ownerDB, owner, user, spec, body.Prompt, body.JSON)
			if err != nil {
				status = st
				recordAskFailure(live, owner, user, spec.Slug, err)
				return actionOutcome{}, err
			}
			return actionOutcome{Result: map[string]any{"text": text}}, nil
		})
	left := false
	job.waitFor(func() {
		select {
		case <-job.done:
		case <-time.After(actionInlineWait):
		case <-r.Context().Done():
			left = true // the person left; the ask carries on and keeps its answer
		}
	})
	if left {
		return
	}
	select {
	case <-job.done:
	default:
		jsonapi.Write(w, job.status())
		return
	}
	job.mu.Lock()
	res, err := job.res, job.err
	job.mu.Unlock()
	if err != nil {
		if status == 0 {
			status = http.StatusInternalServerError
		}
		http.Error(w, err.Error(), status)
		return
	}
	m, _ := res.Result.(map[string]any)
	text, _ := m["text"].(string)
	jsonapi.Write(w, map[string]any{"text": text})
}

// askAppAgent asks spec's agent prompt on user's behalf, under the app's and
// user's daily caps, and returns the text, or why not with the HTTP status
// that says so. The page's ask and a script's gohort.ask both come here, so
// a backend call is held to exactly the caps a page call is.
func askAppAgent(ctx context.Context, ownerDB Database, owner, user string, spec AppSpec, prompt string, jsonMode bool) (string, int, error) {
	if strings.TrimSpace(spec.AgentID) == "" {
		return "", http.StatusBadRequest, fmt.Errorf("this app has no agent to ask: its owner sets agent_id")
	}
	if strings.TrimSpace(prompt) == "" {
		return "", http.StatusBadRequest, fmt.Errorf("ask needs a prompt")
	}
	if len(prompt) > appPromptMaxBytes {
		return "", http.StatusRequestEntityTooLarge, appPromptTooLong
	}
	return appModelCall(ownerDB, spec, user, "ask", func() (string, float64, error) {
		return appAgentAsk(ctx, owner, user, spec.AgentID, prompt, jsonMode)
	})
}

// appModelCall makes one model call for spec on user's behalf, under the
// app's and user's daily caps, and counts what it cost against both: an ask,
// or a script's run_agent or run_pipeline, which share the one allowance so a
// backend cannot spend around it by calling the other way. Returns the text,
// or why not with the HTTP status that says so.
func appModelCall(ownerDB Database, spec AppSpec, user, what string, call func() (string, float64, error)) (string, int, error) {
	if ownerDB == nil {
		return "", http.StatusInternalServerError, fmt.Errorf("the app's store is not available")
	}
	appCap, userCap := askCaps(spec)
	ak, uk := askKeys(spec.Slug, user, time.Now())
	askMu.Lock()
	var appSpent, mine askSpend
	ownerDB.Get(askSpendTable, ak, &appSpent)
	ownerDB.Get(askSpendTable, uk, &mine)
	why := ""
	switch {
	case appSpent.USD >= appCap:
		why = fmt.Sprintf("this app has spent its $%.2f for today on its agent", appCap)
	case mine.USD >= userCap:
		why = fmt.Sprintf("you have spent your $%.2f for today on this app's agent", userCap)
	case mine.Calls >= askUserDailyCalls:
		why = fmt.Sprintf("you have asked this app's agent %d times today", askUserDailyCalls)
	}
	if why == "" {
		// Counted before the call, so a burst of parallel asks cannot all slip
		// under the call cap; the spend is added once the cost is known.
		mine.Calls++
		appSpent.Calls++
		ownerDB.Set(askSpendTable, uk, mine)
		ownerDB.Set(askSpendTable, ak, appSpent)
	}
	askMu.Unlock()
	if why != "" {
		return "", http.StatusTooManyRequests, fmt.Errorf("%s: it resets at midnight UTC", why)
	}
	text, cost, err := call()
	if cost > 0 {
		askMu.Lock()
		ownerDB.Get(askSpendTable, ak, &appSpent)
		ownerDB.Get(askSpendTable, uk, &mine)
		appSpent.USD += cost
		mine.USD += cost
		ownerDB.Set(askSpendTable, ak, appSpent)
		ownerDB.Set(askSpendTable, uk, mine)
		askMu.Unlock()
	}
	if err != nil {
		Log("[customapps] %s %q for %s failed: %v", what, spec.Slug, user, err)
		return "", http.StatusBadGateway, fmt.Errorf("the app's agent could not answer: %w", err)
	}
	return text, http.StatusOK, nil
}

// A script's gohort.ask reaches the same caps, against the owner's store.
func init() {
	appscript.AppAsk = func(ctx context.Context, spec AppSpec, caller, prompt string, jsonMode bool) (string, error) {
		text, _, err := askAppAgent(ctx, appscript.RecordBase(spec, spec.Owner), spec.Owner, caller, spec, prompt, jsonMode)
		return text, err
	}
	// run_agent and run_pipeline: the agent or pipeline with its tools, held
	// to the same allowance as ask.
	appscript.AppRunAgent = func(ctx context.Context, spec AppSpec, caller, agent, prompt string) (string, []string, error) {
		if len(prompt) > appPromptMaxBytes {
			return "", nil, appPromptTooLong
		}
		ctx = withAppReach(ctx, spec.Owner, spec, caller)
		var files []string
		text, _, err := appModelCall(appscript.RecordBase(spec, spec.Owner), spec, caller, "run_agent", func() (string, float64, error) {
			dir, rel, err := agentFilesDir(spec)
			if err != nil {
				return "", 0, err
			}
			text, made, cost, err := appAgentRun(ctx, spec, caller, agent, prompt, dir)
			for _, n := range made {
				files = append(files, path.Join(rel, n))
			}
			if len(made) == 0 {
				os.Remove(dir)
			}
			return text, cost, err
		})
		return text, files, err
	}
	appscript.AppRunPipeline = func(ctx context.Context, spec AppSpec, caller, pipeline, input string) (string, error) {
		if len(input) > appPromptMaxBytes {
			return "", appPromptTooLong
		}
		ctx = withAppReach(ctx, spec.Owner, spec, caller)
		text, _, err := appModelCall(appscript.RecordBase(spec, spec.Owner), spec, caller, "run_pipeline", func() (string, float64, error) {
			return appPipelineRun(ctx, spec, caller, pipeline, input)
		})
		return text, err
	}
}

// appAgentRun and appPipelineRun run the app's agent with its tools, or its
// pipeline; tests replace them. appAgentRun writes what the agent's tools
// made into filesDir and returns their names there.
var appAgentRun = func(ctx context.Context, spec AppSpec, caller, agent, prompt, filesDir string) (string, []string, float64, error) {
	orch := agenthost.Get()
	if orch == nil {
		return "", nil, 0, fmt.Errorf("agents are not available on this deployment")
	}
	return orch.AppAgentRun(ctx, spec.Owner, caller, spec.Slug, spec.AgentID, agent, prompt, filesDir)
}

// agentFilesFolder is where, in the owner's workspace (an app script's
// working folder), each run_agent puts what the agent made, a folder per run.
// An action's files reply moves them onto a record; what no reply claims is
// cleared after agentFilesKeep.
const agentFilesFolder = "agent_files"

var agentFilesKeep = 24 * time.Hour

// agentFilesDir makes the folder one run_agent of spec's hands its files to,
// and returns it with its path relative to the script's folder. Runs older
// than agentFilesKeep are cleared on the way.
func agentFilesDir(spec AppSpec) (string, string, error) {
	ws, err := EnsureWorkspaceDir(spec.Owner)
	if err != nil {
		return "", "", fmt.Errorf("the script's folder is unavailable: %w", err)
	}
	// Made, listed and cleared through the workspace's root: the app's
	// script writes this folder, and an agent_files swapped for a link would
	// otherwise have the clearing empty wherever it pointed.
	base := filepath.Join(ws, agentFilesFolder)
	if err := safefile.MkdirAllIn(ws, base, 0700); err != nil {
		return "", "", err
	}
	if old, err := safefile.ReadDirIn(ws, base); err == nil {
		for _, e := range old {
			if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > agentFilesKeep {
				safefile.RemoveAllIn(ws, filepath.Join(base, e.Name()))
			}
		}
	}
	dir, err := safefile.MkdirTempIn(ws, base, appscript.SanitizeName(spec.Slug)+"-", 0o700)
	if err != nil {
		return "", "", err
	}
	return dir, path.Join(agentFilesFolder, filepath.Base(dir)), nil
}

var appPipelineRun = func(ctx context.Context, spec AppSpec, caller, pipeline, input string) (string, float64, error) {
	orch := agenthost.Get()
	if orch == nil {
		return "", 0, fmt.Errorf("pipelines are not available on this deployment")
	}
	return orch.AppPipelineRun(ctx, spec.Owner, caller, spec.Slug, spec.PipelineID, pipeline, input)
}
