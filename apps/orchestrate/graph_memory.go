// link_entities / recall_about — the graph-memory layer for orchestrate
// agents (core/graphstore.go owns the store). The structured complement to
// store_fact: where a fact is a flat always-in-prompt note, a graph link is a
// relationship between named things the agent can traverse on demand. Pull-
// only (recall_about), so it costs no prompt tokens until used.
//
// Scope: core.GraphEntity / GraphEdge rows under namespace "agent:<id>" in
// the caller's per-user sub-store (udb) — same per-(user, agent) isolation as
// the factstore. Attached alongside store_fact (gated by explicitOff).

package orchestrate

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	. "github.com/cmcoffee/gohort/core"
)

// entityRelatedPassages bridges graph → vector: it runs the hybrid knowledge
// recall on the entity's name + aliases and renders the top few hits, so a
// recall_about returns the structured graph AND the unstructured passages the
// knowledge store holds about the same entity. The entity name is the live
// join key — no stored cross-link to keep in sync. Returns "" when nothing
// matches or there's no corpus.
func (t *chatTurn) entityRelatedPassages(e GraphEntity) string {
	query := strings.TrimSpace(e.Name + " " + strings.Join(e.Aliases, " "))
	if query == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), knowledgeIngestTimeout())
	defer cancel()
	hits := t.searchOwnKnowledge(ctx, generalTopic, query, t.embedQuery(ctx, query), 3, t.skillsActive, ChunkScopeAll)
	// Relevance floor, like every other retrieval surface — this block says
	// "Cite specifics ONLY from these", which makes an unfloored tangential
	// hit not just noise but a licensed wrong citation.
	hits = aboveRelevanceFloor(hits)
	if len(hits) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Related passages (from your knowledge)\n")
	b.WriteString("Top knowledge-store matches about this entity. Cite specifics ONLY from these, not from memory.\n")
	for _, h := range hits {
		title := chFirst(h.Title, h.Section, h.Source, "passage")
		loc := ""
		if strings.TrimSpace(h.Locator) != "" {
			loc = " (" + h.Locator + ")"
		}
		// Dated, so a passage written before something changed reads as
		// old rather than as what is true now.
		if age := knowledgeAgeNote(h.Date); age != "" {
			loc += " " + age
		}
		b.WriteString("- " + title + loc + ": " + truncateObs(h.Text, 280) + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// entityRelatedFacts bridges graph → Explicit memory: it surfaces the Explicit
// facts whose note names this entity (by canonical name or any alias), so one
// recall_about returns the graph relationships AND the flat facts about the same
// thing — the model no longer has to scan the whole always-on fact block to find
// the ones relevant to this entity. Read-only, name-as-join-key like
// entityRelatedPassages; facts share the entity's namespace. Returns "" when
// nothing matches. Short aliases (<3 chars) are skipped to avoid over-matching.
func (t *chatTurn) entityRelatedFacts(e GraphEntity) string {
	facts := ListMemoryFacts(t.memStore(), t.factsNS())
	var matched []string
	for _, f := range facts {
		if GraphEntityMentionedIn(e, f.Note) {
			matched = append(matched, f.Note)
			if len(matched) >= 8 {
				break
			}
		}
	}
	if len(matched) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Recorded facts mentioning " + e.Name + "\n")
	b.WriteString("Explicit-memory facts that name this entity.\n")
	for _, m := range matched {
		b.WriteString("- " + m + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// passageRelatedGraph bridges Reference → graph: given recalled passage text, it
// finds the graph entities those passages name and renders their relationships,
// so a memory_search returns the unstructured recollection AND the structured
// graph about the same things. The exact mirror of entityRelatedPassages (which
// runs graph → Reference). Name-as-join-key like the other bridges; no stored
// cross-link. Capped at a few entities to bound the appended tokens. Returns ""
// when the passages name no known entity.
func (t *chatTurn) passageRelatedGraph(text string) string {
	ns := t.factsNS()
	ents := GraphEntitiesMentionedIn(t.memStore(), ns, text, 3)
	if len(ents) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Related graph relationships\n")
	b.WriteString("Structured relationships you've recorded about entities named in these passages.\n")
	for _, e := range ents {
		b.WriteString(renderGraphRecall(t.memStore(), ns, e, 1))
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// factEntityNudge bridges Explicit → graph the cheapest way there is: a pointer,
// no extra retrieval. Given a fact note and a pre-listed set of graph entities, it
// returns a " (recall_about \"X\" for its relationships)" suffix for the first
// known entity the note names — so a search_facts result quietly reveals when a
// flat fact has structured relationships behind it. Returns "" when the note names
// no known entity. Callers pass the entity slice so a multi-fact render lists the
// namespace once, not per row. Deliberately NOT applied to the always-in-prompt
// fact block: that stays lean (and core-side, with no graph coupling); the nudge
// belongs on the pull-only search path.
func factEntityNudge(entities []GraphEntity, note string) string {
	for _, e := range entities {
		if GraphEntityMentionedIn(e, note) {
			return fmt.Sprintf(" (recall_about %q for its relationships)", e.Name)
		}
	}
	return ""
}

// linkEntitiesToolDef lets the model record a RELATIONSHIP between two named
// things (subject -[relation]-> object), auto-creating/merging the entities.
func (t *chatTurn) linkEntitiesToolDef() AgentToolDef {
	return AgentToolDef{
		Tool: Tool{
			Name:        "link_entities",
			Description: rewriteMemoryToolNames("Record a RELATIONSHIP between two named things in your graph memory: the structured layer for who/what connects to whom. State it as subject-relation-object: subject=\"Robin\", relation=\"works at\", object=\"Acme\". Entities are created on first mention and found again by exact name or alias, case aside: \"Robin\" and \"Robin Vale\" are two entities unless one is an alias of the other, so put the other names a thing goes by in subject_aliases or object_aliases. Use this when you learn how named things relate, people to orgs, people to people, projects to owners, things to places, or how the parts of a system connect: a service to the database it uses, a module to what it imports, a job to the host it runs on.\n\n**Graph vs the other memory layers**: a RELATIONSHIP between named things → link_entities. A preference/directive that shapes every answer (\"user prefers metric\") → store_fact. Bulky reference material to recall later → memory_save. A document → knowledge_search.\n\nSet `replace`=true when this CORRECTS a single-valued relation (job, home, manager) so the old value is removed (\"works at Acme\" → \"works at Globex\"). Leave it off for relations that can have many values at once (knows, owns, member of). Put non-relational details (email, title, phone) in `subject_attrs`, not as fake relationships."),
			Parameters: map[string]ToolParam{
				"subject":         {Type: "string", Description: "The subject entity's name. e.g. \"Robin Vale\"."},
				"subject_kind":    {Type: "string", Description: "Subject type: person, org, project, place, service, module, or thing. Defaults to thing."},
				"relation":        {Type: "string", Description: "The relationship verb. e.g. \"works at\", \"reports to\", \"knows\", \"owns\", \"located in\"."},
				"object":          {Type: "string", Description: "The object entity's name. e.g. \"Acme\"."},
				"object_kind":     {Type: "string", Description: "Object type: person, org, project, place, service, module, or thing. Defaults to thing."},
				"object_attrs":    {Type: "object", Description: "Optional non-relational facts about the object, as key/value strings. e.g. {\"industry\": \"fintech\", \"hq\": \"Berlin\"}."},
				"subject_attrs":   {Type: "object", Description: "Optional non-relational facts about the subject, as key/value strings. e.g. {\"email\": \"robin@acme.com\", \"title\": \"VP Eng\"}."},
				"subject_aliases": {Type: "array", Description: "Optional other names the subject goes by, e.g. [\"Robin\"] for \"Robin Vale\". A later mention under any of them finds the same entity.", Items: &ToolParam{Type: "string"}},
				"object_aliases":  {Type: "array", Description: "Optional other names the object goes by, e.g. [\"Apache License 2.0\"] for \"Apache 2.0\". A later mention under any of them finds the same entity.", Items: &ToolParam{Type: "string"}},
				"note":            {Type: "string", Description: "Optional short qualifier on the relationship. e.g. \"since 2024\"."},
				"replace":         {Type: "boolean", Description: "True if this corrects a SINGLE-VALUED relation (removes the prior value for this subject+relation). Omit for multi-valued relations."},
			},
			Required: []string{"subject", "relation", "object"},
			Caps:     []Capability{CapWrite},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			// The graph is durable state like the facts block, and
			// UpsertGraphEntity / LinkGraphEdge below write straight into the
			// user's own namespace — so a clean room refuses it for the same
			// reason it refuses store_fact.
			if t.cleanRoom() {
				return "", t.refuseDurableMemoryInCleanRoom("not recorded", "a relationship written into the graph would outlive the conversation that made it")
			}
			subject := strings.TrimSpace(stringArg(args, "subject"))
			relation := strings.TrimSpace(stringArg(args, "relation"))
			object := strings.TrimSpace(stringArg(args, "object"))
			if subject == "" || relation == "" || object == "" {
				return "", errors.New("subject, relation, and object are required")
			}
			if why := t.appMemoryWriteRefusal(); why != "" {
				return "", errors.New("not saved: " + why)
			}
			ns := t.factsNS()
			subj, subjNew := UpsertGraphEntity(t.memStore(), ns, stringArg(args, "subject_kind"), subject, stringSliceArg(args, "subject_aliases"), attrsArg(args, "subject_attrs"))
			obj, objNew := UpsertGraphEntity(t.memStore(), ns, stringArg(args, "object_kind"), object, stringSliceArg(args, "object_aliases"), attrsArg(args, "object_attrs"))
			if subj.ID == "" || obj.ID == "" {
				return "", errors.New("failed to record entities")
			}
			replace := oArgBool(args, "replace")
			edge := LinkGraphEdge(t.memStore(), ns, subj.ID, relation, obj.ID, stringArg(args, "note"), replace)
			msg := fmt.Sprintf("Linked: %s → %s → %s.", subj.Name, graphRelWords(edge.Rel), obj.Name)
			if replace {
				msg += replacedNote(t.memStore(), ns, subj, edge)
			}
			if others := pairLinks(t.memStore(), ns, subj, obj, edge); len(others) > 0 {
				msg += " Already linked between them: " + strings.Join(others, "; ") +
					". If one of those says the same thing in other words, remove the one you no longer want with forget_graph, passing its relation as written here."
			}
			if subjNew {
				msg += lookalikeNote(t.memStore(), ns, subj, "subject_aliases")
			}
			if objNew {
				msg += lookalikeNote(t.memStore(), ns, obj, "object_aliases")
			}
			return msg, nil
		},
	}
}

// graphPairLinksCap bounds how many links a reply lists.
const graphPairLinksCap = 8

// graphRelWords is a stored relation slug as words ("works_at" -> "works at"),
// the form a reply names it in and the agent can pass back.
func graphRelWords(rel string) string { return strings.ReplaceAll(rel, "_", " ") }

// pairLinks is every live link between a and b, either way round, written
// "A → relation → B", except skip (the link just made). A relation is stored
// by its wording, so "licensed under" and "has license" are two links between
// the same pair; listing what is there is how the agent sees that and
// removes the one it no longer wants.
func pairLinks(db Database, ns string, a, b GraphEntity, skip GraphEdge) []string {
	var out []string
	add := func(from, to GraphEntity) {
		for _, e := range GraphEdgesFrom(db, ns, from.ID) {
			if e.To != to.ID || (e.From == skip.From && e.Rel == skip.Rel && e.To == skip.To) {
				continue
			}
			out = append(out, fmt.Sprintf("%s → %s → %s", from.Name, graphRelWords(e.Rel), to.Name))
		}
	}
	add(a, b)
	if a.ID != b.ID {
		add(b, a)
	}
	sort.Strings(out)
	if len(out) > graphPairLinksCap {
		out = append(out[:graphPairLinksCap], fmt.Sprintf("and %d more", len(out)-graphPairLinksCap))
	}
	return out
}

// graphLookalikeCap bounds how many lookalikes one reply names.
const graphLookalikeCap = 3

// lookalikeNote names the entities a newly made one may duplicate: those
// where every word of one name is in the other ("Apache 2.0" and "Apache
// License 2.0", "Robin" and "Robin Vale"), checked against each
// name and alias. Entities are found by exact name or alias, so a second
// name for the same thing makes a second entity; the note says how to fold
// it into the first. Empty when there is none.
func lookalikeNote(db Database, ns string, e GraphEntity, aliasArg string) string {
	mine := graphNameWords(e.Name)
	if len(mine) == 0 {
		return ""
	}
	var names []string
	for _, other := range ListGraphEntities(db, ns) {
		if other.ID == e.ID {
			continue
		}
		for _, n := range append([]string{other.Name}, other.Aliases...) {
			if theirs := graphNameWords(n); len(theirs) > 0 && (wordsWithin(mine, theirs) || wordsWithin(theirs, mine)) {
				names = append(names, fmt.Sprintf("%q (%s)", other.Name, other.Kind))
				break
			}
		}
	}
	if len(names) == 0 {
		return ""
	}
	sort.Strings(names)
	if len(names) > graphLookalikeCap {
		names = append(names[:graphLookalikeCap], fmt.Sprintf("and %d more", len(names)-graphLookalikeCap))
	}
	return fmt.Sprintf(" %q is new, and your graph already has %s. If it is one of those under another name, remove it with forget_graph (name=%q), then link again with the existing name and %q in %s, so either name finds the one entity.",
		e.Name, strings.Join(names, ", "), e.Name, e.Name, aliasArg)
}

// graphNameWords is a name's words, lowercased. A name under three
// characters gives none, so "Go" is not taken as part of every name with
// "go" in it.
func graphNameWords(name string) []string {
	if len(strings.TrimSpace(name)) < 3 {
		return nil
	}
	return strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r > 127)
	})
}

// wordsWithin is whether every word of a is in b: the shorter name inside
// the longer one at word boundaries, or the same words written differently
// ("Acme, Inc" and "Acme Inc"; an exact match never gets here, it is found).
func wordsWithin(a, b []string) bool {
	have := map[string]bool{}
	for _, w := range b {
		have[w] = true
	}
	for _, w := range a {
		if !have[w] {
			return false
		}
	}
	return true
}

// replacedNote says what a replace did. It retires only an earlier value
// under the same wording, so when it retired nothing the subject's other
// links are listed: the old value may be there in other words.
func replacedNote(db Database, ns string, subj GraphEntity, edge GraphEdge) string {
	retired := 0
	for _, e := range RetiredGraphEdgesFrom(db, ns, subj.ID) {
		if e.Rel == edge.Rel && e.Reason == RetireSuperseded && e.RetiredAt.Equal(edge.Updated) {
			retired++
		}
	}
	if retired > 0 {
		return fmt.Sprintf(" Replaced the earlier %s value.", graphRelWords(edge.Rel))
	}
	var others []string
	for _, e := range GraphEdgesFrom(db, ns, subj.ID) {
		if e.Rel == edge.Rel {
			continue
		}
		name := e.To
		if to, ok := GetGraphEntity(db, ns, e.To); ok {
			name = to.Name
		}
		others = append(others, fmt.Sprintf("%s → %s → %s", subj.Name, graphRelWords(e.Rel), name))
	}
	if len(others) == 0 {
		return fmt.Sprintf(" Nothing was replaced: %s had no earlier %s value.", subj.Name, graphRelWords(edge.Rel))
	}
	sort.Strings(others)
	if len(others) > graphPairLinksCap {
		others = append(others[:graphPairLinksCap], fmt.Sprintf("and %d more", len(others)-graphPairLinksCap))
	}
	return fmt.Sprintf(" Nothing was replaced: %s had no earlier %s value under that wording. Its other links: %s. If one of those is the old value in other words, remove it with forget_graph.",
		subj.Name, graphRelWords(edge.Rel), strings.Join(others, "; "))
}

// forgetGraphToolDef lets the model delete from graph memory in-band — either a
// whole entity (by name, with every edge touching it) or a single relationship
// (subject-relation-object). The deletion counterpart to link_entities,
// mirroring forget_fact / memory(action="forget") in the other two layers so
// the agent can self-correct stale nodes without the admin UI.
func (t *chatTurn) forgetGraphToolDef() AgentToolDef {
	return AgentToolDef{
		Tool: Tool{
			Name: "forget_graph",
			Description: "Delete from your graph memory when something you recorded is wrong or stale. Two modes:\n" +
				"- Remove ONE relationship: pass subject, relation, object (the same three you'd give link_entities), e.g. subject=\"Robin\", relation=\"works at\", object=\"Acme\" removes just that edge, leaving both entities.\n" +
				"- Remove a WHOLE entity: pass only name, deletes that node and every relationship touching it (use when a person/org/project shouldn't be in the graph at all).\n" +
				"Resolves names/aliases like recall_about. This is the deletion counterpart to link_entities: use it to fix mistakes instead of leaving stale nodes to resurface in recall_about.",
			Parameters: map[string]ToolParam{
				"name":     {Type: "string", Description: "Entity to delete entirely, WITH all its relationships, by name or alias. Use this OR subject/relation/object, not both."},
				"subject":  {Type: "string", Description: "For removing one relationship: the subject entity name (as in link_entities)."},
				"relation": {Type: "string", Description: "For removing one relationship: the relationship verb, e.g. \"works at\"."},
				"object":   {Type: "string", Description: "For removing one relationship: the object entity name."},
			},
			Caps: []Capability{CapWrite},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			if t.cleanRoom() {
				return "", t.refuseDurableMemoryInCleanRoom("nothing deleted", "a deletion would outlive the conversation that asked for it, and cannot be undone")
			}
			if err := t.strangerMayNotForget(); err != nil {
				return "", err
			}
			ns := t.factsNS()
			subject := strings.TrimSpace(stringArg(args, "subject"))
			relation := strings.TrimSpace(stringArg(args, "relation"))
			object := strings.TrimSpace(stringArg(args, "object"))
			name := strings.TrimSpace(stringArg(args, "name"))

			// Edge mode — remove one relationship, keep the entities.
			if subject != "" || relation != "" || object != "" {
				if subject == "" || relation == "" || object == "" {
					return "", errors.New("to remove a relationship, provide subject, relation, AND object (or pass name alone to delete a whole entity)")
				}
				subj, ok := FindGraphEntity(t.memStore(), ns, subject)
				if !ok {
					return fmt.Sprintf("No entity named %q in your graph memory: nothing to unlink.", subject), nil
				}
				obj, ok := FindGraphEntity(t.memStore(), ns, object)
				if !ok {
					return fmt.Sprintf("No entity named %q in your graph memory: nothing to unlink.", object), nil
				}
				if !DeleteGraphEdge(t.memStore(), ns, subj.ID, relation, obj.ID) {
					// A relation is matched by its wording, so a link recorded in
					// other words is a miss here. Say what IS there, rather than
					// "it may already be gone" while it sits between them.
					others := pairLinks(t.memStore(), ns, subj, obj, GraphEdge{})
					if len(others) == 0 {
						return fmt.Sprintf("No %q relationship from %s to %s, and nothing else links them: there is nothing between them to remove.", relation, subj.Name, obj.Name), nil
					}
					return fmt.Sprintf("No %q relationship from %s to %s. Between them there is: %s. To remove one of those, pass its relation as written here.", relation, subj.Name, obj.Name, strings.Join(others, "; ")), nil
				}
				return fmt.Sprintf("Removed relationship: %s → %s → %s. Both entities remain.", subj.Name, relation, obj.Name), nil
			}

			// Entity mode — delete the node and every edge touching it.
			if name == "" {
				return "", errors.New("provide name (to delete a whole entity) or subject/relation/object (to remove one relationship)")
			}
			e, ok := FindGraphEntity(t.memStore(), ns, name)
			if !ok {
				return fmt.Sprintf("Nothing in your graph memory named %q: nothing to delete.", name), nil
			}
			if !DeleteGraphEntity(t.memStore(), ns, e.ID) {
				return fmt.Sprintf("Could not delete %q: it may already have been removed.", e.Name), nil
			}
			return fmt.Sprintf("Deleted entity %q and all its relationships from graph memory.", e.Name), nil
		},
	}
}

// recallAboutToolDef resolves an entity by name/alias and returns what the
// agent knows about it: attributes + relationships (1 hop, or 2 on request).
func (t *chatTurn) recallAboutToolDef() AgentToolDef {
	return AgentToolDef{
		Tool: Tool{
			Name:        "recall_about",
			Description: "Look up EVERYTHING you know about a named thing in one call, resolved by name or alias. Returns the entity's attributes and relationships from graph memory (ask depth 2 to also see the neighbors' connections), PLUS the Explicit-memory facts that name it, PLUS the top matching passages from your knowledge store, so you get the structured graph, the flat facts, and the unstructured detail together instead of checking each layer separately. Use it whenever a person/org/project/place comes up and you want the recorded truth instead of guessing. Read-only; pairs with link_entities (which records).",
			Parameters: map[string]ToolParam{
				"name":  {Type: "string", Description: "The entity to look up, by name or any alias. e.g. \"Robin\"."},
				"depth": {Type: "integer", Description: "How many hops to expand: 1 (default, the entity and its direct relationships) or 2 (also the neighbors' relationships)."},
			},
			Required: []string{"name"},
			Caps:     []Capability{CapRead},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			if t.cleanRoom() {
				return "", t.refuseDurableMemoryInCleanRoom("nothing read", "what the graph holds came from earlier conversations")
			}
			name := strings.TrimSpace(stringArg(args, "name"))
			if name == "" {
				return "", errors.New("name is required")
			}
			ns := t.factsNS()
			e, ok := FindGraphEntity(t.memStore(), ns, name)
			if !ok {
				// Offer a few known names so the model can recognize a near-miss
				// instead of concluding it knows nothing.
				known := ListGraphEntities(t.memStore(), ns)
				if len(known) == 0 {
					return fmt.Sprintf("Nothing in your graph memory about %q (your graph is empty). Record relationships with link_entities as you learn them.", name), nil
				}
				names := make([]string, 0, len(known))
				for _, k := range known {
					names = append(names, k.Name)
					if len(names) >= 12 {
						break
					}
				}
				return fmt.Sprintf("No entity matching %q. Known entities: %s.", name, strings.Join(names, ", ")), nil
			}
			depth := oArgInt(args, "depth")
			if depth < 1 {
				depth = 1
			}
			if depth > 2 {
				depth = 2
			}
			out := renderGraphRecall(t.memStore(), ns, e, depth)
			// Graph → Explicit bridge: fold in the flat facts that name this
			// entity, so a focused recall surfaces them without scanning the
			// whole always-on fact block.
			if facts := t.entityRelatedFacts(e); facts != "" {
				out += "\n\n" + facts
			}
			// Graph → vector bridge: fold in the top passages the knowledge
			// store has about this entity, so one recall returns structured +
			// unstructured together.
			if passages := t.entityRelatedPassages(e); passages != "" {
				out += "\n\n" + passages
			}
			return out, nil
		},
	}
}

// renderGraphRecall formats an entity and its relationships for the LLM.
func renderGraphRecall(db Database, ns string, e GraphEntity, depth int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## %s", e.Name)
	if e.Kind != "" {
		fmt.Fprintf(&b, " (%s)", e.Kind)
	}
	b.WriteString("\n")
	if len(e.Aliases) > 0 {
		fmt.Fprintf(&b, "- Also known as: %s\n", strings.Join(e.Aliases, ", "))
	}
	if len(e.Attrs) > 0 {
		keys := make([]string, 0, len(e.Attrs))
		for k := range e.Attrs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "- %s: %s\n", k, e.Attrs[k])
		}
	}
	out := GraphEdgesFrom(db, ns, e.ID)
	in := GraphEdgesTo(db, ns, e.ID)
	if len(out) == 0 && len(in) == 0 {
		b.WriteString("- (no relationships recorded yet)\n")
	}
	for _, ed := range out {
		name := graphEndName(db, ns, ed.To)
		line := fmt.Sprintf("- %s → %s", strings.ReplaceAll(ed.Rel, "_", " "), name)
		if ed.Note != "" {
			line += " (" + ed.Note + ")"
		}
		// Where it came from, as the recall hint says it (graphSourceTag).
		b.WriteString(line + " " + graphSourceTag(ed.MemoryProvenance) + "\n")
		if depth >= 2 {
			for _, e2 := range GraphEdgesFrom(db, ns, ed.To) {
				if e2.To == e.ID {
					continue // don't loop straight back to the subject
				}
				fmt.Fprintf(&b, "    - %s → %s → %s\n", name, strings.ReplaceAll(e2.Rel, "_", " "), graphEndName(db, ns, e2.To))
			}
		}
	}
	for _, ed := range in {
		fmt.Fprintf(&b, "- %s → %s → (this) %s\n", graphEndName(db, ns, ed.From), strings.ReplaceAll(ed.Rel, "_", " "), graphSourceTag(ed.MemoryProvenance))
	}
	// Past (superseded) relationships — a corrected single-valued relation keeps a
	// validity window so recall can distinguish "used to" from "currently."
	// Only those: a link the daily pass retired for going unmentioned did not
	// end, nobody brought it up, and "(past) ... until" would say it ended.
	for _, ed := range RetiredGraphEdgesFrom(db, ns, e.ID) {
		if ed.Reason != RetireSuperseded {
			continue
		}
		line := fmt.Sprintf("- (past) %s → %s", strings.ReplaceAll(ed.Rel, "_", " "), graphEndName(db, ns, ed.To))
		if !ed.RetiredAt.IsZero() {
			line += " (until " + ed.RetiredAt.Format("2006-01-02") + ")"
		}
		b.WriteString(line + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// graphEndName resolves an entity ID to its display name (falls back to the ID).
// Uses the O(1) by-ID getter — the arg is an ID, so FindGraphEntity (name/alias
// resolution via full scan) would be both slower and semantically wrong here.
func graphEndName(db Database, ns, id string) string {
	if e, ok := GetGraphEntity(db, ns, id); ok {
		return e.Name
	}
	return id
}

// attrsArg reads an object-typed argument into a string map.
func attrsArg(args map[string]any, key string) map[string]string {
	raw, ok := args[key].(map[string]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if k = strings.TrimSpace(k); k != "" {
			out[k] = strings.TrimSpace(fmt.Sprint(v))
		}
	}
	return out
}
