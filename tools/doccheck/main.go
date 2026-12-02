// Command doccheck keeps the agent-facing documentation small and true.
//
// It fails when Markdown appears outside the allowed tree, when the OpenSpec
// capability specs break their shape, their 500-character requirement limit
// or their byte budget, when AGENTS.md or the decision log outgrow their byte
// budgets, when a retired home (ADR files, repo skills) comes back, when a
// backticked repo path or a stable id (INV-n, FR-n, NFR-n, S-n) does not
// resolve or a retired ADR number is cited, when the status names a change
// folder, when a Go comment carries a process id or doc path, or when an
// invariant has no test citing it. Run it from the repository root; make
// check does.
//
// With -openspec <dir> it checks only the OpenSpec tree under dir, as
// scripts/openspec-preview.sh leaves it after archiving a change.
package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "-openspec" {
		report(CheckOpenSpecTree(os.Args[2], openspecMaxBytes))
		return
	}
	if len(os.Args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: doccheck [-openspec <dir>]")
		os.Exit(2)
	}
	out, err := exec.Command("git", "ls-files", "-z").Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "doccheck: git ls-files: %v\n", err)
		os.Exit(2)
	}
	var files []string
	for _, f := range bytes.Split(out, []byte{0}) {
		name := string(f)
		if name == "" {
			continue
		}
		// A file deleted in the work tree but still in the index is not part
		// of the tree being checked.
		if _, err := os.Lstat(name); err != nil {
			continue
		}
		files = append(files, name)
	}
	report(Check(".", files))
}

func report(problems []string) {
	for _, p := range problems {
		fmt.Fprintln(os.Stderr, "doccheck:", p)
	}
	if len(problems) > 0 {
		fmt.Fprintf(os.Stderr, "doccheck: %d problem(s); the documentation rules are in tools/doccheck\n", len(problems))
		os.Exit(1)
	}
}
