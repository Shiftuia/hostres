//go:build linux

// Package cgroupfs provides the real Linux cgroup v2 fs.FS adapter for the systemd user manager.
package cgroupfs

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

const defaultMount = "/sys/fs/cgroup"

// UserManagerPaths returns the filesystem path and cgroup-namespace root for user@<uid>.service.
func UserManagerPaths(uid int) (fsDir, cgroupRoot string) {
	cgroupRoot = fmt.Sprintf("/user.slice/user-%d.slice/user@%d.service", uid, uid)
	fsDir = filepath.Join(defaultMount, filepath.FromSlash(cgroupRoot))
	return fsDir, cgroupRoot
}

// Open returns an fs.FS rooted at the user manager's cgroup directory.
func Open(fsDir string) fs.FS {
	return os.DirFS(fsDir)
}

// OpenUser returns an fs.FS and cgroup root path for the given uid's systemd user manager.
func OpenUser(uid int) (fs.FS, string) {
	dir, root := UserManagerPaths(uid)
	return Open(dir), root
}
