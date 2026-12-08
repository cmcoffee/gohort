// Pipelines, on the page where things are kept.
//
// Machines got a list and an editor page; pipelines had neither. They
// were authored from chat through the `pipeline` grouped tool and
// attached from a picker, which means the only way to answer "what
// pipelines do I have, and is any of them live" was to ask an agent.
// Everything the HTTP layer already served — list, export, import,
// delete, run — was reachable from nothing.
//
// This is the first half of that parity: the index, and a page per
// pipeline that shows what it is made of. The per-stage FORM is the
// second half; a stage has more shapes than a phase does (worker,
// agent, fanout, loop with a nested body, branch, tool) and building
// that against the wrong idea of what people edit is the mistake the
// machine editor spent three versions unwinding.

package orchestrate

import (
	"net/http"
	"strconv"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/netgate"
	"github.com/cmcoffee/gohort/core/ui"
)

func init() {
	RegisterExtensionSection(ExtensionSectionEntry{
		Build: pipelinesExtensionSection,
		Head:  orchJS(assignPillsHead) + artifactExportHead() + createHead(),
		// Directly after Machines: they are the same kind of thing to
		// somebody looking for one, and a workflow that runs to an end
		// belongs next to a workflow a conversation sits in.
		Order: 11,
	})
}

// pipelinesExtensionSection is the index: what you have, what it is made
// of, and who can call it.
func pipelinesExtensionSection(r *http.Request, user string) (ui.Section, bool) {
	if !UserHasAppAccess(r, "/orchestrate") {
		return ui.Section{}, false
	}
	return ui.Section{
		Title: "Pipelines",
		Wide:  true,
		Subtitle: "Workflows that run start to finish and return a result: decompose, investigate, synthesize. " +
			"A pipeline attaches to an agent as a callable tool (run_<name>), so one that is attached to nothing is inert. " +
			"Author them from chat with the pipeline tool; this is where you see what you have.",
		Body: ui.Stack{Children: []ui.Component{
			// The ways to get one, on a line: they are alternatives, and
			// stacked they read as steps somebody is meant to take in order.
			ui.Stack{Row: true, Children: []ui.Component{
				// + New is the assistant: most people would rather say what
				// they want than build from a blank, so the conversation that
				// drafts one is the way in (definition_assist.go's create
				// window, opened over this list), with Start blank instead in
				// its footer.
				ui.Toolbar{Actions: []ui.ToolbarAction{{
					Label:   "+ New pipeline",
					Title:   "Say what it should do; the assistant asks what it needs and drafts it for you to check before anything is saved",
					URL:     "orchestrate_new_pipeline",
					Method:  "client",
					Variant: "primary",
				}}},
				// Import had nothing calling it until v0.6.221. A file
				// field reads the file as TEXT in the browser and submits
				// its contents, so this is a form rather than an upload.
				ui.ModalButton{
					Label:    "Import...",
					Title:    "Bring in a pipeline somebody exported",
					Subtitle: "Pick a .pipeline.json recipe. It lands as a pipeline of your own, with its own id.",
					Width:    "480px",
					Body: ui.FormPanel{
						PostURL:        orchPath("api/pipelines/import"),
						SubmitLabel:    "Import",
						RedirectURL:    orchPath("pipeline?id={id}"),
						RedirectTarget: "_self",
						Fields: []ui.FormField{{
							Field: "recipe", Type: "file", Accept: ".json",
							Label: "Recipe file",
							Help:  "The file an Export produced. Stages, prompts and wiring travel; nothing about the runs that ran it does.",
						}},
					},
				},
			}},
			ui.Table{
				Source:       orchPath("api/pipelines"),
				RecordsField: "pipelines",
				RowKey:       "id",
				RowLink:      "edit_url",
				Columns: []ui.Col{
					{Field: "name", Flex: 1},
					{Field: "stages", Label: "Stages", Mute: true},
					{Field: "status", Label: "Made of", Mute: true, Flex: 2},
					{Field: "used_by_text", Label: "Callable by", Mute: true, Flex: 2},
				},
				RowActions: []ui.RowAction{
					// Assignment from the list, same control the machines
					// table carries and the same one Extensions › Tools uses.
					{Type: "button", Label: "Assign", Method: "client",
						PostTo: "orchestrate_assign"},
					{Type: "button", Label: "Export", Method: "client",
						PostTo: "export_pipeline"},
					{Type: "button", Label: "Delete", Method: "DELETE",
						PostTo:     orchPath("api/pipelines/{id}"),
						Variant:    "danger",
						Confirm:    "Delete this pipeline? Agents that call it lose the tool; runs already finished keep their results.",
						Optimistic: true},
				},
				EmptyText: "No pipelines yet. A pipeline is a saved multi-step flow (decompose a question, research each part in parallel, then synthesize) that an agent can call as one tool. Ask Builder for one in chat.",
			},
		}},
	}, true
}

