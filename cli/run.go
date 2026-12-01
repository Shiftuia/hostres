package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Shiftuia/hostres/client"
	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
)

const cleanupTimeout = 10 * time.Second

// Run acquires and releases one lease around the command, or execs it under inherited coverage.
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	req, ttl, scope, argv, err := parseRunArgs(args, stderr)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "hostres run:", err)
		return ExitUsage
	}

	env := os.Environ()
	inPlace, code, err := CheckInheritedErr(env, req, stderr)
	if err != nil {
		return code
	}
	if code != 0 {
		_, _ = fmt.Fprintln(stderr, "hostres run: command exceeds the inherited lease")
		return code
	}
	if inPlace {
		bin, err := lookupPath(argv[0], lookupEnv(env, "PATH"))
		if err == nil {
			err = syscall.Exec(bin, argv, env)
		}
		_, _ = fmt.Fprintln(stderr, "hostres run:", err)
		return ExitUsage
	}

	// Cancel acquisition on either signal. Once the workload starts, use the
	// signal itself to control the workload and keep waiting for its status.
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	ctx, stopAcquire := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stopAcquire()

	c, err := client.New(client.Options{})
	if err != nil {
		return runFailure(stderr, err)
	}
	session, err := c.OpenSession(ctx, contractv1.SessionOpen{
		Tenant: "adhoc", Holder: "hostres run", TTLS: ttl, BindPeer: true,
	})
	if err != nil {
		return runFailure(stderr, err)
	}

	heartbeatCtx, stopHeartbeat := context.WithCancel(context.WithoutCancel(ctx))
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		for {
			err := session.Run(heartbeatCtx)
			if heartbeatCtx.Err() != nil || errors.Is(err, client.ErrSessionEnded) {
				return
			}
			_, _ = fmt.Fprintln(stderr, "hostres run: heartbeat:", err)
		}
	}()

	outcome := contractv1.OutcomeAbandoned
	defer func() {
		stopHeartbeat()
		<-heartbeatDone
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if err := session.Close(closeCtx, outcome); err != nil && !errors.Is(err, client.ErrSessionEnded) {
			_, _ = fmt.Fprintln(stderr, "hostres run: close:", err)
		}
	}()

	lease, err := session.Acquire(ctx, req)
	if err != nil {
		return runFailure(stderr, err)
	}
	outcome = contractv1.OutcomeFailure
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if _, err := lease.Release(releaseCtx, outcome); err != nil {
			_, _ = fmt.Fprintln(stderr, "hostres run: release:", err)
		}
	}()

	grant := lease.View().Grant
	if grant == nil {
		return runFailure(stderr, errors.New("missing grant"))
	}
	if grant.Slice == nil {
		if _, err := c.Confirm(ctx, lease.ID()); err != nil {
			_, _ = fmt.Fprintln(stderr, "hostres run: confirm:", err)
			if errors.Is(err, context.Canceled) {
				return ExitLeaseLost
			}
			return classifyConfirmError(err)
		}
	}
	cmd, serviceUnit, err := prepareCommand(lease, grant.Slice, argv, env, scope)
	if err != nil {
		return runFailure(stderr, err)
	}
	if err := ctx.Err(); err != nil {
		return runFailure(stderr, err)
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	stopAcquire()
	code = runCommand(cmd, "hostres run", stderr, signals, serviceUnit)
	if code == 0 && serviceUnit != "" {
		// A unit stop can kill hostres exec before it confirms; systemd then reports exit 0, so a
		// missing confirmed_at is what shows the command never ran.
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		view, err := lease.Refresh(readCtx)
		cancel()
		if err != nil || view.ConfirmedAt == nil {
			_, _ = fmt.Fprintln(stderr, "hostres run: command was never confirmed")
			return ExitLeaseLost
		}
	}
	if code == 0 {
		outcome = contractv1.OutcomeSuccess
	}
	return code
}

// RunFlagValues are the bound destinations for NewRunFlagSet's flags.
type RunFlagValues struct {
	class, gpu, label         *string
	cpu, mem                  *int
	maxHold, waitTimeout, ttl *int
	scope                     *bool
}

// NewRunFlagSet builds hostres run's flag set, shared by argument parsing and command help.
func NewRunFlagSet(stderr io.Writer) (*flag.FlagSet, *RunFlagValues) {
	flags := flag.NewFlagSet("hostres run", flag.ContinueOnError)
	flags.SetOutput(stderr)
	v := &RunFlagValues{}
	v.class = flags.String("class", "work", "lease class")
	v.cpu = flags.Int("cpu", 1, "CPU tokens")
	v.mem = flags.Int("mem", 0, "memory in MiB")
	v.gpu = flags.String("gpu", "none", "GPU need")
	v.maxHold = flags.Int("max-hold", 0, "declared maximum hold in seconds")
	v.waitTimeout = flags.Int("wait-timeout", 0, "wait timeout in seconds")
	v.ttl = flags.Int("ttl", enum.DefaultTTLSeconds, "session TTL in seconds")
	v.label = flags.String("label", "", "lease holder label")
	v.scope = flags.Bool("scope", false, "keeps the caller's environment in scope mode, "+
		"or starts service mode with a clean environment plus the grant's HOSTRES_* and thread variables")
	return flags, v
}

