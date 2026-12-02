package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	adrMaxBytes              = 1000
	adrMaxNonBlankLines      = 15
	skillMaxLines            = 300
	acceptanceReadmeMaxLines = 60
	skillsLink               = ".claude/skills"
	skillsLinkTarget         = "../.agents/skills"
)

var lineBudgets = map[string]int{
	"AGENTS.md":      100,
	"README.md":      30,
	"docs/status.md": 150,
}

var requiredDocs = []string{"AGENTS.md", "CLAUDE.md", "README.md", "docs/status.md", openspecConfig}

var adrSections = []string{"Context", "Decision", "Why not the alternative"}

var statusSections = []string{"Next", "Known defects", "Not verified"}

// Go comments point at stable ids, never at document paths, sections or the
// retired decision log.
var forbiddenInComments = []string{"docs/", "SPEC", "§", "decisions.md"}

// Prefixes of stable ids that must resolve to a definition.
var idPrefixes = []string{"INV-", "FR-", "NFR-", "S-"}

// Non-Go files whose text is scanned for id citations.
var textExtensions = map[string]bool{
	".md": true, ".json": true, ".sql": true, ".py": true, ".sh": true,
	".yml": true, ".yaml": true, ".toml": true,
}

type repo struct {
	root     string
	files    []string
	tracked  map[string]bool
	dirs     map[string]bool
	top      map[string]bool
	basename map[string]bool
	cache    map[string]string
	problems []string
}

// Check runs every rule against the tracked files (slash-separated, relative
// to root) and returns the problems found, sorted.
func Check(root string, files []string) []string {
	r := &repo{
		root:     root,
		files:    append([]string(nil), files...),
		tracked:  map[string]bool{},
		dirs:     map[string]bool{},
		top:      map[string]bool{},
		basename: map[string]bool{},
		cache:    map[string]string{},
	}
	sort.Strings(r.files)
	for _, f := range r.files {
		r.tracked[f] = true
		r.top[strings.SplitN(f, "/", 2)[0]] = true
		r.basename[path.Base(f)] = true
		for d := path.Dir(f); d != "."; d = path.Dir(d) {
			r.dirs[d] = true
		}
	}
	r.checkRequired()
	r.checkAllowlist()
	r.checkOpenSpec()
	r.checkBudgets()
	r.checkADRs()
	r.checkSkills()
	r.checkStatus()
	r.checkReferences()
	defs := r.definitions()
	r.checkCitations(defs)
	r.checkGoComments()
	r.checkInvariantCoverage(defs)
	r.checkSkillsLink()
	sort.Strings(r.problems)
	return r.problems
}

func (r *repo) addf(format string, args ...any) {
	r.problems = append(r.problems, fmt.Sprintf(format, args...))
}

func (r *repo) read(name string) string {
	if s, ok := r.cache[name]; ok {
		return s
	}
	b, err := os.ReadFile(filepath.Join(r.root, filepath.FromSlash(name)))
	if err != nil {
		r.addf("%s: %v", name, err)
	}
	r.cache[name] = string(b)
	return string(b)
}

func (r *repo) exists(p string) bool {
	return r.tracked[p] || r.dirs[p]
}

func countLines(s string) int {
	n := strings.Count(s, "\n")
	if s != "" && !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

func countNonBlankLines(s string) int {
	n := 0
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			n++
		}
	}
	return n
}

func (r *repo) markdown() []string {
	var out []string
	for _, f := range r.files {
		if strings.HasSuffix(f, ".md") && allowedMarkdown(f) {
			out = append(out, f)
		}
	}
	return out
}

func (r *repo) checkRequired() {
	for _, f := range requiredDocs {
		if !r.tracked[f] {
			r.addf("%s: required document is missing", f)
		}
	}
	if r.tracked["CLAUDE.md"] && strings.TrimSuffix(r.read("CLAUDE.md"), "\n") != "@AGENTS.md" {
		r.addf("CLAUDE.md: must contain exactly @AGENTS.md")
	}
}

