package acceptance_test

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"html/template"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestUIHeadlineHasSingleProducer(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join(repoRoot, "ui", "*.go"))
	must(t, err)
	fset := token.NewFileSet()
	var decls []ast.Decl
	types := make(map[string]*ast.TypeSpec)
	var builder *ast.FuncDecl
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		must(t, err)
		decls = append(decls, file.Decls...)
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					if typ, ok := spec.(*ast.TypeSpec); ok {
						types[typ.Name.Name] = typ
					}
				}
			case *ast.FuncDecl:
				if d.Recv == nil && d.Name.Name == "buildHeadline" {
					builder = d
				}
			}
		}
	}
	if builder == nil {
		t.Fatal("package ui must define buildHeadline")
	}

	var headlineType string
	pageFields := headlineStructFields(t, types["pageData"])
	for name, fieldType := range pageFields {
		if strings.HasPrefix(name, "Headline") && name != "Headline" {
			t.Errorf("pageData.%s splits the headline across multiple fields", name)
		}
		if name == "Headline" {
			if id, ok := fieldType.(*ast.Ident); ok {
				headlineType = id.Name
			}
		}
	}
	if headlineType == "" {
		t.Error("pageData.Headline must hold the named headline struct")
	} else {
		fields := headlineStructFields(t, types[headlineType])
		state, ok := fields["State"].(*ast.Ident)
		if !ok || types[state.Name] == nil || types[state.Name].Assign.IsValid() {
			t.Error("headline State must have a defined type")
		}
		if _, ok := fields["Tone"].(*ast.Ident); !ok {
			t.Error("headline must have a Tone field")
		}
		parts, ok := fields["Parts"].(*ast.ArrayType)
		if !ok || parts.Len != nil {
			t.Error("headline Parts must be an ordered slice")
		}
	}
	results := builder.Type.Results
	if results.NumFields() != 1 {
		t.Error("buildHeadline must return a single headline value")
	} else if id, ok := results.List[0].Type.(*ast.Ident); !ok || id.Name != headlineType {
		t.Error("buildHeadline must return the same named type used by pageData.Headline")
	}

	var calls int
	// Data helpers may supply counts and labels. The visible clauses and tone belong to the builder.
	for _, decl := range decls {
		if decl == builder {
			continue
		}
		_, inFunction := decl.(*ast.FuncDecl)
		ast.Inspect(decl, func(node ast.Node) bool {
			switch n := node.(type) {
			case *ast.BasicLit:
				if n.Kind == token.STRING {
					value, err := strconv.Unquote(n.Value)
					must(t, err)
					if isHeadlineCopy(value) || inFunction && isHeadlineTone(value) {
						t.Errorf("%s: buildHeadline must own headline copy and tone, found %q outside it", fset.Position(n.Pos()), value)
					}
				}
			case *ast.CallExpr:
				if fn, ok := n.Fun.(*ast.Ident); ok && fn.Name == builder.Name.Name {
					calls++
				}
			case *ast.CompositeLit:
				if id, ok := n.Type.(*ast.Ident); ok && id.Name == headlineType {
					t.Errorf("%s: only buildHeadline may construct the headline value", fset.Position(n.Pos()))
				}
			}
			return true
		})
	}
	if calls != 1 {
		t.Errorf("package ui calls buildHeadline %d times, want one call", calls)
	}
}

func headlineStructFields(t *testing.T, typ *ast.TypeSpec) map[string]ast.Expr {
	t.Helper()
	if typ == nil {
		t.Fatal("missing named headline or page view model")
	}
	st, ok := typ.Type.(*ast.StructType)
	if !ok || typ.Assign.IsValid() {
		t.Fatalf("%s must be a named struct", typ.Name.Name)
	}
	fields := make(map[string]ast.Expr)
	for _, field := range st.Fields.List {
		for _, name := range field.Names {
			fields[name.Name] = field.Type
		}
	}
	return fields
}

func isHeadlineCopy(value string) bool {
	for _, part := range []string{
		"FAILING:", "RECOVERING:", "STARTING:", "ALERT:", "DEGRADED:", "WARNING:", "PAUSED:", "OK:", "UNKNOWN:",
		"running, nothing waiting", "longest ", "ended but processes still run", "in last %s",
	} {
		if strings.Contains(value, part) {
			return true
		}
	}
	return false
}

func isHeadlineTone(value string) bool {
	return value == "red" || value == "amber" || value == "green" || strings.HasPrefix(value, "headline-")
}

func TestUIHeadlineUsesOneTemplatePath(t *testing.T) {
	path := filepath.Join(repoRoot, "ui", "templates", "page.html")
	raw, err := os.ReadFile(path)
	must(t, err)
	var paths int
	for _, tag := range scanHTMLTags(string(raw)) {
		if !tag.closing && tag.hasClass("headline") {
			paths++
		}
	}
	if paths != 1 {
		t.Errorf("page template has %d headline elements, want one", paths)
	}

	const base = "headline base <tag>"
	const suffix = "headline period suffix"
	// Distinct parts expose missing, repeated or reordered output, and the tag checks escaping.
	tmpl, err := template.New("page").Parse(string(raw))
	must(t, err)
	data := map[string]any{
		"Headline": map[string]any{"Tone": "amber", "Parts": []string{base, " — " + suffix}},
	}
	var out bytes.Buffer
	must(t, tmpl.Execute(&out, data))
	page := out.String()
	tone, headline, ok := extractHeadline(page)
	want := base + " — " + suffix
	if !ok || tone != "headline-amber" || headline != want {
		t.Errorf("template headline = %q (%s), want %q (headline-amber) from Headline.Tone and Headline.Parts", headline, tone, want)
	}
	if strings.Count(page, "headline base &lt;tag&gt;") != 1 || strings.Count(page, suffix) != 1 {
		t.Error("template must render each headline part once and escape HTML")
	}
}
