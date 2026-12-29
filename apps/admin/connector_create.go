package admin

// Creating a connector by hand: "Create custom connector..." under the
// Connectors table opens the editor a connector's Edit opens, empty, beside
// the same assistant. The admin names it, picks what it will do (its jobs,
// which decide the pages that offer it) and writes the spec, or describes
// the service and lets the assistant write it, try it and check it against
// those jobs. Nothing is stored until a valid spec is saved, and what is
// stored is an ordinary service connector: from then on it is edited, set up,
// tested and chosen like one made from a template.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/activity"
	"github.com/cmcoffee/gohort/core/assist"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/service"
	"github.com/cmcoffee/gohort/core/ui"
)

func (a *AdminApp) registerConnectorCreateRoutes(sub *http.ServeMux) {
	sub.HandleFunc("/api/connectors/create", jsonapi.Post(a.db, a.handleConnectorCreate, a.gate(), jsonapi.MaxBody(1<<20)))
	sub.HandleFunc("/api/connectors/create/panel", jsonapi.Get(a.db, a.handleConnectorCreatePanel, a.gate()))
	sub.HandleFunc("/api/connectors/create/assist", assist.Handler(assist.Spec{
		Route: "app.admin.connector_create", Label: "Connectors: create a service", App: "/admin",
		Allow: a.requireAdmin, About: connectorCreateAbout, Tools: connectorCreateTools,
		Web: true,
	}))
}

// connectorCreateBody is the create form as it posts.
type connectorCreateBody struct {
	Name        string   `json:"name"`
	DisplayName string   `json:"display_name"`
	Provides    []string `json:"provides"`
	Spec        string   `json:"spec"`
}

// handleConnectorCreatePanel is the create dialog: the empty form beside its
// assistant, opened by the connector_create client action.
func (a *AdminApp) handleConnectorCreatePanel(c *jsonapi.Call) (any, error) {
	var jobs []ui.SelectOption
	for _, ct := range service.ContractInfos() {
		jobs = append(jobs, ui.SelectOption{Value: ct.Name, Label: ct.Name, Help: ct.About + " For " + ct.Where + "."})
	}
	form := ui.FormPanel{
		PostURL: "api/connectors/create", Method: "POST", SubmitLabel: "Save",
		Fields: []ui.FormField{
			{Field: "name", Label: "Name", Required: true,
				Placeholder: "Lowercase letters, digits, - and _",
				Help:        "Its handle: what pages and settings name it by. It cannot be changed later."},
			{Field: "display_name", Label: "Display name",
				Placeholder: "What people see it called",
				Help:        "Shown in the choices of the pages that offer it. Empty shows the name."},
			{Field: "provides", Type: "checklist", Label: "What will it do?", Required: true, Options: jobs,
				Help: "The jobs it does for gohort. Each decides a page that offers it: embed.text puts it under Embeddings, speech.transcribe under Speech."},
			{Field: "spec", Type: "textarea", Label: "Spec", Rows: 20, Code: "a connector spec",
				Placeholder: "How gohort reaches the service and reads its replies, as JSON. Or describe the service to the assistant, and it writes this."},
		},
		Invalidate: connectorListSources,
	}
	return map[string]any{
		"title":    "Create custom connector",
		"subtitle": "Name it, pick what it will do, and write its spec or describe the service to the assistant. Nothing is saved until the spec is valid and you save.",
		"width":    ui.AssistWidth,
		"panel": ui.AssistPanel{
			Work: form, URL: "api/connectors/create/assist", Web: true,
			Intro: "Describe the service: where it is (its address), what it does, and how it is called if you know. " +
				"It writes the spec, picks the jobs, and can try an open address before you save. Tries that cost money count against 5 a day. " +
				"A key is given after saving, under Settings on its row. Turn on web lookups to let it read the provider's documentation.",
			Placeholder: "Describe the service, or paste its API documentation...",
		},
	}, nil
}

