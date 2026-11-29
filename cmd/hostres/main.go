// Command hostres is the single static binary for the hostres daemon and CLI (docs/SPEC.md NFR-1).
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/Shiftuia/hostres/cli"
)

func main() {
	os.Exit(run())
}

func run() int {
	if len(os.Args) < 2 {
		_, _ = fmt.Fprintln(os.Stderr, "usage: hostres <exec> ...")
		return cli.ExitUsage
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	switch os.Args[1] {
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
