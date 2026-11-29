// Package cli implements the hostres CLI subcommands.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/Shiftuia/hostres/client"
	"github.com/Shiftuia/hostres/clock"
	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
)

const defaultConfirmAttemptTimeout = 10 * time.Second

// Exit codes, as the contract exports them. A caller tells a broker denial and
// broker unavailability from a payload failure by them and the lease view.
const (
	ExitUsage       = enum.ExitUsage
	ExitRejected    = enum.ExitRejected
	ExitUnavailable = enum.ExitUnavailable
	ExitTempFail    = enum.ExitTempFail
	ExitLeaseLost   = enum.ExitLeaseLost
)

// ExecOptions configures hostres exec.
type ExecOptions struct {
	Args   []string                       // argv after "exec": "--", cmd, args…
	Env    []string                       // KEY=VALUE; HOSTRES_LEASE and HOSTRES_ENDPOINT are read from here, not os.Environ
	Clock  clock.Clock                    // the Go client's retry waits; nil = clock.Real()
	Exec   func(argv, env []string) error // test seam; nil starts and supervises a child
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
	signals := make(chan os.Signal, 4)
	// A signal ignored at start (SIGHUP under nohup) stays ignored for the
	// command: a child inherits SIG_IGN only if no handler was installed here.
	for _, sig := range []os.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP} {
		if !signal.Ignored(sig) {
			signal.Notify(signals, sig)
		}
	}
	defer signal.Stop(signals)

	rawLease, leasePresent, leaseDup := lookupEnvStrict(o.Env, "HOSTRES_LEASE")
	if leaseDup {
		_, _ = fmt.Fprintln(stderr, "hostres exec: duplicate HOSTRES_LEASE in environment")
		return ExitUsage
	}
	if !leasePresent {
		_, _ = fmt.Fprintln(stderr, "hostres exec: HOSTRES_LEASE missing")
		return ExitUsage
	}
	leaseID, ok := parseCanonicalUUID(rawLease)
	if !ok {
		_, _ = fmt.Fprintf(stderr, "hostres exec: HOSTRES_LEASE is not a canonical UUID: %q\n", rawLease)
		return ExitUsage
	}

	ep, epPresent, epDup := lookupEnvStrict(o.Env, "HOSTRES_ENDPOINT")
	if epDup {
		_, _ = fmt.Fprintln(stderr, "hostres exec: duplicate HOSTRES_ENDPOINT in environment")
		return ExitUsage
	}
	if !epPresent || ep == "" {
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
		Timeout:  defaultConfirmAttemptTimeout,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "hostres exec: %v\n", err)
		return ExitUsage
	}

	if _, err := c.Confirm(ctx, leaseID); err != nil {
		_, _ = fmt.Fprintf(stderr, "hostres exec: confirm %s: %v\n", leaseID, err)
		return classifyConfirmError(err)
	}
	if ctx.Err() != nil {
		return ExitUnavailable
	}

	if o.Exec != nil {
		if err := o.Exec(argv, o.Env); err != nil {
			_, _ = fmt.Fprintf(stderr, "hostres exec: exec %s: %v\n", argv[0], err)
			return ExitUsage
		}
		return 0
	}

	binPath, err := lookupPath(argv[0], lookupEnv(o.Env, "PATH"))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "hostres exec: lookup %s: %v\n", argv[0], err)
		return ExitUsage
	}
	cmd := &exec.Cmd{
		Path: binPath, Args: argv, Env: o.Env,
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr,
	}
	return runCommand(cmd, "hostres exec", stderr, signals, "")
}