func isADR(p string) bool {
	dir, base := path.Split(p)
	if dir != "docs/decisions/" || !strings.HasSuffix(base, ".md") || len(base) < len("0000-x.md") {
		return false
	}
	for _, c := range base[:4] {
		if c < '0' || c > '9' {
			return false
		}
	}
	if base[4] != '-' {
		return false
	}
	for _, c := range strings.TrimSuffix(base[5:], ".md") {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

func allowedMarkdown(p string) bool {
	switch p {
	case "AGENTS.md", "CLAUDE.md", "README.md", "docs/status.md":
		return true
	}
	if isADR(p) || isCapabilitySpec(p) || isOpenSpecChangeMarkdown(p) || isOpenSpecSchemaMarkdown(p) {
		return true
	}
	if isForbiddenOpenSpecSkill(p) {
		return false
	}
	parts := strings.Split(p, "/")
	switch {
	case len(parts) == 4 && parts[0] == ".agents" && parts[1] == "skills" && parts[3] == "SKILL.md":
		return true
	case len(parts) == 5 && parts[0] == ".agents" && parts[1] == "skills" && parts[3] == "references":
		return true
	case len(parts) == 3 && parts[0] == "acceptance" && parts[2] == "README.md":
		return true
	}
	return false
}

func (r *repo) checkAllowlist() {
	for _, f := range r.files {
		if f == "docs/SPEC.md" {
			r.addf("docs/SPEC.md: removed; desired state lives under openspec/specs/<capability>/spec.md")
			continue
		}
		if f == openspecArchive || strings.HasPrefix(f, openspecArchive+"/") {
			continue
		}
		if isForbiddenOpenSpecSkill(f) {
			r.addf("%s: OpenSpec skills are forbidden", f)
			continue
		}
		if strings.HasSuffix(f, ".md") && !allowedMarkdown(f) {
			r.addf("%s: Markdown outside the allowed tree (AGENTS.md lists it); fold it into an allowed document or delete it", f)
		}
	}
}

func (r *repo) checkBudgets() {
	for f, max := range lineBudgets {
		if r.tracked[f] {
			if n := countLines(r.read(f)); n > max {
				r.addf("%s: %d lines, budget %d", f, n, max)
			}
		}
	}
	for _, f := range r.markdown() {
		if isADR(f) {
			text := r.read(f)
			if n := len(text); n > adrMaxBytes {
				r.addf("%s: %d bytes, budget %d", f, n, adrMaxBytes)
			}
			if n := countNonBlankLines(text); n > adrMaxNonBlankLines {
				r.addf("%s: %d non-blank lines, budget %d", f, n, adrMaxNonBlankLines)
			}
			continue
		}
		max := 0
		switch {
		case strings.HasSuffix(f, "/SKILL.md"):
			max = skillMaxLines
		case strings.HasPrefix(f, "acceptance/"):
			max = acceptanceReadmeMaxLines
		}
		if max > 0 {
			if n := countLines(r.read(f)); n > max {
				r.addf("%s: %d lines, budget %d", f, n, max)
			}
		}
	}
}

// adrNumbers maps each ADR number to its file.
func (r *repo) adrNumbers() map[string]string {
	out := map[string]string{}
	for _, f := range r.files {
		if isADR(f) {
			n := path.Base(f)[:4]
			if prev, dup := out[n]; dup {
				r.addf("%s: ADR number %s is also used by %s", f, n, prev)
			}
			out[n] = f
		}
	}
	return out
}

func (r *repo) checkADRs() {
	for _, f := range r.files {
		if !isADR(f) {
			continue
		}
		lines := unfenced(r.read(f))
		var got []string
		var starts []int
		for i, l := range lines {
			if strings.HasPrefix(l, "## ") {
				got = append(got, strings.TrimSpace(l[3:]))
				starts = append(starts, i)
			} else if strings.HasPrefix(l, "### ") {
				r.addf("%s: subsection %q; keep only sections %s", f, strings.TrimSpace(l[4:]), strings.Join(adrSections, ", "))
			}
		}
		if strings.Join(got, "\n") != strings.Join(adrSections, "\n") {
			r.addf("%s: sections %q, want exactly %q", f, got, adrSections)
			continue
		}
		for idx, h := range got {
			end := len(lines)
			if idx+1 < len(starts) {
				end = starts[idx+1]
			}
			nonBlank := 0
			for _, l := range lines[starts[idx]+1 : end] {
				if strings.TrimSpace(l) != "" {
					nonBlank++
				}
				if containsWordFold(l, "tbd") {
					r.addf("%s: section ## %s contains placeholder TBD", f, h)
				}
			}
			if nonBlank == 0 {
				r.addf("%s: section ## %s is empty", f, h)
			}
		}
	}
}

func (r *repo) checkSkills() {
	for _, f := range r.files {
		parts := strings.Split(f, "/")
		if len(parts) != 4 || parts[0] != ".agents" || parts[1] != "skills" || parts[3] != "SKILL.md" {
			continue
		}
		text := r.read(f)
		if !strings.HasPrefix(text, "---\n") {
			r.addf("%s: must start with --- frontmatter", f)
			continue
		}
		front, _, ok := strings.Cut(text[4:], "\n---\n")
		if !ok {
			r.addf("%s: unterminated frontmatter", f)
			continue
		}
		keys := map[string]string{}
		for _, l := range strings.Split(front, "\n") {
			k, v, err := frontmatterLine(l)
			if err != "" {
				r.addf("%s: frontmatter line %q: %s", f, l, err)
				continue
			}
			if _, dup := keys[k]; dup {
				r.addf("%s: frontmatter key %q appears twice", f, k)
			}
			keys[k] = v
		}
		if len(keys) != 2 || keys["name"] == "" || keys["description"] == "" {
			r.addf("%s: frontmatter must hold exactly name and description", f)
		}
		if keys["name"] != parts[2] {
			r.addf("%s: name %q must equal the directory name %q", f, keys["name"], parts[2])
		}
		if !strings.HasPrefix(keys["description"], "Use when ") {
			r.addf("%s: description must start \"Use when \"", f)
		}
	}
}

// frontmatterLine parses one "key: value" line of skill frontmatter under the
// YAML rules a skill loader applies, and returns the problem, if any. Only the
// flat subset skills need is accepted: an unindented key, then a plain,
// single-quoted or double-quoted scalar on the same line. A plain scalar
// containing ": " or " #", or opening with an indicator, does not parse as one
// string in YAML, so the loader would drop the skill or read a different value.
func frontmatterLine(l string) (key, value, problem string) {
	k, v, ok := strings.Cut(l, ":")
	if !ok {
		return "", "", "not key: value"
	}
	if k == "" || strings.TrimSpace(k) != k {
		return "", "", "key must be unindented and non-empty"
	}
	for _, c := range k {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' && c != '-' {
			return "", "", "key must be lowercase letters, digits, - or _"
		}
	}
	if v != "" && v[0] != ' ' {
		return "", "", "a space must follow the key's colon"
	}
	v = strings.TrimSpace(v)
	if strings.ContainsRune(v, '\t') {
		return "", "", "tab in value"
	}
	switch {
	case v == "":
		return k, "", ""
	case v[0] == '"':
		inner := v[1:]
		if len(v) < 2 || !strings.HasSuffix(inner, `"`) {
			return "", "", "unterminated double-quoted value"
		}
		inner = strings.TrimSuffix(inner, `"`)
		if strings.ContainsAny(inner, "\"\\") {
			return "", "", "double-quoted value may not contain quotes or backslashes"
		}
		return k, inner, ""
	case v[0] == '\'':
		inner := v[1:]
		if len(v) < 2 || !strings.HasSuffix(inner, "'") {
			return "", "", "unterminated single-quoted value"
		}
		inner = strings.TrimSuffix(inner, "'")
		if strings.Contains(strings.ReplaceAll(inner, "''", ""), "'") {
			return "", "", "a quote inside a single-quoted value must be doubled"
		}
		return k, strings.ReplaceAll(inner, "''", "'"), ""
	case strings.ContainsRune("-?:,[]{}#&*!|>%@`", rune(v[0])):
		return "", "", "plain value starts with a YAML indicator; quote it"
	case strings.Contains(v, ": ") || strings.HasSuffix(v, ":"):
		return "", "", "plain value contains \": \"; quote it or use a comma"
	case strings.Contains(v, " #"):
		return "", "", "plain value contains \" #\", which starts a YAML comment; quote it"
	}
	return k, v, ""
}

func (r *repo) checkStatus() {
	if !r.tracked["docs/status.md"] {
		return
	}
	var got []string
	for _, l := range unfenced(r.read("docs/status.md")) {
		if strings.HasPrefix(l, "## ") {
			got = append(got, strings.TrimSpace(l[3:]))
		} else if strings.HasPrefix(l, "### ") {
			r.addf("docs/status.md: subsection %q; keep only the sections %s", strings.TrimSpace(l[4:]), strings.Join(statusSections, ", "))
		}
	}
	if strings.Join(got, "\n") != strings.Join(statusSections, "\n") {
		r.addf("docs/status.md: sections %q, want exactly %q", got, statusSections)
	}
}

// unfenced returns the lines of a Markdown text with every fenced block line,
// fences included, blanked, so examples inside a fence never count as
// definitions, headings, references or links. Line numbers are kept.
func unfenced(text string) []string {
	lines := strings.Split(text, "\n")
	var marker byte
	var length int
	for i, l := range lines {
		t := strings.TrimLeft(l, " ")
		n := 0
		if len(l)-len(t) <= 3 && t != "" && (t[0] == '`' || t[0] == '~') {
			for n < len(t) && t[n] == t[0] {
				n++
			}
		}
		if length != 0 {
			lines[i] = ""
			if n >= length && t[0] == marker && strings.TrimSpace(t[n:]) == "" {
				length = 0
			}
		} else if n >= 3 && (t[0] == '~' || !strings.ContainsRune(t[n:], '`')) {
			marker, length = t[0], n
			lines[i] = ""
		}
	}
	return lines
}

// codeSpans returns the inline code spans of a Markdown text, with the line
// each starts on. Fenced blocks are skipped.
func codeSpans(text string) (spans []string, lines []int) {
	for i, l := range unfenced(text) {
		for {
			start := strings.IndexByte(l, '`')
			if start < 0 {
				break
			}
			n := 0
			for start+n < len(l) && l[start+n] == '`' {
				n++
			}
			fence := l[start : start+n]
			rest := l[start+n:]
			end := strings.Index(rest, fence)
			if end < 0 {
				break
			}
			spans = append(spans, strings.TrimSpace(rest[:end]))
			lines = append(lines, i+1)
			l = rest[end+n:]
		}
	}
	return spans, lines
}

// links returns the targets of inline Markdown links and of reference-style
// link definitions ("[label]: target"), with their lines. Code spans and
// fenced blocks are not links.
func links(text string) (targets []string, lines []int) {
	unfencedLines := unfenced(text)
	for i, l := range unfencedLines {
		l = withoutCodeSpans(l)
		if t := strings.TrimLeft(l, " "); len(l)-len(t) <= 3 && strings.HasPrefix(t, "[") {
			if j := strings.Index(t, "]:"); j > 1 {
				dest := strings.TrimSpace(t[j+2:])
				if dest == "" && i+1 < len(unfencedLines) {
					dest = strings.TrimSpace(unfencedLines[i+1])
				}
				if target := referenceDestination(dest); target != "" {
					targets = append(targets, target)
					lines = append(lines, i+1)
				}
				continue
			}
		}
		for {
			j := strings.Index(l, "](")
			if j < 0 {
				break
			}
			rest := l[j+2:]
			end := strings.IndexByte(rest, ')')
			if end < 0 {
				break
			}
			targets = append(targets, rest[:end])
			lines = append(lines, i+1)
			l = rest[end+1:]
		}
	}
	return targets, lines
}

func referenceDestination(s string) string {
	if dest, ok := strings.CutPrefix(s, "<"); ok {
		if target, _, ok := strings.Cut(dest, ">"); ok {
			return target
		}
		return ""
	}
	if fields := strings.Fields(s); len(fields) > 0 {
		return fields[0]
	}
	return ""
}

// withoutCodeSpans drops the inline code spans of one line.
func withoutCodeSpans(l string) string {
	var b strings.Builder
	for {
		start := strings.IndexByte(l, '`')
		if start < 0 {
			break
		}
		n := 0
		for start+n < len(l) && l[start+n] == '`' {
			n++
		}
		end := strings.Index(l[start+n:], l[start:start+n])
		if end < 0 {
			break
		}
		b.WriteString(l[:start])
		l = l[start+n+end+n:]
	}
	b.WriteString(l)
	return b.String()
}

// anchors returns the fragment ids GitHub gives the headings of a Markdown
// text: lowercased, punctuation other than "-" and "_" dropped, spaces turned
// into "-", and "-1", "-2" … appended to repeats.
func anchors(text string) map[string]bool {
	out := map[string]bool{}
	seen := map[string]int{}
	for _, l := range unfenced(text) {
		t := strings.TrimLeft(l, "#")
		if t == l || len(l)-len(t) > 6 || (t != "" && t[0] != ' ') {
			continue
		}
		var b strings.Builder
		for _, c := range strings.ToLower(strings.TrimSpace(t)) {
			switch {
			case c == ' ':
				b.WriteByte('-')
			case c == '-' || c == '_' || unicode.IsLetter(c) || unicode.IsDigit(c):
				b.WriteRune(c)
			}
		}
		id := b.String()
		if n := seen[id]; n > 0 {
			out[fmt.Sprintf("%s-%d", id, n)] = true
		} else {
			out[id] = true
		}
		seen[id]++
	}
	return out
}

// checkedExtensions mark a code span as a file reference whatever directory
// it names, so a path under a deleted top-level directory is still checked.
var checkedExtensions = map[string]bool{
	".go": true, ".md": true, ".json": true, ".sql": true, ".py": true, ".sh": true,
	".toml": true, ".yml": true, ".yaml": true, ".mod": true,
}

// repoPath reports whether a code span names a path in this repository and
// returns it normalized. A span is a repo path when it has no spaces or
// placeholder characters and either starts with a top-level tracked name
// followed by a slash, is a relative path with a slash ending in a checked
// file extension or known basename, or names a Markdown file.
func (r *repo) repoPath(s string) (string, bool) {
	if s == "" || strings.ContainsAny(s, " \t<>*{}$~|=\"'()[],;?#@") || strings.Contains(s, "://") {
		return "", false
	}
	s = strings.TrimPrefix(s, "./")
	if i := strings.LastIndexByte(s, ':'); i > 0 {
		if digits(s[i+1:]) {
			s = s[:i]
		} else {
			return "", false
		}
	}
	first, _, hasSlash := strings.Cut(s, "/")
	s = strings.TrimSuffix(s, "/...")
	s = strings.TrimSuffix(s, "/")
	if hasSlash && r.top[first] {
		return s, true
	}
	if hasSlash && first != "" && first != ".." && (checkedExtensions[path.Ext(s)] || r.basename[path.Base(s)]) {
		return s, true
	}
	if !hasSlash && strings.HasSuffix(s, ".md") {
		return s, true
	}
	return "", false
}

func digits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func (r *repo) checkReferences() {
	for _, f := range r.markdown() {
		text := r.read(f)
		spans, lines := codeSpans(text)
		for i, s := range spans {
			// A path resolves from the repository root or, as a skill's
			// `references/…` does, from the document's own directory.
			if p, ok := r.repoPath(s); ok && !r.exists(p) && !r.exists(path.Join(path.Dir(f), p)) {
				r.addf("%s:%d: `%s` does not exist in the repository", f, lines[i], s)
			}
		}
		targets, tl := links(text)
		for i, t := range targets {
			if t == "" || strings.Contains(t, "://") || strings.HasPrefix(t, "mailto:") {
				continue
			}
			file, frag, _ := strings.Cut(t, "#")
			p := f
			if file != "" {
				p = path.Clean(path.Join(path.Dir(f), file))
				if !r.exists(p) {
					r.addf("%s:%d: link target %s does not exist", f, tl[i], file)
					continue
				}
			}
			if frag != "" && strings.HasSuffix(p, ".md") && r.tracked[p] && !anchors(r.read(p))[frag] {
				r.addf("%s:%d: link fragment #%s has no matching heading in %s", f, tl[i], frag, p)
			}
		}
	}
}

func isAlnum(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b == '_'
}

// citations returns every id with the given prefix in text: the prefix must
// not follow a letter or digit and must be followed by at least one digit.
func citations(text, prefix string) []string {
	var out []string
	for i := 0; ; {
		j := strings.Index(text[i:], prefix)
		if j < 0 {
			return out
		}
		at := i + j
		end := at + len(prefix)
		k := end
		for k < len(text) && text[k] >= '0' && text[k] <= '9' {
			k++
		}
		if k > end && (at == 0 || !isAlnum(text[at-1])) {
			out = append(out, text[at:k])
		}
		i = end
	}
}

// adrCitations returns every "ADR NNNN" in text as the four-digit number.
func adrCitations(text string) []string {
	var out []string
	for i := 0; ; {
		j := strings.Index(text[i:], "ADR ")
		if j < 0 {
			return out
		}
		at := i + j + len("ADR ")
		if at+4 <= len(text) && digits(text[at:at+4]) && (at+4 == len(text) || !isAlnum(text[at+4])) {
			out = append(out, text[at:at+4])
		}
		i = at
	}
}

func isStableID(s string) bool {
	for _, p := range idPrefixes {
		if rest, ok := strings.CutPrefix(s, p); ok && digits(rest) {
			return true
		}
	}
	return false
}

// definitions collects the stable ids defined across openspec/specs/<cap>/spec.md:
// Requirement headings define INV-n, FR-n, NFR-n (unique across capabilities) and S-n;
// Scenario headings define S-n (multiple sub-branch scenarios may share an S-n);
// bold list items ("- **INV-4** ...") also define matching stable ids.
func (r *repo) definitions() map[string]bool {
	defs := map[string]bool{}
	defineUnique := func(f string, line int, id string) {
		if defs[id] {
			r.addf("%s:%d: %s is defined twice", f, line, id)
		}
		defs[id] = true
	}
	for _, f := range r.capabilitySpecs() {
		for i, l := range unfenced(r.read(f)) {
			switch {
			case strings.HasPrefix(l, "### Requirement:"):
				for _, p := range []string{"INV-", "FR-", "NFR-"} {
					for _, id := range citations(l, p) {
						defineUnique(f, i+1, id)
					}
				}
				for _, id := range citations(l, "S-") {
					defs[id] = true
				}
			case strings.HasPrefix(l, "#### Scenario:"):
				for _, id := range citations(l, "S-") {
					defs[id] = true
				}
			case strings.HasPrefix(l, "- **"):
				id, _, ok := strings.Cut(l[len("- **"):], "**")
				if !ok || !isStableID(id) {
					continue
				}
				if strings.HasPrefix(id, "S-") {
					defs[id] = true
				} else {
					defineUnique(f, i+1, id)
				}
			}
		}
	}
	return defs
}

// citingTexts returns, for every file that can cite ids, the text to scan:
// comments for Go files, the whole file otherwise.
func (r *repo) citingTexts() map[string]string {
	out := map[string]string{}
	for _, f := range r.files {
		switch {
		case strings.HasSuffix(f, ".go"):
			var b strings.Builder
			for _, c := range r.goComments(f) {
				b.WriteString(c.text)
				b.WriteByte('\n')
			}
			out[f] = b.String()
		case textExtensions[path.Ext(f)] || path.Base(f) == "Makefile":
			if strings.HasSuffix(f, ".md") && !allowedMarkdown(f) {
				continue
			}
			out[f] = r.read(f)
		}
	}
	return out
}

func (r *repo) checkCitations(defs map[string]bool) {
	adrs := r.adrNumbers()
	texts := r.citingTexts()
	hasSpecs := len(r.capabilitySpecs()) > 0
	for _, f := range r.files {
		text, ok := texts[f]
		if !ok {
			continue
		}
		missing := map[string]bool{}
		if hasSpecs {
			for _, p := range idPrefixes {
				for _, id := range citations(text, p) {
					if !defs[id] {
						missing[id] = true
					}
				}
			}
		}
		for _, n := range adrCitations(text) {
			if _, ok := adrs[n]; !ok {
				missing["ADR "+n] = true
			}
		}
		if strings.HasSuffix(f, ".md") {
			for _, id := range citations(text, "D-") {
				r.addf("%s: cites retired decision id %s; cite an ADR or state the rule", f, id)
			}
		}
		for _, id := range sortedKeys(missing) {
			r.addf("%s: cites %s, which is not defined", f, id)
		}
	}
}

type comment struct {
	line int
	text string
}

func (r *repo) goComments(f string) []comment {
	src := []byte(r.read(f))
	fset := token.NewFileSet()
	file := fset.AddFile(f, fset.Base(), len(src))
	var s scanner.Scanner
	s.Init(file, src, nil, scanner.ScanComments)
	var out []comment
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			return out
		}
		if tok == token.COMMENT {
			out = append(out, comment{line: fset.Position(pos).Line, text: lit})
		}
	}
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// hasKfixToken reports whether text mentions a fix-chain marker as a standalone
// prefix (such as bare or numbered tags, case-insensitively).
func hasKfixToken(text string) bool {
	lower := strings.ToLower(text)
	const needle = "kfix"
	for i := 0; ; {
		j := strings.Index(lower[i:], needle)
		if j < 0 {
			return false
		}
		at := i + j
		end := at + len(needle)
		beforeOK := at == 0 || !isAlnum(lower[at-1])
		afterOK := end == len(lower) || !isASCIIAlpha(lower[end])
		if beforeOK && afterOK {
			return true
		}
		i = at + 1
	}
}

