package customapps

// Find the record: on an app's runs page, a search for the one record that
// breaks a data source. A data source gets every record at once, so when it
// fails nothing says which one it failed on: one that had worked for months
// was killed at the script limit by a single record it did not expect, and
// finding it meant adding log() lines and reading them. The search runs the
// source on halves of the owner's records, keeping the half it still fails
// on, until one record is left.
//
// It runs as an app job (action_jobs.go): the spinner and how far along on
// the row, Stop, a page opened mid-search rejoining it, the outcome kept
// after, the live pill, and a notice when it ends with nobody watching.
// Its tries leave no runs on the record and are never cached.
//
// The owner's records only: a run that failed for someone the app is shared
// with was on their records, which the owner does not search.

import (
	"context"
	"encoding/json"
	"fmt"
	"math/bits"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appcheck"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/textutil"
	"github.com/cmcoffee/gohort/tools/appscript"
)

// recordTry runs a data source on recs and says how it failed: "" when it
// printed its JSON, else what went wrong, read after "it".
type recordTry func(ctx context.Context, recs []map[string]any) string

// searchRecords finds the record in recs that makes try fail, and says what
// it found, for the person. First the whole set, to see that it still fails;
// then none, since a source that fails without records fails whatever they
// hold (an error, or slow work of its own: one walking a growing folder
// timed out with every record fine); then halves, keeping one that fails, until one record is left.
// When neither half of a failing set fails alone, no single record is to
// blame. err is set only when ctx ends (Stop).
func searchRecords(ctx context.Context, recs []map[string]any, key string, try recordTry, progress func(string)) (string, error) {
	most := 2 + 2*bits.Len(uint(len(recs)))
	tries := 0
	run := func(set []map[string]any) string {
		tries++
		progress(fmt.Sprintf("try %d of at most %d, on %s record(s)", tries, most, commaInt(len(set))))
		return try(ctx, set)
	}
	first := run(recs)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if first == "" {
		return fmt.Sprintf("It printed its JSON on your %s record(s): none of them breaks it now. "+
			"If it failed for someone you shared the app with, it was on their records; if it fails only on the page, it needs what the page sends it.", commaInt(len(recs))), nil
	}
	if len(recs) == 0 {
		return "You have no records, and it fails without any: the trouble is in the script's own work, not a record. It " + first, nil
	}
	if none := run(nil); ctx.Err() != nil {
		return "", ctx.Err()
	} else if none != "" {
		return "It fails even with no records, so no record is to blame: the trouble is in the script's own work, an error or work that does not depend on the records taking too long. With none it " + none, nil
	}
	cur, last := recs, first
	for len(cur) > 1 {
		a, b := cur[:len(cur)/2], cur[len(cur)/2:]
		p := run(a)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if p != "" {
			cur, last = a, p
			continue
		}
		p = run(b)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if p != "" {
			cur, last = b, p
			continue
		}
		return fmt.Sprintf("No single record breaks it: it fails on %s records together and on neither half of them alone, "+
			"which points at how much it has to get through in its time, not at one record. On them it %s", commaInt(len(cur)), last), nil
	}
	rec, _ := json.Marshal(cur[0])
	name := strings.TrimSpace(fmt.Sprint(cur[0][key]))
	if v, ok := cur[0][key]; !ok || v == nil || name == "" {
		name = "(no " + key + ")"
	}
	return fmt.Sprintf("Record %s breaks it. On that record alone it %s. The record: %s", name, last, textutil.Clip(string(rec), 400)), nil
}

// commaInt writes n with thousands separators.
func commaInt(n int) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// searchable is whether a data source reads the records, so a record can be
// what breaks it.
func searchable(ds AppDataSource) bool {
	return strings.TrimSpace(ds.Script) != "" && (ds.Reads != nil || strings.Contains(ds.Script, "records"))
}

// findJobKey is the key of the owner's search of one data source.
func findJobKey(owner, slug, name string) string {
	return actionJobKey(owner, slug, owner, "find:"+name)
}

// findSource is the data source a find route names, the owner's only.
func (a *appCall) findSource() (AppDataSource, error) {
	if !a.mine() {
		return AppDataSource{}, jsonapi.NotFound("no such page")
	}
	name := a.R.PathValue("name")
	if i := scriptIndex(len(a.spec.DataSources), func(i int) string { return a.spec.DataSources[i].Name }, name); i >= 0 && searchable(a.spec.DataSources[i]) {
		return a.spec.DataSources[i], nil
	}
	return AppDataSource{}, jsonapi.NotFound("no such data source")
}

