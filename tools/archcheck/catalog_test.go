package archcheck

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

// catalogName is the repository's self-description: the catalog v2 entries for
// the services this repository owns, concatenated unchanged into the host
// catalog by an aggregator outside this repository.
const catalogName = "catalog.yaml"

// catalogReviewFloor is the day the catalog entry was first written; a review
// date only moves forward from it.
const catalogReviewFloor = "2026-12-14"

// catalogFile and catalogEntry are the catalog v2 shape, key for key; the
// strict decode refuses any other key, so an entry stays one the aggregator
// accepts. Keys whose value type the catalog leaves open decode into any.
type catalogFile struct {
	Version  int            `yaml:"version"`
	Services []catalogEntry `yaml:"services"`
}

type catalogEntry struct {
	Name           string            `yaml:"name"`
	Path           string            `yaml:"path"`
	Status         string            `yaml:"status"`
	Type           string            `yaml:"type"`
	Port           *int              `yaml:"port"`
	HostPorts      []any             `yaml:"host_ports"`
	PortAccess     any               `yaml:"port_access"`
	Domain         any               `yaml:"domain"`
	DomainAlias    any               `yaml:"domain_alias"`
	PublicDomain   any               `yaml:"public_domain"`
	Description    string            `yaml:"description"`
	GitRemote      string            `yaml:"git_remote"`
	Owner          any               `yaml:"owner"`
	LastReviewed   string            `yaml:"last_reviewed"`
	RunsAs         any               `yaml:"runs_as"`
	ScheduleOwner  any               `yaml:"schedule_owner"`
	Schedule       any               `yaml:"schedule"`
	OneShot        any               `yaml:"one_shot"`
	HealthPath     string            `yaml:"health_path"`
	SystemdUnits   []string          `yaml:"systemd_units"`
	ComposeProject string            `yaml:"compose_project"`
	Interface      *catalogInterface `yaml:"interface"`
	State          []any             `yaml:"state"`
	Callers        []string          `yaml:"callers"`
}

type catalogInterface struct {
	Kind     string `yaml:"kind"`
	BaseURL  string `yaml:"base_url"`
	SpecURL  string `yaml:"spec_url"`
	DocsURL  string `yaml:"docs_url"`
	Auth     any    `yaml:"auth"`
	Writes   any    `yaml:"writes"`
	Audience string `yaml:"audience"`
}

var (
	catalogStatuses       = []string{"active", "paused", "archived", "decommissioned"}
	catalogTypes          = []string{"docker-compose", "systemd-user", "systemd-system"}
	catalogInterfaceKinds = []string{"none", "rest", "rest-openapi", "cli", "files"}
	catalogAudiences      = []string{"lan", "public"}
)

func oneOf(v string, set []string) bool {
	for _, s := range set {
		if v == s {
			return true
		}
	}
	return false
}

// decodeCatalog decodes data strictly: unknown keys and mistyped values fail.
func decodeCatalog(data []byte) (catalogFile, error) {
	var c catalogFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	err := dec.Decode(&c)
	return c, err
}

func loadCatalog(t *testing.T) (string, catalogFile, []byte) {
	t.Helper()
	root := repoRoot(t)
	data, err := os.ReadFile(filepath.Join(root, catalogName))
	if err != nil {
		t.Fatalf("the repository root holds no readable %s: %v", catalogName, err)
	}
	c, err := decodeCatalog(data)
	if err != nil {
		t.Fatalf("%s is not a catalog v2 file: %v", catalogName, err)
	}
	return root, c, data
}

