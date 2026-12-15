// Package skillimport reads skills written in the Claude skill format (a
// folder holding SKILL.md, a short frontmatter block and a markdown body, and
// any reference files beside it) and keeps the text files a skill carries.
//
// It knows nothing of gohort's skill record: Read turns a SKILL.md, or a zip
// of one or more skill folders, into plain Skills, and core makes those into
// skill records through the ordinary import. The files a skill carries live
// apart from the record (Load, Save, Drop), because every one of a person's
// skills is read on every turn to list them, and the files are read only when
// one is asked for.
//
// Only the standard library: an import reads files a stranger wrote, and the
// frontmatter is simple enough to read by hand.
package skillimport

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"unicode/utf8"
)

// The limits on what one import may bring in. A zip says how big its files
// are before they are read, and is read no further than these allow, so an
// archive that unpacks to far more than it weighs is refused cheaply.
const (
	MaxFiles      = 64        // files kept per skill, SKILL.md not counted
	MaxFileBytes  = 256 << 10 // one file
	MaxTotalBytes = 2 << 20   // every file of one skill together
	maxSkills     = 100       // skills in one zip
	maxEntries    = 5000      // entries in one zip, directories included
	maxZipBytes   = 32 << 20  // everything read from one zip
	maxBodyBytes  = 256 << 10 // a SKILL.md
)

// File is one text file a skill carries, at its path inside the skill's
// folder ("reference/forms.md").
type File struct {
	Path string `json:"path"`
	Body string `json:"body"`
}

// Skill is one skill read from the Claude format.
type Skill struct {
	Name         string
	Description  string
	Instructions string
	Files        []File
	// Notes say what was left out of this skill and why, in the reader's
	// terms, for the import preview.
	Notes []string
}

// Sniff reports whether data looks like a skill in the Claude format: a zip,
// or a SKILL.md's text (frontmatter naming the skill). A data: URL, which a
// browser makes of a binary upload, is looked through.
func Sniff(data []byte) bool {
	data = dataURL(data)
	if isZip(data) {
		return true
	}
	fields, _, ok := frontmatter(string(data))
	return ok && fields["name"] != "" && fields["description"] != ""
}

// Read turns a SKILL.md or a zip of skill folders into skills. An error means
// nothing could be read; a skill that could not be is left out, with a note
// in Notes saying why, and the rest come through.
func Read(data []byte) (skills []Skill, notes []string, err error) {
	data = dataURL(data)
	if isZip(data) {
		return readZip(data)
	}
	s, err := fromMarkdown(string(data), "")
	if err != nil {
		return nil, nil, err
	}
	return []Skill{s}, nil, nil
}

// dataURL returns the bytes a base64 data: URL holds, or data unchanged.
func dataURL(data []byte) []byte {
	t := bytes.TrimSpace(data)
	if !bytes.HasPrefix(t, []byte("data:")) {
		return data
	}
	i := bytes.Index(t, []byte(";base64,"))
	if i < 0 || i > 200 {
		return data
	}
	out, err := base64.StdEncoding.DecodeString(string(t[i+len(";base64,"):]))
	if err != nil {
		return data
	}
	return out
}

func isZip(data []byte) bool { return bytes.HasPrefix(data, []byte("PK\x03\x04")) }

// fromMarkdown reads one SKILL.md. folder names the skill when its
// frontmatter does not (a zip's folder); "" for a bare file.
func fromMarkdown(text, folder string) (Skill, error) {
	if len(text) > maxBodyBytes {
		return Skill{}, fmt.Errorf("SKILL.md is larger than %d KB", maxBodyBytes>>10)
	}
	if !utf8.ValidString(text) {
		return Skill{}, fmt.Errorf("SKILL.md is not text")
	}
	fields, body, ok := frontmatter(text)
	if !ok {
		return Skill{}, fmt.Errorf("SKILL.md has no frontmatter: it should open with --- and name the skill and say what it is for")
	}
	s := Skill{Name: fields["name"], Description: fields["description"], Instructions: strings.TrimSpace(body)}
	if s.Name == "" {
		if folder == "" {
			return Skill{}, fmt.Errorf("SKILL.md does not name the skill (name: in its frontmatter)")
		}
		s.Name = folder
		s.Notes = append(s.Notes, "named after its folder, as its SKILL.md gives no name")
	}
	if s.Description == "" {
		return Skill{}, fmt.Errorf("%s: SKILL.md does not say what the skill is for (description: in its frontmatter), which is how an agent knows when to read it", s.Name)
	}
	var dropped []string
	for k := range fields {
		if k != "name" && k != "description" {
			dropped = append(dropped, k)
		}
	}
	sort.Strings(dropped)
	for _, k := range dropped {
		if k == "allowed-tools" {
			s.Notes = append(s.Notes, "allowed-tools was left out: it names Claude's own tools, which are not gohort's")
			continue
		}
		s.Notes = append(s.Notes, k+" was left out of the frontmatter")
	}
	return s, nil
}