// handleConnectorCreate saves the create form as a new service connector:
// only a name not in use, with a valid spec that does what was picked.
func (a *AdminApp) handleConnectorCreate(c *jsonapi.Call, body connectorCreateBody) (any, error) {
	name := strings.TrimSpace(body.Name)
	if name == "" {
		return nil, jsonapi.BadRequest("give it a name")
	}
	if _, exists := GetConnector(RootDB, name); exists {
		return nil, jsonapi.BadRequest("a connector named " + name + " already exists: choose another name, or edit that one from its row")
	}
	if len(body.Provides) == 0 {
		return nil, jsonapi.BadRequest("pick what it will do: the jobs decide the pages that offer it")
	}
	s, err := service.CheckNew(body.Spec, body.Provides)
	if err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	raw, _ := json.Marshal(s)
	conn := Connector{Name: name, DisplayName: strings.TrimSpace(body.DisplayName), Kind: service.Kind,
		Owner: c.User, Desc: "Custom connector", Spec: raw}
	if err := SaveConnector(RootDB, conn); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	adminChange(c.R, activity.Settings, "created custom connector %s (%s)", name, strings.Join(body.Provides, ", "))
	next := "Test it on its row, then choose it on the page that uses it."
	// Its own settings (a key, an address), not the price every job carries.
	declared := len(s.Config) > 0
	for _, b := range s.Provides {
		declared = declared || len(b.Config) > 0
	}
	if declared {
		next = "Give its settings under Settings on its row, then Test it, then choose it on the page that uses it."
	}
	return map[string]any{"message": "Created " + name + ". " + next}, nil
}

// draftBudget is the name an admin's tries in the create window count
// against: one a connector cannot have, so it never shares a connector's
// record, and the admin's own, so one admin's tries do not use up another's.
func draftBudget(r *http.Request) string { return "draft:" + AuthCurrentUser(r) }

// connectorCreateTools are the create window's: the Fix's, checking a draft
// as a new connector. Its tries count against the default budget whatever
// the draft's test_budget says: the draft is the assistant's own writing, and
// a budget it set would let it spend past what the admin allowed.
func connectorCreateTools(r *http.Request) []AgentToolDef {
	return draftKit{
		check: func(raw string) (service.Spec, error) {
			s, err := service.CheckNew(raw, nil)
			s.TestBudget = 0
			return s, err
		},
		checks: "whether it is valid, with jobs gohort knows",
		passed: "Valid. Saving also checks that it provides exactly the jobs picked in the form.",
		budget: draftBudget(r),
	}.tools()
}

// connectorCreateAbout is what the create window's assistant is told first:
// what a connector is, the spec's shape, every job one can do, and how to
// work when nothing is saved yet.
func connectorCreateAbout(r *http.Request) (string, error) {
	var b strings.Builder
	b.WriteString("Connectors are how gohort reaches outside services. The admin is creating a new service connector: how gohort reaches the service (provider) and what it gives gohort (provides). Nothing exists yet.\n\n")
	b.WriteString(service.Grammar + "\n\n")
	b.WriteString("The jobs a connector can do (each is a capability in provides, and decides a page that offers it):\n")
	for _, n := range service.Names() {
		b.WriteString("  " + service.ContractText(n) + "\n")
	}
	b.WriteString("\nThe form beside this conversation is the new connector. You fill it; the admin saves it. " +
		"name is its handle (lowercase letters, digits, - and _), display_name what people see, provides the jobs it does (picked from the list above), spec the whole service spec as JSON. " +
		"The spec's provides must hold exactly the jobs picked in provides: when the person says what the service does, pick those jobs and write a binding for each.\n\n")
	fmt.Fprintf(&b, "How to work: ask what you need to know (the address, what the service does, how it is called) when the person has not said it. Check your draft with service_check (free). "+
		"See how the service answers with service_request: one operation of your draft and its raw reply. Run service_try for the contract test once the draft looks right, and say what came of it. "+
		"service_request on any operation but the free health check, and service_try, are real calls that may cost money, on a budget of %d today across this admin's new drafts: spend them on purpose. "+
		"Nothing is saved yet, so no setting has a value and no key is set: a service that needs a key, or a setting with no default, cannot be called from here. Declare the key as a secret setting named in auth, and say that the admin gives it under Settings on the row after saving, then runs Test. "+
		"With web lookups on, read the provider's API documentation. Propose the whole form, and say what you wrote and what is left to the admin.",
		service.TestsLeft(draftBudget(r), service.Spec{}))
	return b.String(), nil
}