// roundNumToken returns the first review-round phrase (word followed by spaces
// and digits, case-insensitively) in text, or "".
func roundNumToken(text string) string {
	lower := strings.ToLower(text)
	const needle = "round"
	for i := 0; ; {
		j := strings.Index(lower[i:], needle)
		if j < 0 {
			return ""
		}
		at := i + j
		p := at + len(needle)
		if at == 0 || !isAlnum(lower[at-1]) {
			spaces := 0
			for p < len(lower) && (lower[p] == ' ' || lower[p] == '\t') {
				p++
				spaces++
			}
			if spaces > 0 {
				q := p
				for q < len(lower) && lower[q] >= '0' && lower[q] <= '9' {
					q++
				}
				if q > p && (q == len(lower) || !isAlnum(lower[q])) {
					return text[at:q]
				}
			}
		}
		i = at + 1
	}
}

func (r *repo) checkGoComments() {
	for _, f := range r.files {
		if !strings.HasSuffix(f, ".go") {
			continue
		}
		for _, c := range r.goComments(f) {
			var bad []string
			for _, s := range forbiddenInComments {
				if strings.Contains(c.text, s) {
					bad = append(bad, s)
				}
			}
			if len(citations(c.text, "D-")) > 0 {
				bad = append(bad, "a decision id")
			}
			// Requirement and process ids stay out of Go comments; a comment
			// explains why and may cite only INV-n, S-n or ADR NNNN.
			for _, p := range []string{"FR-", "NFR-", "K-", "AC-"} {
				if ids := citations(c.text, p); len(ids) > 0 {
					bad = append(bad, ids[0])
				}
			}
			if hasKfixToken(c.text) {
				bad = append(bad, "kfix")
			}
			if tok := roundNumToken(c.text); tok != "" {
				bad = append(bad, tok)
			}
			if len(bad) > 0 {
				r.addf("%s:%d: comment cites %s; comments explain why and may cite only INV-n, S-n or ADR NNNN", f, c.line, strings.Join(bad, ", "))
			}
		}
	}
}