// frontmatter splits a SKILL.md into its frontmatter's top-level keys and its
// body. Read by hand, for the forms skills use: plain, quoted, and folded (>)
// or literal (|) values, a plain value carried onto indented lines, and
// nested keys (metadata), which are kept as present but not read.
func frontmatter(text string) (map[string]string, string, bool) {
	text = strings.TrimPrefix(text, "\ufeff")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return nil, "", false
	}
	rest := text[len("---\n"):]
	end := -1
	for i, off := 0, 0; ; i++ {
		nl := strings.IndexByte(rest[off:], '\n')
		line := rest[off:]
		if nl >= 0 {
			line = rest[off : off+nl]
		}
		if strings.TrimRight(line, " \t") == "---" {
			end = off
			break
		}
		if nl < 0 {
			break
		}
		off += nl + 1
	}
	if end < 0 {
		return nil, "", false
	}
	head, body := rest[:end], ""
	if after := rest[end:]; strings.Contains(after, "\n") {
		body = after[strings.IndexByte(after, '\n')+1:]
	}
	fields := map[string]string{}
	lines := strings.Split(head, "\n")
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") || line[0] == ' ' || line[0] == '\t' {
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(line[:colon]))
		first := strings.TrimSpace(line[colon+1:])
		var more []string
		for i+1 < len(lines) && (lines[i+1] == "" || lines[i+1][0] == ' ' || lines[i+1][0] == '\t') {
			i++
			more = append(more, lines[i])
		}
		fields[key] = scalar(first, more)
	}
	return fields, body, true
}