func parseRunArgs(args []string, stderr io.Writer) (contractv1.LeaseRequest, int, bool, []string, error) {
	req := contractv1.LeaseRequest{RequestID: "run"}
	flags, v := NewRunFlagSet(stderr)
	separator := slices.Index(args, "--")
	if separator < 0 || separator+1 == len(args) || args[separator+1] == "" {
		return req, 0, false, nil, errors.New("usage: hostres run [lease flags] -- <cmd> [args...]")
	}
	if err := flags.Parse(args[:separator]); err != nil {
		return req, 0, false, nil, err
	}
	if flags.NArg() != 0 || *v.ttl < enum.MinTTLSeconds || *v.ttl > enum.MaxTTLSeconds {
		return req, 0, false, nil, fmt.Errorf("unexpected argument before -- or TTL outside %d–%d", enum.MinTTLSeconds, enum.MaxTTLSeconds)
	}
	req.CPUTokens, req.MemMiB = *v.cpu, *v.mem
	req.Class = contractv1.Class(*v.class)
	req.GPU = contractv1.GPU(*v.gpu)
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "max-hold":
			req.MaxHoldS = v.maxHold
		case "wait-timeout":
			req.WaitTimeoutS = v.waitTimeout
		case "label":
			value := contractv1.Label(*v.label)
			req.HolderLabel = &value
		}
	})
	body, err := json.Marshal(req)
	if err == nil {
		_, err = contractv1.Decode("lease-request.schema.json", body)
	}
	return req, *v.ttl, *v.scope, args[separator+1:], err
}

func prepareCommand(lease *client.Lease, grantSlice any, argv, env []string, scope bool) (*exec.Cmd, string, error) {
	grantEnv := lease.Env()
	if grantSlice == nil {
		cmd := exec.Command(argv[0], argv[1:]...)
		env = slices.DeleteFunc(slices.Clone(env), func(entry string) bool {
			return strings.HasPrefix(entry, "HOSTRES_SLICE=")
		})
		cmd.Env = append(env, grantEnv...)
		return cmd, "", nil
	}

	slice, ok := grantSlice.(string)
	if !ok || slice == "" {
		return nil, "", errors.New("invalid grant slice")
	}
	binary, err := os.Executable()
	if err != nil {
		return nil, "", err
	}
	unit := "hostres-L" + strings.ReplaceAll(lease.ID().String(), "-", "")
	args := []string{"--user", "--quiet", "--slice=" + slice, "--expand-environment=no"}
	serviceUnit := ""
	if scope {
		args = append(args, "--scope", "--unit="+unit+".scope")
	} else {
		serviceUnit = unit + ".service"
		args = append(args, "--wait", "--pipe", "--collect", "--same-dir", "--unit="+serviceUnit)
	}
	for _, entry := range grantEnv {
		args = append(args, "--setenv="+entry)
	}
	args = append(args, "--", binary, "exec", "--")
	args = append(args, argv...)
	cmd := exec.Command("systemd-run", args...)
	if serviceUnit != "" {
		// Keep the waiter alive on terminal Ctrl-C so it can report unit exit.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	return cmd, serviceUnit, nil
}

func runFailure(stderr io.Writer, err error) int {
	_, _ = fmt.Fprintln(stderr, "hostres run:", err)
	if errors.Is(err, context.Canceled) {
		return ExitLeaseLost
	}
	if errors.Is(err, client.ErrWaitTimeout) {
		return ExitTempFail
	}
	var apiErr *client.Error
	if errors.As(err, &apiErr) {
		switch apiErr.Code {
		case contractv1.ErrorCodeLeaseRejected:
			return ExitRejected
		case contractv1.ErrorCodeLeaseTimedOut:
			return ExitTempFail
		case contractv1.ErrorCodeSessionEnded, contractv1.ErrorCodeLeaseExpired,
			contractv1.ErrorCodeLeaseRevoked, contractv1.ErrorCodeLeaseCancelled,
			contractv1.ErrorCodeLeaseReleased, contractv1.ErrorCodeInvalidTransition:
			return ExitLeaseLost
		default:
			return ExitUnavailable
		}
	}
	return ExitUnavailable
}