// isTest uses the name and signature the Go test loader looks for.
func isTest(fn *ast.FuncDecl) bool {
	suffix, ok := strings.CutPrefix(fn.Name.Name, "Test")
	first, _ := utf8.DecodeRuneInString(suffix)
	if !ok || unicode.IsLower(first) || fn.Recv != nil ||
		fn.Type.TypeParams.NumFields() != 0 || fn.Type.Results.NumFields() != 0 {
		return false
	}
	params := fn.Type.Params.List
	if len(params) != 1 || len(params[0].Names) > 1 {
		return false
	}
	ptr, ok := params[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	switch typ := ptr.X.(type) {
	case *ast.Ident:
		return typ.Name == "T"
	case *ast.SelectorExpr:
		return typ.Sel.Name == "T"
	default:
		return false
	}
}

// testCitations returns the invariants cited in the doc comment or body of a
// TestXxx function of a _test.go file. A citation elsewhere in the file, such
// as the package comment or a helper, proves nothing by itself.
func (r *repo) testCitations(f string) []string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, f, r.read(f), parser.ParseComments)
	if err != nil {
		r.addf("%s: %v", f, err)
		return nil
	}
	var out []string
	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || !isTest(fn) {
			continue
		}
		start, end := fn.Pos(), fn.End()
		if fn.Doc != nil {
			start = fn.Doc.Pos()
		}
		for _, g := range file.Comments {
			if g.Pos() >= start && g.End() <= end {
				out = append(out, citations(g.Text(), "INV-")...)
			}
		}
	}
	return out
}