// scalar is a frontmatter value: first is what follows the key's colon, more
// the indented lines under it.
func scalar(first string, more []string) string {
	trimmed := func() []string {
		var out []string
		for _, l := range more {
			out = append(out, strings.TrimSpace(l))
		}
		return out
	}
	switch {
	case strings.HasPrefix(first, "|"):
		return strings.TrimSpace(strings.Join(dedent(more), "\n"))
	case strings.HasPrefix(first, ">"):
		return fold(trimmed())
	case strings.HasPrefix(first, `"`):
		v := fold(append([]string{first}, trimmed()...))
		v = strings.TrimSuffix(strings.TrimPrefix(v, `"`), `"`)
		return strings.NewReplacer(`\"`, `"`, `\\`, `\`, `\n`, "\n", `\t`, "\t").Replace(v)
	case strings.HasPrefix(first, "'"):
		v := fold(append([]string{first}, trimmed()...))
		v = strings.TrimSuffix(strings.TrimPrefix(v, "'"), "'")
		return strings.ReplaceAll(v, "''", "'")
	}
	if first == "" {
		// A nested map (metadata:) or a value on the lines below.
		for _, l := range more {
			if t := strings.TrimSpace(l); t != "" && strings.Contains(t, ": ") {
				return "(nested)"
			}
		}
	}
	return fold(append([]string{first}, trimmed()...))
}

// fold joins lines the way a folded value reads: one space between lines, a
// blank line kept as a paragraph break.
func fold(lines []string) string {
	var b strings.Builder
	gap := false
	for _, l := range lines {
		if l == "" {
			gap = b.Len() > 0
			continue
		}
		switch {
		case gap:
			b.WriteString("\n\n")
		case b.Len() > 0:
			b.WriteByte(' ')
		}
		gap = false
		b.WriteString(l)
	}
	return b.String()
}

// dedent removes the indentation every non-blank line shares.
func dedent(lines []string) []string {
	min := -1
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		n := len(l) - len(strings.TrimLeft(l, " \t"))
		if min < 0 || n < min {
			min = n
		}
	}
	out := make([]string, len(lines))
	for i, l := range lines {
		if len(l) >= min && min > 0 {
			l = l[min:]
		}
		out[i] = strings.TrimRight(l, " \t")
	}
	return out
}

// readZip reads every skill folder in a zip: each folder holding a SKILL.md
// is a skill, and every file under it (below any skill folder nested inside
// it) is that skill's.
func readZip(data []byte) ([]Skill, []string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, nil, fmt.Errorf("not a zip that can be read: %v", err)
	}
	if len(zr.File) > maxEntries {
		return nil, nil, fmt.Errorf("the zip holds %d entries; at most %d are read", len(zr.File), maxEntries)
	}
	var notes []string
	budget := int64(maxZipBytes)
	read := func(f *zip.File, limit int64) (string, error) {
		if int64(f.UncompressedSize64) > limit || int64(f.UncompressedSize64) > budget {
			return "", fmt.Errorf("too large")
		}
		rc, err := f.Open()
		if err != nil {
			return "", err
		}
		defer rc.Close()
		b, err := io.ReadAll(io.LimitReader(rc, limit+1))
		if err != nil {
			return "", err
		}
		if int64(len(b)) > limit {
			return "", fmt.Errorf("too large")
		}
		budget -= int64(len(b))
		return string(b), nil
	}
	// The skill folders, deepest first, so a file goes to the nearest.
	var roots []string
	byRoot := map[string]*zip.File{}
	for _, f := range zr.File {
		name, ok := cleanPath(f.Name)
		if !ok || f.FileInfo().IsDir() || skipped(name) {
			continue
		}
		if strings.EqualFold(path.Base(name), "SKILL.md") {
			root := path.Dir(name)
			if root == "." {
				root = ""
			}
			if _, dup := byRoot[root]; !dup {
				roots = append(roots, root)
				byRoot[root] = f
			}
		}
	}
	if len(roots) == 0 {
		return nil, nil, fmt.Errorf("the zip holds no SKILL.md, which is what makes a folder a skill")
	}
	if len(roots) > maxSkills {
		return nil, nil, fmt.Errorf("the zip holds %d skills; at most %d are read at once", len(roots), maxSkills)
	}
	sort.Slice(roots, func(i, j int) bool {
		di, dj := strings.Count(roots[i], "/"), strings.Count(roots[j], "/")
		if roots[i] == "" || roots[j] == "" {
			return roots[j] == ""
		}
		if di != dj {
			return di > dj
		}
		return roots[i] < roots[j]
	})
	under := func(name, root string) bool { return root == "" || strings.HasPrefix(name, root+"/") }
	skills := map[string]*Skill{}
	sizes := map[string]int{}
	for _, root := range roots {
		text, err := read(byRoot[root], maxBodyBytes)
		if err != nil {
			notes = append(notes, fmt.Sprintf("%s: left out, its SKILL.md is %v", label(root), err))
			continue
		}
		folder := ""
		if root != "" {
			folder = path.Base(root)
		}
		s, err := fromMarkdown(text, folder)
		if err != nil {
			notes = append(notes, fmt.Sprintf("%s: left out, %v", label(root), err))
			continue
		}
		skills[root] = &s
	}
	var refused []string
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		name, ok := cleanPath(f.Name)
		if !ok {
			refused = append(refused, f.Name)
			continue
		}
		if skipped(name) {
			continue
		}
		var root string
		found := false
		for _, r := range roots {
			if under(name, r) {
				root, found = r, true
				break
			}
		}
		if !found || byRoot[root] == f {
			continue
		}
		s := skills[root]
		if s == nil {
			continue
		}
		rel := name
		if root != "" {
			rel = strings.TrimPrefix(name, root+"/")
		}
		switch {
		case len(s.Files) >= MaxFiles:
			s.Notes = append(s.Notes, rel+" was left out: a skill keeps at most "+fmt.Sprint(MaxFiles)+" files")
			continue
		case int(f.UncompressedSize64) > MaxFileBytes:
			s.Notes = append(s.Notes, fmt.Sprintf("%s was left out: larger than %d KB", rel, MaxFileBytes>>10))
			continue
		case sizes[root]+int(f.UncompressedSize64) > MaxTotalBytes:
			s.Notes = append(s.Notes, fmt.Sprintf("%s was left out: the skill's files would pass %d MB", rel, MaxTotalBytes>>20))
			continue
		}
		body, err := read(f, MaxFileBytes)
		if err != nil {
			s.Notes = append(s.Notes, rel+" was left out: "+err.Error())
			continue
		}
		if !isText(body) {
			s.Notes = append(s.Notes, rel+" was left out: it is not a text file")
			continue
		}
		sizes[root] += len(body)
		s.Files = append(s.Files, File{Path: rel, Body: body})
	}
	if len(refused) > 0 {
		notes = append(notes, "refused paths that leave their folder: "+strings.Join(refused, ", "))
	}
	var out []Skill
	for i := len(roots) - 1; i >= 0; i-- {
		if s := skills[roots[i]]; s != nil {
			sort.Slice(s.Files, func(a, b int) bool { return s.Files[a].Path < s.Files[b].Path })
			out = append(out, *s)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	if len(out) == 0 {
		return nil, notes, fmt.Errorf("no skill in the zip could be read: %s", strings.Join(notes, "; "))
	}
	return out, notes, nil
}

func label(root string) string {
	if root == "" {
		return "SKILL.md"
	}
	return root
}

// cleanPath is a zip entry's path, or false when it is one that would leave
// its folder: absolute, climbing with .., or written with backslashes.
func cleanPath(name string) (string, bool) {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, `\`) {
		return "", false
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return "", false
		}
	}
	return path.Clean(name), true
}

// skipped is a file no skill means to carry: macOS's resource forks and any
// hidden file or folder.
func skipped(name string) bool {
	for _, seg := range strings.Split(name, "/") {
		if strings.HasPrefix(seg, ".") || seg == "__MACOSX" {
			return true
		}
	}
	return false
}

// isText reports whether a file is one an agent can read: UTF-8 with no NUL.
func isText(s string) bool { return utf8.ValidString(s) && !strings.ContainsRune(s, 0) }

// Store is the part of a database the files are kept in.
type Store interface {
	Get(table, key string, output interface{}) bool
	Set(table, key string, value interface{})
	Unset(table, key string)
}

const filesTable = "skill_files"

// Load returns the files kept under key, in path order; nil when there are
// none.
func Load(st Store, key string) []File {
	if st == nil || key == "" {
		return nil
	}
	var files []File
	if !st.Get(filesTable, key, &files) {
		return nil
	}
	return files
}

// Save keeps files under key, replacing any kept there; no files removes
// them.
func Save(st Store, key string, files []File) {
	if st == nil || key == "" {
		return
	}
	if len(files) == 0 {
		st.Unset(filesTable, key)
		return
	}
	sorted := append([]File(nil), files...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	st.Set(filesTable, key, sorted)
}

// Drop removes the files kept under key.
func Drop(st Store, key string) {
	if st != nil && key != "" {
		st.Unset(filesTable, key)
	}
}

// Find returns the file at p, matched as written or once cleaned ("./a.md").
func Find(files []File, p string) (File, bool) {
	p = strings.TrimSpace(p)
	clean := path.Clean(strings.TrimPrefix(p, "./"))
	for _, f := range files {
		if f.Path == p || f.Path == clean {
			return f, true
		}
	}
	return File{}, false
}

// Listing names each file with its size, one per line, for an agent.
func Listing(files []File) string {
	var b strings.Builder
	for _, f := range files {
		fmt.Fprintf(&b, "- %s (%s)\n", f.Path, size(len(f.Body)))
	}
	return strings.TrimRight(b.String(), "\n")
}

// Scripts are the files an agent would be told to run: by folder or by
// extension.
func Scripts(files []File) []string {
	var out []string
	for _, f := range files {
		ext := strings.ToLower(path.Ext(f.Path))
		if strings.HasPrefix(f.Path, "scripts/") || ext == ".py" || ext == ".sh" || ext == ".js" || ext == ".ts" || ext == ".rb" || ext == ".pl" {
			out = append(out, f.Path)
		}
	}
	return out
}

func size(n int) string {
	if n < 1024 {
		return fmt.Sprintf("%d bytes", n)
	}
	return fmt.Sprintf("%d KB", (n+1023)/1024)
}
