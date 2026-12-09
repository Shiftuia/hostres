//go:build realproc && linux

package realproc_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Shiftuia/hostres/client"
	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/internal/livewait"
)

// TestRealStraysOfAScopeRunAreStopped: with the real user manager, a --scope run whose command exits leaving a
// setsid child drains; stray_grace_s later the daemon stops the scope, the child is gone, the lease ends released
// with measured usage and one strays_killed names the child.
// S-16
func TestRealStraysOfAScopeRunAreStopped(t *testing.T) {
	testRealScopeStray(t, false)
}

func TestRealRevokeStopsScopeStray(t *testing.T) {
	testRealScopeStray(t, true)
}

func testRealScopeStray(t *testing.T, revoke bool) {
	t.Helper()
	h := newHarness(t)
	if !insideUserManager() {
		t.Skip("the test runs outside user@.service; the user manager cannot move it into a scope")
	}
	pidFile := filepath.Join(h.dir, "stray.pid")
	cmd := h.hostresRun("--class", "work", "--cpu", "1", "--label", "realproc-stray", "--scope", "--",
		"/bin/sh", "-c", "setsid sleep 1000 </dev/null >/dev/null 2>&1 & echo $! > '"+pidFile+"'; exit 0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("hostres run --scope: %v\n%s", err, out)
	}
	l := h.lastLease()
	ownUnits["hostres-L"+strings.ReplaceAll(l.id, "-", "")+".scope"] = true
	raw, err := os.ReadFile(pidFile)
	must(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	must(t, err)
	running := func() bool { return procRunning(pid) }
	if !running() {
		t.Fatal("the setsid child is not running after hostres run returned")
	}
	livewait.Until(t, "draining", func() bool { return h.state(l.id) == "draining/client_release" })
	drained := time.Now()
	terminal := "released/client_release"
	if revoke {
		admin, err := client.NewAdmin(client.Options{Endpoint: "unix://" + filepath.Join(h.cfg.SocketDir, "admin.sock")})
		must(t, err)
		view, err := admin.Revoke(livewait.Context(t), uuid.MustParse(l.id), contractv1.RevokeRequest{Actor: "cli", ReasonCode: contractv1.ReasonCodeOperatorRequest})
		must(t, err)
		if view.State != contractv1.LeaseStateDraining {
			t.Fatalf("revoke with live scope child returned %s", view.State)
		}
		terminal = "revoked/operator_revoke"
	}
	livewait.Until(t, terminal+" after the stray stop", func() bool { return h.state(l.id) == terminal })
	if d := time.Since(drained); d < 8*time.Second {
		t.Errorf("lease released %v after it drained, before stray_grace_s (10 s)", d)
	}
	if running() {
		t.Errorf("stray %d still runs", pid)
	}
	if n := h.events("strays_killed", l.id); n != 1 {
		t.Fatalf("%d strays_killed, want one", n)
	}
	if got := h.dbString("SELECT json_extract(payload_json, '$.processes[0].comm') FROM events WHERE kind = 'strays_killed' AND lease_id = ?", l.id); got != "sleep" {
		t.Errorf("strays_killed lists %q, want sleep", got)
	}
	if got := h.dbInt("SELECT measured FROM usage_receipts WHERE lease_id = ?", l.id); got != 1 {
		t.Errorf("usage measured = %d, want 1", got)
	}
}

// procRunning reports whether pid is alive and not a zombie.
func procRunning(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	i := strings.LastIndexByte(string(b), ')')
	return i > 0 && len(b) > i+2 && b[i+2] != 'Z'
}

// TestRealStraysOfAStoppedUnitAreKilled: with the real user manager, a client unit with Slice= and KillMode=process
// whose main process exits leaving a setsid child reads inactive while its cgroup keeps the child, so a StopUnit
// changes nothing; stray_grace_s after the release the daemon kills the unit's processes, the child is gone, the
// lease ends released with measured usage and one strays_killed names the child.
// S-16
func TestRealStraysOfAStoppedUnitAreKilled(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	l := h.acquire(f, "work", 1, 0)
	pidFile := filepath.Join(h.dir, "stray.pid")
	u := h.startUnitWith(l, []string{"KillMode=process"}, hostresBin, "exec", "--",
		"/bin/sh", "-c", "setsid sleep 1000 </dev/null >/dev/null 2>&1 & echo $! > '"+pidFile+"'; exit 0")
	if code, out := u.wait(t); code != 0 {
		t.Fatalf("payload unit: exit %d\n%s", code, out)
	}
	if !h.confirmed(l.id) {
		t.Fatal("hostres exec did not confirm the lease")
	}
	raw, err := os.ReadFile(pidFile)
	must(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	must(t, err)
	t.Cleanup(func() {
		if procRunning(pid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	if !procRunning(pid) {
		t.Fatal("the setsid child is not running after its unit's main process exited")
	}
	if out, _ := systemctl("show", "--property=ActiveState", "--value", u.name); strings.TrimSpace(out) != "inactive" {
		t.Fatalf("unit %s is %q with its child left, want inactive", u.name, strings.TrimSpace(out))
	}

	h.ok("POST", "/v1/leases/"+l.id+"/release", f.secret, map[string]any{"outcome": "success"})
	if got := h.state(l.id); got != "draining/client_release" {
		t.Fatalf("lease %s after the release with a populated slice, want draining/client_release", got)
	}
	drained := time.Now()
	livewait.Until(t, "released after the stray kill", func() bool { return h.state(l.id) == "released/client_release" })
	if d := time.Since(drained); d < 8*time.Second {
		t.Errorf("lease released %v after it drained, before stray_grace_s (10 s)", d)
	}
	if procRunning(pid) {
		t.Errorf("stray %d still runs", pid)
	}
	if n := h.events("strays_killed", l.id); n != 1 {
		t.Fatalf("%d strays_killed, want one", n)
	}
	if got := h.dbString("SELECT json_extract(payload_json, '$.processes[0].comm') FROM events WHERE kind = 'strays_killed' AND lease_id = ?", l.id); got != "sleep" {
		t.Errorf("strays_killed lists %q, want sleep", got)
	}
	if got := h.dbInt("SELECT measured FROM usage_receipts WHERE lease_id = ?", l.id); got != 1 {
		t.Errorf("usage measured = %d, want 1", got)
	}
}
