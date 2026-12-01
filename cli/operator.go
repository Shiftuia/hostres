package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"

	"github.com/Shiftuia/hostres/client"
	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
)

// NewReadFlagSet builds the status/metrics flag set, shared by argument parsing and command help.
func NewReadFlagSet(name string, stderr io.Writer) (*flag.FlagSet, *bool) {
	flags := flag.NewFlagSet("hostres "+name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	asJSON := flags.Bool("json", false, "print the wire reply as JSON")
	return flags, asJSON
}

// NewAdminFlagSet builds the pause/resume/switch/revoke flag set, shared by argument parsing and command help.
func NewAdminFlagSet(name string, stderr io.Writer) (flags *flag.FlagSet, actor, reason, note *string) {
	flags = flag.NewFlagSet("hostres "+name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	actor = flags.String("actor", enum.ActorCLI, "audit actor")
	reason = flags.String("reason", "operator_request", "audit reason code")
	note = flags.String("note", "", "audit note")
	return flags, actor, reason, note
}

// Operator handles observability reads and audited admin operations.
func Operator(ctx context.Context, name string, args []string, stdout, stderr io.Writer) int {
	var err error
	switch name {
	case "status", "metrics":
		err = readCommand(ctx, name, args, stdout, stderr)
	default:
		err = adminCommand(ctx, name, args, stderr)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "hostres %s: %v\n", name, err)
		return enum.ExitFailure
	}
	return enum.ExitSuccess
}

func readCommand(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
	flags, asJSON := NewReadFlagSet(name, stderr)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected arguments")
	}
	c, err := client.New(client.Options{})
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(stdout)
	if name == "status" {
		status, err := c.Status(ctx)
		if err != nil {
			return err
		}
		if *asJSON {
			return encoder.Encode(status)
		}
		_, err = fmt.Fprintf(stdout, "%s (%s)  CPU %d/%d tokens  Memory %d/%d MiB\n",
			status.HostID, status.Mode, status.Capacity.CPU.ChargedTokens, status.Capacity.CPU.CapacityTokens,
			status.Capacity.Mem.ChargedMiB, status.Capacity.Mem.BudgetMiB)
		if err != nil {
			return err
		}
		for _, lease := range status.Leases {
			if _, err := fmt.Fprintf(stdout, "%s  %-8s  %-11s  %s\n",
				lease.LeaseID, lease.Class, lease.State, lease.SessionHolder); err != nil {
				return err
			}
		}
		return nil
	}
	metrics, err := c.Metrics(ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		return encoder.Encode(metrics)
	}
	return printMetrics(stdout, metrics)
}

func printMetrics(stdout io.Writer, m contractv1.Metrics) error {
	if _, err := fmt.Fprintf(stdout, "%s (%s)  Since %s\nClass        Queued  Charged  Granted  Timed out\n",
		m.HostID, m.Mode, m.StartedAt); err != nil {
		return err
	}
	for _, class := range []struct {
		name string
		contractv1.ClassMetrics
	}{
		{"interactive", m.Classes.Interactive},
		{"prod", m.Classes.Prod},
		{"work", m.Classes.Work},
		{"bg", m.Classes.Bg},
	} {
		if _, err := fmt.Fprintf(stdout, "%-11s  %6d  %7d  %7d  %9d\n",
			class.name, class.Queued, class.Charged, class.Granted, class.TimedOut); err != nil {
			return err
		}
	}
	return nil
}

func adminCommand(ctx context.Context, name string, args []string, stderr io.Writer) error {
	if name == "switch" {
		if len(args) == 0 || args[0] != "set" {
			return errors.New("usage: hostres switch set [audit flags] <key> <value>")
		}
		args = args[1:]
	}
	flags, actor, reason, note := NewAdminFlagSet(name, stderr)
	if err := flags.Parse(args); err != nil {
		return err
	}
	var auditNote *contractv1.Note
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "note" {
			value := contractv1.Note(*note)
			auditNote = &value
		}
	})
	admin, err := client.NewAdmin(client.Options{})
	if err != nil {
		return err
	}

	params := contractv1.SwitchSet{
		Actor: contractv1.Actor(*actor), ReasonCode: contractv1.ReasonCode(*reason), Note: auditNote,
	}
	switch name {
	case "revoke":
		if flags.NArg() != 1 {
			return errors.New("usage: hostres revoke [audit flags] <lease-id>")
		}
		id, ok := parseCanonicalUUID(flags.Arg(0))
		if !ok || id.Version() != 7 {
			return errors.New("lease ID must be a UUIDv7")
		}
		_, err := admin.Revoke(ctx, id, contractv1.RevokeRequest{
			Actor: params.Actor, ReasonCode: params.ReasonCode, Note: params.Note,
		})
		return err
	case "switch":
		if flags.NArg() != 2 {
			return errors.New("usage: hostres switch set [audit flags] <key> <value>")
		}
		value, err := strconv.Atoi(flags.Arg(1))
		if err != nil {
			return fmt.Errorf("switch value must be an integer: %w", err)
		}
		params.Key, params.Value = contractv1.SwitchKey(flags.Arg(0)), value
		_, err = admin.SetSwitch(ctx, params)
		return err
	case "pause", "resume":
		if flags.NArg() == 0 {
			return errors.New("at least one class is required")
		}
		for _, class := range flags.Args() {
			switch contractv1.Class(class) {
			case contractv1.ClassInteractive, contractv1.ClassProd, contractv1.ClassWork, contractv1.ClassBg:
			default:
				return fmt.Errorf("unknown class %q", class)
			}
		}
		if name == "pause" {
			params.Value = 1
		}
		for _, class := range flags.Args() {
			params.Key = contractv1.SwitchKey("pause_" + class)
			if _, err := admin.SetSwitch(ctx, params); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("unknown command %q", name)
	}
}
