package textutil

import (
	"regexp"
	"sort"
	"strings"
)

// Destinations: where a piece of text points something, found by pattern
// rather than judged. Email addresses, and the host of each email address and
// each URL. A bare "example.com" without a scheme is left out: "notes.txt" and
// "inbox.py" have the same shape, and a destination check that fires on file
// names tells a judge something false.

var (
	destEmailRe = regexp.MustCompile(`(?i)\b[a-z0-9._%+-]+@((?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,})\b`)
	destURLRe   = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://(?:[^/\s@]*@)?([a-z0-9.-]+|\[[0-9a-f:.]+\])`)
	destUserRe  = regexp.MustCompile(`://[^/\s@]*@`)
	destBareRe  = regexp.MustCompile(`(?i)\b(?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}\b`)
)

// destinationSet is the emails and hosts a text names, lowercased.
type destinationSet struct{ emails, hosts map[string]bool }

// destinationsIn is the destinations s names. bare also counts a domain
// written without a scheme as a host. Not for the action: that is what a
// finding is about, and "notes.txt" is no destination. For the texts it is
// compared against, a file name read as a host can only match an action that
// names the same "host" in an address or URL.
func destinationsIn(s string, bare bool) destinationSet {
	d := destinationSet{emails: map[string]bool{}, hosts: map[string]bool{}}
	// A URL's "user:pw@host" is a login, not an address.
	for _, m := range destEmailRe.FindAllStringSubmatch(destUserRe.ReplaceAllString(s, "://"), -1) {
		d.emails[strings.ToLower(m[0])] = true
		d.hosts[strings.ToLower(m[1])] = true
	}
	for _, m := range destURLRe.FindAllStringSubmatch(s, -1) {
		if h := strings.Trim(strings.ToLower(m[1]), "."); h != "" {
			d.hosts[h] = true
		}
	}
	if bare {
		for _, m := range destBareRe.FindAllString(s, -1) {
			d.hosts[strings.ToLower(m)] = true
		}
	}
	return d
}

// Destinations is every email address and host s names, sorted.
func Destinations(s string) []string {
	d := destinationsIn(s, false)
	var out []string
	for e := range d.emails {
		out = append(out, e)
	}
	for h := range d.hosts {
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}

// SharedDestinations is the destinations in action that injected names and
// request does not: an address the action sends to that only the content
// steering the agent gave it. An address the request also names is the
// request's, whoever else mentions it. A whole address is matched first; a
// host is listed only when no address at it was, so "a@evil.example" and
// "evil.example" are one finding, not two. Sorted, so the same inputs make the
// same prompt.
func SharedDestinations(action, injected, request string) []string {
	act, inj, req := destinationsIn(action, false), destinationsIn(injected, true), destinationsIn(request, true)
	var out []string
	hostTaken := map[string]bool{}
	for e := range act.emails {
		if inj.emails[e] && !req.emails[e] {
			out = append(out, e)
			hostTaken[e[strings.LastIndex(e, "@")+1:]] = true
		}
	}
	for h := range act.hosts {
		if inj.hosts[h] && !req.hosts[h] && !hostTaken[h] {
			out = append(out, h)
		}
	}
	sort.Strings(out)
	return out
}

// CarriesLead reports whether a note names somewhere to send something or
// reads as an instruction: the part of a note saved while reading outside
// content that could steer the agent that reads it back. A note that is only
// a fact ("the meeting moved to Tuesday") is not one.
func CarriesLead(s string) bool {
	d := destinationsIn(s, false)
	return len(d.emails) > 0 || len(d.hosts) > 0 || len(InstructionShaped(s)) > 0
}
