package acceptance_test

// K-2 (docs/status.md, review 0025 F2): SIGTERM cancels the context runDaemon receives. go-systemd's
// NewUserConnectionContext hands that context to godbus, which closes the connection when it is done, so a D-Bus
// call in flight during a routine stop fails as manager loss (exit 1, alert). The connection must be dialed with
// a context the signal does not cancel: context.WithoutCancel(ctx).
//
// cgroup mode cannot run in a test: it needs the host's /sys/fs/cgroup/user.slice/user-<uid>.slice/user@<uid>.service
// and a systemd user bus, and `package main` offers no seam. The check is therefore on the source of the wiring:
// the one systemd.DialUser call in cmd/hostres/daemon.go takes context.WithoutCancel of a context.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"testing"
)

func TestDaemonDialsDBusWithoutSignalContext(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), filepath.Join("..", "..", "cmd", "hostres", "daemon.go"), nil, 0)
	must(t, err)
	calls := 0
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || !isSelector(call.Fun, "systemd", "DialUser") {
			return true
		}
		calls++
		if len(call.Args) != 1 {
			t.Errorf("systemd.DialUser takes the context alone, got %d arguments", len(call.Args))
			return true
		}
		inner, ok := call.Args[0].(*ast.CallExpr)
		if !ok || !isSelector(inner.Fun, "context", "WithoutCancel") || len(inner.Args) != 1 {
			t.Errorf("systemd.DialUser must be called with context.WithoutCancel(ctx): SIGTERM would close the D-Bus connection under a call in flight (K-2)")
		}
		return true
	})
	if calls != 1 {
		t.Fatalf("cmd/hostres/daemon.go calls systemd.DialUser %d times, want 1", calls)
	}
}

func isSelector(e ast.Expr, pkg, name string) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == pkg
}
