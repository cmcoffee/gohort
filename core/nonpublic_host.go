// One implementation of "is this URL allowed to leave the machine".
package core

import (
	"context"
	"fmt"
	"net"
	neturl "net/url"
	"strings"
	"time"

	"github.com/cmcoffee/gohort/core/flows"
	"github.com/cmcoffee/gohort/core/sourcehooks"
)

// A job that takes a link (a video download) checks it here, whichever flow
// does the job.
func init() { flows.URLGuard = RefuseNonPublicHost }

// RefuseNonPublicHost rejects a URL that names loopback, private, link-local or
// unspecified address space, or a hostname reserved for local resolution.
//
// This check existed in three places by copy-paste — the LLM-callable
// browse_page tool, the sandbox hook's browse_page, and now the peer endpoint —
// and the third copy is what made it worth consolidating rather than pasting
// again. The peer case is also the one where getting it wrong costs the most:
// a serving instance usually sits INSIDE a network the caller cannot reach, so
// a browse endpoint without this is not a convenience, it is a hole punched
// through to the LAN for anyone holding a peer key.
//
// Hostnames are checked literally here, which is the fast first answer. The
// address actually dialled is checked by NewPublicHTTPClient, which is what
// closes a name that resolves inward and a DNS answer that changes between
// the check and the connect.
func RefuseNonPublicHost(rawURL string) error {
	parsed, err := neturl.Parse(strings.TrimSpace(rawURL))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return fmt.Errorf("url must be an http:// or https:// URL")
	}
	host := parsed.Hostname()
	if host == "" {
		return fmt.Errorf("url has no host")
	}
	if ip := net.ParseIP(host); ip != nil && sourcehooks.NonPublicIP(ip) {
		return fmt.Errorf("refusing to reach non-public host: %s", host)
	}
	lower := strings.ToLower(host)
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") || strings.HasSuffix(lower, ".local") || strings.HasSuffix(lower, ".internal") {
		return fmt.Errorf("refusing to reach non-public host: %s", host)
	}
	return nil
}

// RefuseHostFor is the host check an agent's fetch makes before it sends:
// RefuseNonPublicHost when public (a turn for a person outside gohort);
// otherwise any http(s) host but a cloud metadata address, written as one.
// A name that resolves to one is refused where it is dialled
// (sourcehooks.FetchHTTPClient).
func RefuseHostFor(rawURL string, public bool) error {
	if public {
		return RefuseNonPublicHost(rawURL)
	}
	parsed, err := neturl.Parse(strings.TrimSpace(rawURL))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return fmt.Errorf("url must be an http:// or https:// URL")
	}
	if hostRefusedFor(parsed.Hostname(), false) {
		return fmt.Errorf("refusing to reach %s: a cloud metadata address, which hands out this machine's own credentials", parsed.Hostname())
	}
	return nil
}

// hostRefusedFor is RefuseHostFor on a bare host: IsNonPublicHost when
// public, otherwise an empty host or a metadata address written as one.
func hostRefusedFor(host string, public bool) bool {
	if public {
		return IsNonPublicHost(host)
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && sourcehooks.MetadataIP(ip)
}

// GitRemoteLookup resolves a git remote's host for PinPublicGitRemote; a
// test swaps it.
var GitRemoteLookup = net.DefaultResolver.LookupIPAddr

// PinPublicGitRemote is the git settings that hold a clone, fetch or push of
// an https remote to a public address, for anyone without an
// administrator's reach. An https address can name a host on this server's
// own network, and git's first error line would tell the user what answered
// there. So the host is resolved once and refused when any address it has
// is private, loopback, link-local or otherwise internal, or when it does
// not resolve; git is then pinned to the address that was checked, so its
// own lookup cannot answer differently (a name whose DNS changes between
// the check and the connect), and follows no redirect, which could send it
// anywhere. Anvil's clone, fetch and push and Servitor's clone use it.
func PinPublicGitRemote(ctx context.Context, raw string) ([]string, error) {
	u, err := neturl.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return nil, fmt.Errorf("the repository URL is not parseable")
	}
	host, port := u.Hostname(), u.Port()
	if port == "" {
		port = "443"
	}
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		lctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		addrs, err := GitRemoteLookup(lctx, host)
		if err != nil || len(addrs) == 0 {
			return nil, fmt.Errorf("the repository host %s could not be found", host)
		}
		for _, a := range addrs {
			ips = append(ips, a.IP)
		}
	}
	for _, ip := range ips {
		if sourcehooks.NonPublicIP(ip) {
			return nil, fmt.Errorf("the repository host %s is on a private or internal network, and only an administrator may clone from one", host)
		}
	}
	addr := ips[0].String()
	if ips[0].To4() == nil {
		addr = "[" + addr + "]"
	}
	return []string{"-c", "http.curloptResolve=" + host + ":" + port + ":" + addr, "-c", "http.followRedirects=false"}, nil
}
