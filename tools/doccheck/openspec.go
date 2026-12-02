package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const (
	// openspecMaxBytes caps the combined size of all capability specs under
	// openspec/specs/<capability>/spec.md: their size at the contract 2.2.0
	// freeze (49,006 bytes) plus 5 %, so the compaction stays locked in.
	openspecMaxBytes = 56000

	// requirementMaxChars is the OpenSpec strict limit on a requirement's
	// text (between its heading and its first scenario); detail belongs in
	// the scenarios.
	requirementMaxChars = 500

	openspecConfig  = "openspec/config.yaml"
	openspecArchive = "openspec/changes/archive"
)

func isSlug(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return s[0] != '-' && s[len(s)-1] != '-'
}

func isCapabilitySpec(p string) bool {
	parts := strings.Split(p, "/")
	return len(parts) == 4 &&
		parts[0] == "openspec" &&
		parts[1] == "specs" &&
		isSlug(parts[2]) &&
		parts[3] == "spec.md"
}

func isOpenSpecChangeMarkdown(p string) bool {
	parts := strings.Split(p, "/")
	if len(parts) < 4 || parts[0] != "openspec" || parts[1] != "changes" {
		return false
	}
	change := parts[2]
	if change == "archive" || !isSlug(change) {
		return false
	}
	if len(parts) == 4 && parts[3] == "proposal.md" {
		return true
	}
	return len(parts) == 6 && parts[3] == "specs" && isSlug(parts[4]) && parts[5] == "spec.md"
}

func isOpenSpecSchemaMarkdown(p string) bool {
	parts := strings.Split(p, "/")
	return len(parts) >= 4 && parts[0] == "openspec" && parts[1] == "schemas" && isSlug(parts[2]) && strings.HasSuffix(p, ".md")
}

func (r *repo) capabilitySpecs() []string {
	var out []string
	for _, f := range r.files {
		if isCapabilitySpec(f) {
			out = append(out, f)
		}
	}
	return out
}

func (r *repo) checkOpenSpec() {
	r.checkNoOpenSpecArchive()
	if r.tracked[openspecConfig] {
		if !hasYAMLContent(r.read(openspecConfig)) {
			r.addf("%s: must not be empty", openspecConfig)
		}
	}
	r.checkCapabilitySpecs(openspecMaxBytes)
}

// checkCapabilitySpecs checks the shape of every capability spec and their
// combined size against budget.
func (r *repo) checkCapabilitySpecs(budget int) {
	specs := r.capabilitySpecs()
	if len(specs) == 0 {
		r.addf("openspec/specs: no capability spec found; expected openspec/specs/<capability>/spec.md")
		return
	}
	totalBytes := 0
	for _, f := range specs {
		text := r.read(f)
		totalBytes += len(text)
		r.checkCapabilitySpec(f, text)
	}
	if totalBytes > budget {
		r.addf("openspec/specs: %d bytes across %d capabilities, budget %d", totalBytes, len(specs), budget)
	}
}

