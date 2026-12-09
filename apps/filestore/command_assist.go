// The ✨ helper on a store command's forms: adding one, its Uses, and Show it
// how.
//
// The plain helper sees only the form's fields, so it filled in how a command
// is used without knowing what the program says about itself: the --help that
// Browse shows was in the browser and never reached it. This one is told which
// command it is helping with and can read a program's help, in the same
// sandbox Browse's preview reads it in (flows.Probe: no network, an empty
// folder). It cannot run the command: running it for real is Show it how's
// Run, which keeps what it printed as an example for Map with Builder.
package filestore

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/assist"
	"github.com/cmcoffee/gohort/core/flows"
)

// commandAssistURL is the helper's endpoint; ?id=<slug>/<name> names a
// registered command, and none means one being added.
const commandAssistURL = "/filestore/api/commands/assist"

// commandAssist serves the helper.
func (T *FileStoreApp) commandAssist() http.HandlerFunc { return assist.Handler(T.commandAssistSpec()) }

func (T *FileStoreApp) commandAssistSpec() assist.Spec {
	return assist.Spec{
		Route: "app.filestore.command_assist", Label: "File stores: help with a command", App: "/filestore",
		Allow: func(w http.ResponseWriter, r *http.Request) bool {
			if RequestIsAdmin(r) {
				return true
			}
			http.Error(w, errAdminOnly.Error(), http.StatusForbidden)
			return false
		},
		About: T.commandAbout,
		Tools: T.commandAssistTools,
	}
}

// commandScope is what every command form's helper is told first.
const commandScope = "This is a file store's command: a program on this server registered against the store's folder. " +
	"A person runs it from a button, as `<command> <folder>`, with no shell; a two-phase one runs again as `<command> <folder> <input>`. " +
	"Agents run only its allowed uses, each the arguments after the command with {placeholders} for the values they fill in, " +
	"and only once an admin turns Agents on.\n\n" +
	"Read the program's help (command_help) before you fill in anything about how it is used, and go by what it prints, not by what a program of that name usually does. " +
	"You cannot run the command itself: to see what a line really does, the admin runs it from Show it how."

// commandAbout says which command the helper is working on.
func (T *FileStoreApp) commandAbout(r *http.Request) (string, error) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		return commandScope + "\n\nThe admin is registering a new command. The Command field holds the program's full path, once they have chosen one.", nil
	}
	cmd, ok := T.commandByID(id)
	if !ok {
		return "", fmt.Errorf("there is no command %q", id)
	}
	store := cmd.Slug
	if st, ok := LoadStore(T.DB, cmd.Slug); ok {
		store = st.Name + " (" + st.Path + ")"
	}
	var b strings.Builder
	b.WriteString(commandScope + "\n\nThe command being worked on:\n")
	fmt.Fprintf(&b, "  name: %s\n  store: %s\n  program: %s\n", cmd.Name, store, cmd.Command)
	if cmd.Label != "" {
		fmt.Fprintf(&b, "  button: %s\n", cmd.Label)
	}
	if cmd.TwoPhase {
		fmt.Fprintf(&b, "  two phases, asking for: %s\n", firstNonEmpty(cmd.InputLabel, "a value"))
	}
	if cmd.Help != "" {
		fmt.Fprintf(&b, "  note: %s\n", cmd.Help)
	}
	return b.String(), nil
}

// commandByID loads the command <slug>/<name> names.
func (T *FileStoreApp) commandByID(id string) (StoreCommand, bool) {
	slug, name, _ := strings.Cut(id, "/")
	return LoadStoreCommand(T.DB, slug, name)
}

// commandAssistTools is the helper's one tool: read a program's help.
func (T *FileStoreApp) commandAssistTools(r *http.Request) []AgentToolDef {
	program := ""
	if cmd, ok := T.commandByID(strings.TrimSpace(r.URL.Query().Get("id"))); ok {
		program = cmd.Command
	}
	desc := "What a program on this server prints for a help, version or usage flag, read in a sandbox (no network, an empty folder). Use it to learn the program's arguments: its subcommands, options and what each value means."
	if program != "" {
		desc += " Leave program out for this command's own program."
	}
	return []AgentToolDef{{
		Tool: Tool{
			Name:        "command_help",
			Description: desc,
			Parameters: map[string]ToolParam{
				"program": {Type: "string", Description: "The program's full path, or its name to look it up on the server's path."},
				"flag":    {Type: "string", Description: "One of --help, -h, -help, help, --version, -version, -V, --usage, or empty for none. --help when left out."},
			},
			Caps: []Capability{CapExecute},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			prog, _ := args["program"].(string)
			if prog = strings.TrimSpace(prog); prog == "" {
				prog = program
			}
			if prog == "" {
				return "", fmt.Errorf("say which program: the Command field holds its path once one is chosen")
			}
			flag, ok := args["flag"].(string)
			if !ok {
				flag = "--help"
			}
			text, err := flows.Probe(ctx, prog, strings.TrimSpace(flag))
			if err != nil {
				return "", fmt.Errorf("%v. It is read in a sandbox that may not see every folder on this server, so a program can work as a command and still not show here", err)
			}
			return text, nil
		},
	}}
}
