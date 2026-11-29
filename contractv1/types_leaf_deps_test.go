package contractv1_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/types"
)

// TestTypesLeafDeps verifies that the models-only leaf package contractv1/types pulls in
// no validator, IO, network, regexp, or stdlib packages at all: its go list -deps closure
// is strictly {contractv1/enum, contractv1/types} on both host and darwin/arm64 (docs/ARCHITECTURE.md §2).
func TestTypesLeafDeps(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"github.com/Shiftuia/hostres/contractv1/enum",
		"github.com/Shiftuia/hostres/contractv1/types",
	}
	forbiddenPrefixes := []string{
		"os", "io/fs", "net", "math/rand", "regexp", "unsafe", "reflect", "fmt", "encoding/json", "syscall",
	}
	for _, target := range []struct{ name, goos, goarch string }{
		{"host", "", ""},
		{"darwin/arm64", "darwin", "arm64"},
	} {
		cmd := exec.Command("go", "list", "-deps", "./contractv1/types")
		cmd.Dir = root
		cmd.Env = os.Environ()
		if target.goos != "" {
			cmd.Env = append(cmd.Env, "GOOS="+target.goos, "GOARCH="+target.goarch, "CGO_ENABLED=0")
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: go list -deps ./contractv1/types: %v\n%s", target.name, err, stderr.String())
		}
		got := slices.Sorted(slices.Values(strings.Fields(string(out))))
		for _, dep := range got {
			if strings.Contains(dep, "jsonschema") {
				t.Errorf("%s: contractv1/types depends on forbidden jsonschema package %q", target.name, dep)
			}
			for _, bad := range forbiddenPrefixes {
				if dep == bad || strings.HasPrefix(dep, bad+"/") {
					t.Errorf("%s: contractv1/types depends on forbidden package %q", target.name, dep)
				}
			}
		}
		if !slices.Equal(want, got) {
			t.Errorf("%s: go list -deps ./contractv1/types\nwant: %v\ngot:  %v", target.name, want, got)
		}
	}
}

func TestParseTimestampAndLeafAlias(t *testing.T) {
	ts := types.Timestamp("2026-11-26T09:12:00.123456789012Z")
	if ts.String() != "2026-11-26T09:12:00.123456789012Z" {
		t.Fatalf("String() = %q", ts.String())
	}
	parsed, err := contractv1.ParseTimestamp(ts)
	if err != nil {
		t.Fatalf("ParseTimestamp(%q): %v", ts, err)
	}
	want := time.Date(2026, 11, 26, 9, 12, 0, 123456789, time.UTC)
	if !parsed.Equal(want) {
		t.Fatalf("ParseTimestamp = %v, want %v", parsed, want)
	}
}