// CheckOpenSpecTree checks the OpenSpec directory under root as an archived
// change would leave it: the capability specs' shape, their byte budget and
// requirement length. scripts/openspec-preview.sh runs it on a scratch copy
// after `openspec archive`, next to the openspec CLI's own strict validation.
func CheckOpenSpecTree(root string, budget int) []string {
	var files []string
	err := filepath.WalkDir(filepath.Join(root, "openspec"), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	r := newRepo(root, files)
	if err != nil {
		r.addf("openspec: %v", err)
	}
	r.checkCapabilitySpecs(budget)
	return r.problems
}

func (r *repo) checkNoOpenSpecArchive() {
	found := false
	for _, f := range r.files {
		if f == openspecArchive || strings.HasPrefix(f, openspecArchive+"/") {
			found = true
			break
		}
	}
	if !found {
		if _, err := os.Lstat(filepath.Join(r.root, filepath.FromSlash(openspecArchive))); err == nil {
			found = true
		}
	}
	if found {
		r.addf("%s: directory is forbidden; delete archived changes after archive (git keeps history)", openspecArchive)
	}
}

func hasYAMLContent(s string) bool {
	for _, l := range strings.Split(s, "\n") {
		t := strings.TrimSpace(l)
		if t != "" && !strings.HasPrefix(t, "#") {
			return true
		}
	}
	return false
}

func (r *repo) checkCapabilitySpec(f, text string) {
	lines := unfenced(text)
	purposeIdx, reqIdx := -1, -1
	purposeEnd, reqEnd := len(lines), len(lines)

	for i, l := range lines {
		if !strings.HasPrefix(l, "## ") {
			continue
		}
		h := strings.TrimSpace(l[3:])
		if purposeIdx >= 0 && purposeEnd == len(lines) {
			purposeEnd = i
		}
		if reqIdx >= 0 && reqEnd == len(lines) {
			reqEnd = i
		}
		switch h {
		case "Purpose":
			if purposeIdx >= 0 {
				r.addf("%s:%d: duplicate ## Purpose section", f, i+1)
			} else {
				purposeIdx = i
			}
		case "Requirements":
			if reqIdx >= 0 {
				r.addf("%s:%d: duplicate ## Requirements section", f, i+1)
			} else {
				reqIdx = i
			}
		}
	}

	if purposeIdx < 0 {
		r.addf("%s: missing ## Purpose section", f)
	} else {
		r.checkPurposeSection(f, lines[purposeIdx+1:purposeEnd], purposeIdx+2)
	}

	if reqIdx < 0 {
		r.addf("%s: missing ## Requirements section", f)
		return
	}
	if purposeIdx >= 0 && reqIdx < purposeIdx {
		r.addf("%s:%d: ## Purpose must appear before ## Requirements", f, purposeIdx+1)
	}
	r.checkRequirementsSection(f, lines[reqIdx+1:reqEnd], reqIdx+2)
}

func (r *repo) checkPurposeSection(f string, lines []string, startLine int) {
	nonBlank := 0
	for i, l := range lines {
		if strings.TrimSpace(l) != "" {
			nonBlank++
		}
		if containsWordFold(l, "tbd") {
			r.addf("%s:%d: ## Purpose contains placeholder TBD", f, startLine+i)
		}
	}
	if nonBlank == 0 {
		r.addf("%s: ## Purpose section is empty", f)
	}
}

type parsedScenario struct {
	name      string
	line      int
	firstWhen int
	firstThen int
}

type parsedReq struct {
	name      string
	line      int
	hasShall  bool
	body      []string
	scenarios []parsedScenario
}

func (r *repo) checkRequirementsSection(f string, lines []string, startLine int) {
	var reqs []parsedReq
	var curReq *parsedReq
	var curScen *parsedScenario

	flush := func() {
		if curScen != nil && curReq != nil {
			curReq.scenarios = append(curReq.scenarios, *curScen)
			curScen = nil
		}
		if curReq != nil {
			reqs = append(reqs, *curReq)
			curReq = nil
		}
	}

	for i, l := range lines {
		ln := startLine + i
		switch {
		case strings.HasPrefix(l, "### "):
			flush()
			if !strings.HasPrefix(l, "### Requirement:") {
				r.addf("%s:%d: heading %q under ## Requirements must start with \"### Requirement:\"", f, ln, strings.TrimSpace(l))
				continue
			}
			name := strings.TrimSpace(l[len("### Requirement:"):])
			if name == "" {
				r.addf("%s:%d: ### Requirement: heading must have a name", f, ln)
			}
			curReq = &parsedReq{name: name, line: ln}
		case strings.HasPrefix(l, "#### "):
			if curReq == nil {
				r.addf("%s:%d: %q appears before any ### Requirement:", f, ln, strings.TrimSpace(l))
				continue
			}
			if curScen != nil {
				curReq.scenarios = append(curReq.scenarios, *curScen)
				curScen = nil
			}
			if !strings.HasPrefix(l, "#### Scenario:") {
				r.addf("%s:%d: heading %q under requirement %q must start with \"#### Scenario:\"", f, ln, strings.TrimSpace(l), curReq.name)
				continue
			}
			name := strings.TrimSpace(l[len("#### Scenario:"):])
			if name == "" {
				r.addf("%s:%d: #### Scenario: heading must have a name", f, ln)
			}
			curScen = &parsedScenario{name: name, line: ln}
		default:
			if curScen != nil {
				if isScenarioBullet(l, "WHEN") && curScen.firstWhen == 0 {
					curScen.firstWhen = ln
				}
				if isScenarioBullet(l, "THEN") && curScen.firstThen == 0 {
					curScen.firstThen = ln
				}
			} else if curReq != nil {
				if containsWord(l, "SHALL") || containsWord(l, "MUST") {
					curReq.hasShall = true
				}
				curReq.body = append(curReq.body, l)
			}
		}
	}
	flush()

	if len(reqs) == 0 {
		r.addf("%s: ## Requirements has no ### Requirement: headings", f)
		return
	}
	for _, req := range reqs {
		if !req.hasShall {
			r.addf("%s:%d: requirement %q must include normative SHALL text", f, req.line, req.name)
		}
		if n := utf8.RuneCountInString(strings.TrimSpace(strings.Join(req.body, "\n"))); n > requirementMaxChars {
			r.addf("%s:%d: requirement %q text is %d characters, limit %d; move detail into its scenarios", f, req.line, req.name, n, requirementMaxChars)
		}
		if len(req.scenarios) == 0 {
			r.addf("%s:%d: requirement %q has no #### Scenario:", f, req.line, req.name)
			continue
		}
		for _, sc := range req.scenarios {
			if sc.firstWhen == 0 {
				r.addf("%s:%d: scenario %q has no - **WHEN** bullet", f, sc.line, sc.name)
			}
			if sc.firstThen == 0 {
				r.addf("%s:%d: scenario %q has no - **THEN** bullet", f, sc.line, sc.name)
			}
			if sc.firstWhen > 0 && sc.firstThen > 0 && sc.firstWhen > sc.firstThen {
				r.addf("%s:%d: scenario %q puts **THEN** before **WHEN**", f, sc.line, sc.name)
			}
		}
	}
}

// isScenarioBullet reports whether line is a Markdown bullet carrying **WHEN**
// or **THEN** followed by non-empty clause text.
func isScenarioBullet(line, kw string) bool {
	t := strings.TrimLeft(line, " \t")
	switch {
	case strings.HasPrefix(t, "- "):
		t = strings.TrimLeft(t[2:], " \t")
	case strings.HasPrefix(t, "* "):
		t = strings.TrimLeft(t[2:], " \t")
	default:
		return false
	}
	marker := "**" + kw + "**"
	rest, ok := strings.CutPrefix(t, marker)
	if !ok {
		return false
	}
	rest = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(rest), ":"))
	return rest != ""
}

// containsWord reports whether s contains word as a case-sensitive whole ASCII
// identifier token (not adjacent to letters, digits or underscores).
func containsWord(s, word string) bool {
	if word == "" {
		return false
	}
	for i := 0; ; {
		j := strings.Index(s[i:], word)
		if j < 0 {
			return false
		}
		at := i + j
		end := at + len(word)
		beforeOK := at == 0 || !isAlnum(s[at-1])
		afterOK := end == len(s) || !isAlnum(s[end])
		if beforeOK && afterOK {
			return true
		}
		i = at + 1
	}
}

func containsWordFold(s, lowerWord string) bool {
	return containsWord(strings.ToLower(s), lowerWord)
}
