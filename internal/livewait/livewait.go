// Package livewait bounds the tests' waits for "eventually X happens". Real time only bounds liveness
// there: a wait polls state or a signal and returns as soon as X happens, so a generous bound costs nothing
// when green and keeps a busy shared host from turning a slow success into a failure. Timing that is itself
// the behaviour under test, and a wait that proves something does not happen, do not use it.
package livewait

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"
)

// DefaultSeconds is the bound when Env is unset.
const DefaultSeconds = 90

// Env overrides DefaultSeconds in whole seconds.
const Env = "HOSTRES_TEST_WAIT_S"

// Interval is the polling period of Until and Poll.
const Interval = 10 * time.Millisecond

// Bound is the give-up limit for one wait.
func Bound(t testing.TB) time.Duration {
	t.Helper()
	bound, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	return bound
}

// FromEnv is Bound for code that runs outside a test, such as TestMain or a package-level helper.
func FromEnv() (time.Duration, error) {
	raw := os.Getenv(Env)
	if raw == "" {
		return DefaultSeconds * time.Second, nil
	}
	seconds, err := strconv.Atoi(raw)
	if err != nil || seconds <= 0 {
		return 0, fmt.Errorf("%s=%q: want a positive whole number of seconds", Env, raw)
	}
	return time.Duration(seconds) * time.Second, nil
}

// Limit is FromEnv for package-level values; an invalid override panics at first use.
func Limit() time.Duration {
	bound, err := FromEnv()
	if err != nil {
		panic(err)
	}
	return bound
}

// Context bounds a call the test only needs to end. It is cancelled when the test ends.
func Context(t testing.TB) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), Bound(t))
	t.Cleanup(cancel)
	return ctx
}

// Detached is Context for cleanups, which run after the test's own context has ended.
func Detached() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), Limit())
}

// Until polls probe until it holds and fails the test naming what it waited for.
func Until(t testing.TB, what string, probe func() bool) {
	t.Helper()
	bound := Bound(t)
	if !Poll(context.Background(), bound, probe) {
		t.Fatalf("timed out after %s waiting for %s", bound, what)
	}
}

// Poll polls probe until it holds, ctx ends or limit passes, and reports whether it held. It suits waits whose
// failure the caller reports itself.
func Poll(ctx context.Context, limit time.Duration, probe func() bool) bool {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	ticker := time.NewTicker(Interval)
	defer ticker.Stop()
	for !probe() {
		select {
		case <-ctx.Done():
			return probe()
		case <-ticker.C:
		}
	}
	return true
}

// Recv waits for one value on ch and fails the test naming what it waited for.
func Recv[T any](t testing.TB, ch <-chan T, what string) T {
	t.Helper()
	bound := Bound(t)
	timer := time.NewTimer(bound)
	defer timer.Stop()
	select {
	case v := <-ch:
		return v
	case <-timer.C:
		t.Fatalf("timed out after %s waiting for %s", bound, what)
	}
	var zero T
	return zero
}

// After is time.After with the bound, for a select that reports its own failure.
func After() <-chan time.Time {
	return time.After(Limit())
}
