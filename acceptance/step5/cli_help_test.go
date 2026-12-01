package acceptance_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Shiftuia/hostres/cli"
)

func runHelp(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	bin := hostresBin(t)
	ctx, cancel := context.WithTimeout(context.Background(), livenessLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"XDG_RUNTIME_DIR=" + cmd.Dir, "XDG_STATE_HOME=" + cmd.Dir}
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if ctx.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() < 0 {
			t.Fatalf("hostres %v: %v", args, err)
		}
		code = exit.ExitCode()
	}
	return out.String(), errs.String(), code
}

func TestCLIHelp(t *testing.T) {
	want, stderr, code := runHelp(t, "--help")
	if code != 0 || strings.TrimSpace(want) == "" || stderr != "" {
		t.Errorf("hostres --help: exit %d, stdout %q, stderr %q, want help on stdout and exit 0", code, want, stderr)
	}
	if strings.Contains(want, "\t") {
		t.Errorf("hostres --help contains raw tab characters; align columns with spaces:\n%q", want)
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "no arguments"},
		{name: "short help", args: []string{"-h"}},
		{name: "help command", args: []string{"help"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, errs, code := runHelp(t, tc.args...)
			if code != 0 || out != want || errs != "" {
				t.Errorf("hostres %v: exit %d, stdout %q, stderr %q, want the --help output on stdout and exit 0", tc.args, code, out, errs)
			}
		})
	}
	var unknownCode int
	t.Run("unknown command", func(t *testing.T) {
		out, errs, code := runHelp(t, "unknown-command")
		unknownCode = code
		if code == 0 || out != "" || strings.TrimSpace(want) == "" || !strings.Contains(errs, strings.TrimSpace(want)) || !strings.Contains(errs, "unknown-command") {
			t.Errorf("unknown command: exit %d, stdout %q, stderr %q, want the --help output and command name on stderr and nonzero exit", code, out, errs)
		}
	})
	t.Run("help unknown command", func(t *testing.T) {
		out, errs, code := runHelp(t, "help", "unknown-command")
		if code == 0 || out != "" || strings.TrimSpace(want) == "" || !strings.Contains(errs, strings.TrimSpace(want)) || !strings.Contains(errs, "unknown-command") {
			t.Errorf("hostres help unknown-command: exit %d, stdout %q, stderr %q, want the unknown-command help on stderr and nonzero exit", code, out, errs)
		}
		if unknownCode != 0 && code != unknownCode {
			t.Errorf("hostres help unknown-command: exit %d, want same exit code as unknown command (%d)", code, unknownCode)
		}
	})
}

type helpCommand struct {
	Name, Usage, Summary string
	Flags                []struct{ Name, Description, Default string }
}

func TestCLIHelpCoversCommandTable(t *testing.T) {
	data := probeCommandTable(t, "TestAcceptanceReadCommandTable")
	var commands []helpCommand
	must(t, json.Unmarshal(data, &commands))
	top, topErr, code := runHelp(t, "--help")
	if code != 0 || topErr != "" {
		t.Fatalf("hostres --help: exit %d, stderr %q, want 0 and empty stderr", code, topErr)
	}
	// Keep existing dispatch entries covered if one is accidentally removed from the table.
	names := make(map[string]bool)
	for _, command := range commands {
		names[command.Name] = true
	}
	for _, name := range []string{"daemon", "run", "exec", "status", "metrics", "pause", "resume", "switch", "revoke"} {
		if !names[name] {
			t.Errorf("command table lacks %q", name)
		}
	}

	summaryCol := -1
	indentCol := -1
	for _, command := range commands {
		t.Run(command.Name, func(t *testing.T) {
			if strings.TrimSpace(command.Name) == "" || strings.ContainsAny(command.Name, " \t\r\n") {
				t.Errorf("command name must be a non-empty single token, got %q", command.Name)
			}
			if strings.TrimSpace(command.Summary) == "" || strings.ContainsAny(command.Summary, "\r\n") {
				t.Errorf("command %q needs a non-empty one-line summary, got %q", command.Name, command.Summary)
			}
			checkCommandUsage(t, command)

			indent, col, listed := findTopHelpRow(top, command.Name, command.Summary)
			if !listed {
				t.Errorf("top-level help lacks an aligned space-padded row for %q with summary %q:\n%s", command.Name, command.Summary, top)
			} else {
				if indentCol < 0 {
					indentCol = indent
				} else if indent != indentCol {
					t.Errorf("top-level help row for %q starts at column %d, want %d:\n%s", command.Name, indent, indentCol, top)
				}
				if summaryCol < 0 {
					summaryCol = col
				} else if col != summaryCol {
					t.Errorf("top-level help summary for %q starts at column %d, want %d:\n%s", command.Name, col, summaryCol, top)
				}
			}

			out, errs, code := runHelp(t, command.Name, "--help")
			if code != 0 || errs != "" {
				t.Fatalf("hostres %s --help: exit %d, stdout %q, stderr %q, want command help on stdout and exit 0", command.Name, code, out, errs)
			}
			checkCommandHelpOutput(t, command, out)

			shortOut, shortErr, shortCode := runHelp(t, command.Name, "-h")
			if shortCode != 0 || shortOut != out || shortErr != "" {
				t.Errorf("hostres %s -h: exit %d, stdout %q, stderr %q, want same output as --help", command.Name, shortCode, shortOut, shortErr)
			}

			helpOut, helpErr, helpCode := runHelp(t, "help", command.Name)
			if helpCode != 0 || helpOut != out || helpErr != "" {
				t.Errorf("hostres help %s: exit %d, stdout %q, stderr %q, want same output as %s --help", command.Name, helpCode, helpOut, helpErr, command.Name)
			}
		})
	}
}

