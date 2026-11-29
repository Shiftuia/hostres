// Command hostres is the single static binary for the hostres daemon and CLI (docs/SPEC.md NFR-1).
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/Shiftuia/hostres/cli"
	"github.com/Shiftuia/hostres/daemon"
)

func main() {
	os.Exit(run())
}

func run() int {
	if len(os.Args) < 2 {
		_, _ = fmt.Fprintln(os.Stderr, "usage: hostres <daemon|run|exec|status|metrics|pause|resume|switch|revoke> ...")
		return cli.ExitUsage
	}
	if os.Args[1] == "run" {
		return cli.Run(context.Background(), os.Args[2:], os.Stdin, os.Stdout, os.Stderr)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	switch os.Args[1] {
	case "daemon":
		if len(os.Args) != 2 {
			_, _ = fmt.Fprintln(os.Stderr, "usage: hostres daemon")
			return cli.ExitUsage
		}
		if err := runDaemon(ctx); err != nil {
			if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
				return 0
			}
			daemon.NewLogger(os.Stderr).Error("hostres daemon failed", "err", err.Error())
			return 1
		}
		return 0
	case "status", "metrics", "pause", "resume", "switch", "revoke":
		return cli.Operator(ctx, os.Args[1], os.Args[2:], os.Stdout, os.Stderr)
	case "exec":
		return cli.Exec(ctx, cli.ExecOptions{
			Args:   os.Args[2:],
			Env:    os.Environ(),
			Stderr: os.Stderr,
		})
	default:
		_, _ = fmt.Fprintf(os.Stderr, "hostres: unknown subcommand %q\n", os.Args[1])
		return cli.ExitUsage
	}
}
