// The released contract: what the working tree is compared with, so that a
// refreshed hash cannot stand in for a version decision.

package main

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// mainBranch is the branch whose merge base with HEAD holds the released contract.
const mainBranch = "origin/main"

type release struct {
	commit  string
	version version
	content map[string]string
}

// baseRelease reads the contract of the merge base of HEAD and mainBranch, or
// of the last reachable tag when that has no manifest to offer. It can skip
// comparison only before any tag carries a manifest. A checkout in which
// neither commit resolves is an error.
func baseRelease(root string) (*release, string, error) {
	switch _, err := os.Lstat(filepath.Join(root, ".git")); {
	case errors.Is(err, fs.ErrNotExist):
		return nil, "not a git checkout", nil
	case err != nil:
		return nil, "", err
	}
	var resolved bool
	var failures []error
	for _, args := range [][]string{
		{"merge-base", "HEAD", mainBranch},
		{"describe", "--tags", "--abbrev=0"},
	} {
		out, err := git(root, args...)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		resolved = true
		commit := strings.TrimSpace(string(out))
		listed, err := git(root, "ls-tree", "--name-only", commit, "--", manifestPath)
		if err != nil {
			return nil, "", err
		}
		if len(listed) == 0 {
			continue
		}
		r, err := readRelease(root, commit)
		if err != nil {
			return nil, "", fmt.Errorf("contract at %s: %w", commit, err)
		}
		return r, "", nil
	}
	if !resolved {
		return nil, "", fmt.Errorf("no commit to compare the contract with; fetch %s or the tags:\n%w",
			mainBranch, errors.Join(failures...))
	}
	tags, err := git(root, "for-each-ref", "--format=%(refname)", "refs/tags")
	if err != nil {
		return nil, "", err
	}
	for _, tag := range strings.Fields(string(tags)) {
		listed, err := git(root, "ls-tree", "--name-only", tag, "--", manifestPath)
		if err != nil {
			return nil, "", err
		}
		if len(listed) > 0 {
			return nil, "", fmt.Errorf("no baseline manifest at the merge base or last reachable tag, but %s carries one; rebase onto %s with a manifest",
				strings.TrimPrefix(tag, "refs/tags/"), mainBranch)
		}
	}
	return nil, "no earlier commit records a manifest", nil
}

// readRelease reads contracts/ as the commit has it.
func readRelease(root, commit string) (*release, error) {
	archive, err := git(root, "archive", "--format=tar", commit, "--", contractsDir)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	for r := tar.NewReader(bytes.NewReader(archive)); ; {
		hdr, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		name, ok := strings.CutPrefix(hdr.Name, contractsDir+"/")
		if !ok || hdr.Typeflag != tar.TypeReg {
			continue
		}
		if files[name], err = io.ReadAll(r); err != nil {
			return nil, err
		}
	}
	m, err := parse(files[manifestName])
	if err != nil {
		return nil, err
	}
	content, err := hashContent(files)
	if err != nil {
		return nil, err
	}
	return &release{commit: commit, version: m.Version, content: content}, nil
}

func git(root string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}
