//go:build linux

package daemon

import (
	"testing"
	"testing/fstest"

	"github.com/Shiftuia/hostres/contractv1/enum"
)

func TestSliceNameParseAndPath(t *testing.T) {
	id := "0193a5c0-0000-7000-8000-00000000cafe"
	name := leaseSliceName(enum.ClassWork, id)
	if name != "res-work-L0193a5c000007000800000000000cafe.slice" {
		t.Fatalf("leaseSliceName = %q", name)
	}
	cls, parsedID, ok := parseLeaseSliceName(name)
	if !ok || cls != enum.ClassWork || parsedID != id {
		t.Fatalf("parseLeaseSliceName(%q) = (%q, %q, %v)", name, cls, parsedID, ok)
	}
	if _, _, ok := parseLeaseSliceName("res-work.slice"); ok {
		t.Fatal("class slice parsed as lease slice")
	}
	if _, _, ok := parseLeaseSliceName("res.slice"); ok {
		t.Fatal("res.slice parsed as lease slice")
	}
	wantPath := "res.slice/res-work.slice/" + name
	if got := sliceRelPath(name); got != wantPath {
		t.Fatalf("sliceRelPath = %q, want %q", got, wantPath)
	}
}

func TestIsCallerInSliceS2dCases(t *testing.T) {
	root := "/user.slice/user-1000.slice/user@1000.service"
	slice := leaseSliceName(enum.ClassWork, "0193a5c0-0000-7000-8000-000000000001")
	otherSlice := leaseSliceName(enum.ClassWork, "0193a5c0-0000-7000-8000-000000000002")
	sliceCG := root + "/" + sliceRelPath(slice)

	if !isCallerInSlice(root, slice, sliceCG+"/faro-run.service") {
		t.Fatal("unit inside lease slice should be accepted")
	}
	rejected := []string{
		root + "/app.slice/acceptance-test.service",
		root + "/" + sliceRelPath(otherSlice) + "/hs-render-1.scope",
		root + "/res.slice/res-work.slice/x.service",
		sliceCG + "x/faro-run.service",
		"/user.slice/user-1001.slice/user@1001.service/" + sliceRelPath(slice) + "/faro-run.service",
		sliceCG, // slice directory itself, not a child unit
	}
	for _, cg := range rejected {
		if isCallerInSlice(root, slice, cg) {
			t.Errorf("caller cgroup %q unexpectedly accepted for slice %s", cg, slice)
		}
	}
}

func TestReadSliceUsageAndResetFallback(t *testing.T) {
	slice := leaseSliceName(enum.ClassWork, "0193a5c0-0000-7000-8000-000000000003")
	dir := sliceRelPath(slice)
	m := fstest.MapFS{
		dir + "/cpu.stat":        &fstest.MapFile{Data: []byte("usage_usec 12345\n")},
		dir + "/memory.peak":     &fstest.MapFile{Data: []byte("65536\n")},
		dir + "/memory.events":   &fstest.MapFile{Data: []byte("low 0\nhigh 2\nmax 1\noom_kill 0\n")},
		dir + "/cpu.pressure":    &fstest.MapFile{Data: []byte("some avg10=0.00 avg60=0.00 avg300=0.00 total=77\n")},
		dir + "/memory.pressure": &fstest.MapFile{Data: []byte("some avg10=0.00 avg60=0.00 avg300=0.00 total=88\n")},
	}
	u := readSliceUsage(m, slice)
	if !u.measured || u.cpuUsec != 12345 || u.memPeakBytes != 65536 || u.memHighEvents != 2 || u.memMaxEvents != 1 || u.cpuPressureSomeUsec != 77 || u.memPressureSomeUsec != 88 {
		t.Fatalf("unexpected usage: %+v", u)
	}
	delete(m, dir+"/cpu.stat")
	u2 := readSliceUsage(m, slice)
	if u2.measured {
		t.Fatalf("expected reset receipt when cpu.stat is missing, got %+v", u2)
	}
}
