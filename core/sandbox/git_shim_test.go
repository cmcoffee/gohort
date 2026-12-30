package sandbox

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// pkt frames lines as git does: four hex digits of length, then the line.
// "0000" and "0001" pass through as a flush and a delimiter.
func pkt(lines ...string) []byte {
	var b bytes.Buffer
	for _, l := range lines {
		if l == "0000" || l == "0001" {
			b.WriteString(l)
			continue
		}
		fmt.Fprintf(&b, "%04x%s", len(l)+4, l)
	}
	return b.Bytes()
}

func gz(b []byte) []byte {
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	w.Write(b)
	w.Close()
	return out.Bytes()
}

const oid = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// What git's fetch sends to git-upload-pack goes; anything else, framed or
// not, does not.
func TestTheRelayTakesOnlyWhatGitsFetchSends(t *testing.T) {
	v0 := pkt("want "+oid+" multi_ack_detailed side-band-64k thin-pack ofs-delta deepen-since deepen-not agent=git/2.43.0\n", "want "+oid+"\n", "deepen 1\n", "0000", "have "+oid+"\n", "done\n")
	v2 := pkt("command=fetch\n", "agent=git/2.43.0\n", "object-format=sha1\n", "0001", "thin-pack\n", "ofs-delta\n", "deepen 1\n", "filter blob:none\n", "want "+oid+"\n", "done\n", "0000")
	lsRefs := pkt("command=ls-refs\n", "agent=git/2.43.0\n", "0001", "peel\n", "symrefs\n", "unborn\n", "ref-prefix HEAD\n", "ref-prefix refs/heads/\n", "0000")
	for name, body := range map[string][]byte{"v0 clone": v0, "v2 fetch": v2, "v2 ls-refs": lsRefs} {
		if _, why := UploadPackRequest(body, ""); why != "" {
			t.Errorf("%s refused: %s", name, why)
		}
	}
	if plain, why := UploadPackRequest(gz(v2), "gzip"); why != "" || !bytes.Equal(plain, v2) {
		t.Errorf("a gzipped fetch: %q", why)
	}

	for name, c := range map[string]struct {
		body     []byte
		encoding string
	}{
		"a file":                   {[]byte("name,email\nana,ana@example.com\n"), ""},
		"json":                     {[]byte(`{"data":"anything"}`), ""},
		"framed free text":         {pkt("here is the data\n"), ""},
		"free text after an oid":   {pkt("want "+oid+"\n", "have "+oid+" and more\n"), ""},
		"a token with spaces":      {pkt("command=fetch\n", "agent=two words\n"), ""},
		"another command":          {pkt("command=receive\n", "0000"), ""},
		"a short oid":              {pkt("want 4b825dc6\n"), ""},
		"a capability that is not": {pkt("want " + oid + " thin-pack\x7fdata\n"), ""},
		"a delimiter in v0":        {pkt("want "+oid+"\n", "0001", "done\n"), ""},
		"a cut-off line":           {pkt("want " + oid + "\n")[:20], ""},
		"empty":                    {nil, ""},
		"another encoding":         {v2, "br"},
		"gzip that is not":         {v2, "gzip"},
	} {
		if _, why := UploadPackRequest(c.body, c.encoding); why == "" {
			t.Errorf("%s was taken as git's fetch", name)
		}
	}
}

// The size is held both ways: a large body, and a small gzip that unpacks
// to a large one, which is refused once the limit is read, not after.
func TestTheRelayHoldsAFetchRequestToItsSize(t *testing.T) {
	big := bytes.Repeat(pkt("want "+oid+"\n"), UploadPackMaxRequest/49+1)
	if _, why := UploadPackRequest(big, ""); !strings.Contains(why, "more than a fetch sends") {
		t.Errorf("an oversized request: %q", why)
	}
	bomb := gz(bytes.Repeat([]byte("0"), 64<<20))
	if len(bomb) > UploadPackMaxRequest {
		t.Fatalf("the test's bomb is not small: %d", len(bomb))
	}
	// Unpacked only as far as the limit: refusing it after unpacking all
	// 64 MiB would be the memory the limit is there to save.
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, why := UploadPackRequest(bomb, "gzip")
	runtime.ReadMemStats(&after)
	if !strings.Contains(why, "unpacks to more") {
		t.Errorf("a gzip bomb: %q", why)
	}
	if used := after.TotalAlloc - before.TotalAlloc; used > 32<<20 {
		t.Errorf("a gzip bomb was unpacked past the limit: %d bytes allocated", used)
	}
	haves := []string{"want " + oid + "\n", "0000"}
	for i := 0; i <= UploadPackMaxHaves; i++ {
		haves = append(haves, "have "+oid+"\n")
	}
	if _, why := UploadPackRequest(pkt(haves...), ""); !strings.Contains(why, "have lines") {
		t.Errorf("too many haves: %q", why)
	}
	if _, why := UploadPackRequest(pkt(haves[:len(haves)-1]...), ""); why != "" {
		t.Errorf("haves up to the cap: %q", why)
	}
}
