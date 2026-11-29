// Command contractmanifest ties the contract version to the contract content.
// contracts/manifest.json records the version and one canonical hash per schema
// file, so a schema cannot change without being recorded. A file under
// contracts/ that differs from the released contract also needs a version above
// the released one; which bump it needs is for review.
//
// Usage:
//
//	contractmanifest check
//	contractmanifest update -bump patch|minor|major
package main

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	contractsDir = "contracts"
	manifestName = "manifest.json"
	manifestPath = contractsDir + "/" + manifestName

	recordHint = "Classify the change by the versioning rule of the wire contract, then run " +
		"`make contract-manifest BUMP=patch|minor|major`"
)

type version struct {
	Major int `json:"major"`
	Minor int `json:"minor"`
	Patch int `json:"patch"`
}

func (v version) String() string { return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch) }

func (v version) above(other version) bool {
	return cmp.Or(
		cmp.Compare(v.Major, other.Major),
		cmp.Compare(v.Minor, other.Minor),
		cmp.Compare(v.Patch, other.Patch),
	) > 0
}

func (v version) bump(level string) (version, error) {
	switch level {
	case "major":
		return version{Major: v.Major + 1}, nil
	case "minor":
		return version{Major: v.Major, Minor: v.Minor + 1}, nil
	case "patch":
		return version{Major: v.Major, Minor: v.Minor, Patch: v.Patch + 1}, nil
	default:
		return version{}, fmt.Errorf("-bump must be patch, minor or major, not %q", level)
	}
}

type manifest struct {
	Version version           `json:"version"`
	Schemas map[string]string `json:"schemas"`
}

func main() {
	if err := run(".", os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "contract manifest:", err)
		os.Exit(1)
	}
}

func run(root string, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: contractmanifest check | update -bump patch|minor|major")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	var level string
	if args[0] == "update" {
		flags.StringVar(&level, "bump", "", "patch, minor or major")
	}
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	switch args[0] {
	case "check":
		return check(root, stderr)
	case "update":
		return update(root, level, stdout)
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func check(root string, warnings io.Writer) error {
	m, current, err := workingTree(root)
	if err != nil {
		return err
	}
	if stale := differences(m.Schemas, schemasOf(current), "not in the manifest"); len(stale) > 0 {
		return fmt.Errorf("%s (version %s) is stale:\n  %s\n%s",
			manifestPath, m.Version, strings.Join(stale, "\n  "), recordHint)
	}
	base, reason, err := baseRelease(root)
	if err != nil {
		return err
	}
	if base == nil {
		_, err = fmt.Fprintf(warnings, "contract manifest: version %s not compared: %s\n", m.Version, reason)
		return err
	}
	if changed := differences(base.content, current, "added"); len(changed) > 0 && !m.Version.above(base.version) {
		return fmt.Errorf("contract content differs from commit %s, so the version must be above %s, not %s:\n  %s\n%s",
			base.commit, base.version, m.Version, strings.Join(changed, "\n  "), recordHint)
	}
	return nil
}

func update(root, level string, stdout io.Writer) error {
	m, current, err := workingTree(root)
	if err != nil {
		return err
	}
	schemas := schemasOf(current)
	if len(differences(m.Schemas, schemas, "not in the manifest")) == 0 {
		// Only schemas are recorded; the released contract shows that another file needs a bump.
		base, _, err := baseRelease(root)
		if err != nil {
			return err
		}
		if base == nil || m.Version.above(base.version) || maps.Equal(base.content, current) {
			return fmt.Errorf("nothing to record in %s; the version stays %s", manifestPath, m.Version)
		}
	}
	next, err := m.Version.bump(level)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(manifest{Version: next, Schemas: schemas}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, manifestPath), append(raw, '\n'), 0o644); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "contract version %s -> %s; run `make contracts`\n", m.Version, next)
	return err
}

// workingTree reads the manifest and hashes the covered files under contracts/.
func workingTree(root string) (manifest, map[string]string, error) {
	dir := os.DirFS(filepath.Join(root, contractsDir))
	files := map[string][]byte{}
	err := fs.WalkDir(dir, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		files[name], err = fs.ReadFile(dir, name)
		return err
	})
	if err != nil {
		return manifest{}, nil, err
	}
	raw, ok := files[manifestName]
	if !ok {
		return manifest{}, nil, fmt.Errorf("%s: %w", manifestPath, fs.ErrNotExist)
	}
	m, err := parse(raw)
	if err != nil {
		return manifest{}, nil, err
	}
	content, err := hashContent(files)
	if err != nil {
		return manifest{}, nil, err
	}
	if len(schemasOf(content)) == 0 {
		return manifest{}, nil, errors.New("no schema files under contracts/")
	}
	return m, content, nil
}

func parse(raw []byte) (manifest, error) {
	var m manifest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return manifest{}, fmt.Errorf("%s: %w", manifestPath, err)
	}
	if v := m.Version; v.Major < 1 || v.Minor < 0 || v.Patch < 0 {
		return manifest{}, fmt.Errorf("%s: incomplete or negative version %s", manifestPath, v)
	}
	return m, nil
}

// isSchema reports whether the slash path below contracts/ is a schema of a
// contract namespace.
func isSchema(name string) bool {
	namespace, file, ok := strings.Cut(name, "/")
	return ok && strings.HasPrefix(namespace, "v") && !strings.Contains(file, "/") &&
		strings.HasSuffix(file, ".schema.json")
}

// hashContent hashes the covered files, keyed by their slash path below
// contracts/. Everything a client can pin is covered: all but the manifest
// itself and the Go code that embeds the schemas. A schema is hashed by its
// parsed document; any other file, examples included, byte for byte.
func hashContent(files map[string][]byte) (map[string]string, error) {
	out := make(map[string]string, len(files))
	for name, raw := range files {
		switch {
		case name == manifestName || strings.HasSuffix(name, ".go"):
		case isSchema(name):
			sum, err := canonicalHash(raw)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			out[name] = sum
		default:
			sum := sha256.Sum256(raw)
			out[name] = hex.EncodeToString(sum[:])
		}
	}
	return out, nil
}

func schemasOf(content map[string]string) map[string]string {
	out := maps.Clone(content)
	maps.DeleteFunc(out, func(name, _ string) bool { return !isSchema(name) })
	return out
}

// canonicalHash is independent of layout and key order: the document is parsed
// and re-encoded with sorted keys. Number literals are kept as written.
func canonicalHash(raw []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return "", err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", errors.New("data after the JSON document")
	}
	canonical, err := json.Marshal(doc)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// differences names the files whose hash differs between two states, calling a
// file that only the current one has by the added label.
func differences(recorded, current map[string]string, added string) []string {
	var out []string
	for _, key := range slices.Sorted(maps.Keys(current)) {
		switch old, ok := recorded[key]; {
		case !ok:
			out = append(out, key+": "+added)
		case old != current[key]:
			out = append(out, key+": changed")
		}
	}
	for _, key := range slices.Sorted(maps.Keys(recorded)) {
		if _, ok := current[key]; !ok {
			out = append(out, key+": removed")
		}
	}
	return out
}