func TestCLISwitchSetHelp(t *testing.T) {
	want, stderr, code := runHelp(t, "switch", "--help")
	if code != 0 || stderr != "" || strings.TrimSpace(want) == "" {
		t.Fatalf("hostres switch --help: exit %d, stdout %q, stderr %q, want help on stdout and exit 0", code, want, stderr)
	}
	if !strings.Contains(want, "hostres switch set ") || !strings.Contains(want, "<key>") || !strings.Contains(want, "<value>") {
		t.Errorf("hostres switch --help must show real `hostres switch set ... <key> <value>` syntax:\n%s", want)
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "switch set --help", args: []string{"switch", "set", "--help"}},
		{name: "switch set -h", args: []string{"switch", "set", "-h"}},
		{name: "switch set with flag then --help", args: []string{"switch", "set", "-actor", "ops", "--help"}},
		{name: "switch set with flag then -h", args: []string{"switch", "set", "--actor", "ops", "-h"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, errs, code := runHelp(t, tc.args...)
			if code != 0 || out != want || errs != "" {
				t.Errorf("hostres %v: exit %d, stdout %q, stderr %q, want switch --help on stdout and exit 0", tc.args, code, out, errs)
			}
		})
	}
	t.Run("exec does not intercept payload --help after --", func(t *testing.T) {
		out, errs, code := runHelp(t, "exec", "--", "true", "--help")
		if code != cli.ExitUsage || out != "" || !strings.Contains(errs, "HOSTRES_LEASE missing") {
			t.Errorf("hostres exec -- true --help: exit %d, stdout %q, stderr %q, want ExitUsage (%d) from exec handler", code, out, errs, cli.ExitUsage)
		}
	})
	t.Run("run does not intercept payload --help after --", func(t *testing.T) {
		out, errs, code := runHelp(t, "run", "-ttl", "0", "--", "true", "--help")
		if code != cli.ExitUsage || out != "" || !strings.Contains(errs, "hostres run:") {
			t.Errorf("hostres run -ttl 0 -- true --help: exit %d, stdout %q, stderr %q, want ExitUsage (%d) from run handler", code, out, errs, cli.ExitUsage)
		}
	})
}

func TestCLIRunHelpEnvironment(t *testing.T) {
	out, errs, code := runHelp(t, "run", "--help")
	if code != 0 || errs != "" {
		t.Fatalf("hostres run --help: exit %d, stderr %q, want help on stdout and exit 0", code, errs)
	}
	for line := range strings.Lines(flagHelp(out, "scope")) {
		line = strings.ToLower(line)
		inherits := strings.Contains(line, "keeps the caller's environment") ||
			strings.Contains(line, "inherits the caller's environment") ||
			strings.Contains(line, "preserves the caller's environment")
		if inherits && strings.Contains(line, "service mode") && strings.Contains(line, "clean environment") &&
			strings.Contains(line, "grant") && strings.Contains(line, "hostres_*") && strings.Contains(line, "thread") {
			return
		}
	}
	t.Fatalf("--scope help needs one line explaining caller inheritance and the clean service environment with grant variables:\n%s", out)
}

func TestCLICommandTableValidation(t *testing.T) {
	probeCommandTable(t, "TestAcceptanceValidateCommandTable")
}

