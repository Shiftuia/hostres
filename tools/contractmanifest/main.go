// Command contractmanifest ties the contract version to the schema content.
// contracts/manifest.json records the version and one canonical hash per schema
// file, so a schema cannot change without someone choosing a version bump.
//
// Usage:
//
//	contractmanifest check
//	contractmanifest update -bump patch|minor|major
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const manifestPath = "contracts/manifest.json"

type version struct {
	Major int `json:"major"`
	Minor int `json:"minor"`
	Patch int `json:"patch"`
}

func (v version) String() string { return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch) }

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
	if err := run(".", os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "contract manifest:", err)
		os.Exit(1)
	}
}

func run(root string, args []string, stdout io.Writer) error {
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
		return check(root)
	case "update":
		return update(root, level, stdout)
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func check(root string) error {
	m, err := load(root)
	if err != nil {
		return err
	}
	current, err := hashSchemas(root)
	if err != nil {
		return err
	}
	if stale := differences(m.Schemas, current); len(stale) > 0 {
		return fmt.Errorf("%s (version %s) is stale:\n  %s\n"+
			"Classify the change by the versioning rule of the wire contract, then run %s",
			manifestPath, m.Version, strings.Join(stale, "\n  "), "`make contract-manifest BUMP=patch|minor|major`")
	}
	return nil
}

func update(root, level string, stdout io.Writer) error {
	m, err := load(root)
	if err != nil {
		return err
	}
	current, err := hashSchemas(root)
	if err != nil {
		return err
	}
	if len(differences(m.Schemas, current)) == 0 {
		return fmt.Errorf("no schema differs from %s; the version stays %s", manifestPath, m.Version)
	}
	next, err := m.Version.bump(level)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(manifest{Version: next, Schemas: current}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, manifestPath), append(raw, '\n'), 0o644); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "contract version %s -> %s; run `make contracts`\n", m.Version, next)
	return err
}

func load(root string) (manifest, error) {
	raw, err := os.ReadFile(filepath.Join(root, manifestPath))
	if err != nil {
		return manifest{}, err
	}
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

// hashSchemas hashes every schema of every contract namespace, keyed by its
// slash path below contracts/.
func hashSchemas(root string) (map[string]string, error) {
	paths, err := filepath.Glob(filepath.Join(root, "contracts", "v*", "*.schema.json"))
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, errors.New("no schema files under contracts/")
	}
	out := make(map[string]string, len(paths))
	for _, p := range paths {
		key := filepath.Base(filepath.Dir(p)) + "/" + filepath.Base(p)
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		sum, err := canonicalHash(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		out[key] = sum
	}
	return out, nil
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

func differences(recorded, current map[string]string) []string {
	var out []string
	for _, key := range slices.Sorted(maps.Keys(current)) {
		switch old, ok := recorded[key]; {
		case !ok:
			out = append(out, key+": not in the manifest")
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