func (r *repo) checkInvariantCoverage(defs map[string]bool) {
	cited := map[string]bool{}
	for _, f := range r.files {
		if !strings.HasSuffix(f, "_test.go") {
			continue
		}
		for _, id := range r.testCitations(f) {
			cited[id] = true
		}
	}
	for _, id := range sortedKeys(defs) {
		if strings.HasPrefix(id, "INV-") && !cited[id] {
			r.addf("openspec/specs: %s is not cited by any TestXxx in a _test.go; add // %s to the doc comment or body of a test that proves it", id, id)
		}
	}
}

func (r *repo) checkSkillsLink() {
	if !r.tracked[skillsLink] {
		r.addf("%s: missing from the tracked files; it must be a symlink to %s", skillsLink, skillsLinkTarget)
		return
	}
	name := filepath.Join(r.root, filepath.FromSlash(skillsLink))
	fi, err := os.Lstat(name)
	if err != nil {
		r.addf("%s: missing; it must be a symlink to %s", skillsLink, skillsLinkTarget)
		return
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		r.addf("%s: must be a symlink to %s", skillsLink, skillsLinkTarget)
		return
	}
	if target, err := os.Readlink(name); err != nil || target != skillsLinkTarget {
		r.addf("%s: points to %q, want %s", skillsLink, target, skillsLinkTarget)
		return
	}
	if fi, err := os.Stat(name); err != nil || !fi.IsDir() {
		r.addf("%s: does not resolve to a directory", skillsLink)
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
