// The To look up list is the one part of an investigation's answer that is
// written to leave: the agent that asked searches the web with it. The
// prompt asks for it without the system's own details (outsideLookupSection),
// and this holds the part code can check: the system's own name and host,
// and its members' on a workspace, are taken out of those lines before the
// answer goes back. The rest of the answer is for the agent and keeps them.
package servitor

import (
	"sort"
	"strings"

	. "github.com/cmcoffee/gohort/core"
)

// lookupStandIn replaces a system's own name in a To look up line.
const lookupStandIn = "the system"

// lookupTerms are the names the To look up list must not carry: the
// system's name and host, the host's first label ("db01" of
// "db01.example.net"), and the same for each member of a workspace. Under
// three characters a term would match inside ordinary words, so it is left.
func (T *Servitor) lookupTerms(user string, udb Database, a Appliance) []string {
	systems := []Appliance{a}
	if a.Type == "workspace" && T != nil {
		members, _ := T.workspaceMembers(user, udb, a)
		for _, m := range members {
			systems = append(systems, m.Rec)
		}
	}
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if len(s) < 3 || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	for _, s := range systems {
		add(s.Name)
		host := s.Host
		if i := strings.LastIndexByte(host, '@'); i >= 0 {
			host = host[i+1:]
		}
		if strings.Count(host, ":") == 1 {
			host = host[:strings.IndexByte(host, ':')]
		}
		add(host)
		if i := strings.IndexByte(host, '.'); i > 0 && !looksLikeIPv4(host) {
			add(host[:i])
		}
	}
	// Longest first, so a whole host goes before its first label does.
	sort.SliceStable(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

func looksLikeIPv4(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) != 4 {
		return false
	}
	for _, p := range parts {
		if p == "" || strings.Trim(p, "0123456789") != "" {
			return false
		}
	}
	return true
}

// scrubLookupList takes terms out of an answer's To look up list: the lines
// from its heading to the first blank line not followed by another item, or
// the next heading. An answer without the list comes back as it was.
func scrubLookupList(answer string, terms []string) string {
	if len(terms) == 0 {
		return answer
	}
	lines := strings.Split(answer, "\n")
	in := false
	for i, line := range lines {
		trim := strings.TrimSpace(line)
		if !in {
			in = isLookupHeading(trim)
			continue
		}
		if strings.HasPrefix(trim, "#") {
			break
		}
		if trim == "" {
			if i+1 < len(lines) && isListItem(strings.TrimSpace(lines[i+1])) {
				continue
			}
			break
		}
		lines[i] = scrubTerms(line, terms)
	}
	return strings.Join(lines, "\n")
}

// isLookupHeading is the To look up list's heading line, however it is
// marked up: "**To look up**", "## To look up:", "To look up".
func isLookupHeading(trim string) bool {
	return strings.ToLower(strings.Trim(trim, "#*_: \t")) == "to look up"
}

func isListItem(trim string) bool {
	if strings.HasPrefix(trim, "- ") || strings.HasPrefix(trim, "* ") || strings.HasPrefix(trim, "+ ") {
		return true
	}
	d := strings.TrimLeft(trim, "0123456789")
	return d != trim && (strings.HasPrefix(d, ". ") || strings.HasPrefix(d, ") "))
}

// scrubTerms replaces each whole-word, case-insensitive occurrence of a
// term with lookupStandIn. A match inside a longer name is left: "db01" is
// not taken out of "db01x" or "db01.other.net".
func scrubTerms(line string, terms []string) string {
	for _, term := range terms {
		low := strings.ToLower(line)
		var b strings.Builder
		at := 0
		for {
			j := strings.Index(low[at:], term)
			if j < 0 {
				break
			}
			j += at
			end := j + len(term)
			if !nameByte(low, j-1) && !continuesName(low, end) {
				b.WriteString(line[at:j])
				// "the Lab Box's" reads "the system's", not "the the".
				if strings.HasSuffix(low[:j], "the ") {
					b.WriteString(strings.TrimPrefix(lookupStandIn, "the "))
				} else {
					b.WriteString(lookupStandIn)
				}
			} else {
				b.WriteString(line[at:end])
			}
			at = end
		}
		b.WriteString(line[at:])
		line = b.String()
	}
	return line
}

// nameByte is whether s[i] would make a match part of a longer name.
func nameByte(s string, i int) bool {
	if i < 0 || i >= len(s) {
		return false
	}
	c := s[i]
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.'
}

// continuesName is whether the text from end carries the name on. A period
// counts only when a name character follows it, so a sentence's full stop
// after the host still ends the match.
func continuesName(s string, end int) bool {
	if end >= len(s) {
		return false
	}
	if s[end] == '.' {
		return end+1 < len(s) && nameByte(s, end+1) && s[end+1] != '.'
	}
	return nameByte(s, end)
}
