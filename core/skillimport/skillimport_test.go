package skillimport

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
)

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// The frontmatter forms skills are written in all read the same way.
func TestTheFrontmatterIsReadInEveryFormSkillsUse(t *testing.T) {
	for _, c := range []struct{ name, text, desc string }{
		{"plain", "---\nname: pdf\ndescription: Use when a PDF is involved.\n---\nbody", "Use when a PDF is involved."},
		{"a colon in the value", "---\nname: pdf\ndescription: Use for forms: filling and reading.\n---\nbody", "Use for forms: filling and reading."},
		{"double quoted", "---\nname: pdf\ndescription: \"Says \\\"hi\\\"\"\n---\nbody", `Says "hi"`},
		{"single quoted", "---\nname: pdf\ndescription: 'It''s here'\n---\nbody", "It's here"},
		{"folded", "---\nname: pdf\ndescription: >\n  Use when\n  a PDF is involved.\n---\nbody", "Use when a PDF is involved."},
		{"literal", "---\nname: pdf\ndescription: |\n  line one\n  line two\n---\nbody", "line one\nline two"},
		{"carried on", "---\nname: pdf\ndescription: Use when\n  a PDF is involved.\n---\nbody", "Use when a PDF is involved."},
		{"CRLF and a BOM", "\ufeff---\r\nname: pdf\r\ndescription: Use when a PDF is involved.\r\n---\r\nbody", "Use when a PDF is involved."},
	} {
		skills, _, err := Read([]byte(c.text))
		if err != nil || len(skills) != 1 {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		s := skills[0]
		if s.Name != "pdf" || s.Description != c.desc || s.Instructions != "body" {
			t.Errorf("%s: name %q description %q body %q", c.name, s.Name, s.Description, s.Instructions)
		}
	}
}

// What is left out of the frontmatter is said, and a SKILL.md that cannot
// stand as a skill is refused with the reason.
func TestWhatASkillLeavesOutIsSaid(t *testing.T) {
	skills, _, err := Read([]byte("---\nname: pdf\ndescription: d\nlicense: see LICENSE.txt\nallowed-tools: Read, Bash\nmetadata:\n  version: 2\n---\n# Body\n"))
	if err != nil {
		t.Fatal(err)
	}
	notes := strings.Join(skills[0].Notes, "\n")
	for _, want := range []string{"allowed-tools was left out: it names Claude's own tools", "license was left out", "metadata was left out"} {
		if !strings.Contains(notes, want) {
			t.Errorf("notes do not say %q:\n%s", want, notes)
		}
	}
	for _, c := range []struct{ text, want string }{
		{"# no frontmatter", "no frontmatter"},
		{"---\ndescription: d\n---\nb", "does not name the skill"},
		{"---\nname: x\n---\nb", "does not say what the skill is for"},
		{"---\nname: x\ndescription: d\nb", "no frontmatter"},
	} {
		if _, _, err := Read([]byte(c.text)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: error %v, want one saying %q", c.text, err, c.want)
		}
	}
	if Sniff([]byte(`{"bundle":"x"}`)) || Sniff([]byte("# just markdown")) || !Sniff([]byte("---\nname: a\ndescription: b\n---\n")) {
		t.Error("Sniff misjudged what is a skill")
	}
}

// A zip of a repository of skills brings each skill with its own files, and
// leaves out what no skill means to carry, saying so where it matters.
func TestAZipOfSkillsBringsEachWithItsFiles(t *testing.T) {
	big := strings.Repeat("x", MaxFileBytes+1)
	data := zipOf(t, map[string]string{
		"skills-main/README.md":               "not a skill's",
		"skills-main/pdf/SKILL.md":            "---\nname: pdf\ndescription: PDFs.\n---\nSee reference/forms.md.",
		"skills-main/pdf/reference/forms.md":  "# Forms",
		"skills-main/pdf/scripts/fill.py":     "print(1)",
		"skills-main/pdf/logo.png":            "\x89PNG\x00\x00",
		"skills-main/pdf/huge.txt":            big,
		"skills-main/pdf/.DS_Store":           "junk",
		"__MACOSX/skills-main/pdf/._SKILL.md": "junk",
		"skills-main/docx/SKILL.md":           "---\nname: docx\ndescription: Word.\n---\nWord body",
		"skills-main/docx/ooxml.md":           "# OOXML",
		"skills-main/docx/inner/SKILL.md":     "---\nname: inner\ndescription: Nested.\n---\nInner body",
		"skills-main/docx/inner/notes.md":     "inner's",
		"skills-main/broken/SKILL.md":         "no frontmatter",
		"skills-main/pdf/../../escape.md":     "out",
	})
	skills, notes, err := Read(data)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]Skill{}
	for _, s := range skills {
		byName[s.Name] = s
	}
	paths := func(s Skill) string {
		var out []string
		for _, f := range s.Files {
			out = append(out, f.Path)
		}
		return strings.Join(out, ",")
	}
	if got := paths(byName["pdf"]); got != "reference/forms.md,scripts/fill.py" {
		t.Errorf("pdf carries %q", got)
	}
	if got := paths(byName["docx"]); got != "ooxml.md" {
		t.Errorf("docx carries %q; a nested skill's files are its own", got)
	}
	if got := paths(byName["inner"]); got != "notes.md" || byName["inner"].Instructions != "Inner body" {
		t.Errorf("inner carries %q", got)
	}
	pdfNotes := strings.Join(byName["pdf"].Notes, "\n")
	for _, want := range []string{"logo.png was left out: it is not a text file", "huge.txt was left out: larger than 256 KB"} {
		if !strings.Contains(pdfNotes, want) {
			t.Errorf("pdf notes do not say %q:\n%s", want, pdfNotes)
		}
	}
	all := strings.Join(notes, "\n")
	if !strings.Contains(all, "broken: left out") || !strings.Contains(all, "refused paths") {
		t.Errorf("zip notes: %s", all)
	}
	// Sent from a browser as a data: URL, it reads the same.
	url := "data:application/zip;base64," + base64.StdEncoding.EncodeToString(data)
	if again, _, err := Read([]byte(url)); err != nil || len(again) != len(skills) || !Sniff([]byte(url)) {
		t.Errorf("the data: URL form read %d skills: %v", len(again), err)
	}
}

