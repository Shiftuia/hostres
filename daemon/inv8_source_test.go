package daemon

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestDaemonSourceNeverSignalsFreezesOrSetsQuota: the daemon's own code (this
// package, its host adapters, the store, the policy core and the binary's
// entry point) has no call that could kill, signal or freeze a client
// process, never names CPUQuota and never runs sudo. The CLI package may
// signal the workload it launched, so it is not scanned. The one way the
// daemon ends client processes is the user manager's StopUnit of a draining
// lease's units after stray_grace_s, and KillUnit of one that reads stopped
// with its cgroup still populated; KillUnit may appear only in the port, its
// adapter and the stray stop. Behaviour tests show a granted lease is never
// stopped or killed and a drain only after its grace, and this check covers
// the rest of the rule at its source.
// INV-8
// S-16
func TestDaemonSourceNeverSignalsFreezesOrSetsQuota(t *testing.T) {
	forbidden := []string{
		"CPUQuota", ".Kill(", ".Signal(", "Tgkill", "PidfdSendSignal", "KillUnit", "FreezeUnit",
		"cgroup.freeze", "cgroup.kill", "sudo", `"kill"`,
	}
	killUnitFiles := []string{"ports.go", "strays.go", "systemd.go"}
	scanned := 0
	for _, dir := range []string{".", "../adapters", "../store", "../policy", "../db", "../cmd/hostres"} {
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			scanned++
			src := withoutLivenessProbes(string(b))
			for _, s := range forbidden {
				if s == "KillUnit" && slices.Contains(killUnitFiles, filepath.Base(p)) {
					continue
				}
				if strings.Contains(src, s) {
					t.Errorf("%s contains %q", p, s)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if scanned < 20 {
		t.Fatalf("scanned only %d files; the walk missed the daemon's source", scanned)
	}
}

// withoutLivenessProbes drops pidfd_send_signal calls with signal 0: they
// deliver nothing and only ask whether the pinned process still exists.
func withoutLivenessProbes(src string) string {
	const call = "PidfdSendSignal("
	var b strings.Builder
	for {
		i := strings.Index(src, call)
		if i < 0 {
			break
		}
		args := src[i+len(call):]
		_, rest, ok := strings.Cut(args, ", ")
		if !ok || !strings.HasPrefix(rest, "0,") {
			b.WriteString(src[:i+len(call)])
			src = args
			continue
		}
		b.WriteString(src[:i])
		src = rest
	}
	b.WriteString(src)
	return b.String()
}