// CheckInherited enforces the no-nested-acquisition rule (R6-18):
// if HOSTRES_LEASE is absent from env, returns (false, 0) so the caller may acquire;
// if HOSTRES_LEASE is present and valid, returns (true, 0) when covered or (false, ExitRejected=65) when exceeded;
// if HOSTRES_LEASE is present but malformed, duplicated, or has missing/malformed resource fields,
// returns (false, ExitUsage=2) and never treats it as absent.
func CheckInherited(env []string, req contractv1.LeaseRequest) (inPlace bool, code int) {
	inPlace, code, _ = CheckInheritedErr(env, req, io.Discard)
	return inPlace, code
}

// CheckInheritedErr behaves like CheckInherited and writes a diagnostic message to stderr on malformed env (R6-18).
func CheckInheritedErr(env []string, req contractv1.LeaseRequest, stderr io.Writer) (inPlace bool, code int, err error) {
	inh, present, perr := parseInheritedEnv(env)
	if perr != nil {
		if stderr != nil {
			_, _ = fmt.Fprintf(stderr, "hostres: malformed inherited lease environment: %v\n", perr)
		}
		return false, ExitUsage, perr
	}
	if !present {
		return false, 0, nil
	}
	if inh.Covers(req) {
		return true, 0, nil
	}
	return false, ExitRejected, nil
}

func parseInheritedEnv(env []string) (client.InheritedLease, bool, error) {
	rawID, present, dup := lookupEnvStrict(env, "HOSTRES_LEASE")
	if dup {
		return client.InheritedLease{}, true, errors.New("duplicate HOSTRES_LEASE")
	}
	if !present {
		return client.InheritedLease{}, false, nil
	}
	id, ok := parseCanonicalUUID(rawID)
	if !ok {
		return client.InheritedLease{}, true, fmt.Errorf("HOSTRES_LEASE %q is not a canonical UUID", rawID)
	}
	rawCPU, cpuPresent, cpuDup := lookupEnvStrict(env, "HOSTRES_CPU")
	if cpuDup || !cpuPresent {
		return client.InheritedLease{}, true, errors.New("HOSTRES_CPU missing or duplicated")
	}
	cpu, err := strconv.Atoi(rawCPU)
	if err != nil || cpu < 0 {
		return client.InheritedLease{}, true, fmt.Errorf("invalid HOSTRES_CPU %q", rawCPU)
	}
	rawMem, memPresent, memDup := lookupEnvStrict(env, "HOSTRES_MEM_MIB")
	if memDup || !memPresent {
		return client.InheritedLease{}, true, errors.New("HOSTRES_MEM_MIB missing or duplicated")
	}
	mem, err := strconv.Atoi(rawMem)
	if err != nil || mem < 0 {
		return client.InheritedLease{}, true, fmt.Errorf("invalid HOSTRES_MEM_MIB %q", rawMem)
	}
	rawGPU, gpuPresent, gpuDup := lookupEnvStrict(env, "HOSTRES_GPU")
	if gpuDup || !gpuPresent {
		return client.InheritedLease{}, true, errors.New("HOSTRES_GPU missing or duplicated")
	}
	gpu := contractv1.GPU(rawGPU)
	if gpu != contractv1.GPUNone && gpu != contractv1.GPUExclusive {
		return client.InheritedLease{}, true, fmt.Errorf("invalid HOSTRES_GPU %q", rawGPU)
	}
	slice, _, sliceDup := lookupEnvStrict(env, "HOSTRES_SLICE")
	if sliceDup {
		return client.InheritedLease{}, true, errors.New("duplicate HOSTRES_SLICE")
	}
	return client.InheritedLease{
		LeaseID: id,
		CPU:     cpu,
		MemMiB:  mem,
		GPU:     gpu,
		Slice:   slice,
	}, true, nil
}

func classifyConfirmError(err error) int {
	var apiErr *client.Error
	if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 {
		return ExitLeaseLost
	}
	return ExitUnavailable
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

func lookupEnvStrict(env []string, key string) (val string, present bool, duplicate bool) {
	prefix := key + "="
	count := 0
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, prefix); ok {
			val = v
			count++
		}
	}
	return val, count > 0, count > 1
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
