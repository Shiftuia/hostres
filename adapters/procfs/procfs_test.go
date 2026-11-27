//go:build linux

package procfs

import (
	"io/fs"
	"testing"
)

func TestOpenImplementsReadLinkFS(t *testing.T) {
	f := Open("/proc")
	if _, ok := f.(fs.ReadLinkFS); !ok {
		t.Fatalf("procfs.Open does not implement fs.ReadLinkFS")
	}
}
