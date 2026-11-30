package main

import (
	"bytes"
	"io"
	"os/exec"
	"strings"
	"testing"
)

// predatingFixture commits a contract without a manifest and then records one in the work tree only, as the
// branch that introduces the manifest does. release tags that work-tree contract, at version 1.2.4, on a commit
// beside HEAD: neither the merge base nor the last tag of HEAD ever sees it.
func predatingFixture(t *testing.T, mainRef, oldTag bool) (root string, write func(name, body string), release func()) {
	t.Helper()
	root, write = fixture(t)
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{
			"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.invalid",
			"-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false", "-c", "tag.forceSignAnnotated=false",
		}, args...)...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, stderr.String())
		}
		return strings.TrimSpace(stdout.String())
	}
	git("init", "-q")
	git("add", "--", "contracts/v1")
	git("commit", "-q", "--no-verify", "-m", "before the manifest")
	if oldTag {
		git("tag", "v1.0.0")
	}
	if mainRef {
		git("update-ref", "refs/remotes/origin/main", "HEAD")
	}
	if err := update(root, "patch", io.Discard); err != nil {
		t.Fatal(err)
	}
	write("examples/ok.json", `{"a":1}`)
	release = func() {
		t.Helper()
		git("add", "--", "contracts")
		commit := git("commit-tree", git("write-tree"), "-p", "HEAD", "-m", "release")
		git("reset", "-q")
		git("tag", "v1.2.4", commit)
	}
	return root, write, release
}

// Once any tag carries a manifest there is a released version to exceed, so a branch whose merge base and last
// tag both come from before the manifest must not pass uncompared.
func TestCheckDoesNotSkipWhileATagCarriesAManifest(t *testing.T) {
	for _, c := range []struct {
		name            string
		mainRef, oldTag bool
	}{
		{"merge base and last tag predate the manifest", true, true},
		{"merge base predates it and HEAD reaches no tag", true, false},
		{"no origin/main and the last tag predates it", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, write, release := predatingFixture(t, c.mainRef, c.oldTag)

			// No commit anywhere carries a manifest yet: nothing to compare with, and the check says so.
			var warnings bytes.Buffer
			if err := check(root, &warnings); err != nil || !strings.Contains(warnings.String(), "not compared") {
				t.Fatalf("before any release: check = %v, warnings %q", err, warnings.String())
			}

			release()
			write("v1/a.schema.json", `{"type":"object","maxLength":2}`)
			for _, v := range []struct {
				name  string
				patch int
			}{{"the released version", 4}, {"a lower version", 3}} {
				rewriteManifest(t, root, write, 1, 2, v.patch)
				warnings.Reset()
				err := check(root, &warnings)
				if err == nil {
					t.Fatalf("changed contract at %s passed beside tag v1.2.4; warnings %q", v.name, warnings.String())
				}
				// The refusal is about the comparison, not a git command that failed on the way.
				if msg := err.Error(); !strings.Contains(msg, "version") && !strings.Contains(msg, "manifest") {
					t.Fatalf("changed contract at %s: check = %v, want an error about the version or the manifest", v.name, err)
				}
			}
		})
	}
}