// findList answers _runs/find: a row for each data source that reads the
// records, with how its latest run went.
func (T *CustomApps) findList(a *appCall) (any, error) {
	if !a.mine() {
		return nil, jsonapi.NotFound("no such page")
	}
	latest := map[string]appscript.AppRun{}
	for _, r := range appscript.RecentRuns(a.owner, a.spec.Slug) { // newest first
		if _, seen := latest[r.Name]; r.Kind == "data" && !seen {
			latest[r.Name] = r
		}
	}
	rows := []map[string]any{}
	for _, ds := range a.spec.DataSources {
		if !searchable(ds) {
			continue
		}
		history := "It has not run yet."
		if r, ok := latest[ds.Name]; ok && r.OK {
			history = "Its latest run went fine."
		} else if ok {
			history = "Its latest run failed."
			if r.Other {
				history = "Its latest run failed, for someone you shared the app with: on their records, which this does not search."
			}
		}
		rows = append(rows, map[string]any{
			"name":    ds.Name,
			"label":   "Data source " + ds.Name,
			"desc":    "Runs it on halves of your records until one record is left that breaks it.",
			"history": history,
		})
	}
	return rows, nil
}

// findStart answers POST _runs/find/<name>: starts the search, or joins the
// one already going.
func (T *CustomApps) findStart(a *appCall, _ struct{}) (any, error) {
	ds, err := a.findSource()
	if err != nil {
		return nil, err
	}
	spec, owner, udb := a.spec, a.owner, a.appdb
	db := T.recordBase(spec, owner)
	try := func(ctx context.Context, recs []map[string]any) string {
		if recs == nil {
			recs = []map[string]any{}
		}
		recJSON, _ := json.Marshal(recs)
		args := map[string]any{"records": string(recJSON)}
		if len(spec.SharedCollections) > 0 {
			args["shared"] = sharedInput(db, spec)
		}
		T.applySettings(args, spec, owner)
		j := appscript.Job{Owner: owner, DB: db, Slug: spec.Slug, Kind: "data", Name: ds.Name, Language: ds.Language, Script: ds.Script, Caps: ds.Capabilities, Args: args, Caller: owner, Libs: spec.Libraries, Interactive: true, Spec: &spec,
			Reads: ds.Reads, KeyField: recordKeyField(spec), Records: udb, Ctx: ctx}
		withAppCredentials(&j, owner, spec)
		out, err := runAppScript(j)
		switch {
		case ctx.Err() != nil:
			return ""
		case err != nil:
			return "could not run: " + err.Error()
		}
		if _, _, ok := appcheck.ScriptReply(out); !ok {
			return "printed no valid JSON: " + appcheck.NoReplyDetail(out)
		}
		return ""
	}
	info := appWork{UID: owner, Slug: spec.Slug, AppName: spec.Name, What: "Search for the record that breaks " + ds.Name, Kind: "search", Owner: owner, Tell: true}
	j, _ := startOrJoinJob(findJobKey(owner, spec.Slug, ds.Name), "find:"+ds.Name, "find", info, func(ctx context.Context, progress func(string)) (actionOutcome, error) {
		recs := appscript.ReadRecords(udb, spec.Slug)
		msg, err := searchRecords(ctx, recs, recordKeyField(spec), try, progress)
		return actionOutcome{Message: msg}, err
	})
	return map[string]any{"running": true, "job": j.id}, nil
}

// findProgress answers _runs/find/<name>/progress: the search's status, as
// action-progress answers for an action.
func (T *CustomApps) findProgress(a *appCall) (any, error) {
	ds, err := a.findSource()
	if err != nil {
		return nil, err
	}
	j := findActionJob(a.R, findJobKey(a.owner, a.spec.Slug, ds.Name))
	if j == nil {
		return map[string]any{}, nil
	}
	j.markSeen()
	return j.status(), nil
}

// findStop answers POST _runs/find/<name>/stop.
func (T *CustomApps) findStop(a *appCall, _ struct{}) (any, error) {
	ds, err := a.findSource()
	if err != nil {
		return nil, err
	}
	if j := findActionJob(a.R, findJobKey(a.owner, a.spec.Slug, ds.Name)); j != nil {
		j.cancel()
	}
	return map[string]any{"ok": true}, nil
}

// findRoutes are the search's routes under an app.
func (T *CustomApps) findRoutes() {
	T.HandleFunc("/{slug}/_runs/find", jsonapi.Methods{"GET": T.appGet(T.findList)}.Serve)
	T.HandleFunc("/{slug}/_runs/find/{name}", appPost(T, T.findStart))
	T.HandleFunc("/{slug}/_runs/find/{name}/progress", jsonapi.Methods{"GET": T.appGet(T.findProgress)}.Serve)
	T.HandleFunc("/{slug}/_runs/find/{name}/stop", appPost(T, T.findStop))
}
