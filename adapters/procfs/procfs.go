//go:build linux

// Package procfs provides the real Linux /proc fs.FS adapter (implementing fs.ReadLinkFS via os.DirFS).
package procfs

import (
	"io/fs"
	"os"
)

// Open returns an fs.FS rooted at root (typically "/proc").
// os.DirFS implements fs.ReadLinkFS for reading /proc/<pid>/fd symlinks.
func Open(root string) fs.FS {
	if root == "" {
		root = "/proc"
	}
	return os.DirFS(root)
}