// The limits on one skill's files hold.
func TestASkillsFilesAreCapped(t *testing.T) {
	files := map[string]string{"s/SKILL.md": "---\nname: s\ndescription: d\n---\nb"}
	for i := 0; i < MaxFiles+3; i++ {
		files[fmt.Sprintf("s/f%03d.md", i)] = "x"
	}
	skills, _, err := Read(zipOf(t, files))
	if err != nil || len(skills[0].Files) != MaxFiles {
		t.Fatalf("kept %d files, want %d: %v", len(skills[0].Files), MaxFiles, err)
	}
	if !strings.Contains(strings.Join(skills[0].Notes, "\n"), "at most 64 files") {
		t.Error("the files past the cap were not said")
	}
	files = map[string]string{"s/SKILL.md": "---\nname: s\ndescription: d\n---\nb"}
	chunk := strings.Repeat("y", MaxFileBytes-10)
	for i := 0; i < 10; i++ {
		files[fmt.Sprintf("s/part%d.txt", i)] = chunk
	}
	skills, _, _ = Read(zipOf(t, files))
	total := 0
	for _, f := range skills[0].Files {
		total += len(f.Body)
	}
	if total > MaxTotalBytes || !strings.Contains(strings.Join(skills[0].Notes, "\n"), "would pass 2 MB") {
		t.Errorf("kept %d bytes in all; notes %v", total, skills[0].Notes)
	}
	if _, _, err := Read(zipOf(t, map[string]string{"a.md": "no skill here"})); err == nil || !strings.Contains(err.Error(), "no SKILL.md") {
		t.Errorf("a zip with no skill: %v", err)
	}
}

type mapStore map[string]any

func (m mapStore) Get(table, key string, out interface{}) bool {
	v, ok := m[table+"/"+key]
	if ok {
		*(out.(*[]File)) = v.([]File)
	}
	return ok
}
func (m mapStore) Set(table, key string, v interface{}) { m[table+"/"+key] = v }
func (m mapStore) Unset(table, key string)              { delete(m, table+"/"+key) }

// Files are kept in path order, found as written or with ./, listed with
// sizes, and the scripts among them are named.
func TestKeptFilesAreFoundListedAndDropped(t *testing.T) {
	st := mapStore{}
	Save(st, "u:s", []File{{Path: "scripts/fill.py", Body: "x"}, {Path: "reference/a.md", Body: strings.Repeat("y", 2048)}})
	files := Load(st, "u:s")
	if len(files) != 2 || files[0].Path != "reference/a.md" {
		t.Fatalf("loaded %v", files)
	}
	if f, ok := Find(files, "./reference/a.md"); !ok || f.Path != "reference/a.md" {
		t.Error("a ./ path was not found")
	}
	if _, ok := Find(files, "reference/missing.md"); ok {
		t.Error("a missing path was found")
	}
	if l := Listing(files); l != "- reference/a.md (2 KB)\n- scripts/fill.py (1 bytes)" {
		t.Errorf("listing %q", l)
	}
	if s := Scripts(files); len(s) != 1 || s[0] != "scripts/fill.py" {
		t.Errorf("scripts %v", s)
	}
	Drop(st, "u:s")
	if Load(st, "u:s") != nil {
		t.Error("dropped files still load")
	}
	Save(st, "u:t", []File{{Path: "a", Body: "b"}})
	Save(st, "u:t", nil)
	if _, kept := st["skill_files/u:t"]; kept || Load(st, "u:t") != nil {
		t.Error("saving no files left an entry behind")
	}
}
