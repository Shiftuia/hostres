// Command hostres is the single static binary for the hostres daemon and CLI.
package main

import (
	"fmt"
	"os"

	"github.com/Shiftuia/hostres/cli"
)

func main() {
	os.Exit(run())
}

func run() int {
	commands := commandTable()
	if err := validateCommands(commands); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "hostres:", err)
		return 1
	}

	args := os.Args[1:]
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		writeHelp(os.Stdout, commands)
		return 0
	}
	if args[0] == "help" {
		if len(args) == 1 {
			writeHelp(os.Stdout, commands)
			return 0
		}
		return runCommandHelp(commands, args[1])
	}
	name, rest := args[0], args[1:]
	cmd, ok := findCommand(commands, name)
	if !ok {
		return unknownCommand(commands, name)
	}
	if commandWantsHelp(cmd, rest) {
		writeCommandHelp(os.Stdout, cmd)
		return 0
	}
	return cmd.run(rest)
}

// runCommandHelp backs `hostres help <cmd>`, printing the same help as `hostres <cmd> --help`
// and taking the same unknown-command path on stderr as a bare unknown command.
func runCommandHelp(commands []command, name string) int {
	cmd, ok := findCommand(commands, name)
	if !ok {
		return unknownCommand(commands, name)
	}
	writeCommandHelp(os.Stdout, cmd)
	return 0
}

func unknownCommand(commands []command, name string) int {
	_, _ = fmt.Fprintf(os.Stderr, "hostres: unknown command %q\n\n", name)
	writeHelp(os.Stderr, commands)
	return cli.ExitUsage
}
