// Machines on the Extensions page, and the editor as a PAGE rather than
// a modal.
//
// A machine is a reusable thing a person owns, like a tool or a
// credential — not a property of the conversation they happen to have
// open. Extensions is where those already live, so it registers a
// section there (core/sections) rather than the Extensions page learning
// what a machine is.
//
// The editor moved out of the modal because the modal was the
// constraint. A phase has a prompt, a routing rule, a list of declared
// fields and a guard; four phases is a page. Squeezed into a dialog it
// reads as a form to get through, which is the opposite of building an
// idea out.
//
// Configure → Machines stays in chat, shrunk to what it should always
// have been: pick one for THIS agent, with a link here to edit it.
// Attaching is a decision about an agent; authoring is not.

package orchestrate

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/netgate"
	"github.com/cmcoffee/gohort/core/ui"
)

func init() {
	RegisterExtensionSection(ExtensionSectionEntry{
		Build: machinesExtensionSection,
		Head:  orchJS(assignPillsHead) + artifactExportHead() + createHead(),
		// After the page's own tools and credentials, which are what
		// somebody reaches for constantly.
		Order: 10,
	})
}

// machinesExtensionSection is the index: what you have, what state it is
// in, and a way into the editor.
func machinesExtensionSection(r *http.Request, user string) (ui.Section, bool) {
	if !UserHasAppAccess(r, "/orchestrate") {
		return ui.Section{}, false
	}
	return ui.Section{
		Title: "Machines",
		Wide:  true,
		Subtitle: "Workflows an agent moves through and stays in, instead of re-deciding its approach every turn. " +
			"A machine is yours and reusable: point several agents at the same one. " +
			"Attach one to an agent from that agent's chat toolbar (Configure → Machines); this is where you build them.",
		Body: ui.Stack{Children: []ui.Component{
			// The ways to get a machine, on one line: they are alternatives
			// to each other, and stacked they read as steps somebody is meant
			// to take in order.
			ui.Stack{Row: true, Children: []ui.Component{
				// + New is the assistant: most people would rather say what
				// they want than build from a blank, so the conversation that
				// drafts one is the way in (definition_assist.go's create
				// window, opened over this list), with Start blank instead in
				// its footer.
				ui.Toolbar{Actions: []ui.ToolbarAction{{
					Label:   "+ New machine",
					Title:   "Say what it should do; the assistant asks what it needs and drafts it for you to check before anything is saved",
					URL:     "orchestrate_new_machine",
					Method:  "client",
					Variant: "primary",
				}}},
				// The third way in. The endpoint has existed since machines
				// did, with nothing on any page calling it — so a recipe
				// somebody was handed could only be brought in through the
				// tool or a bundle. A file field reads the file as TEXT in
				// the browser and submits its contents, so this is a form
				// rather than an upload path.
				ui.ModalButton{
					Label:    "Import...",
					Title:    "Bring in a machine somebody exported",
					Subtitle: "Pick a .machine.json recipe. It lands as a machine of your own, a copy with its own id, and opens in the editor.",
					Width:    "480px",
					Body: ui.FormPanel{
						PostURL:        orchPath("api/machines/import"),
						SubmitLabel:    "Import",
						RedirectURL:    orchPath("machine?id={id}"),
						RedirectTarget: "_self",
						Fields: []ui.FormField{{
							Field: "recipe", Type: "file", Accept: ".json",
							Label:  "Recipe file",
							Help:   "The file an Export produced.",
							Detail: "Steps, prompts and wiring travel. Nothing about the conversations that ran it does.",
						}},
					},
				},
			}},
			ui.Table{
				Source: orchPath("api/machines"),
				RowKey: "id",
				// The whole row opens the editor — a machine's name is a
				// link to the thing, not a label beside a button.
				RowLink: "edit_url",
				Columns: []ui.Col{
					{Field: "name", Flex: 1},
					{Field: "phases", Label: "Steps", Mute: true},
					{Field: "status", Label: "State", Mute: true, Flex: 2},
					{Field: "used_by_text", Label: "Used by", Mute: true, Flex: 2},
				},
				RowActions: []ui.RowAction{
					// Assignment from the LIST, the way Extensions › Tools does it.
					// Somebody deciding which agents run what is looking
					// at all of them at once; opening each machine to
					// answer that is the navigation the tools table
					// already avoids.
					//
					// "Assign" rather than "Runs on": the label is the
					// VERB of what the button does, which is how every
					// other row action on this page reads (Export,
					// Duplicate, Delete) and how the tools table's
					// Access reads. A noun phrase describes the state
					// and leaves you to guess whether clicking changes
					// it.
					{Type: "button", Label: "Assign", Method: "client",
						PostTo: "orchestrate_assign"},
					// Downloading a recipe should not require opening the
					// machine first — the reason to take a copy is usually
					// that you are about to change it.
					{Type: "button", Label: "Export", Method: "client",
						PostTo: "export_machine"},
					{Type: "button", Label: "Duplicate", Method: "POST",
						PostTo:         orchPath("api/machines/{id}/duplicate"),
						RedirectURL:    orchPath("machine?id={id}"),
						RedirectTarget: "_self"},
					{Type: "button", Label: "Delete", Method: "DELETE",
						PostTo:     orchPath("api/machines/{id}"),
						Variant:    "danger",
						Confirm:    "Delete this machine? Agents pointing at it are detached; conversations already running it finish as ordinary agent turns.",
						Optimistic: true},
				},
				EmptyText: "No machines yet. A machine is a set of steps a conversation moves through (decide what kind of question this is, go and look, then answer), where the conversation SETTLES in one of them rather than starting over each turn.",
			},
		}},
	}, true
}

// assignPillsHead registers the assignment pills for BOTH extension
// sections — machines and pipelines contribute it, and registering a
// client action twice is harmless because the second registration
// replaces an identical first.
//
// The generic renderer is the framework's (uiRenderScopePills); this
// only knows which endpoint to talk to, which is the app-specific half
// per the extension-registry rule. The endpoint comes from the ROW
// (edit_url carries the id), so one action serves both kinds rather
// than each growing its own copy.
const assignPillsHead = `<script>
(function(){
  function register(){
    if (!window.uiRegisterClientAction) { setTimeout(register, 50); return; }
    window.uiRegisterClientAction('orchestrate_assign', function(ctx){
      var r = (ctx && ctx.record) || {};
      var url = String(r.edit_url || '');
      // /orchestrate/machine?id=X or /orchestrate/pipeline?id=X: the
      // row already carries where it lives, so the action does not have
      // to be told which kind it is.
      var kind = url.indexOf('/pipeline') >= 0 ? 'pipelines' : 'machines';
      var id = (url.split('id=')[1] || '').split('&')[0];
      if (!id) { window.uiAlert && window.uiAlert('No row selected.'); return; }
      var base = ORCH_BASE + '/api/' + kind + '/' + encodeURIComponent(id) + '/agents';
      var reload = ctx && ctx.reload;
      window.uiOpenSimpleModal({
        title: 'Assign: ' + (r.name || ''),
        width: '560px',
        mount: function(body){
          var host = document.createElement('div');
          body.appendChild(host);
          window.uiRenderScopePills(host, {
            load: function(){
              return fetch(base + '?pills=1', {cache:'no-store'}).then(function(res){
                if(!res.ok) return res.text().then(function(t){ throw new Error(t || ('HTTP ' + res.status)); });
                return res.json();
              });
            },
            toggle: function(key, on){
              return fetch(base, {
                method: 'POST',
                headers: {'Content-Type':'application/json'},
                body: JSON.stringify({ target: key, on: on })
              }).then(function(res){
                if(!res.ok) return res.text().then(function(t){ throw new Error(t || ('HTTP ' + res.status)); });
                if (reload) reload();
              });
            }
          });
        }
      });
    });
  }
  register();
})();
</script>`