// Exported constructors in package cli must not expose unexported return types.
func TestCLIExportedAPIReturnsExportedTypes(t *testing.T) {
	cliDir := filepath.Join("..", "..", "cli")
	entries, err := os.ReadDir(cliDir)
	must(t, err)
	fset := token.NewFileSet()
	parsed := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(cliDir, name), nil, 0)
		must(t, err)
		parsed++
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || !fn.Name.IsExported() || fn.Type.Results == nil {
				continue
			}
			if fn.Recv != nil && !exportedReceiver(fn.Recv) {
				continue
			}
			for _, field := range fn.Type.Results.List {
				if bad := unexportedTypeIdent(field.Type); bad != "" {
					t.Errorf("cli.%s returns unexported type %q", fn.Name.Name, bad)
				}
			}
		}
	}
	if parsed == 0 {
		t.Fatal("parsed no non-test Go files in cli")
	}
}

func checkCommandUsage(t *testing.T, command helpCommand) {
	t.Helper()
	u := command.Usage
	if strings.TrimSpace(u) == "" || strings.ContainsAny(u, "\r\n") {
		t.Errorf("command %q needs a non-empty one-line usage, got %q", command.Name, u)
		return
	}
	prefix := "hostres " + command.Name
	if u != prefix && !strings.HasPrefix(u, prefix+" ") {
		t.Errorf("command %q usage %q must start with %q", command.Name, u, prefix)
	}
	hasFlags := hasFlagsPlaceholder(u)
	if len(command.Flags) == 0 && hasFlags {
		t.Errorf("flagless command %q usage %q must not advertise [flags]", command.Name, u)
	}
	if len(command.Flags) > 0 && !hasFlags {
		t.Errorf("command %q has %d flags so usage %q must include a [flags] placeholder", command.Name, len(command.Flags), u)
	}

	lower := strings.ToLower(u)
	idxFlags := strings.Index(lower, "flags]")
	switch command.Name {
	case "daemon":
		if u != "hostres daemon" {
			t.Errorf("daemon usage = %q, want %q", u, "hostres daemon")
		}
	case "exec":
		idxSep := strings.Index(u, " -- ")
		idxCmd := strings.Index(u, "<cmd>")
		if idxSep < 0 || idxCmd < idxSep {
			t.Errorf("exec usage %q must show `-- <cmd>` separator and command argument", u)
		}
	case "run":
		idxSep := strings.Index(u, " -- ")
		idxCmd := strings.Index(u, "<cmd>")
		if idxFlags < 0 || idxSep < idxFlags || idxCmd < idxSep {
			t.Errorf("run usage %q must show flags before `-- <cmd>`", u)
		}
	case "status", "metrics":
		if !strings.HasSuffix(lower, "flags]") {
			t.Errorf("%s usage %q should end with its flags placeholder (no positional arguments)", command.Name, u)
		}
	case "pause", "resume":
		idxClass := strings.Index(u, "<class>")
		if idxFlags < 0 || idxClass < idxFlags {
			t.Errorf("%s usage %q must show flags followed by <class>", command.Name, u)
		}
	case "switch":
		idxSet := strings.Index(u, " set ")
		idxKey := strings.Index(u, "<key>")
		idxVal := strings.Index(u, "<value>")
		if !strings.HasPrefix(u, "hostres switch set ") || idxSet < 0 || idxFlags < idxSet || idxKey < idxFlags || idxVal < idxKey {
			t.Errorf("switch usage %q must show `hostres switch set [flags] <key> <value>`", u)
		}
	case "revoke":
		idxID := strings.Index(u, "<lease-id>")
		if idxFlags < 0 || idxID < idxFlags {
			t.Errorf("revoke usage %q must show flags followed by <lease-id>", u)
		}
	}
}

