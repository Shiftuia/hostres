package livewait

import (
	"context"
	"testing"
	"time"
)

func TestBoundFromEnv(t *testing.T) {
	t.Setenv(Env, "")
	if got := Bound(t); got != DefaultSeconds*time.Second {
		t.Fatalf("default bound %s, want %ds", got, DefaultSeconds)
	}
	t.Setenv(Env, "240")
	if got := Bound(t); got != 240*time.Second {
		t.Fatalf("bound %s with %s=240, want 4m0s", got, Env)
	}
	for _, bad := range []string{"0", "-3", "1.5", "soon"} {
		t.Setenv(Env, bad)
		if _, err := FromEnv(); err == nil {
			t.Fatalf("%s=%q accepted, want an error", Env, bad)
		}
	}
}

func TestPollReturnsOnceTheProbeHolds(t *testing.T) {
	n := 0
	if !Poll(context.Background(), time.Minute, func() bool { n++; return n == 3 }) {
		t.Fatal("Poll gave up on a probe that held on its third call")
	}
	if Poll(context.Background(), 30*time.Millisecond, func() bool { return false }) {
		t.Fatal("Poll reported a probe that never held")
	}
}
