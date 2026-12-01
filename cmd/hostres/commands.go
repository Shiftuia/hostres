package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/Shiftuia/hostres/cli"
	"github.com/Shiftuia/hostres/daemon"
)

// command is one dispatch-table row: its name, one-line usage, one-line summary, its flag
// set (parsed for the command and listed by `hostres <name> --help`), and its handler.
type command struct {
	name    string
	usage   string
	summary string
	flags   *flag.FlagSet
	run     func(args []string) int
}

// commandTable is the single source for dispatch and help: every subcommand owns one row.
func commandTable() []command {
	readFlags, _ := cli.NewReadFlagSet("status", io.Discard)
	metricsFlags, _ := cli.NewReadFlagSet("metrics", io.Discard)
	pauseFlags, _, _, _ := cli.NewAdminFlagSet("pause", io.Discard)
	resumeFlags, _, _, _ := cli.NewAdminFlagSet("resume", io.Discard)
	switchFlags, _, _, _ := cli.NewAdminFlagSet("switch", io.Discard)
	revokeFlags, _, _, _ := cli.NewAdminFlagSet("revoke", io.Discard)
	runFlags, _ := cli.NewRunFlagSet(io.Discard)

	return []command{
		{
			name:    "daemon",
			usage:   "hostres daemon",
			summary: "run the hostres daemon",
			flags:   flag.NewFlagSet("hostres daemon", flag.ContinueOnError),
			run:     runDaemonCommand,
		},
		{
			name:    "run",
			usage:   "hostres run [flags] -- <cmd> [args...]",
			summary: "acquire a lease and run a command under it",
			flags:   runFlags,
			run: func(args []string) int {
				return cli.Run(context.Background(), args, os.Stdin, os.Stdout, os.Stderr)
			},
		},
		{
			name:    "exec",
			usage:   "hostres exec -- <cmd> [args...]",
			summary: "run a command under an inherited lease",
			flags:   flag.NewFlagSet("hostres exec", flag.ContinueOnError),
			run: func(args []string) int {
				ctx, stop := signalContext()
				defer stop()
				return cli.Exec(ctx, cli.ExecOptions{Args: args, Env: os.Environ(), Stderr: os.Stderr})
			},
		},
		operatorCommand("status", "hostres status [flags]", "print capacity and active lease status", readFlags),
		operatorCommand("metrics", "hostres metrics [flags]", "print per-class admission metrics", metricsFlags),
		operatorCommand("pause", "hostres pause [flags] <class>...", "pause admission for one or more classes", pauseFlags),
		operatorCommand("resume", "hostres resume [flags] <class>...", "resume admission for one or more classes", resumeFlags),
		operatorCommand("switch", "hostres switch set [flags] <key> <value>", "set an operator switch value", switchFlags),
		operatorCommand("revoke", "hostres revoke [flags] <lease-id>", "revoke a lease by id", revokeFlags),
	}
}

func operatorCommand(name, usage, summary string, flags *flag.FlagSet) command {
	return command{
		name:    name,
		usage:   usage,
		summary: summary,
		flags:   flags,
		run: func(args []string) int {
			ctx, stop := signalContext()
			defer stop()
			return cli.Operator(ctx, name, args, os.Stdout, os.Stderr)
		},
	}
}

func signalContext() (context.Context, func()) {
	return signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
}

func runDaemonCommand(args []string) int {
	if len(args) != 0 {
		_, _ = fmt.Fprintln(os.Stderr, "usage: hostres daemon")
		return cli.ExitUsage
	}
	ctx, stop := signalContext()
	defer stop()
	if err := runDaemon(ctx); err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return 0
		}
		daemon.NewLogger(os.Stderr).Error("hostres daemon failed", "err", err.Error())
		return 1
	}
	return 0
}

// validateCommands fails startup if a dispatch row is missing any field writeHelp
// or writeCommandHelp depends on.
func validateCommands(commands []command) error {
	for _, c := range commands {
		if strings.TrimSpace(c.name) == "" {
			return fmt.Errorf("command %q has an empty name", c.name)
		}
		if strings.TrimSpace(c.summary) == "" || strings.ContainsAny(c.summary, "\r\n") {
			return fmt.Errorf("command %q has an invalid summary %q", c.name, c.summary)
		}
		if strings.TrimSpace(c.usage) == "" || strings.ContainsAny(c.usage, "\r\n") {
			return fmt.Errorf("command %q has an invalid usage %q", c.name, c.usage)
		}
		if c.flags == nil {
			return fmt.Errorf("command %q has no flag set", c.name)
		}
		if c.run == nil {
			return fmt.Errorf("command %q has no handler", c.name)
		}
	}
	return nil
}

func findCommand(commands []command, name string) (command, bool) {
	for _, c := range commands {
		if c.name == name {
			return c, true
		}
	}
	return command{}, false
}

// wantsHelp parses args against flags purely to detect -h/--help; flag.Parse stops at
// a "--" terminator, so payload arguments after it in `hostres run ... -- cmd` are never seen.
func wantsHelp(flags *flag.FlagSet, args []string) bool {
	flags.SetOutput(io.Discard)
	return errors.Is(flags.Parse(args), flag.ErrHelp)
}

// commandWantsHelp detects -h/--help for a dispatch row, with one exception: `switch`
// takes its own "set" subcommand before any flags, so --help/-h is looked for after it.
func commandWantsHelp(cmd command, args []string) bool {
	if cmd.name == "switch" && len(args) > 0 && args[0] == "set" {
		return wantsHelp(cmd.flags, args[1:])
	}
	return wantsHelp(cmd.flags, args)
}

func writeHelp(w io.Writer, commands []command) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "usage: hostres <command> [flags] [args...]")
	_, _ = fmt.Fprintln(tw)
	for _, c := range commands {
		_, _ = fmt.Fprintf(tw, "  %s\t%s\n", c.name, c.summary)
	}
	_ = tw.Flush()
}

// writeCommandHelp always prints a flag's default, including false, zero and the empty
// string, quoted, so help text does not depend on the stdlib's zero-value suppression.
func writeCommandHelp(w io.Writer, cmd command) {
	_, _ = fmt.Fprintf(w, "%s\n\n%s\n", cmd.usage, cmd.summary)
	cmd.flags.VisitAll(func(f *flag.Flag) {
		name, usage := flag.UnquoteUsage(f)
		_, _ = fmt.Fprintf(w, "  -%s", f.Name)
		if name != "" {
			_, _ = fmt.Fprintf(w, " %s", name)
		}
		_, _ = fmt.Fprintf(w, "\n\t%s (default %s)\n", usage, strconv.Quote(f.DefValue))
	})
}