func checkCommandHelpOutput(t *testing.T, command helpCommand, out string) {
	t.Helper()
	header := helpHeaderLines(out)
	if len(header) < 2 {
		t.Errorf("hostres %s --help must print both usage and summary before flags:\n%s", command.Name, out)
	} else {
		if header[0] != command.Usage && header[0] != "usage: "+command.Usage {
			t.Errorf("hostres %s --help first line = %q, want %q or %q", command.Name, header[0], command.Usage, "usage: "+command.Usage)
		}
		foundSummary := false
		wantSummary := normalHelp(command.Summary)
		for _, line := range header[1:] {
			if normalHelp(line) == wantSummary {
				foundSummary = true
				break
			}
		}
		if !foundSummary {
			t.Errorf("hostres %s --help header lacks summary %q:\n%s", command.Name, command.Summary, out)
		}
	}

	if len(command.Flags) == 0 {
		if hasFlagsPlaceholder(out) {
			t.Errorf("flagless command %s --help must not print [flags]:\n%s", command.Name, out)
		}
		for line := range strings.Lines(out) {
			fields := strings.Fields(line)
			if len(fields) > 0 && strings.HasPrefix(fields[0], "-") {
				t.Errorf("flagless command %s --help printed unexpected flag line %q", command.Name, strings.TrimSpace(line))
			}
		}
		return
	}

	for _, f := range command.Flags {
		block := normalHelp(flagHelp(out, f.Name))
		if strings.TrimSpace(f.Description) == "" || block == "" || !strings.Contains(block, normalHelp(f.Description)) {
			t.Errorf("--%s has no matching description %q in help: %q", f.Name, f.Description, block)
		}
		quoted := "(default " + strconv.Quote(f.Default) + ")"
		plain := "(default " + f.Default + ")"
		if !strings.Contains(block, quoted) && (f.Default == "" || !strings.Contains(block, plain)) {
			t.Errorf("--%s has no default %q in help: %q", f.Name, f.Default, block)
		}
	}
}

func hasFlagsPlaceholder(s string) bool {
	lower := strings.ToLower(s)
	return strings.Contains(lower, "[") && strings.Contains(lower, "flags]")
}

func helpHeaderLines(output string) []string {
	var header []string
	for line := range strings.Lines(output) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if strings.HasPrefix(fields[0], "-") {
			break
		}
		header = append(header, strings.TrimSpace(line))
	}
	return header
}

func findTopHelpRow(top, name, summary string) (indent, summaryCol int, ok bool) {
	wantSummary := normalHelp(summary)
	for line := range strings.Lines(top) {
		line = strings.TrimRight(line, "\r\n")
		if strings.Contains(line, "\t") {
			continue
		}
		trimmed := strings.TrimLeft(line, " ")
		ind := len(line) - len(trimmed)
		rest, matched := strings.CutPrefix(trimmed, name)
		if !matched || rest == "" || rest[0] != ' ' {
			continue
		}
		afterSpaces := strings.TrimLeft(rest, " ")
		gap := len(rest) - len(afterSpaces)
		if gap < 2 {
			continue
		}
		if normalHelp(afterSpaces) == wantSummary {
			return ind, ind + len(name) + gap, true
		}
	}
	return 0, 0, false
}

func normalHelp(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func flagHelp(output, name string) string {
	lines := strings.Split(output, "\n")
	start := -1
	for i, line := range lines {
		fields := strings.Fields(line)
		if len(fields) == 0 || !strings.HasPrefix(fields[0], "-") {
			continue
		}
		if start >= 0 {
			return strings.Join(lines[start:i], "\n")
		}
		if strings.TrimLeft(fields[0], "-") == name {
			start = i
		}
	}
	if start < 0 {
		return ""
	}
	return strings.Join(lines[start:], "\n")
}

func exportedReceiver(recv *ast.FieldList) bool {
	if len(recv.List) == 0 {
		return false
	}
	expr := recv.List[0].Type
	for {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		case *ast.Ident:
			return ast.IsExported(e.Name)
		default:
			return false
		}
	}
}

func unexportedTypeIdent(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		if !ast.IsExported(e.Name) && !isPredeclaredType(e.Name) {
			return e.Name
		}
	case *ast.StarExpr:
		return unexportedTypeIdent(e.X)
	case *ast.ArrayType:
		return unexportedTypeIdent(e.Elt)
	case *ast.Ellipsis:
		return unexportedTypeIdent(e.Elt)
	case *ast.ChanType:
		return unexportedTypeIdent(e.Value)
	case *ast.MapType:
		if bad := unexportedTypeIdent(e.Key); bad != "" {
			return bad
		}
		return unexportedTypeIdent(e.Value)
	case *ast.IndexExpr:
		if bad := unexportedTypeIdent(e.X); bad != "" {
			return bad
		}
		return unexportedTypeIdent(e.Index)
	case *ast.IndexListExpr:
		if bad := unexportedTypeIdent(e.X); bad != "" {
			return bad
		}
		for _, idx := range e.Indices {
			if bad := unexportedTypeIdent(idx); bad != "" {
				return bad
			}
		}
	case *ast.FuncType:
		for _, list := range []*ast.FieldList{e.Params, e.Results} {
			if list == nil {
				continue
			}
			for _, f := range list.List {
				if bad := unexportedTypeIdent(f.Type); bad != "" {
					return bad
				}
			}
		}
	}
	return ""
}

