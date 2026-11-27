package cli

import (
	"testing"

	"github.com/Shiftuia/hostres/contractv1"
)

func TestCheckInherited(t *testing.T) {
	env := []string{
		"HOSTRES_LEASE=0193a5c0-0000-7000-8000-000000000001",
		"HOSTRES_CPU=4",
		"HOSTRES_MEM_MIB=2048",
		"HOSTRES_GPU=none",
	}
	inPlace, code := CheckInherited(env, contractv1.LeaseRequest{
		RequestID: "r1",
		Class:     contractv1.ClassWork,
		CPUTokens: 2,
		MemMiB:    1024,
		GPU:       contractv1.GPUNone,
	})
	if !inPlace || code != 0 {
		t.Fatalf("covered request: inPlace=%v code=%d, want true, 0", inPlace, code)
	}
	inPlace, code = CheckInherited(env, contractv1.LeaseRequest{
		RequestID: "r2",
		Class:     contractv1.ClassWork,
		CPUTokens: 2,
		MemMiB:    1024,
		GPU:       contractv1.GPUExclusive,
	})
	if inPlace || code != ExitRejected {
		t.Fatalf("uncovered request: inPlace=%v code=%d, want false, %d", inPlace, code, ExitRejected)
	}
	inPlace, code = CheckInherited(nil, contractv1.LeaseRequest{
		RequestID: "r3",
		Class:     contractv1.ClassWork,
		CPUTokens: 2,
		GPU:       contractv1.GPUNone,
	})
	if inPlace || code != 0 {
		t.Fatalf("no inherited lease: inPlace=%v code=%d, want false, 0", inPlace, code)
	}
}
