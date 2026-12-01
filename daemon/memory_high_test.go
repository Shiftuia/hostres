//go:build linux

package daemon

import (
	"math"
	"testing"
	"testing/fstest"
)

func TestSliceVerificationRequiresUnlimitedMemoryHigh(t *testing.T) {
	const slice = "res-work-L0193a5c0000070008000000000000cafe.slice"
	want := computeExpectedSliceProps(2, 128, 150)
	t.Run("dbus", func(t *testing.T) {
		props := map[string]any{
			"LoadState": "loaded", "ActiveState": "active", "CPUWeight": uint64(200),
			"MemoryMax": uint64(192 << 20), "MemorySwapMax": uint64(0), "MemoryHigh": uint64(128 << 20),
		}
		if sliceMatchesProps(props, want) {
			t.Error("D-Bus verification accepted the v0.8.0 MemoryHigh of 128 MiB")
		}
		delete(props, "MemoryHigh")
		if sliceMatchesProps(props, want) {
			t.Error("D-Bus verification accepted a missing MemoryHigh")
		}
		props["MemoryHigh"] = uint64(math.MaxUint64)
		if !sliceMatchesProps(props, want) {
			t.Error("D-Bus verification rejected MemoryHigh=infinity")
		}
	})
	t.Run("cgroupfs", func(t *testing.T) {
		dir := sliceRelPath(slice)
		high := dir + "/memory.high"
		fs := fstest.MapFS{
			dir + "/cpu.weight":      {Data: []byte("200\n")},
			dir + "/memory.max":      {Data: []byte("201326592\n")},
			dir + "/memory.swap.max": {Data: []byte("0\n")},
			high:                     {Data: []byte("134217728\n")},
		}
		if sliceCgroupLimitsMatch(fs, slice, want) {
			t.Error("cgroupfs verification accepted the v0.8.0 memory.high of 128 MiB")
		}
		delete(fs, high)
		if sliceCgroupLimitsMatch(fs, slice, want) {
			t.Error("cgroupfs verification accepted a missing memory.high")
		}
		fs[high] = &fstest.MapFile{Data: []byte("max\n")}
		if !sliceCgroupLimitsMatch(fs, slice, want) {
			t.Error("cgroupfs verification rejected memory.high=max")
		}
	})
}
