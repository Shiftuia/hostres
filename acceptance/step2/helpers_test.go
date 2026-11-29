package acceptance_test

// Shared helpers for the Ф2 step 2 acceptance tests (docs/SPEC.md S-16 step 2). File and SQL handling is plain string
// scanning; nothing in this package uses regular expressions (NFR-17). The schema and DDL helpers are copied from
// acceptance/step1 (a different package), trimmed to what step 2 needs.

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// repoRoot is the module root, relative to this package directory (go test runs in acceptance/step2).
const repoRoot = "../.."

const modulePath = "github.com/Shiftuia/hostres"

func readRepoFile(t testing.TB, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(data)
}

// codeLines returns the trimmed lines of a file, without blank lines and without lines that start with "#".
func codeLines(text string) []string {
	var out []string
	for line := range strings.SplitSeq(text, "\n") {
		s := strings.TrimSpace(line)
		if s != "" && !strings.HasPrefix(s, "#") {
			out = append(out, s)
		}
	}
	return out
}

// ---- contract schemas (read only) ----

func loadSchema(t testing.TB, name string) any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot, "contracts", "v1", name))
	if err != nil {
		t.Fatalf("read schema %s: %v", name, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("parse schema %s: %v", name, err)
	}
	return v
}

func dig(node any, keys ...string) any {
	for _, k := range keys {
		m, ok := node.(map[string]any)
		if !ok {
			return nil
		}
		node = m[k]
	}
	return node
}

func stringList(node any) ([]string, bool) {
	arr, ok := node.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(arr))
	for _, v := range arr {
		s, ok := v.(string)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

// ---- the migration file ----

const migrationRel = "db/migrations/0001_init.sql"

// stripLineComment cuts a `--` comment that starts outside a single-quoted literal.
func stripLineComment(line string) string {
	inQuote := false
	for i := 0; i < len(line); i++ {
		switch {
		case line[i] == '\'':
			inQuote = !inQuote
		case !inQuote && line[i] == '-' && i+1 < len(line) && line[i+1] == '-':
			return line[:i]
		}
	}
	return line
}

// normalizeSQL removes `--` comments, collapses whitespace runs to one space and drops a trailing semicolon, so
// the text sqlite_schema keeps for an object compares equal however the migration tool passed comments on.
func normalizeSQL(sql string) string {
	var b strings.Builder
	for line := range strings.SplitSeq(sql, "\n") {
		b.WriteString(stripLineComment(line))
		b.WriteByte('\n')
	}
	s := strings.Join(strings.Fields(b.String()), " ")
	return strings.TrimSpace(strings.TrimSuffix(s, ";"))
}

// migrationUpStatements splits the `-- +goose Up` section of 0001_init.sql into statements the way goose does:
// a statement ends with `;` at the end of a line, except between `-- +goose StatementBegin` and `StatementEnd`.
func migrationUpStatements(t testing.TB) []string {
	t.Helper()
	text := readRepoFile(t, migrationRel)
	_, rest, okUp := strings.Cut(text, "-- +goose Up")
	up, _, okDown := strings.Cut(rest, "-- +goose Down")
	if !okUp || !okDown {
		t.Fatalf("%s: missing goose Up or Down marker", migrationRel)
	}
	var stmts []string
	var cur strings.Builder
	block := false
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			stmts = append(stmts, s)
		}
		cur.Reset()
	}
	for line := range strings.SplitSeq(up, "\n") {
		switch strings.TrimSpace(line) {
		case "-- +goose StatementBegin":
			flush()
			block = true
			continue
		case "-- +goose StatementEnd":
			block = false
			flush()
			continue
		}
		code := stripLineComment(line)
		cur.WriteString(code)
		cur.WriteByte('\n')
		if !block && strings.HasSuffix(strings.TrimSpace(code), ";") {
			flush()
		}
	}
	flush()
	if len(stmts) < 10 {
		t.Fatalf("%s: only %d Up statements found; the splitter is broken", migrationRel, len(stmts))
	}
	return stmts
}

func isIdentByte(c byte) bool {
	return c == '_' || ('0' <= c && c <= '9') || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
}

// inList returns the quoted values of the first `<column> IN (...)` in sql (plain string scanning).
func inList(sql, column string) ([]string, bool) {
	key := column + " IN ("
	from := 0
	for {
		i := strings.Index(sql[from:], key)
		if i < 0 {
			return nil, false
		}
		i += from
		if i > 0 && isIdentByte(sql[i-1]) {
			from = i + 1
			continue
		}
		body := sql[i+len(key):]
		j := strings.IndexByte(body, ')')
		if j < 0 {
			return nil, false
		}
		var out []string
		for part := range strings.SplitSeq(body[:j], ",") {
			out = append(out, strings.Trim(strings.TrimSpace(part), "'"))
		}
		return out, true
	}
}
