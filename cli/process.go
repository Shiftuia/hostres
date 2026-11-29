package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/Shiftuia/hostres/contractv1/enum"
)

func runCommand(cmd *exec.Cmd, label string, stderr io.Writer, signals <-chan os.Signal, serviceUnit string) int {
	if err := cmd.Start(); err != nil {
		_, _ = fmt.Fprintln(stderr, label+":", err)
		return ExitUsage
	}
	var waitErr error
	done := make(chan struct{})
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()

	interrupted := false
	for {
		select {
		case <-done:
			if interrupted {
				return enum.ExitInterrupted
			}
			if waitErr == nil {
				return 0
			}
			var exitErr *exec.ExitError
			if errors.As(waitErr, &exitErr) {
				if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
					return 128 + int(status.Signal())
				}
				return exitErr.ExitCode()
			}
			_, _ = fmt.Fprintln(stderr, label+":", waitErr)
			return ExitUsage
		case sig := <-signals:
			switch {
			case serviceUnit != "" && sig == syscall.SIGINT && !interrupted:
				interrupted = true
				_, _ = fmt.Fprintln(stderr, label+": stopping", serviceUnit)
				signalService(stderr, done, serviceUnit, "stop")
			case serviceUnit != "" && sig == syscall.SIGTERM && !interrupted:
				signalService(stderr, done, serviceUnit, "--kill-who=main", "--signal=SIGTERM", "kill")
			case serviceUnit == "" && sig == syscall.SIGTERM:
				if err := cmd.Process.Signal(sig); err != nil && !errors.Is(err, os.ErrProcessDone) {
					_, _ = fmt.Fprintln(stderr, label+": forward SIGTERM:", err)
				}
			}
		}
	}
}

func signalService(stderr io.Writer, done <-chan struct{}, unit string, args ...string) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	args = append(append([]string{"--user", "--quiet", "--no-block"}, args...), unit)
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		// systemd-run can still be creating the unit when the signal arrives.
		out, err := exec.CommandContext(ctx, "systemctl", args...).CombinedOutput()
		if err == nil {
			return
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			_, _ = fmt.Fprintf(stderr, "hostres run: systemctl for %s: %v\n", unit, err)
			return
		}
		select {
		case <-done:
			return
		case <-ctx.Done():
			_, _ = fmt.Fprintf(stderr, "hostres run: systemctl for %s: %v: %s\n", unit, err, out)
			return
		case <-ticker.C:
		}
	}
}
