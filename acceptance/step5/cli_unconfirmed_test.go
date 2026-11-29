package acceptance_test

// K-1 (review 0025 F1): a service-mode hostres run whose unit ends with status 0 although hostres exec never
// confirmed (docs/SPEC.md FR-20, FR-21, FR-45).

import (
	"syscall"
	"testing"
)

// AC-K1: in service mode, a unit that ends with exit status 0 while the lease has no confirmed_at means the command
// never ran. systemd reports a first process killed by SIGTERM as success, so hostres run must read the lease
// itself: without confirmed_at it releases `failure` and exits 77 (lost before cmd starts, FR-46). With
// confirmed_at set, exit 0 stays `success`.
func TestRunServiceExitZeroWithoutConfirm(t *testing.T) {
	t.Run("unconfirmed exits 77 and releases failure", func(t *testing.T) {
		c := newCLI(t, cgroupMode())
		pl := c.newPayload(payloadSpec{})
		// The unit is stopped before hostres exec can install handlers or confirm: the fake kills its first
		// process with SIGTERM right after placing it, as `systemctl stop` would, and reports status 0 like systemd.
		c.ctl.setOnPlace(func(m ctlMsg) { _ = syscall.Kill(m.Pid, syscall.SIGTERM) })
		p := c.startRun(serviceRun(), pl.argv())
		id := c.cliLease(p)
		p.wantCode(77)
		if pl.ran() {
			t.Error("the command ran although the unit was killed first")
		}
		if got := c.h.dbInt("SELECT confirmed_at_ms IS NOT NULL FROM leases WHERE id = ?", id); got != 0 {
			t.Error("the lease was confirmed; the test no longer exercises K-1")
		}
		c.h.wantOutcome(id, "released/client_release", "failure")
	})
	t.Run("confirmed exits 0 and releases success", func(t *testing.T) {
		c := newCLI(t, cgroupMode())
		pl := c.newPayload(payloadSpec{})
		p := c.startRun(serviceRun(), pl.argv())
		p.wantCode(0)
		pl.report(nil)
		id := c.cliLease(nil)
		if got := c.h.dbInt("SELECT confirmed_at_ms IS NOT NULL FROM leases WHERE id = ?", id); got != 1 {
			t.Error("the command ran without a confirm (FR-21)")
		}
		c.h.wantOutcome(id, "released/client_release", "success")
	})
}
