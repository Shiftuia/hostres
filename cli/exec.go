// Package cli implements the hostres CLI subcommands (ADR-0001 §1, §7.2; docs/client-integration.md §0).
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/google/uuid"

	"github.com/Shiftuia/hostres/client"
	"github.com/Shiftuia/hostres/clock"
	"github.com/Shiftuia/hostres/contractv1"
)

// Exit codes specified by docs/client-integration.md §0.
const (
	ExitUsage       = 2
	ExitRejected    = 65
	ExitUnavailable = 69
	ExitTempFail    = 75
	ExitLeaseLost   = 77
)

// ExecOptions configures hostres exec (ADR-0001 §7.2, §15).
type ExecOptions struct {
	Args   []string                       // argv after "exec": "--", cmd, args…
	Env    []string                       // KEY=VALUE; HOSTRES_LEASE and HOSTRES_ENDPOINT are read from here, not os.Environ
	Clock  clock.Clock                    // the Go client's retry waits; nil = clock.Real()
	Exec   func(argv, env []string) error // the Exec seam (§15); nil = syscall.Exec after a PATH lookup in Env
	Stderr io.Writer
}

// Exec implements `hostres exec -- cmd [args...]` and returns the process exit code.
func Exec(ctx context.Context, o ExecOptions) int {
	stderr := o.Stderr
	if stderr == nil {
		stderr = io.Discard
	}

	if len(o.Args) < 2 || o.Args[0] != "--" || o.Args[1] == "" {
		_, _ = fmt.Fprintln(stderr, "hostres exec: usage: hostres exec -- <cmd> [args...]")
		return ExitUsage
	}
	argv := o.Args[1:]

	rawLease := strings.TrimSpace(lookupEnv(o.Env, "HOSTRES_LEASE"))
	leaseID, ok := parseCanonicalUUID(rawLease)
	if !ok {
		_, _ = fmt.Fprintf(stderr, "hostres exec: HOSTRES_LEASE missing or not a UUID: %q\n", rawLease)
		return ExitUsage
	}

	ep := strings.TrimSpace(lookupEnv(o.Env, "HOSTRES_ENDPOINT"))
	if ep == "" {
		xdg := strings.TrimSpace(lookupEnv(o.Env, "XDG_RUNTIME_DIR"))
		if xdg == "" {
			_, _ = fmt.Fprintln(stderr, "hostres exec: HOSTRES_ENDPOINT and XDG_RUNTIME_DIR are both unset")
			return ExitUsage
		}
		ep = "unix://" + filepath.Join(xdg, "hostres", "hostres.sock")
	}

	c, err := client.New(client.Options{
		Endpoint: ep,
		Clock:    o.Clock,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "hostres exec: %v\n", err)
		return ExitUsage
	}

	if _, err := c.Confirm(ctx, leaseID); err != nil {
		_, _ = fmt.Fprintf(stderr, "hostres exec: confirm %s: %v\n", leaseID, err)
		return classifyConfirmError(err)
	}

	if o.Exec != nil {
		if err := o.Exec(argv, o.Env); err != nil {
			_, _ = fmt.Fprintf(stderr, "hostres exec: exec %s: %v\n", argv[0], err)
			return execErrorCode(err)
		}
		return 0
	}

	binPath, err := lookupPath(argv[0], lookupEnv(o.Env, "PATH"))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "hostres exec: lookup %s: %v\n", argv[0], err)
		return execErrorCode(err)
	}
	if err := syscall.Exec(binPath, argv, o.Env); err != nil {
		_, _ = fmt.Fprintf(stderr, "hostres exec: exec %s: %v\n", binPath, err)
		return execErrorCode(err)
	}
	return 0
}

// CheckInherited enforces the no-nested-acquisition rule (ADR-0001 §2, X-4):
// if env holds HOSTRES_LEASE, a request covered by it runs in place (inPlace=true, code=0),
// while a request exceeding it fails immediately with ExitRejected (65).
func CheckInherited(env []string, req contractv1.LeaseRequest) (inPlace bool, code int) {
	inh, ok := inheritedFromEnv(env)
	if !ok {
		return false, 0
	}
	if inh.Covers(req) {
		return true, 0
	}
	return false, ExitRejected
}

func inheritedFromEnv(env []string) (client.InheritedLease, bool) {
	rawID := strings.TrimSpace(lookupEnv(env, "HOSTRES_LEASE"))
	id, ok := parseCanonicalUUID(rawID)
	if !ok {
		return client.InheritedLease{}, false
	}
	cpu, err := strconv.Atoi(strings.TrimSpace(lookupEnv(env, "HOSTRES_CPU")))
	if err != nil || cpu < 0 {
		return client.InheritedLease{}, false
	}
	mem, err := strconv.Atoi(strings.TrimSpace(lookupEnv(env, "HOSTRES_MEM_MIB")))
	if err != nil || mem < 0 {
		return client.InheritedLease{}, false
	}
	gpu := contractv1.GPU(strings.TrimSpace(lookupEnv(env, "HOSTRES_GPU")))
	if gpu != contractv1.GPUNone && gpu != contractv1.GPUExclusive {
		return client.InheritedLease{}, false
	}
	return client.InheritedLease{
		LeaseID: id,
		CPU:     cpu,
		MemMiB:  mem,
		GPU:     gpu,
		Slice:   lookupEnv(env, "HOSTRES_SLICE"),
	}, true
}

func classifyConfirmError(err error) int {
	if errors.Is(err, client.ErrUnavailable) {
		return ExitUnavailable
	}
	var apiErr *client.Error
	if errors.As(err, &apiErr) {
		if apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 {
			return ExitLeaseLost
		}
		return ExitUnavailable
	}
	return ExitUnavailable
}

func execErrorCode(err error) int {
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) {
		return 127
	}
	return 126
}

func lookupEnv(env []string, key string) string {
	prefix := key + "="
	val := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, prefix); ok {
			val = v
		}
	}
	return val
}

func parseCanonicalUUID(s string) (uuid.UUID, bool) {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, false
	}
	return id, strings.EqualFold(id.String(), s)
}

func lookupPath(cmd, pathEnv string) (string, error) {
	if strings.ContainsRune(cmd, '/') {
		if err := checkExecutable(cmd); err != nil {
			return "", err
		}
		return cmd, nil
	}
	for dir := range strings.SplitSeq(pathEnv, string(os.PathListSeparator)) {
		if dir == "" {
			dir = "."
		}
		candidate := filepath.Join(dir, cmd)
		if err := checkExecutable(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%s: %w", cmd, os.ErrNotExist)
}

func checkExecutable(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return syscall.EACCES
	}
	if info.Mode().Perm()&0o111 == 0 {
		return syscall.EACCES
	}
	return nil
}
