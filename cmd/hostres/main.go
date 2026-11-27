// Command hostres is the single static binary for the hostres daemon and CLI (ADR-0001 §1).
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/Shiftuia/hostres/cli"
)

func main() {
	if len(os.Args) < 2 {
		_, _ = fmt.Fprintln(os.Stderr, "usage: hostres <exec> ...")
		os.Exit(cli.ExitUsage)
	}
	switch os.Args[1] {
	case "exec":
		os.Exit(cli.Exec(context.Background(), cli.ExecOptions{
			Args:   os.Args[2:],
			Env:    os.Environ(),
			Stderr: os.Stderr,
		}))
	default:
		_, _ = fmt.Fprintf(os.Stderr, "hostres: unknown subcommand %q\n", os.Args[1])
		os.Exit(cli.ExitUsage)
	}
}