func isPredeclaredType(name string) bool {
	switch name {
	case "any", "bool", "byte", "comparable",
		"complex64", "complex128", "error",
		"float32", "float64",
		"int", "int8", "int16", "int32", "int64",
		"rune", "string",
		"uint", "uint8", "uint16", "uint32", "uint64", "uintptr":
		return true
	default:
		return false
	}
}

// An overlay lets the probe exercise the executable's private table as a Go test in its own package.
func probeCommandTable(t *testing.T, test string) []byte {
	t.Helper()
	root, err := filepath.Abs("../..")
	must(t, err)
	dir := t.TempDir()
	source := filepath.Join(dir, "command_table_test.go")
	overlay := filepath.Join(dir, "overlay.json")
	result := filepath.Join(dir, "commands.json")
	must(t, os.WriteFile(source, []byte(commandTableProbe), 0o600))
	data, err := json.Marshal(map[string]map[string]string{"Replace": {
		filepath.Join(root, "cmd", "hostres", "acceptance_command_table_test.go"): source,
	}})
	must(t, err)
	must(t, os.WriteFile(overlay, data, 0o600))

	ctx, cancel := context.WithTimeout(context.Background(), livenessLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "test", "-count=1", "-overlay", overlay, "./cmd/hostres", "-run", test)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "HOSTRES_ACCEPTANCE_COMMAND_TABLE="+result)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("probe the hostres dispatch table (%s): %v\n%s", test, err, out)
	}
	if test == "TestAcceptanceReadCommandTable" {
		data, err = os.ReadFile(result)
		must(t, err)
		return data
	}
	return nil
}

const commandTableProbe = `package main

import (
	"encoding/json"
	"flag"
	"os"
	"slices"
	"testing"
)

func TestAcceptanceReadCommandTable(t *testing.T) {
	type flagHelp struct{ Name, Description, Default string }
	type commandHelp struct {
		Name, Usage, Summary string
		Flags                []flagHelp
	}
	var commands []commandHelp
	for _, c := range commandTable() {
		if c.flags == nil {
			t.Fatalf("command %q has no FlagSet", c.name)
		}
		if c.run == nil {
			t.Fatalf("command %q has no handler", c.name)
		}
		view := commandHelp{Name: c.name, Usage: c.usage, Summary: c.summary}
		c.flags.VisitAll(func(f *flag.Flag) {
			_, description := flag.UnquoteUsage(f)
			view.Flags = append(view.Flags, flagHelp{f.Name, description, f.DefValue})
		})
		commands = append(commands, view)
	}
	data, err := json.Marshal(commands)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("HOSTRES_ACCEPTANCE_COMMAND_TABLE"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAcceptanceValidateCommandTable(t *testing.T) {
	commands := commandTable()
	if len(commands) == 0 {
		t.Fatal("empty dispatch table")
	}
	validExtra := func() command {
		extra := commands[0]
		extra.name = "extra-command"
		extra.usage = "hostres extra-command"
		extra.summary = "An extra command"
		extra.flags = flag.NewFlagSet(extra.name, flag.ContinueOnError)
		extra.run = func([]string) int { return 0 }
		return extra
	}
	entries := append(slices.Clone(commands), validExtra())
	if err := validateCommands(entries); err != nil {
		t.Fatalf("valid extra command rejected: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*command)
	}{
		{"empty name", func(c *command) { c.name = "" }},
		{"whitespace name", func(c *command) { c.name = " \t" }},
		{"empty summary", func(c *command) { c.summary = "" }},
		{"whitespace summary", func(c *command) { c.summary = " \t" }},
		{"newline summary", func(c *command) { c.summary = "first line\nsecond line" }},
		{"carriage-return summary", func(c *command) { c.summary = "first line\rsecond line" }},
		{"empty usage", func(c *command) { c.usage = "" }},
		{"whitespace usage", func(c *command) { c.usage = " \t" }},
		{"newline usage", func(c *command) { c.usage = "hostres extra-command\nsecond line" }},
		{"carriage-return usage", func(c *command) { c.usage = "hostres extra-command\rsecond line" }},
		{"nil flags", func(c *command) { c.flags = nil }},
		{"nil run", func(c *command) { c.run = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testEntries := append(slices.Clone(commands), validExtra())
			tc.mutate(&testEntries[len(testEntries)-1])
			if err := validateCommands(testEntries); err == nil {
				t.Errorf("invalid extra command accepted (%s)", tc.name)
			}
		})
	}
}
`