// handleMachinePage is the editor, full width.
//
//	GET /orchestrate/machine?id=<machine>
func (T *OrchestrateApp) handleMachinePage(w http.ResponseWriter, r *http.Request) {
	user, udb, ok := RequireUser(w, r, T.DB)
	if !ok {
		return
	}
	// ?new=1 mints one and lands you IN the editor rather than on a form
	// asking for a name. The starter comes from the server (StarterMachine)
	// and a test proves it validates, so the first thing somebody sees is a
	// machine that would run — not an empty box and a save that refuses.
	//
	// It has to be minted here because POST /api/machines validates: an
	// EMPTY machine cannot be created at all, so "make one and fill it in"
	// was not a path that existed.
	// Not from a link on another site (see handlePipelinePage).
	if r.URL.Query().Get("new") == "1" && !netgate.CrossSite(r) {
		fresh := StarterMachine()
		fresh.Owner = user
		fresh.ID = ""
		saved := SaveMachineDef(udb, fresh)
		Log("[orchestrate.machines] user=%q started a new machine (id=%s)", user, saved.ID)
		// Starting blank is building it by hand, so it lands in the editor.
		http.Redirect(w, r, orchPath("machine?id=")+saved.ID+"&hand=1", http.StatusSeeOther)
		return
	}
	// ?describe=1 was + New machine's page of its own. + New now opens its
	// window over the list on Extensions, so an old link or bookmark goes
	// there with the window opening.
	if r.URL.Query().Get("describe") == "1" {
		http.Redirect(w, r, "/extensions?new=machine#machines", http.StatusSeeOther)
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	// Own, or one somebody shared (machine_sharing.go). A recipient gets a
	// READ-ONLY page rather than this one: every section here is a form that
	// writes, and the endpoints behind them now refuse a non-owner, so building
	// them for somebody who cannot use them is a page that lies twice.
	def, defOwner, mine, found := resolveMachineFor(user, udb, id)
	if !found {
		http.NotFound(w, r)
		return
	}
	// An editor (MachineDef.Editors) gets this page too, working on the
	// owner's copy in the owner's namespace; what stays the owner's, who it
	// is shared with and which agents carry it, is left off for them.
	ed := recipeEditFor(user, udb, defOwner, mine, def.Editors)
	if !ed.ok {
		T.serveSharedMachinePage(w, r, def, defOwner)
		return
	}
	udb, user = ed.db, ed.owner
	// The pieces by NAME, not by position in a flat list. Indexing into
	// that list is how every phase's form ended up under the first phase
	// and the second phase's section showed the "add" button: the menu
	// and the diagram were right, and the bodies under them were not.
	checklist := machineChecklist(udb, user, def)
	spec := machineEditorSpec(def, editorCatalog{
		agents: agentOptions(udb, user), tools: phaseToolOptions(user),
		pipelines: pipelineOptions(udb, user), machines: childMachineOptions(udb, user, def),
		checklist: checklist, runners: T.stepRunners(def),
	})
	meta, _ := spec["meta"].(ui.FormPanel)
	panels, _ := spec["phases"].([]ui.Component)
	add, _ := spec["add"].(ui.ModalButton)

	page := ui.Page{
		Title:     def.Name,
		ShowTitle: true,
		BackURL:   "/extensions",
		Nav:       HubNav("/extensions"),
		// The tables and the prompt boxes are the content. A machine with
		// four phases does not fit a dialog, which is why this is a page.
		MaxWidth: "100%",
		// One section at a time, with the steps as the rail. This is the
		// navigation: a machine IS a list of steps, so the page's index
		// should be that list rather than a scroll position.
		SectionNav: true,
		// The map, above every step rather than parked in a section of
		// its own. SectionNav shows ONE section at a time, so the picture
		// and the step you are editing could never be on screen together
		// — and a split is exactly what a step's own form cannot show
		// you: it lists the names it may choose between, while the SHAPE
		// of that choice lives in the arrows.
		Sticky: machineMapCard(def),
		Head: ui.NewHead().
			JS(ArtifactClientJS).
			ClientAction("export_machine", `function(ctx){ window.gohortArtifacts.exportAction('machine', 'id', 'name')(ctx); }`).
			ClientAction("machine_remove_step", machineRemoveStepJS).
			ClientAction("machine_move_step", orchJS(machineMoveStepJS)).
			ClientAction("machine_try", orchJS(machineTryJS)).
			ClientAction("machine_try_reset", machineTryResetJS).
			ClientAction("machine_duplicate", orchJS(machineDuplicateJS)).
			ClientAction("machine_repair", orchJS(machineRepairJS)).
			ClientAction("machine_undo", orchJS(machineUndoJS)).
			CSS(machineMapCSS).
			CSS(definitionAssistCSS).
			JS(definitionAssistJS).
			JS(machineMapHereJS).
			JS(machineRewriteJS).
			JS(machineTryEnterJS).
			JS(machinePreviewRefreshJS),
		Sections: []ui.Section{
			{
				Title:    "The machine",
				Group:    railSteps,
				Wide:     true,
				Subtitle: "Its name, and where a new conversation begins.",
				Body: ui.Stack{Children: []ui.Component{
					meta,
					// The portable recipe and the safe-experiment copy,
					// both of which already existed as endpoints and
					// neither of which was reachable from the page where
					// you author. Export downloads the same JSON the
					// bundle carries; Duplicate lands in the copy, so
					// trying something drastic never costs the original.
					ui.Toolbar{Actions: machineTools(def, mine)},
				}},
			},
		},
	}
	// One section PER STEP, so the left rail is the list of steps and you
	// work on one at a time. A machine is read step by step; a page that
	// stacks four of them asks you to scroll to find where you were.
	// One section per step, each with ITS OWN panel. Aligned by index
	// against the same slice the spec built from def.Phases, so the
	// section titled "verify" holds verify's form and nothing else.
	// Which steps are ALTERNATIVES, and to what. A flat rail draws two
	// steps that a decision picks between exactly like two steps that
	// run one after the other — the one distinction this list most needs
	// to make, and the reason a branch was hard to see anywhere but the
	// map.
	forks := branchAlternatives(def)
	for i, p := range def.Phases {
		if i >= len(panels) {
			break
		}
		page.Sections = append(page.Sections, ui.Section{
			Title:    p.Name,
			Group:    railSteps,
			Wide:     true,
			Indent:   len(forks[p.Name]),
			Subtitle: phaseSubtitle(p) + forkNote(forks[p.Name]),
			Body:     panels[i],
		})
	}
	// The rail in four parts (Section.Group): the steps and what shapes
	// them, trying and running it, what is wrong or worth a look, and who
	// else has it. A group's sections stay together, which is why the
	// rehearsal and the agents that carry it sit apart from the cost.
	page.Sections = append(page.Sections, []ui.Section{
		{
			Title:    "Add a step",
			Group:    railSteps,
			Wide:     true,
			Subtitle: "Name it and say what it does; wire it up in its own section afterwards, where every option is real.",
			Body:     add,
		},
		// The change ✨ Get assistance last applied, and the way back
		// from it. Empty when there is none, and dropped below.
		inRailGroup(railSteps, machineLastChangeSection(def)),
		// Behaviour, next to shape. Everything a machine is about
		// happens ACROSS turns, and until this the editor could only
		// ever show its configuration — you authored twelve fields per
		// step and then opened a chat and hoped.
		{
			Title:    "Try it",
			Group:    railTry,
			Wide:     true,
			Subtitle: "Hold a rehearsal conversation with it: send a message and watch where it goes.",
			Detail:   "Keep sending and later turns resume the parked step, so you can watch a guard fire or a handoff happen.\n\nReal driver, no tools, and the step it lands in is not run: it shows the PATH, not the answer.",
			Body:     machineTryPanel(def),
		},
		// The real thing, next to the rehearsal, and only for a machine
		// that RUNS: a conversational machine has nowhere for this to
		// land, and a button that always refuses is worse than no button.
		// Empty for those, and dropped below rather than rendered — see
		// withoutEmptySections.
		inRailGroup(railTry, unattendedRunSection(def)),
		{
			// "Assign to agents", matching the button that does the
			// same job from the list. The heading used to ask a
			// question ("Who runs it"), which describes the state and
			// leaves you to work out that the checklist under it
			// CHANGES that state.
			Title: "Assign to agents",
			Group: railTry,
			Wide:  true,
			Subtitle: "An unattached machine does nothing: an agent has to carry it into its conversations. " +
				"Checking an agent points it at this machine; an agent can only run one at a time, so checking one that runs another moves it.",
			Body: ui.FormPanel{
				Source:  machineAPIBase(def) + "/agents",
				PostURL: machineAPIBase(def) + "/agents",
				Fields: []ui.FormField{{
					Field: "agents", Type: "checklist",
					Placeholder: "(no agents yet: create one in the chat sidebar first)",
					Options:     attachAgentOptions(udb, user, def),
				}},
			},
		},
		{
			// Derived, not written: the definition knows exactly which
			// steps cost a model call and which turns pay a guard check,
			// and the person choosing between one step and three should
			// see the price where they are choosing.
			Title:    "What a turn costs",
			Group:    railChecks,
			Wide:     true,
			Subtitle: costText(def),
		},
		// The criticism goes AFTER the work. Landing on two lists of
		// what is wrong before seeing the thing you are building reads
		// as a rebuke; the list is still one scroll away, and the
		// Extensions row already said how much was outstanding before
		// you opened it.
		{
			Title: "Worth a look",
			Group: railChecks,
			// Separate from the checklist below, and phrased as a
			// suggestion: this reads prompt wording, which is a guess
			// about intent. A guess that looked like a defect would
			// send somebody rewriting something that works.
			Subtitle: "Nothing here refuses a save. It is what the machine looks like it might not have meant.",
			Wide:     true,
			Body: withRepairButton(def, RepairAdvice, ui.Card{
				HTML:      `<div data-machine-advice>` + adviceHTML(udb, user, def) + `</div>`,
				Source:    machineBlockURL(def.ID, "advice"),
				RefreshOn: machineDerivedFrom(def),
			}),
		},
		{
			Title: "What is still missing",
			Group: railChecks,
			// Validate's own findings, phrased as work remaining. A
			// machine mid-build has problems by definition; reporting
			// them as failure argues with somebody who is not finished.
			//
			// In the BODY rather than the heading so it can be kept
			// true: this is the list somebody works against, fixing one
			// thing at a time, and a list that still says "3 to fix"
			// after the third fix is the one place staleness actually
			// costs something.
			Subtitle: "The same findings a save is checked against, as work remaining.",
			Wide:     true,
			Body: withRepairButton(def, RepairProblems, ui.Card{
				HTML:      `<div data-machine-checklist>` + checklistHTML(def, checklist) + `</div>`,
				Source:    machineBlockURL(def.ID, "checklist"),
				RefreshOn: machineDerivedFrom(def),
			}),
		},
	}...)
	if !mine {
		// Attaching it to agents is the owner's: the agents are theirs.
		kept := page.Sections[:0]
		for _, sec := range page.Sections {
			if sec.Title != "Assign to agents" {
				kept = append(kept, sec)
			}
		}
		page.Sections = append(kept, ui.Section{
			Title:    "Shared with you to edit",
			Group:    railSharing,
			Subtitle: defOwner + " shared this machine with you and lets you change it. Your changes are to " + defOwner + "'s copy, which everyone it is shared with runs; who it is shared with, the agents that carry it, and deleting it stay " + defOwner + "'s.",
		})
		if T.serveAppOwnedPage(w, r, user, def.Owner, def.OwningApp, "machine", def.Name) {
			return
		}
		T.serveMachineEditor(w, r, page, def, mine)
		return
	}
	// Share with users — the owner's decision, so the section exists only on
	// the owner's page. A recipient gets the note on theirs instead.
	page.Sections = append(page.Sections, ui.Section{
		Title:    "Who may run this machine",
		Group:    railSharing,
		Subtitle: recipeShareSubtitle("machine", def.Published, publishPending(machinePromotionKind, def.Owner, def.Name)),
		Detail: "They run YOUR procedure against THEIR agents, tools and credentials: nothing of yours travels with the share, and nothing of theirs comes back. " +
			"A recipient can run it, put it on a timetable, hand it to their agents, and take a copy. Making one of them a maintainer lets them change its steps too, in your copy; who it is shared with, the agents that carry it, and deleting it stay yours. Everyone can run it and never maintain it. An admin can audit or revoke shares.\n\n" + recipeEveryoneDetail,
		Body: ui.ACLPicker(ui.ACLPickerConfig{
			OptionsSource: "api/user-candidates?groups=1&everyone=" + everyoneParam(def.Published),
			RecordSource:  "api/machines/" + url_(def.ID) + "/share",
			Field:         "allowed_users",
			PostTo:        "api/machines/" + url_(def.ID) + "/share",
			Method:        "POST",
			Noun:          "user",
			Intro:         "Everyone, people, or a team you are on, who may run this machine.",
			EmptyText:     "No other users to share with yet.",
			FlagField:     "editors",
			FlagLabel:     "Maintainer",
			FlagOffLabel:  "Can run",
			FlagHelp:      "Maintainer: change its name, description and steps, in your copy. Sharing, the agents that carry it and deleting it stay yours.",
			FlagWhenField: "named",
		}),
	})
	if T.serveAppOwnedPage(w, r, user, def.Owner, def.OwningApp, "machine", def.Name) {
		return
	}
	T.serveMachineEditor(w, r, page, def, mine)
}

// serveMachineEditor serves the machine's page, the editor, with ✨ Use
// Builder over it when there is a model to answer.
func (T *OrchestrateApp) serveMachineEditor(w http.ResponseWriter, r *http.Request, page ui.Page, def MachineDef, mine bool) {
	page.Sections = withoutEmptySections(page.Sections)
	if T.builderOnEditor() {
		page.Head.JS(machineAssist(def).js())
	}
	page.ServeHTTP(w, r)
}

// machineTools are Export (the portable recipe) and Duplicate (a copy to
// experiment on, opened), on the editor.
func machineTools(def MachineDef, mine bool) []ui.ToolbarAction {
	return []ui.ToolbarAction{exportToolbarAction("machine", def.ID, def.Name,
		orchPath("api/machines/")+url_(def.ID)+"/export", mine), {
		Label:  "Duplicate",
		Title:  "Make a copy to experiment on, and open it",
		Method: "client",
		URL:    "machine_duplicate",
		Data:   def.ID,
	}}
}

// serveSharedMachinePage is what a RECIPIENT sees: the same machine, with
// everything that writes taken out.
//
// Reading what a machine does is most of why it was shared, so the steps are
// still here — as the composed block each one actually receives (phasePreview),
// which is the honest read-only form of a step and already exists for the
// author's own preview. What is gone is every form: the meta panel, the per-step
// editors, add-a-step, the checklist and the advice, all of which post to
// endpoints that refuse a non-owner.
//
// Run it and Try it stay, because those are the share. Duplicate stays, because
// taking a copy is how a recipient makes a procedure their own — the copy is
// re-owned, and from then on it is theirs to edit.
func (T *OrchestrateApp) serveSharedMachinePage(w http.ResponseWriter, r *http.Request, def MachineDef, owner string) {
	page := ui.Page{
		Title:      def.Name,
		ShowTitle:  true,
		BackURL:    "/extensions",
		Nav:        HubNav("/extensions"),
		MaxWidth:   "100%",
		SectionNav: true,
		Sticky:     machineMapCard(def),
		Head: ui.NewHead().CSS(machineMapCSS).
			JS(machineMapHereJS).
			JS(machineTryEnterJS).
			ClientAction("machine_try", orchJS(machineTryJS)).
			ClientAction("machine_try_reset", machineTryResetJS).
			ClientAction("machine_duplicate", orchJS(machineDuplicateJS)),
		Sections: []ui.Section{{
			Title: "Shared with you",
			Wide:  true,
			Subtitle: owner + " shared this machine with you. You can run it, put it on a timetable, let your agents dispatch it, and duplicate it; " +
				"the definition stays theirs, and every run happens against your own agents, tools and credentials rather than " + owner + "'s.",
			Body: ui.Stack{Children: []ui.Component{
				ui.Card{HTML: `<p style="margin:0">` + HTMLEscape(chFirst(def.Description, "No description.")) + `</p>`},
				ui.Toolbar{Actions: []ui.ToolbarAction{{
					Label:  "Export",
					Title:  "Download this machine's portable recipe",
					Method: "GET",
					URL:    orchPath("api/machines/") + url_(def.ID) + "/export",
				}, {
					Label:  "Duplicate",
					Title:  "Make your own copy, which you can then edit",
					Method: "client",
					URL:    "machine_duplicate",
					Data:   def.ID,
				}}},
			}},
		}},
	}
	forks := branchAlternatives(def)
	for _, p := range def.Phases {
		page.Sections = append(page.Sections, ui.Section{
			Title:    p.Name,
			Wide:     true,
			Indent:   len(forks[p.Name]),
			Subtitle: phaseSubtitle(p) + forkNote(forks[p.Name]),
			Body:     phasePreview(def, p),
		})
	}
	page.Sections = append(page.Sections, ui.Section{
		Title:    "Try it",
		Wide:     true,
		Subtitle: "Hold a rehearsal conversation with it: send a message and watch where it goes.",
		Detail:   "Real driver, no tools, and the step it lands in is not run: it shows the PATH, not the answer.",
		Body:     machineTryPanel(def),
	})
	page.Sections = append(page.Sections, unattendedRunSection(def))
	page.Sections = withoutEmptySections(page.Sections)
	page.ServeHTTP(w, r)
}

// withoutEmptySections drops sections that hold nothing.
//
// A section is skipped by building it empty rather than by branching
// around it in the middle of a slice literal, which keeps the page's
// reading order visible in one place. The rail, though, names an untitled
// section by its POSITION — "Section 8" — so an empty one is not invisible
// at all: it is a menu entry that opens nothing. Hence this pass.
func withoutEmptySections(in []ui.Section) []ui.Section {
	out := in[:0]
	for _, s := range in {
		if strings.TrimSpace(s.Title) == "" && s.Body == nil && strings.TrimSpace(s.Subtitle) == "" {
			continue
		}
		out = append(out, s)
	}
	return out
}

// withRepairButton puts a fix-it button under a findings list, and only
// when there is something it can honestly fix.
//
// The button is scoped to the panel it sits under: each list settles
// its own findings. It is labelled with the COUNT and titled with the
// changes themselves, because a button that edits the thing you are
// building has to say what it will do before it does it — and because
// the ones it cannot fix stay in the list, so "fix 2" next to five
// findings is the honest shape rather than a bug.
func withRepairButton(def MachineDef, kind string, body ui.Component) ui.Component {
	fixable := def.Repairs(kind)
	if len(fixable) == 0 {
		return body
	}
	label := "Fix it"
	if len(fixable) > 1 {
		label = "Fix " + strconv.Itoa(len(fixable)) + " of these"
	}
	return ui.Stack{Children: []ui.Component{
		body,
		ui.Toolbar{Actions: []ui.ToolbarAction{{
			Label:  label,
			Title:  "Applies exactly these:\n• " + strings.Join(RepairLines(fixable), "\n• "),
			Method: "client",
			URL:    "machine_repair",
			Data:   kind,
		}}},
	}}
}

// machineRepairJS applies one panel's mechanical fixes and reloads.
//
// A reload rather than a patch of the two lists: a repair rewrites the
// wiring of steps whose own forms are on this page, so their pickers
// and previews are stale the moment it succeeds.
const machineRepairJS = `function(ctx) {
  var kind = (ctx && ctx.action && ctx.action.data) || '';
  var id = new URLSearchParams(window.location.search).get('id');
  if (!id) return;
  fetch(ORCH_BASE + '/api/machines/' + encodeURIComponent(id) +
        '/repair?kind=' + encodeURIComponent(kind), {method: 'POST'})
    .then(function(r) {
      if (!r.ok) return r.text().then(function(t) { throw new Error(t || ('HTTP ' + r.status)); });
      return r.json();
    })
    .then(function(d) {
      // Nothing to do is worth saying: the alternative is a button that
      // looks like it did something and a page that looks unchanged.
      if (!d || !d.fixed || !d.fixed.length) {
        window.uiAlert && window.uiAlert('Nothing left to fix here.');
        return;
      }
      window.location.reload();
    })
    .catch(function(err) {
      window.uiAlert && window.uiAlert('Could not fix it: ' + (err && err.message || err));
    });
}`

// undoRevisionToolbar offers to put back what a revision replaced, and
// only while there is something to put back.
//
// A revision is the one edit on this page that can rewrite work nobody
// asked it to touch — every other control changes the field it names.
// Without a way back it is a control people are right not to press.
// machineAssist is the page's ✨ Get assistance (definition_assist.go).
func machineAssist(def MachineDef) definitionAssist {
	return definitionAssist{
		Noun:        "machine",
		Base:        orchPath(machineAPIBase(def) + "/conversation"),
		Intro:       "Ask about this machine, or for a change to any part of it: a step, the way they connect, the instructions. A change is drafted and shown before anything is saved.",
		Placeholder: "What should be different? For example: let triage choose between three lanes, and give the config lane its own step.",
		Starters:    []string{"Look it over: what would you change?", "Walk me through what it does."},
	}
}

// machineLastChangeSection holds Undo for the last change ✨ Get assistance
// applied. The change itself is made in that dialog (definition_assist.go);
// what stays on the page is the way back, and only while there is one.
func machineLastChangeSection(def MachineDef) ui.Section {
	if def.Previous == nil {
		return ui.Section{}
	}
	return ui.Section{
		Title:    "Last change",
		Wide:     true,
		Subtitle: "The last change Builder proposed and you applied is in place, and the version before it is kept.",
		Detail:   "Undo puts that version back. Every version is also in the machine's history.",
		Body:     undoRevisionToolbar(def),
	}
}

func undoRevisionToolbar(def MachineDef) ui.Component {
	if def.Previous == nil {
		return ui.Stack{}
	}
	return ui.Toolbar{Actions: []ui.ToolbarAction{{
		Label:   "Undo the revision",
		Title:   "Put back the version this machine had before the last change",
		Method:  "client",
		URL:     "machine_undo",
		Data:    def.ID,
		Variant: "danger",
	}}}
}

// machineUndoJS restores the previous version and reloads.
const machineUndoJS = `function(ctx) {
  var id = ctx && ctx.action && ctx.action.data;
  if (!id) return;
  Promise.resolve(window.uiConfirm
    ? window.uiConfirm('Put back the version from before the last revision? What the revision produced is discarded.')
    : confirm('Put back the version from before the last revision?')).then(function(ok) {
    if (!ok) return;
    fetch(ORCH_BASE + '/api/machines/' + encodeURIComponent(id) + '/undo', {method: 'POST'})
      .then(function(r) {
        if (!r.ok) return r.text().then(function(t) { throw new Error(t || ('HTTP ' + r.status)); });
        // Reload: every step's form, the map and both findings lists are
        // showing the version being replaced.
        window.location.reload();
      })
      .catch(function(err) {
        window.uiAlert && window.uiAlert('Could not undo it: ' + (err && err.message || err));
      });
  });
}`

// machineRemoveStepJS deletes one step and reloads.
//
// A client action rather than a plain DELETE toolbar button because the
// toolbar fires the request and does not refresh — the removed step
// would sit on screen looking removed-but-not, which is the same class of
// lie as a menu that disagrees with its content.
const machineRemoveStepJS = `function(ctx) {
  var step = ctx && ctx.action && ctx.action.data;
  var id = new URLSearchParams(window.location.search).get('id');
  if (!step || !id) return;
  fetch(ORCH_BASE + '/api/machines/' + encodeURIComponent(id) +
        '/phases?name=' + encodeURIComponent(step), {method: 'DELETE'})
    .then(function(r) {
      if (!r.ok) return r.text().then(function(t) { throw new Error(t || ('HTTP ' + r.status)); });
      // Reload rather than removing the section in place: deleting a step
      // changes what every OTHER step can route to, so their forms are
      // stale the moment this succeeds.
      window.location.reload();
    })
    .catch(function(err) {
      window.uiAlert && window.uiAlert('Could not remove it: ' + (err && err.message || err));
    });
}`

// machinePreviewRefreshJS keeps "What this step actually receives"
// honest without reloading the page.
//
// The framework already broadcasts ui-data-changed with the endpoint a
// form just wrote to (uiInvalidateSaved), and a phase form writes to
// .../phases?name=<step> — so the step whose preview went stale is
// named in the event. A page reload would be the other way to do this,
// and the wrong one: the prompt textarea saves on a typing debounce, so
// reloading would yank the page out from under somebody mid-sentence.
const machinePreviewRefreshJS = `window.addEventListener('ui-data-changed', function(ev) {
  var sources = (ev.detail && ev.detail.sources) || [];
  sources.forEach(function(src) {
    var at = String(src).indexOf('/phases?name=');
    if (at < 0) return;
    var step = decodeURIComponent(String(src).slice(at + '/phases?name='.length));
    var box = document.querySelector('[data-preview-step="' + (window.CSS && CSS.escape ? CSS.escape(step) : step) + '"]');
    if (!box) return;
    fetch(src + '&preview=1')
      .then(function(r) { return r.ok ? r.json() : null; })
      .then(function(d) {
        if (!d) return;
        var body = box.querySelector('[data-preview-body]');
        var note = box.querySelector('[data-preview-note]');
        if (body) body.textContent = d.block || '';
        if (note && d.note) note.textContent = d.note;
      })
      .catch(function() {});
  });
});`

// machineDuplicateJS copies the machine and opens the copy — the point
// of duplicating is to work on the copy, so staying on the original
// would be the wrong half of the action.
const machineDuplicateJS = `function(ctx) {
  var id = ctx && ctx.action && ctx.action.data;
  if (!id) return;
  fetch(ORCH_BASE + '/api/machines/' + encodeURIComponent(id) + '/duplicate', {method: 'POST'})
    .then(function(r) {
      if (!r.ok) return r.text().then(function(t) { throw new Error(t || ('HTTP ' + r.status)); });
      return r.json();
    })
    .then(function(d) { window.location.href = ORCH_BASE + '/machine?id=' + encodeURIComponent(d.id); })
    .catch(function(err) {
      window.uiAlert && window.uiAlert('Could not duplicate it: ' + (err && err.message || err));
    });
}`

// machineMoveStepJS reorders one step and reloads — the rail, the
// sections and every "then go to" summary are ordered by the list this
// changes, so a stale page would disagree with the machine.
const machineMoveStepJS = `function(ctx) {
  var data = ctx && ctx.action && ctx.action.data;
  var id = new URLSearchParams(window.location.search).get('id');
  if (!data || !id) return;
  var cut = data.lastIndexOf('|');
  var step = data.slice(0, cut), dir = data.slice(cut + 1);
  fetch(ORCH_BASE + '/api/machines/' + encodeURIComponent(id) + '/move', {
    method: 'POST',
    headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({name: step, dir: dir})
  }).then(function(r) {
    if (!r.ok) return r.text().then(function(t) { throw new Error(t || ('HTTP ' + r.status)); });
    window.location.reload();
  }).catch(function(err) {
    window.uiAlert && window.uiAlert('Could not move it: ' + (err && err.message || err));
  });
}`

// branchAlternatives maps each step to the steps that CHOOSE it — but
// only where the choosing is a real fork (two or more destinations).
// A step that hands off to exactly one place is a sequence, not a
// branch, and drawing it as one would make every machine look forked.
func branchAlternatives(def MachineDef) map[string][]string {
	out := map[string][]string{}
	for _, p := range def.Phases {
		choices := p.RoutingChoices()
		if len(choices) < 2 {
			continue
		}
		for _, c := range choices {
			c = strings.TrimSpace(c)
			if _, real := def.Phase(c); real {
				out[c] = append(out[c], p.Name)
			}
		}
	}
	return out
}

// forkNote says what a step is an alternative TO, in the step's own
// heading — the rail shows the shape, this says what the shape means.
func forkNote(deciders []string) string {
	if len(deciders) == 0 {
		return ""
	}
	return " - one of the ways " + strings.Join(deciders, " and ") + " can go"
}

// phaseSubtitle says what a step is and where it goes, in the rail and
// above its form — so the shape of the machine is legible without
// opening every section.
func phaseSubtitle(p MachinePhase) string {
	var b strings.Builder
	if d := strings.TrimSpace(p.Desc); d != "" {
		b.WriteString(d + " - ")
	}
	if p.Resident {
		b.WriteString("the conversation waits here")
		if p.Next != "" {
			b.WriteString(", then goes to " + p.Next)
		}
	} else {
		switch {
		case len(p.RoutingChoices()) > 0:
			b.WriteString("then chooses between " + strings.Join(p.RoutingChoices(), ", "))
		case p.NextFrom != "":
			b.WriteString("then goes to whichever step it names in " + p.NextFrom)
		case p.Next != "":
			b.WriteString("then goes to " + p.Next)
		default:
			b.WriteString("goes nowhere yet")
		}
	}
	if p.Agent != "" {
		b.WriteString(" - run by another agent")
	}
	return b.String()
}

// A findings list is a LIST. Joined into one paragraph with inline
// bullets, three findings that each run to four lines of prose read as
// a wall — and the wall is what somebody works down one item at a time,
// so it is the last place to save vertical space.
// And the step a finding names is a LINK to that step. Several of them
// end in an instruction to go somewhere — tick its tools, set next,
// turn on resident — and the rail is one section at a time, so a
// finding that names a step you then have to go and find is asking you
// to do the navigation twice.
func findingsHTML(def MachineDef, items []string, empty string) string {
	if len(items) == 0 {
		return `<div class="machine-findings-none">` + HTMLEscape(empty) + `</div>`
	}
	// The findings whose fix is prose. Matched by VALUE against the same
	// sentence core writes, because a step can carry two findings at once
	// and only one of them is a rewrite — matching by step would put the
	// button on whichever came first.
	rewritable := map[string]string{}
	for _, rw := range def.PromptRewrites() {
		rewritable[rw.Why] = rw.Step
	}
	var b strings.Builder
	b.WriteString(`<ul class="machine-findings">`)
	for _, it := range items {
		b.WriteString(`<li>`)
		if step := findingStep(def, it); step != "" {
			lead := "step " + step
			b.WriteString(`<a class="machine-finding-step" href="#` + ui.SectionSlug(step) + `">` +
				HTMLEscape(lead) + `</a>` + HTMLEscape(strings.TrimPrefix(it, lead)))
		} else {
			b.WriteString(HTMLEscape(it))
		}
		if step, ok := rewritable[it]; ok {
			b.WriteString(` <button type="button" class="machine-finding-rewrite" data-rewrite-step="` +
				HTMLEscape(step) + `">✨ Rewrite the instructions...</button>`)
		}
		b.WriteString(`</li>`)
	}
	b.WriteString(`</ul>`)
	return b.String()
}

// findingStep is the step a finding opens with, or "" for a finding
// about the machine itself.
//
// The boundary is a colon OR a space, because the findings are written
// as sentences and not all of them punctuate the same way ("step x:
// next names..." but "step x passes on but goes nowhere"). Longest match
// wins: a step may be named with another step's name as its prefix, and
// then both match and only the longer one is right.
func findingStep(def MachineDef, line string) string {
	best := ""
	for _, p := range def.Phases {
		n := strings.TrimSpace(p.Name)
		if n == "" || len(n) <= len(best) || !strings.HasPrefix(line, "step "+n) {
			continue
		}
		switch rest := line[len("step "+n):]; {
		case rest == "", rest[0] == ':', rest[0] == ' ':
			best = n
		}
	}
	return best
}

func adviceHTML(udb Database, user string, def MachineDef) string {
	return findingsHTML(def, machineAdvice(udb, user, def),
		"Nothing: the steps read as instructions rather than specifications.")
}

// machineAdvice is the soft list every surface shows: what the definition
// works out about itself, plus what only the catalog can say — a step naming
// tools where a reach would survive better. One function, for the reason
// machineChecklist is one.
func machineAdvice(udb Database, user string, def MachineDef) []string {
	return append(def.Advice(), reachAdvice(udb, user, def)...)
}

// checklistHTML renders work remaining. probs is passed in rather than read
// from def: half of it (do this phase's tool names resolve?) depends on the
// user's pool and the agents attached to this machine — see machineChecklist.
func checklistHTML(def MachineDef, probs []string) string {
	if len(probs) == 0 {
		return findingsHTML(def, nil, "✓ Nothing outstanding: this machine will run as written.")
	}
	return `<div class="machine-findings-count">` + strconv.Itoa(len(probs)) + ` to fix</div>` +
		findingsHTML(def, probs, "")
}

// machineMapCard is the sticky map: the whole machine, the step you are
// on lit up, every box a door into that step's form.
//
// Not collapsible. The map is how this page is read — the steps below
// it are a form per box, and hiding the shape leaves a list of forms
// whose relationship to each other is invisible. A collapse control
// offers to turn the page back into the thing the map was built to
// replace, and the height it would reclaim is capped already.
func machineMapCard(def MachineDef) ui.Component {
	return ui.Card{
		HTML:      machineMapHTML(def),
		Source:    machineBlockURL(def.ID, "map"),
		RefreshOn: machineDerivedFrom(def),
	}
}

// machineMapHTML is the map block — caption and picture — in ONE place,
// so what the page renders and what a refresh fetches cannot drift.
func machineMapHTML(def MachineDef) string {
	return `<div class="machine-map">` +
		`<div class="machine-map-flow">` + machineFlowHTML(def) + `</div>` +
		`<div class="machine-map-cap">Click a step to open it.</div>` +
		`<div class="machine-map-body">` + machineGraphSVG(def) + `</div>` +
		`</div>`
}

// machineFlowHTML says what happens when the machine runs, walked from where
// it starts along the arrows: the picture's story in a sentence or two, for
// someone who cannot read the picture yet. The owner found the editor hard to
// follow, and the caption it replaces ("its shape follows the arrows, not the
// step order") explained the drawing, not the machine. Built from the
// definition, so it changes as the machine does; it stops at a step that
// decides, whose choices the picture shows.
func machineFlowHTML(def MachineDef) string {
	start := def.StartPhase()
	if _, ok := def.Phase(start); !ok {
		return "No steps yet."
	}
	var parts []string
	ending, tail := ".", ""
	seen := map[string]bool{}
	for cur := start; ; {
		p, ok := def.Phase(cur)
		if !ok {
			break
		}
		if seen[cur] {
			parts = append(parts, "back to "+flowName(cur))
			break
		}
		seen[cur] = true
		parts = append(parts, flowName(p.Name)+flowNote(machineStepNote(p)))
		if p.RoutesBy() != "" {
			var choices []string
			for _, c := range p.RoutingChoices() {
				if _, ok := def.Phase(strings.TrimSpace(c)); ok {
					choices = append(choices, flowName(strings.TrimSpace(c)))
				}
			}
			switch len(choices) {
			case 0:
				ending = ", which decides which step comes next."
			case 1:
				ending = ", which goes on to " + choices[0] + "."
			default:
				ending = ", which decides between " + flowAnd(choices) + "."
			}
			break
		}
		if p.Next != "" {
			if p.Resident {
				parts[len(parts)-1] += " (replies once)"
			}
			cur = p.Next
			continue
		}
		switch {
		case p.Resident && def.RouteEachMessage:
			tail = " The next message starts again at " + flowName(start) + "."
		case p.Resident:
			tail = " Later messages come back to " + flowName(p.Name) + "."
		case def.Unattended:
			tail = " Its result is what " + flowName(p.Name) + " produces."
		default:
			tail = " The turn ends after " + flowName(p.Name) + "."
		}
		break
	}
	opening := "A conversation starts at "
	switch {
	case def.Unattended:
		opening = "Given an input: "
	case def.RouteEachMessage:
		opening = "Every message starts at "
	}
	return opening + strings.Join(parts, " &rarr; ") + ending + tail
}

// machineStepNote is a step's one line for the flow: its description, or
// failing that who does its work, or the start of its instructions.
func machineStepNote(p MachinePhase) string {
	switch {
	case strings.TrimSpace(p.Desc) != "":
		return p.Desc
	case p.Agent != "":
		return "handed to agent " + p.Agent
	case p.Pipeline != "":
		return "runs pipeline " + p.Pipeline
	case p.Machine != "":
		return "runs machine " + p.Machine
	case p.Tool != "":
		return "calls " + p.Tool
	}
	return indexLead(plainTemplates(p.Prompt), 90)
}

// flowName is a step's or stage's name as the flow line shows it.
func flowName(name string) string { return "<b>" + HTMLEscape(name) + "</b>" }

// flowNote is a part's one line in brackets, without its closing period (a
// cut one keeps its "..."), and with any template in it read out in words.
func flowNote(note string) string {
	note = strings.TrimSpace(plainTemplates(note))
	if !strings.HasSuffix(note, "...") {
		note = strings.TrimSuffix(note, ".")
	}
	if note == "" {
		return ""
	}
	return " (" + HTMLEscape(note) + ")"
}

// flowTemplate matches the templates instructions carry: {input}, {prev},
// {stage:NAME}, {stage:NAME.field}, {state:STEP.field} and the like.
var flowTemplate = regexp.MustCompile(`\{(?:(stage|state):)?([A-Za-z0-9_ -]+?)(?:\.([A-Za-z0-9_]+))?\}`)

// plainTemplates reads a line's templates out in words, so the flow line
// says "keeping to plan's focus" rather than "keeping to {stage:plan.focus}".
func plainTemplates(s string) string {
	return flowTemplate.ReplaceAllStringFunc(s, func(m string) string {
		g := flowTemplate.FindStringSubmatch(m)
		ref, name, field := g[1], g[2], g[3]
		switch {
		case ref != "" && field != "":
			return name + "'s " + strings.ReplaceAll(field, "_", " ")
		case ref != "":
			return name + "'s result"
		case name == "input" || name == "original_input":
			return "the input"
		case name == "prev":
			return "the previous result"
		case name == "established":
			return "what earlier steps worked out"
		}
		return m
	})
}

// flowAnd joins two or more names as "a and b", "a, b and c".
func flowAnd(names []string) string {
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// machineDerivedFrom is what these blocks are worked out from: a step,
// and the machine's own meta. Ticking a choice on a step ADDS AN ARROW,
// and "Starts at" is the entry the whole layout is ranked from, so
// either can rearrange every box on the map. Structural edits that
// reload the page do not need it; the ones that quietly change routing
// do.
func machineDerivedFrom(def MachineDef) []string {
	return []string{machineAPIBase(def) + "/phases", machineAPIBase(def) + "/meta"}
}

// machineBlockURL addresses one derived block for refetching.
func machineBlockURL(id, name string) string {
	return "api/machines/" + url_(id) + "/block?name=" + name
}

// machinePageBlock renders one derived block by name — the ONE place
// each is built, called both when the page is first served and when a
// step save asks for it again.
//
// This list is what the editor WORKED OUT: the shape, and the two
// findings lists somebody works down one item at a time. The list that
// still says "3 to fix" after the third fix is the one place staleness
// actually costs something.
func machinePageBlock(udb Database, user string, def MachineDef, name string) (string, bool) {
	switch name {
	case "map":
		return machineMapHTML(def), true
	case "advice":
		return `<div data-machine-advice>` + adviceHTML(udb, user, def) + `</div>`, true
	case "checklist":
		return `<div data-machine-checklist>` + checklistHTML(def, machineChecklist(udb, user, def)) + `</div>`, true
	}
	return "", false
}

// machineMapCSS keeps the map from eating the page, and lights the step
// the reader is on.
const machineMapCSS = `
.machine-map { padding: 0.3rem 0.5rem; }
/* What happens, in words, above the picture of it. */
.machine-map-flow {
  max-width: 62rem; margin: 0 auto 0.3rem; text-align: center;
  font-size: var(--fs-sm, 0.85rem); line-height: 1.55; color: var(--text);
}
.machine-map-flow b { font-weight: 600; }
.machine-map-cap {
  font-size: var(--fs-2xs, 0.72rem); letter-spacing: 0.04em;
  text-transform: uppercase; color: var(--text-mute);
  text-align: center;
}
/* Centred, and only while it FITS: a machine wider than the card still
   scrolls from its left edge, where the first step is. Centring a
   scrolled diagram would hide both ends at once. */
.machine-map-body {
  overflow: auto; max-height: 42vh; padding-top: 0.35rem;
  display: flex; justify-content: center;
}
.machine-map-body > svg { flex: 0 0 auto; margin: 0 auto; }
/* One finding per line, and each one indented under its own marker so a
   four-line finding does not read as four findings. */
.machine-findings { margin: 0; padding-left: 1.1rem; }
.machine-findings > li { margin: 0 0 0.5rem 0; line-height: 1.5; }
.machine-findings > li:last-child { margin-bottom: 0; }
.machine-findings-count {
  font-size: var(--fs-2xs, 0.72rem); letter-spacing: 0.04em; text-transform: uppercase;
  color: var(--text-mute); margin-bottom: 0.4rem;
}
.machine-findings-none { color: var(--text-mute); }
.machine-finding-step {
  color: var(--accent, #6366f1); text-decoration: none; font-weight: 600;
}
.machine-finding-step:hover { text-decoration: underline; }
/* Offered where the finding is, not in a toolbar: this one settles ONE
   finding, and a button away from the sentence it answers has to
   restate it. */
.machine-finding-rewrite {
  display: inline-block; margin-left: 0.25rem; padding: 0.05rem 0.45rem;
  font: inherit; font-size: var(--fs-xs, 0.74rem); cursor: pointer;
  color: var(--accent, #6366f1); background: transparent;
  border: 1px solid var(--accent, #6366f1); border-radius: 999px;
  white-space: nowrap;
}
.machine-finding-rewrite:hover { background: var(--accent-soft, rgba(99,102,241,0.16)); }
/* It sits in a line of text, so on a touch screen it keeps its size and its
   hit area grows instead, as the framework's in-line marks do. */
@media (pointer: coarse) {
  .machine-finding-rewrite { position: relative; }
  .machine-finding-rewrite::after { content: ""; position: absolute; inset: -0.55rem; }
}
.machine-map svg a { text-decoration: none; }
/* You are here. The fill is what carries it: a border alone is lost
   among the boxes that are already drawn heavier for holding a turn. */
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
`

// machineMapHereJS lights the step whose section is open.
//
// The section rail already addresses sections by hash (#step-slug) and
// the map's boxes already link to those anchors, so "which step am I
// on" is a question the URL answers — on arrival, on every click, and
// on the back button.
//
// The redraw that used to live here is gone: the map and the two
// findings lists are cards with a source (machineDerivedFrom), so the
// framework refetches them when a step is saved. What was left behind
// was a second implementation of findingsHTML in JavaScript, kept in
// step with the Go one by hand and by a test — for content the server
// was already able to render.
const machineMapHereJS = `(function() {
  function mark() {
    var want = (window.location.hash || '').replace(/^#/, '');
    var nodes = document.querySelectorAll('.machine-map [data-node]');
    for (var i = 0; i < nodes.length; i++) {
      var slug = String(nodes[i].getAttribute('data-node') || '')
        .toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '');
      nodes[i].classList.toggle('here', !!want && slug === want);
    }
  }
  window.addEventListener('hashchange', mark);
  // A redraw is new elements, so the mark went with the old ones.
  window.addEventListener('ui-card-refreshed', mark);
  mark();
})();`

// machineRewriteJS is the one finding whose fix is prose.
//
// It opens the page's ✨ Get assistance (definition_assist.go) with the fix
// already asked for, so the rewrite is drafted and shown against the
// instructions as they are, and applied, or not, like any other change. It
// had a step assist of its own, a second set of rules about what a step's
// instructions may say, with a save path of its own.
const machineRewriteJS = `(function() {
  // Delegated: the findings lists are redrawn on every save, so a
  // handler bound to the buttons would survive exactly one edit.
  document.addEventListener('click', function(ev) {
    var btn = ev.target && ev.target.closest && ev.target.closest('[data-rewrite-step]');
    if (!btn) return;
    ev.preventDefault();
    var step = btn.getAttribute('data-rewrite-step');
    if (!step || !window.orchDefinitionAssistOpen) return;
    window.orchDefinitionAssistOpen('Rewrite the instructions of the step ' + JSON.stringify(step) +
      ': they hand-roll the JSON its declared fields already produce. Delete the format instructions and ' +
      'any example object, keep everything that says how to do the work, and add nothing new.');
  });
})();`

// machineGraphSVG renders the picture with each step linking to its own
// section — the graph is the rail, drawn. The anchors use the SAME slug
// the section nav computes from its titles (SectionSlug ↔ secnavSlug),
// which is the contract that makes a drawn box a working door.
func machineGraphSVG(def MachineDef) string {
	g := def.Graph()
	for i := range g.Nodes {
		g.Nodes[i].Href = "#" + ui.SectionSlug(g.Nodes[i].ID)
	}
	return g.SVG(nil)
}

// costText derives the machine's price in model calls. Per PIECE rather
// than per turn, because a deciding step makes the turn-1 path dynamic
// and a guessed total would be a lie some of the time — each piece's
// price is exact.
func costText(def MachineDef) string {
	var passing, pinned, guarded, searching, delegated []string
	for _, p := range def.Phases {
		switch {
		case p.Resident:
			if strings.TrimSpace(p.Guard) != "" {
				guarded = append(guarded, p.Name)
			}
		case strings.TrimSpace(p.Agent) != "":
			delegated = append(delegated, p.Name)
		case len(p.ModelOutput()) == 0 && strings.TrimSpace(p.Prompt) == "" && len(p.StaticFields()) > 0:
			pinned = append(pinned, p.Name)
		case len(p.Tools) > 0:
			searching = append(searching, p.Name)
		default:
			passing = append(passing, p.Name)
		}
	}
	var parts []string
	if len(passing) > 0 {
		parts = append(parts, strings.Join(passing, ", ")+" each cost one model call when they run (a reply that fails to decode costs one repair retry)")
	}
	// A step with tools is a small agent loop, not one call — the number
	// comes from the cap itself so it cannot go stale.
	if len(searching) > 0 {
		parts = append(parts, strings.Join(searching, ", ")+" may use tools, so each is a short loop: one call per round, up to "+
			strconv.Itoa(StageToolRounds))
	}
	if len(delegated) > 0 {
		parts = append(parts, strings.Join(delegated, ", ")+" hand their work to another agent, which spends its own turn (and its own tools) before this one records what came back")
	}
	if len(pinned) > 0 {
		parts = append(parts, strings.Join(pinned, ", ")+" only pin values and are free")
	}
	if len(guarded) > 0 {
		parts = append(parts, "every new turn arriving in "+strings.Join(guarded, " or ")+" pays one extra check (its guard)")
	}
	if len(parts) == 0 {
		return "Nothing beyond the reply itself: no step runs before it and no guard checks it."
	}
	return "Beyond the reply itself: " + strings.Join(parts, "; ") + ". The reply step is the turn you were paying for anyway."
}

// machineCreateAssist is + New machine's window: nothing saved until
// Create, which lands in the editor, and Start blank instead in its footer.
func machineCreateAssist() definitionAssist {
	return definitionAssist{
		Noun:   "machine",
		Base:   orchPath("api/machines/new/conversation"),
		Create: true,
		Next:   orchPath("machine?id="),
		Blank:  orchPath("machine?new=1"),
		// One shape named concretely, because it is the one people arrive
		// wanting and describe badly: they ask for an agent that "checks
		// first" and get a machine that reasons about checking. Builder is
		// told it too.
		Intro: "Say what this machine should do: what kinds of turns arrive and what should happen to each. It asks what it needs, then drafts it for you to check; nothing is saved until you choose Create. " +
			"A shape worth asking for by name: a first step that goes and LOOKS, read-only, and a step that answers only from what it found.",
		Placeholder: "what it should do, in your own words",
	}
}

// The groups a machine's or pipeline's rail is drawn in (Section.Group).
const (
	railSteps   = "Steps"
	railTry     = "Try and run"
	railChecks  = "Checks"
	railSharing = "Sharing"
)

// inRailGroup files a section that may come back empty (and is then dropped)
// under a rail group.
func inRailGroup(group string, sec ui.Section) ui.Section {
	sec.Group = group
	return sec
}