// repoFiles reads every tracked or new, not ignored, file except the catalog
// itself, so a catalog value is checked against what the repository says
// elsewhere and never against its own text.
func repoFiles(t *testing.T, root string) map[string][]byte {
	t.Helper()
	cmd := exec.Command("git", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	files := map[string][]byte{}
	for _, name := range strings.Split(string(out), "\x00") {
		if name == "" || name == catalogName {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted in the work tree, not yet staged
		}
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		files[name] = data
	}
	return files
}

// socketNames returns the base names of every token in text that ends in
// ".sock", sorted and without duplicates.
func socketNames(text string) []string {
	seen := map[string]bool{}
	for _, tok := range strings.FieldsFunc(text, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == ',' || r == ';' || r == '`' || r == '(' || r == ')' || r == '"' || r == '\''
	}) {
		tok = strings.TrimRight(tok, ".:")
		if strings.HasSuffix(tok, ".sock") {
			seen[path.Base(tok)] = true
		}
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// repoPath resolves an interface path that must exist inside this repository.
func repoPath(t *testing.T, root, service, key, p string) (string, bool) {
	t.Helper()
	clean := path.Clean(p)
	if p == "" || path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
		t.Errorf("%s: interface.%s %q is not a path inside this repository", service, key, p)
		return "", false
	}
	full := filepath.Join(root, filepath.FromSlash(clean))
	if _, err := os.Stat(full); err != nil {
		t.Errorf("%s: interface.%s %q does not exist: %v", service, key, p, err)
		return "", false
	}
	return full, true
}

func TestCatalogDecodeIsStrict(t *testing.T) {
	ok := "version: 2\nservices:\n  - name: x\n    port: null\n    last_reviewed: 2026-12-14\n    interface: {kind: none}\n    callers: [any client]\n"
	c, err := decodeCatalog([]byte(ok))
	if err != nil {
		t.Fatalf("valid catalog refused: %v", err)
	}
	if c.Services[0].LastReviewed != "2026-12-14" {
		t.Errorf("an unquoted date decodes to %q", c.Services[0].LastReviewed)
	}
	for name, bad := range map[string]string{
		"unknown top key":       "version: 2\nservices: []\nunits: [a]\n",
		"unknown entry key":     "version: 2\nservices:\n  - name: x\n    calls: [y]\n",
		"unknown interface key": "version: 2\nservices:\n  - name: x\n    interface: {kind: rest, spec: a}\n",
		"port as text":          "version: 2\nservices:\n  - name: x\n    port: unix\n",
	} {
		if _, err := decodeCatalog([]byte(bad)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if got := socketNames("unix:/run/user/1/hostres/a.sock, unix:$XDG_RUNTIME_DIR/hostres/b.sock `a.sock`."); strings.Join(got, "|") != "a.sock|b.sock" {
		t.Errorf("socketNames: got %v", got)
	}
}

// TestCatalogUsesTheV2EntryShape pins the file shape: version 2, a services
// list, every enumerated value from its catalog set, a dated review and a
// description of at most three lines.
func TestCatalogUsesTheV2EntryShape(t *testing.T) {
	_, c, _ := loadCatalog(t)
	if c.Version != 2 {
		t.Errorf("version = %d, want 2", c.Version)
	}
	if len(c.Services) == 0 {
		t.Fatal("services is empty")
	}
	names := map[string]bool{}
	for i, e := range c.Services {
		if e.Name == "" {
			t.Errorf("services[%d] has no name", i)
		}
		if names[e.Name] {
			t.Errorf("service %q is listed twice", e.Name)
		}
		names[e.Name] = true
		if !oneOf(e.Status, catalogStatuses) {
			t.Errorf("%s: status %q is not one of %v", e.Name, e.Status, catalogStatuses)
		}
		if !oneOf(e.Type, catalogTypes) {
			t.Errorf("%s: type %q is not one of %v", e.Name, e.Type, catalogTypes)
		}
		switch e.Type {
		case "docker-compose":
			if e.ComposeProject == "" {
				t.Errorf("%s: a docker-compose service names its compose_project", e.Name)
			}
		case "systemd-user", "systemd-system":
			if len(e.SystemdUnits) == 0 {
				t.Errorf("%s: a %s service lists its systemd_units", e.Name, e.Type)
			}
		}
		if e.Interface == nil {
			t.Errorf("%s: no interface", e.Name)
		} else {
			if !oneOf(e.Interface.Kind, catalogInterfaceKinds) {
				t.Errorf("%s: interface.kind %q is not one of %v", e.Name, e.Interface.Kind, catalogInterfaceKinds)
			}
			if e.Interface.Audience != "" && !oneOf(e.Interface.Audience, catalogAudiences) {
				t.Errorf("%s: interface.audience %q is not one of %v", e.Name, e.Interface.Audience, catalogAudiences)
			}
		}
		if day, err := time.Parse(time.DateOnly, e.LastReviewed); err != nil {
			t.Errorf("%s: last_reviewed %q is not a YYYY-MM-DD date", e.Name, e.LastReviewed)
		} else if floor, _ := time.Parse(time.DateOnly, catalogReviewFloor); day.Before(floor) {
			t.Errorf("%s: last_reviewed %s predates the catalog entry (%s)", e.Name, e.LastReviewed, catalogReviewFloor)
		}
		desc := strings.TrimSpace(e.Description)
		if desc == "" {
			t.Errorf("%s: no description", e.Name)
		} else if lines := strings.Count(desc, "\n") + 1; lines > 3 {
			t.Errorf("%s: description has %d lines, at most 3", e.Name, lines)
		}
		if len(e.Callers) == 0 {
			t.Errorf("%s: callers is empty", e.Name)
		}
	}
}

// TestCatalogListsExactlyThisRepoService pins the set of entries to the one
// service this module builds, named after the module, with the module's own
// repository as its remote.
func TestCatalogListsExactlyThisRepoService(t *testing.T) {
	_, c, _ := loadCatalog(t)
	want := path.Base(module)
	var got []string
	for _, e := range c.Services {
		got = append(got, e.Name)
	}
	if strings.Join(got, "|") != want {
		t.Fatalf("services = %v, want exactly [%s]", got, want)
	}
	remote := strings.TrimSuffix(strings.TrimSuffix(strings.ReplaceAll(c.Services[0].GitRemote, ":", "/"), "/"), ".git")
	if !strings.HasSuffix(remote, module) {
		t.Errorf("git_remote %q does not name the module repository %s", c.Services[0].GitRemote, module)
	}
}

// TestCatalogEntryMatchesTheRepo checks the entry against what the repository
// declares elsewhere: the daemon is a user unit the repository names, it
// listens on no TCP port, its base_url names exactly the sockets the specs
// define, its interface spec is a path in this repository, and callers are
// roles, never client names.
func TestCatalogEntryMatchesTheRepo(t *testing.T) {
	root, c, raw := loadCatalog(t)
	files := repoFiles(t, root)
	for _, e := range c.Services {
		if e.Status != "active" {
			t.Errorf("%s: status %q, want active: the daemon runs on the host", e.Name, e.Status)
		}
		if e.Type != "systemd-user" {
			t.Errorf("%s: type %q, want systemd-user: the daemon runs under the user manager", e.Name, e.Type)
		}
		for _, unit := range e.SystemdUnits {
			named := false
			for _, data := range files {
				named = named || bytes.Contains(data, []byte(unit))
			}
			if !named {
				t.Errorf("%s: unit %q is named nowhere else in the repository", e.Name, unit)
			}
		}
		// The broker serves only on same-UID UNIX sockets: no TCP listener,
		// no published binding and no domain routed to it.
		if e.Port != nil {
			t.Errorf("%s: port = %d, want null: the daemon has no TCP listener", e.Name, *e.Port)
		}
		if len(e.HostPorts) != 0 {
			t.Errorf("%s: host_ports = %v, want none", e.Name, e.HostPorts)
		}
		for key, v := range map[string]any{"domain": e.Domain, "domain_alias": e.DomainAlias, "public_domain": e.PublicDomain} {
			if v != nil && v != "" {
				t.Errorf("%s: %s = %v, want none: nothing is routed to a UNIX socket", e.Name, key, v)
			}
		}
		if e.ComposeProject != "" {
			t.Errorf("%s: compose_project %q on a systemd service", e.Name, e.ComposeProject)
		}
		if e.HealthPath != "" {
			named := false
			for name, data := range files {
				named = named || (strings.HasPrefix(name, "openspec/specs/") && bytes.Contains(data, []byte(e.HealthPath)))
			}
			if !named {
				t.Errorf("%s: health_path %q is no route the specs name", e.Name, e.HealthPath)
			}
		}
		if e.Interface == nil {
			continue
		}
		in := e.Interface
		if in.Kind != "rest" {
			t.Errorf("%s: interface.kind %q, want rest: the wire contract is JSON Schema message schemas, not an OpenAPI document", e.Name, in.Kind)
		}
		if in.Audience == "public" {
			t.Errorf("%s: interface.audience public for a same-UID socket", e.Name)
		}
		var specSockets strings.Builder
		for name, data := range files {
			if strings.HasPrefix(name, "openspec/specs/") {
				specSockets.Write(data)
				specSockets.WriteByte('\n')
			}
		}
		want := socketNames(specSockets.String())
		if len(want) == 0 {
			t.Fatal("the specs name no socket")
		}
		if got := socketNames(in.BaseURL); strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%s: interface.base_url %q names sockets %v, want the specs' sockets %v", e.Name, in.BaseURL, got, want)
		}
		if dir, ok := repoPath(t, root, e.Name, "spec_url", in.SpecURL); ok {
			if schemas, _ := filepath.Glob(filepath.Join(dir, "*.schema.json")); len(schemas) == 0 {
				t.Errorf("%s: interface.spec_url %q is no directory of contract schemas", e.Name, in.SpecURL)
			}
		}
		// docs_url may be a web address; a relative one points into this repository.
		if in.DocsURL != "" && !strings.Contains(in.DocsURL, "://") {
			repoPath(t, root, e.Name, "docs_url", in.DocsURL)
		}
	}
	if n := clientWord(string(raw)); n != "" {
		t.Errorf("%s names the client %q: callers are declared by role", catalogName, n)
	}
}