// handlePipelinePage is one pipeline, read end to end.
//
//	GET /orchestrate/pipeline?id=<pipeline>
func (T *OrchestrateApp) handlePipelinePage(w http.ResponseWriter, r *http.Request) {
	user, udb, ok := RequireUser(w, r, T.DB)
	if !ok {
		return
	}
	// ?new=1 mints a pipeline that runs and lands you IN it, rather than
	// on a form asking for a name. The starter comes from the server
	// (StarterPipeline) and a test proves it validates, so the first
	// thing anybody sees is something that would run.
	// Not from a link on another site: that would make a pipeline in a
	// signed-in person's account without them asking.
	if r.URL.Query().Get("new") == "1" && !netgate.CrossSite(r) {
		fresh := StarterPipeline()
		fresh.Owner = user
		fresh.ID = ""
		saved := SavePipelineDef(udb, fresh)
		Log("[orchestrate.pipelines] user=%q started a new pipeline (id=%s)", user, saved.ID)
		// Starting blank is building it by hand, so it lands in the editor.
		http.Redirect(w, r, orchPath("pipeline?id=")+saved.ID+"&hand=1", http.StatusSeeOther)
		return
	}
	// ?describe=1 was + New pipeline's page of its own. + New now opens its
	// window over the list on Extensions, so an old link or bookmark goes
	// there with the window opening.
	if r.URL.Query().Get("describe") == "1" {
		http.Redirect(w, r, "/extensions?new=pipeline#pipelines", http.StatusSeeOther)
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	// Own, or one somebody shared (pipeline_sharing.go). A recipient sees the
	// same page — reading what a pipeline does is most of why it was shared —
	// and the sections that WRITE are simply not built for them, which is a
	// better answer than a form that posts and 403s.
	def, defOwner, mine, found := resolvePipelineFor(user, udb, id)
	if !found {
		http.NotFound(w, r)
		return
	}
	// An editor (PipelineDef.Editors) works on the owner's copy, so the
	// pickers offer what the owner's namespace holds.
	ed := recipeEditFor(user, udb, defOwner, mine, def.Editors)
	catDB, catUser := udb, user
	if ed.ok {
		catDB, catUser = ed.db, ed.owner
	}

	tools := pipelineTools(def, mine)
	page := ui.Page{
		Title:     def.Name,
		ShowTitle: true,
		BackURL:   "/extensions",
		Nav:       HubNav("/extensions"),
		MaxWidth:  "100%",
		// One section at a time, with the stages as the rail: a pipeline
		// IS a list of stages, so the page's index should be that list.
		SectionNav: true,
		// The picture, pinned above every stage. Same reasoning as the
		// machine editor: SectionNav shows ONE section at a time, so a
		// diagram parked in a section of its own could never be on
		// screen with the stage being read — and a branch or a fanout is
		// exactly what a stage's own section cannot show.
		Sticky: pipelineMapCard(def),
		Head: ui.NewHead().CSS(pipelineStageCSS).
			CSS(definitionAssistCSS).
			JS(definitionAssistJS).
			JS(ArtifactClientJS).
			ClientAction("export_pipeline", `function(ctx){ window.gohortArtifacts.exportAction('pipeline', 'id', 'name')(ctx); }`).
			JS(pipelineMapHereJS).
			ClientAction("pipeline_duplicate", orchJS(pipelineDuplicateJS)),
		Sections: []ui.Section{{
			Title:    "The pipeline",
			Group:    railSteps,
			Wide:     true,
			Subtitle: "Its name and what it is for.",
			Detail:   "Both are what an agent reads when deciding whether to call it, so the description is not decoration.",
			Body: ui.Stack{Children: []ui.Component{
				pipelineNameForm(def),
				ui.Toolbar{Actions: tools},
			}},
		}},
	}
	// The order matches the machine editor's, section for section, so
	// somebody moving between the two finds the same things in the same
	// places, in the same four rail groups: identity, the parts and the last
	// change applied (while there is one to undo); running it and who gets
	// it; what it costs and what is worth a look; who else has it. They had
	// drifted into two different
	// orders within a day of each other, and the pinned test is what keeps
	// them from doing it again (TestBothEditorsPresentTheSameOrder).
	//
	// A change is asked for in ✨ Use Builder, at the top of the page
	// (definition_assist.go), not in a section of its own.
	stageSecs := pipelineStageSections(def,
		editorCatalog{agents: agentOptions(catDB, catUser), tools: phaseToolOptions(catUser),
			machines: childMachineOptions(catDB, catUser, MachineDef{})})
	for i := range stageSecs {
		stageSecs[i].Group = railSteps
	}
	page.Sections = append(page.Sections, stageSecs...)
	// Grouped as the machine editor's rail is (railSteps and the rest).
	page.Sections = append(page.Sections,
		// The change ✨ Get assistance last applied, and the way back
		// from it. Empty when there is none, and dropped below.
		inRailGroup(railSteps, pipelineLastChangeSection(def)),
		// Run it, here. The streaming endpoints have existed since a
		// PipelineDef could back an app (core/pipeline_runs.go), and
		// nothing on any page for the pipeline ITSELF called them — the
		// only way to try one you had just built was to attach it to an
		// agent and ask. Same class as every other door this work has
		// opened: the capability was there and unreachable.
		//
		// The framework's own panel, not a bespoke run box: a custom app
		// backed by a pipeline already mounts exactly this, so a
		// pipeline gets the transcript, the run history and the cancel
		// button by pointing at its own endpoints rather than growing a
		// second, worse version of them.
		ui.Section{
			Title:    "Run it",
			Group:    railTry,
			Wide:     true,
			NoChrome: true, // the panel manages its own layout
			Body: ui.PipelinePanel{
				SessionsListURL:  "api/pipelines/" + url_(def.ID) + "/sessions",
				SessionLoadURL:   "api/pipelines/" + url_(def.ID) + "/sessions/{id}",
				SessionDeleteURL: "api/pipelines/" + url_(def.ID) + "/sessions/{id}",
				SubmitURL:        "api/pipelines/" + url_(def.ID) + "/stream",
				// A run outlives the tab: Cancel stops one, and a page that
				// comes back (or opens a run's link) rejoins it.
				CancelURL:    "api/pipelines/" + url_(def.ID) + "/cancel",
				ReconnectURL: "api/pipelines/" + url_(def.ID) + "/reconnect/{id}",
				FollowUpsURL: "api/pipelines/" + url_(def.ID) + "/followups",
				SubmitLabel:  "Run it",
				// This page's ?id= is the PIPELINE. Without naming the param,
				// the panel's deep-link fallback reads it as a session id and
				// opens a run that cannot exist.
				DeepLinkParam: "session",
				Fields: []ui.PipelineField{{
					// "topic" because the stream endpoint accepts
					// input|topic and the panel titles a run from it.
					Name: "topic", Type: "textarea", Required: true, Rows: 3,
					Label:       "What should this run on?",
					Placeholder: "A real question. This is a REAL run: it spends model calls and its stages reach whatever tools they name.",
				}},
				// A stage transcript is prose, and a run history is
				// something you prune in batches.
				Markdown:   true,
				BulkSelect: true,
				EmptyText:  "No runs yet. This is the fastest way to find out whether a stage is doing what its prompt says.",
			},
		},
		// Assign to agents. The list has said "callable by" since it
		// existed and nothing could change it — a pipeline attached to
		// nothing is a tool no agent has, which is the single most
		// useful fact about one and was read-only.
		ui.Section{
			Title: "Assign to agents",
			Group: railTry,
			Wide:  true,
			Subtitle: "A pipeline reaches an agent as a tool named run_" + strings.ToLower(strings.ReplaceAll(def.Name, " ", "_")) + ". " +
				"Unlike a machine, an agent can hold several: checking one here adds this pipeline to that agent's list rather than replacing what it already has.",
			Body: ui.FormPanel{
				Source:  "api/pipelines/" + url_(def.ID) + "/agents",
				PostURL: "api/pipelines/" + url_(def.ID) + "/agents",
				Fields: []ui.FormField{{
					Field: "agents", Type: "checklist",
					Placeholder: "(no agents yet: create one in the chat sidebar first)",
					Options:     attachPipelineAgentOptions(udb, user),
				}},
			},
		},
		ui.Section{
			// Derived, not written: the definition knows which stages
			// call a model, and a fanout or a loop turns one line of a
			// stage list into twelve calls.
			Title:    "What a run costs",
			Group:    railChecks,
			Wide:     true,
			Subtitle: "Before you pay for one: worked out from the definition, not from a run.",
			Body: ui.Card{
				HTML:      costCardHTML(def),
				Source:    pipelineBlockURL(def.ID, "cost"),
				RefreshOn: []string{pipelineStagesBase(def.ID)},
			},
		},
		ui.Section{
			Title:    "What it will do",
			Group:    railChecks,
			Wide:     true,
			Subtitle: "Worked out from the definition, without running anything.",
			Detail:   "The order, what each stage is handed, and what a run costs before you pay for one.",
			Body: ui.Card{
				HTML:      planHTML(def),
				Source:    pipelineBlockURL(def.ID, "plan"),
				RefreshOn: []string{pipelineStagesBase(def.ID)},
			},
		},
		ui.Section{
			Title:    "Worth a look",
			Group:    railChecks,
			Wide:     true,
			Subtitle: "Nothing here refuses a save. It is what the pipeline looks like it might not have meant.",
			Body: ui.Card{
				HTML:      findingsHTMLPlain(pipelineChecklist(udb, user, def), pipelineChecklistEmpty),
				Source:    pipelineBlockURL(def.ID, "checklist"),
				RefreshOn: []string{pipelineStagesBase(def.ID)},
			},
		},
	)
	// Share with users — the owner's decision, so the section exists only for
	// them. The recipient gets the note below instead: a page that shows a
	// picker you cannot use is a page that has to explain itself twice.
	if mine {
		page.Sections = append(page.Sections, ui.Section{
			Title:    "Who may run this pipeline",
			Group:    railSharing,
			Subtitle: recipeShareSubtitle("pipeline", def.Published, publishPending(pipelinePromotionKind, def.Owner, def.Name)),
			Detail: "They run YOUR recipe against THEIR agents, tools and credentials: nothing of yours travels with the share, and nothing of theirs comes back. " +
				"A recipient can run it and take a copy. Making one of them a maintainer lets them change its stages too, in your copy; who it is shared with, the agents that carry it, and deleting it stay yours. Everyone can run it and never maintain it. An admin can audit or revoke shares.\n\n" + recipeEveryoneDetail,
			Body: ui.ACLPicker(ui.ACLPickerConfig{
				OptionsSource: "api/user-candidates?groups=1&everyone=" + everyoneParam(def.Published),
				RecordSource:  "api/pipelines/" + url_(def.ID) + "/share",
				Field:         "allowed_users",
				PostTo:        "api/pipelines/" + url_(def.ID) + "/share",
				Method:        "POST",
				Noun:          "user",
				Intro:         "Everyone, people, or a team you are on, who may run this pipeline.",
				EmptyText:     "No other users to share with yet.",
				FlagField:     "editors",
				FlagLabel:     "Maintainer",
				FlagOffLabel:  "Can run",
				FlagHelp:      "Maintainer: change its name, description and stages, in your copy. Sharing, the agents that carry it and deleting it stay yours.",
				FlagWhenField: "named",
			}),
		})
	} else {
		who := defOwner + " shared this pipeline with you."
		if def.Published {
			who = "This pipeline is published to everybody in the deployment, by " + defOwner + "."
		}
		can := " You can run it and duplicate it; the definition stays theirs"
		if ed.ok {
			can = " You can run it, duplicate it and change it: your changes are to " + defOwner + "'s copy, which everyone it is shared with runs. Who it is shared with, the agents that carry it and deleting it stay theirs"
		}
		page.Sections = append(page.Sections, ui.Section{
			Title:    "Shared with you",
			Group:    railSharing,
			Subtitle: who + can + ", and it runs against your own agents, tools and credentials rather than " + defOwner + "'s.",
		})
	}
	if T.serveAppOwnedPage(w, r, user, def.Owner, def.OwningApp, "pipeline", def.Name) {
		return
	}
	page.Sections = withoutEmptySections(page.Sections)
	// Someone who may change it gets ✨ Use Builder over the editor, when
	// there is a model to answer.
	if ed.ok && T.builderOnEditor() {
		page.Head.JS(pipelineAssist(def).js())
	}
	page.ServeHTTP(w, r)
}

// pipelineNameForm is a pipeline's name and what it is for, on the editor.
func pipelineNameForm(def PipelineDef) ui.FormPanel {
	return ui.FormPanel{
		Source:  orchPath("api/pipelines/") + url_(def.ID),
		PostURL: orchPath("api/pipelines/") + url_(def.ID),
		Method:  "PUT",
		// The last few edits, each readable without applying it.
		// On the pipeline's own fields rather than on a stage's:
		// history is a fact about the whole definition.
		HistoryURL:   orchPath("api/pipelines/") + url_(def.ID) + "/revisions",
		HistoryLabel: "Version history",
		Fields: []ui.FormField{
			{Field: "name", Type: "text", Label: "Name"},
			{Field: "description", Type: "textarea", Rows: 2, Label: "What it is for",
				Help:   "One line. This is what an agent sees in its tool list.",
				Detail: "It is the difference between a pipeline that gets called and one that does not."},
		},
	}
}

// pipelineTools are Export and Duplicate, on the editor.
func pipelineTools(def PipelineDef, mine bool) []ui.ToolbarAction {
	return []ui.ToolbarAction{exportToolbarAction("pipeline", def.ID, def.Name,
		orchPath("api/pipelines/")+url_(def.ID)+"/export", mine), {
		// A client action, not a POST toolbar button: the
		// toolbar fires the request and stays put, and the
		// point of duplicating is to work on the COPY.
		Label:  "Duplicate",
		Title:  "Make a copy to experiment on, and open it",
		Method: "client",
		URL:    "pipeline_duplicate",
		Data:   def.ID,
	}}
}

// pipelineDuplicateJS copies the pipeline and opens the copy — the
// point of duplicating is to work on the copy, so staying on the
// original would be the wrong half of the action.
const pipelineDuplicateJS = `function(ctx) {
  var id = ctx && ctx.action && ctx.action.data;
  if (!id) return;
  fetch(ORCH_BASE + '/api/pipelines/' + encodeURIComponent(id) + '/duplicate', {method: 'POST'})
    .then(function(r) {
      if (!r.ok) return r.text().then(function(t) { throw new Error(t || ('HTTP ' + r.status)); });
      return r.json();
    })
    .then(function(d) { window.location.href = ORCH_BASE + '/pipeline?id=' + encodeURIComponent(d.id); })
    .catch(function(err) {
      window.uiAlert && window.uiAlert('Could not duplicate it: ' + (err && err.message || err));
    });
}`

// undoPipelineRevisionToolbar offers to put back what a revision
// replaced, and only while there is something to put back.
// pipelineAssist is the page's ✨ Get assistance (definition_assist.go).
func pipelineAssist(def PipelineDef) definitionAssist {
	return definitionAssist{
		Noun:        "pipeline",
		Base:        orchPath("api/pipelines/") + url_(def.ID) + "/conversation",
		Intro:       "Ask about this pipeline, or for a change to any part of it: a stage, the order, the instructions. A change is drafted and shown before anything is saved, and one that would not run is not saved.",
		Placeholder: "what you want changed, or a question about how it works...",
		Starters:    []string{"Look it over: what would you change?", "Walk me through what it does."},
	}
}

// pipelineLastChangeSection holds Undo for the last change ✨ Get
// assistance applied, only while there is one.
func pipelineLastChangeSection(def PipelineDef) ui.Section {
	if def.Previous == nil {
		return ui.Section{}
	}
	return ui.Section{
		Title:    "Last change",
		Wide:     true,
		Subtitle: "The last change Builder proposed and you applied is in place, and the version before it is kept.",
		Detail:   "Undo puts that version back. Every version is also in the pipeline's history.",
		Body:     undoPipelineRevisionToolbar(def),
	}
}

func undoPipelineRevisionToolbar(def PipelineDef) ui.Component {
	if def.Previous == nil {
		return ui.Stack{}
	}
	return ui.Toolbar{Actions: []ui.ToolbarAction{{
		Label:   "Undo the revision",
		Title:   "Put back the version this pipeline had before the last change",
		Method:  "POST",
		URL:     orchPath("api/pipelines/") + url_(def.ID) + "/undo",
		Variant: "danger",
		Confirm: "Put back the version from before the last revision? What the revision produced is discarded.",
	}}}
}

// pipelineMapCard is the picture: the whole pipeline, every box a door
// into that stage's section.
//
// Sourced, because the shape is not only in the stage LIST: pointing a
// branch somewhere else adds an arrow and giving a loop a body puts
// boxes inside it, and neither of those reloads the page. RefreshOn is
// the stage route rather than the card's own source — what changed is a
// stage, and the picture is what it changed.
func pipelineMapCard(def PipelineDef) ui.Component {
	if len(def.Stages) == 0 {
		return ui.Stack{}
	}
	return ui.Card{
		HTML:      pipelineMapHTML(def),
		Source:    pipelineBlockURL(def.ID, "map"),
		RefreshOn: []string{pipelineStagesBase(def.ID)},
	}
}

// pipelineMapHTML is the map block itself — caption and picture — in
// ONE place, so what the page renders and what a refresh fetches cannot
// drift into two different blocks.
func pipelineMapHTML(def PipelineDef) string {
	return `<div class="machine-map">` +
		`<div class="machine-map-flow">` + pipelineFlowHTML(def) + `</div>` +
		`<div class="machine-map-cap">Click a stage to open it. A loop's or a fanout's own stages are drawn inside it.</div>` +
		`<div class="machine-map-body">` + pipelineGraphSVG(def) + `</div>` +
		`</div>`
}

// pipelineFlowHTML says what a run does, stage by stage, the pipeline's
// counterpart of machineFlowHTML: each stage with the start of its
// instructions, or what runs it (PipelinePlan's words) when it has none, and
// a loop's or a fanout's own stages inside it.
func pipelineFlowHTML(def PipelineDef) string {
	if len(def.Stages) == 0 {
		return "No stages yet."
	}
	var runBy []string
	for _, s := range def.Plan().Steps {
		if s.Depth == 0 {
			runBy = append(runBy, s.RunBy)
		}
	}
	var parts []string
	for i, s := range def.Stages {
		note := ""
		if i < len(runBy) {
			note = runBy[i]
		}
		switch s.Kind {
		case StageWorker, StageSynthesize, "":
			if lead := indexLead(plainTemplates(s.Prompt), 90); lead != "" {
				note = lead
			}
		case StageAgent:
			if lead := indexLead(plainTemplates(s.Prompt), 90); lead != "" {
				note += ": " + lead
			}
		}
		part := flowName(s.Name) + flowNote(note)
		if len(s.Body) > 0 {
			var body []string
			for _, b := range s.Body {
				body = append(body, flowName(b.Name))
			}
			part += ", each time: " + strings.Join(body, " &rarr; ")
		}
		parts = append(parts, part)
	}
	last := def.Stages[len(def.Stages)-1].Name
	return "Given an input: " + strings.Join(parts, " &rarr; ") + ". Its result is what " + flowName(last) + " produces."
}

// pipelineStagesBase is the route every stage save posts to, top-level
// or inside a body. A card naming it as RefreshOn is saying "redraw me
// when a stage changes", which is the only thing these blocks are
// derived from.
func pipelineStagesBase(id string) string {
	return "api/pipelines/" + url_(id) + "/stages"
}

// pipelineBlockURL addresses one derived block for refetching.
func pipelineBlockURL(id, name string) string {
	return "api/pipelines/" + url_(id) + "/block?name=" + name
}

// pipelinePageBlock renders one derived block by name — the ONE place
// each is built, called both when the page is first served and when a
// stage save asks for it again.
//
// Everything here is worked out from the definition: change a stage
// from a worker to a loop and the plan, the price and the findings all
// say something different. Rendered once and left alone, they describe
// the pipeline as it was before the edit that was made while looking at
// them, which is worse than showing nothing — it is wrong and it looks
// fine.
func pipelinePageBlock(udb Database, user string, def PipelineDef, name string) (string, bool) {
	switch name {
	case "map":
		return pipelineMapHTML(def), true
	case "plan":
		return planHTML(def), true
	case "cost":
		return costCardHTML(def), true
	case "checklist":
		return findingsHTMLPlain(pipelineChecklist(udb, user, def), pipelineChecklistEmpty), true
	}
	return "", false
}

// costCardHTML is the price of a run as a block, so it can be refetched.
func costCardHTML(def PipelineDef) string {
	return `<p style="margin:0">` + HTMLEscape(pipelineCostText(def)) + `</p>`
}

// pipelineChecklistEmpty is written once: the page and the refresh must
// say the same thing about an empty list, or a save that fixed the last
// finding would look like the panel changing its mind.
const pipelineChecklistEmpty = "Nothing: the stages read as instructions rather than specifications."

// pipelineGraphSVG draws the pipeline with each stage linking to its own
// section.
//
// WHERE a node links is the surface's knowledge, not the graph's — the
// adapter builds shape and this sets Href — so the anchors use the same
// slug the section nav computes from the section TITLES, which is what
// makes a drawn box a working door.
func pipelineGraphSVG(def PipelineDef) string {
	g := def.Graph()
	titles := map[string]string{}
	for i, s := range def.Stages {
		name := strings.TrimSpace(s.Name)
		titles[name] = stageSectionTitle(i, s.Name)
		// A body step is drawn as its own box and gets its own section,
		// so it is a door for the same reason its parent is. The graph
		// scopes its id to the loop it lives in, exactly as the section
		// title does.
		for _, b := range s.Body {
			titles[name+" \u203a "+strings.TrimSpace(b.Name)] = bodyStageSectionTitle(s.Name, b.Name)
		}
	}
	for i := range g.Nodes {
		if title, ok := titles[g.Nodes[i].ID]; ok {
			g.Nodes[i].Href = "#" + ui.SectionSlug(title)
		}
	}
	return g.SVG(nil)
}

// stageSectionTitle is the ONE place a stage's section title is written,
// so the rail, the anchor and the box agree.
func stageSectionTitle(i int, name string) string {
	return strconv.Itoa(i+1) + ". " + name
}

// bodyStageSectionTitle names a step INSIDE a body. Prefixed with its
// parent because the rail lists every section flat, and two bodies may
// both hold a step called "check".
func bodyStageSectionTitle(parent, name string) string {
	return parent + " › " + name
}

// pipelineStageSections is one section per stage, in order, so the rail
// is the stage list and you read the pipeline the way it runs.
//
// A form per stage, plus the facts a form does not hold — what it
// returns, what a loop's body is. Those stay a card because they are
// derived: the declared output belongs to the stage spec and a loop's
// body is a stage list of its own, and inventing a control for either
// here would be a worse editor than the tool that writes them.
func pipelineStageSections(def PipelineDef, cat editorCatalog) []ui.Section {
	base := "api/pipelines/" + url_(def.ID) + "/stages"
	out := make([]ui.Section, 0, len(def.Stages))
	for i, s := range def.Stages {
		body := []ui.Component{
			ui.FormPanel{
				Source:  base + "?name=" + url_(s.Name),
				PostURL: base + "?name=" + url_(s.Name),
				Fields:  stageFormFields(def, s, cat),
			},
		}
		if extra := stageDerivedHTML(s); extra != "" {
			body = append(body, ui.Card{HTML: extra})
		}
		body = append(body, ui.Toolbar{Actions: []ui.ToolbarAction{{
			Label:   "Remove this stage",
			Title:   "Delete it. Refused while another stage still reads it, naming which.",
			Method:  "DELETE",
			URL:     orchPath("") + base + "?name=" + url_(s.Name),
			Variant: "danger",
			Confirm: "Remove the stage \"" + s.Name + "\"?",
		}}})
		out = append(out, ui.Section{
			Title:    stageSectionTitle(i, s.Name),
			Wide:     true,
			Subtitle: stageSubtitle(s),
			Body:     ui.Stack{Children: body},
		})
		// A loop repeats these and a fanout may run one set per item, so
		// they are the stage's substance rather than a detail of it: each
		// gets its own section, indented, in the order it runs.
		out = append(out, pipelineBodySections(def, s, base, cat)...)
	}
	// The add form, last, so the rail ends where a new stage would go.
	out = append(out, ui.Section{
		Title:    "Add a stage",
		Wide:     true,
		Subtitle: "It lands at the end. Wire it up afterwards, where every option is a real stage.",
		Body: ui.FormPanel{
			PostURL:        "api/pipelines/" + url_(def.ID) + "/stages",
			SubmitLabel:    "Add it",
			RedirectURL:    orchPath("pipeline?id=") + url_(def.ID),
			RedirectTarget: "_self",
			Fields: []ui.FormField{
				{Field: "name", Type: "text", Label: "Name",
					Help: "Lowercase, no dots, a dot would make {stage:a.b} ambiguous between a stage called a.b and field b of stage a."},
				{Field: "kind", Type: "select", Label: "What it does", Options: []ui.SelectOption{
					{Value: "worker", Label: "Worker: one model call"},
					{Value: "agent", Label: "Agent: dispatch to one of your agents"},
					{Value: "fanout", Label: "Fanout: run once per item of an earlier list"},
					{Value: "loop", Label: "Loop: repeat a body of stages"},
					{Value: "branch", Label: "Branch: read a bool and skip or stop"},
					{Value: "tool", Label: "Tool: call a tool directly"},
					{Value: "gather", Label: "Gather: search the web and read the best pages"},
					{Value: "verify", Label: "Verify: check an earlier stage's writing"},
				}},
				{Field: "prompt", Type: "textarea", Rows: 4, Label: "Instructions", ShowWhen: "kind:!loop|branch|tool|verify",
					Help: "What it should DO. The rest is wired on its own panel once it exists."},
			},
		},
	})
	return out
}

// stageDerivedHTML is what the form does not hold: the contract this
// stage declares, and a loop's body.
func stageDerivedHTML(s PipelineStage) string {
	var facts []string
	// The parts of a declared field the rows control does NOT edit: a
	// list of legal values, and a nested shape. Shown only when a field
	// actually has one, so the note is never an unexplained absence —
	// and named as the tool's, because a control that half-edits a
	// structure is worse than one that says it does not.
	for _, f := range s.Output {
		if len(f.Enum) > 0 {
			facts = append(facts, f.Name+" may only be "+strings.Join(f.Enum, " | "))
		}
		if len(f.Fields) > 0 {
			inner := make([]string, 0, len(f.Fields))
			for _, n := range f.Fields {
				inner = append(inner, n.Name)
			}
			facts = append(facts, f.Name+" holds {"+strings.Join(inner, ", ")+"}")
		}
	}
	if len(s.Body) > 0 {
		inner := make([]string, 0, len(s.Body))
		for _, b := range s.Body {
			inner = append(inner, b.Name)
		}
		facts = append(facts, "body: "+strings.Join(inner, " → "))
	}
	if len(facts) == 0 {
		return ""
	}
	return `<div class="pipeline-stage-facts">` + HTMLEscape(strings.Join(facts, " - ")) +
		`, written with the pipeline tool, which owns the shapes that nest. Editing them here would half-edit a structure.</div>`
}

// stageSubtitle says what KIND of stage this is in one line, in the
// vocabulary the spec uses.
func stageSubtitle(s PipelineStage) string {
	kind := strings.TrimSpace(string(s.Kind))
	if kind == "" {
		kind = string(StageWorker)
	}
	switch PipelineStageKind(kind) {
	case StageAgent:
		return "Dispatched to " + chFirst(s.Agent, "an agent") + ", which answers with its own persona, tools and memory."
	case StageFanout:
		return "Runs once per element of " + chFirst(s.FanOver, "an earlier list") + ", in parallel, then collects the results into one block."
	case StageLoop:
		return "Repeats its body up to " + strconv.Itoa(s.Count) + " times" + chIf(s.Until != "", ", stopping early when "+s.Until, "") + "."
	case StageBranch:
		return "No model call: reads " + chFirst(s.When, "a bool") + " and " + chIf(s.SkipTo != "", "skips to "+s.SkipTo, "ends the pipeline") + " when it is true."
	case StageTool:
		return "Calls the " + chFirst(s.Tool, "(unnamed)") + " tool directly: no model, no tokens."
	}
	return "A worker step: one model call with this stage's instructions."
}

// stageDetailHTML is retained for the row-level preview the chat
// modal renders. The PAGE shows a form instead.
//
//nolint:unused

func stageDetailHTML(s PipelineStage) string {
	var b strings.Builder
	if p := strings.TrimSpace(s.Prompt); p != "" {
		b.WriteString(`<div class="pipeline-stage-prompt">` + HTMLEscape(p) + `</div>`)
	}
	var facts []string
	if len(s.Tools) > 0 {
		facts = append(facts, "tools: "+strings.Join(s.Tools, ", "))
	}
	if m := strings.TrimSpace(s.Model); m != "" {
		facts = append(facts, "model: "+m)
	}
	if s.Think != nil {
		facts = append(facts, "thinking: "+chIf(*s.Think, "on", "off"))
	}
	if len(s.Output) > 0 {
		names := make([]string, 0, len(s.Output))
		for _, f := range s.Output {
			n := f.Name
			if strings.TrimSpace(f.From) != "" {
				n += " (filled from " + f.From + ")"
			}
			names = append(names, n)
		}
		facts = append(facts, "returns: "+strings.Join(names, ", "))
	}
	if len(s.Body) > 0 {
		inner := make([]string, 0, len(s.Body))
		for _, b := range s.Body {
			inner = append(inner, b.Name)
		}
		facts = append(facts, "body: "+strings.Join(inner, " → "))
	}
	if len(facts) > 0 {
		b.WriteString(`<div class="pipeline-stage-facts">` + HTMLEscape(strings.Join(facts, " - ")) + `</div>`)
	}
	if b.Len() == 0 {
		return `<div class="pipeline-stage-facts">Nothing declared beyond its name.</div>`
	}
	return b.String()
}

// findingsHTMLPlain renders a findings list with no per-item link — the
// machine editor's version anchors each finding to the step it names,
// which needs sections addressed by slug. Pipelines will earn that when
// their stages become editable.
func findingsHTMLPlain(items []string, empty string) string {
	if len(items) == 0 {
		return `<div class="machine-findings-none">` + HTMLEscape(empty) + `</div>`
	}
	var b strings.Builder
	b.WriteString(`<ul class="machine-findings">`)
	for _, it := range items {
		b.WriteString(`<li>` + HTMLEscape(it) + `</li>`)
	}
	b.WriteString(`</ul>`)
	return b.String()
}

// chIf is the ternary Go does not have, for one-line prose assembly.
func chIf(cond bool, yes, no string) string {
	if cond {
		return yes
	}
	return no
}

// pipelineStageCSS. The findings classes are shared with the machine
// editor on purpose — a findings list should look the same wherever the
// framework shows one, and a second stylesheet is a second thing to
// keep in step.
const pipelineStageCSS = `
.pipeline-stage-prompt {
  white-space: pre-wrap; line-height: 1.5; font-size: var(--fs-md, 0.88rem);
}
.pipeline-stage-facts {
  margin-top: 0.5rem; font-size: var(--fs-xs, 0.78rem); color: var(--text-mute);
}
/* The map, same shape and rules as the machine editor's: centred while
   it fits, scrolling from its left edge (where the first stage is) when
   it does not. */
.machine-map { padding: 0.3rem 0.5rem; }
/* What happens, in words, above the picture of it (machineFlowHTML). */
.machine-map-flow {
  max-width: 62rem; margin: 0 auto 0.3rem; text-align: center;
  font-size: var(--fs-sm, 0.85rem); line-height: 1.55; color: var(--text);
}
.machine-map-flow b { font-weight: 600; }
.machine-map-cap {
  font-size: var(--fs-2xs, 0.72rem); letter-spacing: 0.04em; text-transform: uppercase;
  color: var(--text-mute); text-align: center;
}
.machine-map-body {
  overflow: auto; max-height: 42vh; padding-top: 0.35rem;
  display: flex; justify-content: center;
}
.machine-map-body > svg { flex: 0 0 auto; margin: 0 auto; }
.machine-map svg a { text-decoration: none; }
/* You are here. The fill is what carries it: a border alone is lost
   among the boxes already drawn heavier for being the entry or the
   result. */
/* Colour is for "you are here" only. The picture marks where a run starts
   in the accent too, which beside the open step read as two selected boxes
   (owner, 2026-12-07); the start keeps its heavier border, and the flow
   line above says where it starts. */
.machine-map [data-node]:not(.here) rect { stroke: var(--border, #d4d4d8); }
.machine-map [data-node].here rect {
  fill: var(--accent-soft, rgba(99,102,241,0.16));
  stroke: var(--accent, #6366f1);
  stroke-width: 2.5;
}
.machine-findings { margin: 0; padding-left: 1.1rem; }
.machine-findings > li { margin: 0 0 0.5rem 0; line-height: 1.5; }
.machine-findings > li:last-child { margin-bottom: 0; }
.machine-findings-none { color: var(--text-mute); }
`

// pipelineMapHereJS lights the box whose section is open.
//
// The rail and the map address the same stage by the same hash — the
// rail sets it on a click, the boxes link to it — so "which stage am I
// on" is a question the URL already answers: on arrival, on a click in
// either place, and on the back button.
//
// Matched on the box's own LINK rather than on a slug recomputed from
// its name, which is where the machine editor's version cannot be
// reused: a stage's section is titled "3. draft", so the bare name in
// data-node is not its anchor. The href is.
const pipelineMapHereJS = `(function() {
  function mark() {
    var want = (window.location.hash || '').replace(/^#/, '').toLowerCase();
    var links = document.querySelectorAll('.machine-map svg a[href]');
    for (var i = 0; i < links.length; i++) {
      var href = String(links[i].getAttribute('href') || '').replace(/^#/, '').toLowerCase();
      var box = links[i].querySelector('[data-node]');
      if (box) box.classList.toggle('here', !!want && href === want);
    }
  }
  window.addEventListener('hashchange', mark);
  // The map redraws itself when a stage is saved (ui.Card + RefreshOn),
  // and a redraw is new elements: the mark went with the old ones. All
  // this page adds is putting it back.
  window.addEventListener('ui-card-refreshed', mark);
  mark();
})();`

// pipelineBodySections renders the stages inside one body-bearing stage,
// plus the form that adds another.
//
// Nothing for a stage that holds no body, and nothing for a kind that
// cannot: an "add a step" control under a worker stage would be an
// invitation to a refusal.
func pipelineBodySections(def PipelineDef, parent PipelineStage, base string, cat editorCatalog) []ui.Section {
	if parent.Kind != StageLoop && parent.Kind != StageFanout {
		return nil
	}
	out := make([]ui.Section, 0, len(parent.Body)+1)
	for _, b := range parent.Body {
		path := url_(parent.Name) + "." + url_(b.Name)
		out = append(out, ui.Section{
			Title:    bodyStageSectionTitle(parent.Name, b.Name),
			Wide:     true,
			Indent:   1,
			Subtitle: bodyStageSubtitle(parent, b),
			Body: ui.Stack{Children: []ui.Component{
				ui.FormPanel{
					Source:  base + "?name=" + path,
					PostURL: base + "?name=" + path,
					Fields:  bodyStageFormFields(def, b, cat),
				},
				ui.Toolbar{Actions: []ui.ToolbarAction{{
					Label:   "Remove this step",
					Title:   "Delete it from " + parent.Name + "'s body. Refused while another step in the same body reads it.",
					Method:  "DELETE",
					URL:     orchPath("") + base + "?name=" + path,
					Variant: "danger",
					Confirm: "Remove " + strconv.Quote(b.Name) + " from " + strconv.Quote(parent.Name) + "?",
				}}},
			}},
		})
	}
	out = append(out, ui.Section{
		Title:    bodyStageSectionTitle(parent.Name, "add a step"),
		Wide:     true,
		Indent:   1,
		Subtitle: "It lands at the end of " + strconv.Quote(parent.Name) + "'s body. Wire it up afterwards, where every option is real.",
		Body: ui.FormPanel{
			PostURL:        base + "?parent=" + url_(parent.Name),
			SubmitLabel:    "Add it",
			RedirectURL:    orchPath("pipeline?id=") + url_(def.ID),
			RedirectTarget: "_self",
			Fields: []ui.FormField{
				{Field: "name", Type: "text", Label: "Name",
					Help: "How the other steps in this body address it: {stage:NAME}. Unique within the body; lowercase, no dots."},
				{Field: "kind", Type: "select", Label: "What it does", Options: bodyKindOptions()},
				{Field: "prompt", Type: "textarea", Rows: 3, Label: "What it should do", ShowWhen: "kind:!loop|branch|tool",
					Help: "Wire the rest of it afterwards, in its own section."},
			},
		},
	})
	return out
}

// bodyStageSubtitle says what a body step is and what it can see, which
// differs from a top-level stage in one way worth stating every time.
func bodyStageSubtitle(parent, b PipelineStage) string {
	sub := stageSubtitle(b)
	switch parent.Kind {
	case StageFanout:
		sub += " Runs once per item: {item} is the element, {branch} its number. What it produces is this branch's alone."
	case StageLoop:
		sub += " Runs every pass: {iteration} is the pass number, {prev} what the last one produced."
	}
	return strings.TrimSpace(sub)
}

// planHTML renders PipelineDef.Plan for the page.
//
// Two facts per stage, because they are the two a definition hides: what feeds
// it, and what it costs. The first is the one that bites — nothing
// auto-supplies a stage with the work before it, so a prompt with no
// placeholder sees its own text and nothing else, and the symptom at run time
// is a fluent answer to the wrong question rather than an error.
func planHTML(def PipelineDef) string {
	plan := def.Plan()
	if len(plan.Steps) == 0 {
		return `<div class="ui-mute">No stages yet: add one and this fills in.</div>`
	}
	var b strings.Builder
	b.WriteString(`<div style="font-weight:600;margin-bottom:0.5rem">` + HTMLEscape(plan.Summary()) + `</div>`)
	for _, s := range plan.Steps {
		indent := s.Depth * 18
		b.WriteString(`<div style="margin:0.35rem 0 0.35rem ` + strconv.Itoa(indent) + `px">`)
		b.WriteString(`<span style="font-weight:600">` + HTMLEscape(s.Name) + `</span>`)
		b.WriteString(`<span class="ui-mute"> ` + HTMLEscape(s.RunBy) + `</span>`)
		if s.Max > 0 {
			calls := strconv.Itoa(s.Min)
			if s.Max != s.Min {
				calls = strconv.Itoa(s.Min) + "–" + strconv.Itoa(s.Max)
			}
			b.WriteString(`<span class="ui-mute"> - ` + calls + ` call` + HTMLEscape(pluralOf(s.Max)) + `</span>`)
		}
		b.WriteString(`<div class="ui-mute" style="font-size:var(--fs-sm, 0.82rem)">`)
		if len(s.Reads) == 0 && s.Kind != StageTool && s.Kind != StageBranch {
			// The finding, stated where the shape is being read rather than
			// filed away in a checklist somebody opens separately.
			b.WriteString(`<span style="color:var(--danger)">reads nothing, its prompt places no {input}, {prev} or {stage:...}, so it sees only its own text</span>`)
		} else if len(s.Reads) > 0 {
			b.WriteString(`reads ` + HTMLEscape(strings.Join(s.Reads, ", ")))
		}
		if s.Note != "" {
			if len(s.Reads) > 0 || s.Kind == StageTool || s.Kind == StageBranch {
				b.WriteString(` - `)
			}
			b.WriteString(HTMLEscape(s.Note))
		}
		b.WriteString(`</div></div>`)
	}
	return b.String()
}

// pluralOf is the s, for a count rendered beside a noun.
func pluralOf(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// pipelineCreateAssist is + New pipeline's window, as machineCreateAssist.
func pipelineCreateAssist() definitionAssist {
	return definitionAssist{
		Noun:        "pipeline",
		Base:        orchPath("api/pipelines/new/conversation"),
		Create:      true,
		Next:        orchPath("pipeline?id="),
		Blank:       orchPath("pipeline?new=1"),
		Intro:       "Say what this pipeline should do: what the work is, start to finish. It asks what it needs, then drafts it for you to check; nothing is saved until you choose Create.",
		Placeholder: "what it should do, in your own words",
	}
}
