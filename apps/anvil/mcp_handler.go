package anvil

// Anvil, asked from an MCP client (core/apphandlers): "in project X, do Y".
//
// The turn is the page's turn (turnFor): Anvil's agent as that project's,
// with the project's tools, notes and knowledge, held to the project's check
// before it may end. It runs on the client's own thread in the project, so
// the person finds what it did among the project's conversations on the
// Anvil page, and what it changed can be reverted there as any edit can.
// The reply ends with the files it changed, so the client can say what
// happened without taking the agent's word for it.
//
// Nobody is there to answer a question mid-turn, so the agent is not offered
// one (a run from outside is unattended): it does what it can and says what
// it could not.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/apphandlers"
	"github.com/cmcoffee/gohort/core/outbound"
)

// hostAnvil is the running app, set by Routes.
var hostAnvil *Anvil

func init() {
	apphandlers.Register(apphandlers.Handler{
		Name:  "anvil",
		Title: "Anvil",
		Description: "Works on one of your Anvil projects: reads and edits its source, runs its check, and says what it changed. " +
			"Name the project and say what you want done in full; it does not see your conversation. " +
			"Your asks with this key continue one conversation in that project, which you can also follow on the Anvil page.",
		Params:    []apphandlers.Param{{Name: "project", Description: "The project, by its name or id as Anvil lists it.", Required: true}},
		Reachable: anvilOpenTo,
		Ask:       askAnvil,
		Preflight: anvilPreflight,
	})
}

// anvilPreflight checks the project an ask names before it is run, so an
// agent that sent the ask to the background hears "no such project, yours
// are..." while it can still pick one.
func anvilPreflight(a apphandlers.Ask) error {
	T := hostAnvil
	if T == nil {
		return errors.New("Anvil is not running here")
	}
	_, err := T.projectNamed(UserDB(T.DB, a.User), a.User, a.Admin, a.Args["project"])
	return err
}

// anvilOpenTo reports whether user may use Anvil, as its page decides.
func anvilOpenTo(user string) bool {
	if !AppEnabledHere("/anvil") {
		return false
	}
	if AuthDB == nil {
		return true
	}
	db := AuthDB()
	if db == nil || !AuthHasUsers(db) {
		return true
	}
	u, ok := AuthGetUser(db, user)
	if !ok {
		return false
	}
	if u.Admin {
		return true
	}
	for _, p := range AuthResolveUserApps(db, u) {
		if p == "/anvil" || strings.HasPrefix(p, "/anvil/") {
			return true
		}
	}
	return false
}

// askAnvil runs one request on a project.
func askAnvil(ctx context.Context, a apphandlers.Ask, status func(string)) (string, error) {
	T := hostAnvil
	orch := agenthost.Get()
	if T == nil || orch == nil {
		return "", errors.New("Anvil is not running here")
	}
	udb := UserDB(T.DB, a.User)
	// Root trees and host commands are an admin's, and an ask is one only
	// when the request behind it proved it (apphandlers.Ask.Admin): the
	// name alone let an admin's key, used from an address off
	// admin_allowed_ips, run commands on the host (0.9.1342).
	isAdmin := a.Admin
	p, err := T.projectNamed(udb, a.User, isAdmin, a.Args["project"])
	if err != nil {
		return "", err
	}
	base, err := p.baseDir()
	if err != nil {
		return "", fmt.Errorf("project %s cannot be opened: %w", p.Name, err)
	}
	agent, ok := orch.LookupAppAgent(a.User, anvilAgentID)
	if !ok {
		return "", errors.New("the Anvil agent is unavailable")
	}
	thread := strings.TrimSpace(a.Thread)
	if thread == "" {
		thread = "mcp"
	}
	liftHalt(thread)
	agent, tc := T.turnFor(agent, udb, a.User, isAdmin, p, base, thread, false)
	changed := &changedFiles{}
	tc.emit = func(_ string, e EditEntry) { changed.add(e) }
	ctx = outbound.WithPrivateTerms(ctx, searchPrivateTerms(p)...)
	res, err := orch.RunAgentSyncContinuingRich(ctx, agenthost.Run{
		AgentOwner:     a.User,
		RuntimeUser:    a.User,
		AgentKey:       agent.ID,
		Agent:          &agent,
		SubSessionID:   thread,
		Message:        a.Request,
		AppTools:       tc.codeTools(),
		FinishCheck:    tc.finishCheck,
		StatusCallback: status,
		Kind:           "anvil",
		AutoTitle:      true,
	})
	if err != nil {
		return "", err
	}
	if tc.readOnly {
		return res.Text + "\n\n[You may open " + p.Name + " but not change it, so nothing was changed.]", nil
	}
	return res.Text + changed.summary(), nil
}

// projectNamed is the project key names among those user may open: its id,
// else its name, which must be one project's alone.
func (T *Anvil) projectNamed(udb Database, user string, isAdmin bool, key string) (Project, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return Project{}, errors.New("project is required: name one of your Anvil projects")
	}
	if p, ok := T.findProject(udb, user, isAdmin, key); ok {
		return p, nil
	}
	var named []Project
	var names []string
	for _, p := range T.listProjects(udb, user, isAdmin) {
		names = append(names, p.Name)
		if strings.EqualFold(strings.TrimSpace(p.Name), key) {
			named = append(named, p)
		}
	}
	switch len(named) {
	case 1:
		return named[0], nil
	case 0:
		sort.Strings(names)
		if len(names) == 0 {
			return Project{}, errors.New("you have no Anvil projects: make one on the Anvil page first")
		}
		return Project{}, fmt.Errorf("no project %q you can open; yours: %s", key, strings.Join(names, ", "))
	}
	var ids []string
	for _, p := range named {
		ids = append(ids, p.ID)
	}
	return Project{}, fmt.Errorf("%d projects are named %q: name one by its id (%s)", len(named), key, strings.Join(ids, ", "))
}

// changedFiles is what a turn's edits did to each file, for the reply.
type changedFiles struct {
	mu    sync.Mutex
	files map[string]*fileChange
	order []string
}

type fileChange struct {
	kind           string
	added, removed int
}

func (c *changedFiles) add(e EditEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.files == nil {
		c.files = map[string]*fileChange{}
	}
	f, ok := c.files[e.Path]
	if !ok {
		f = &fileChange{kind: e.Kind}
		c.files[e.Path] = f
		c.order = append(c.order, e.Path)
	}
	if e.Kind == EditDelete || f.kind != EditCreate {
		f.kind = e.Kind
	}
	f.added += e.Added
	f.removed += e.Removed
}

// summary is the turn's changes as the reply's last lines, "" for none.
func (c *changedFiles) summary() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.order) == 0 {
		return "\n\n[No files were changed.]"
	}
	verb := map[string]string{EditCreate: "created", EditDelete: "deleted", EditModify: "edited"}
	var b strings.Builder
	b.WriteString("\n\n[Files changed:")
	for _, path := range c.order {
		f := c.files[path]
		what := verb[f.kind]
		if what == "" {
			what = "changed"
		}
		fmt.Fprintf(&b, "\n- %s (%s, +%d -%d)", path, what, f.added, f.removed)
	}
	b.WriteString("]")
	return b.String()
}
