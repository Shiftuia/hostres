package acceptance_test

// The CLI tests run the real binary. This test binary also plays two parts for them, chosen in TestMain:
//   - systemd-run: a fake on the CLI's PATH. It reports its argv to the test, runs the command in the "unit"
//     (a launcher that places its pid in the slice, then execs the command), waits, and reports the exit.
//   - the payload: it records its argv, env and pid, echoes stdin and exits with a chosen code.

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	helperEnv  = "HR5_HELPER"
	controlEnv = "HR5_CONTROL"
	unitEnv    = "HR5_UNIT"
	sliceEnv   = "HR5_SLICE"
	payloadArg = "hr5-payload"
	launchArg  = "hr5-launch"
)

var buildDir string // holds the built hostres binary; removed after the run

func TestMain(m *testing.M) {
	if os.Getenv(helperEnv) == "systemd-run" {
		os.Exit(fakeSystemdRun(os.Args[1:]))
	}
	if len(os.Args) > 2 && os.Args[1] == launchArg {
		os.Exit(launch(os.Args[2:]))
	}
	if len(os.Args) > 2 && os.Args[1] == payloadArg {
		os.Exit(payload(os.Args[2]))
	}
	code := m.Run()
	if buildDir != "" {
		_ = os.RemoveAll(buildDir)
	}
	os.Exit(code)
}

// ---- control protocol ----

type ctlMsg struct {
	Op    string   `json:"op"` // run, place, exit, bad
	Args  []string `json:"args,omitempty"`
	Pid   int      `json:"pid,omitempty"`
	Unit  string   `json:"unit,omitempty"`
	Slice string   `json:"slice,omitempty"`
	Err   string   `json:"err,omitempty"`
}

func control(msg ctlMsg) error {
	conn, err := net.Dial("unix", os.Getenv(controlEnv))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if err := json.NewEncoder(conn).Encode(msg); err != nil {
		return err
	}
	var ack struct{}
	return json.NewDecoder(conn).Decode(&ack)
}

// ---- fake systemd-run ----

type runInvocation struct {
	args                             []string
	user, wait, pipe, collect, scope bool
	sameDir                          bool
	unit, slice, workDir             string
	setenv, cmd                      []string
}

// parseSystemdRun understands the options a caller may reasonably pass; an unknown one is an error.
func parseSystemdRun(args []string) (runInvocation, error) {
	inv := runInvocation{args: args}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			inv.cmd = args[i+1:]
			break
		}
		if !strings.HasPrefix(a, "-") {
			inv.cmd = args[i:]
			break
		}
		name, val, hasVal := a, "", false
		if strings.HasPrefix(a, "--") {
			name, val, hasVal = strings.Cut(a, "=")
		} else if len(a) > 2 {
			name, val, hasVal = a[:2], a[2:], true
		}
		var missing bool
		take := func() string {
			if hasVal {
				return val
			}
			if i+1 >= len(args) {
				missing = true
				return ""
			}
			i++
			return args[i]
		}
		switch name {
		case "--user":
			inv.user = true
		case "--wait":
			inv.wait = true
		case "--pipe", "-P":
			inv.pipe = true
		case "--collect", "-G":
			inv.collect = true
		case "--scope":
			inv.scope = true
		case "--same-dir", "-d":
			inv.sameDir = true
		case "--quiet", "-q", "--pty", "-t", "--no-ask-password", "--send-sighup", "--slice-inherit":
		case "--unit", "-u":
			inv.unit = take()
		case "--slice":
			inv.slice = take()
		case "--property", "-p":
			if k, v, _ := strings.Cut(take(), "="); k == "Slice" {
				inv.slice = v
			}
		case "--setenv", "-E":
			e := take()
			if !strings.Contains(e, "=") {
				e += "=" + os.Getenv(e)
			}
			inv.setenv = append(inv.setenv, e)
		case "--working-directory":
			inv.workDir = take()
		case "--description", "--service-type", "--expand-environment", "--uid", "--gid", "--nice":
			take()
		default:
			return inv, fmt.Errorf("the fake systemd-run does not know option %q", a)
		}
		if missing {
			return inv, fmt.Errorf("option %q has no value", a)
		}
	}
	if len(inv.cmd) == 0 {
		return inv, fmt.Errorf("no command")
	}
	if inv.slice != "" && !strings.HasSuffix(inv.slice, ".slice") {
		inv.slice += ".slice"
	}
	suffix := ".service"
	if inv.scope {
		suffix = ".scope"
	}
	if inv.unit != "" && !strings.HasSuffix(inv.unit, suffix) {
		inv.unit += suffix
	}
	return inv, nil
}

func withoutHelperEnv(env []string) []string {
	var out []string
	for _, e := range env {
		if !strings.HasPrefix(e, "HR5_") {
			out = append(out, e)
		}
	}
	return out
}

func fakeSystemdRun(args []string) int {
	inv, err := parseSystemdRun(args)
	if err != nil {
		_ = control(ctlMsg{Op: "bad", Args: args, Err: err.Error()})
		fmt.Fprintln(os.Stderr, "fake systemd-run:", err)
		return 125
	}
	unit := inv.unit
	if unit == "" {
		unit = "run-r" + strconv.Itoa(os.Getpid()) + ".scope"
	}
	if err := control(ctlMsg{Op: "run", Args: args, Unit: unit, Slice: inv.slice}); err != nil {
		fmt.Fprintln(os.Stderr, "fake systemd-run:", err)
		return 125
	}
	self, err := os.Executable()
	if err != nil {
		return 125
	}
	// A service gets the user manager's environment plus --setenv; a scope inherits its caller's.
	env := []string{"PATH=/usr/bin:/bin", "GORACE=atexit_sleep_ms=0"}
	if inv.scope {
		env = withoutHelperEnv(os.Environ())
	}
	env = append(env, inv.setenv...)
	env = append(env, controlEnv+"="+os.Getenv(controlEnv), unitEnv+"="+unit, sliceEnv+"="+inv.slice)
	cmd := exec.Command(self, append([]string{launchArg}, inv.cmd...)...)
	cmd.Env = env
	if inv.pipe || inv.scope {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	}
	switch {
	case inv.workDir != "":
		cmd.Dir = inv.workDir
	case !inv.scope && !inv.sameDir:
		cmd.Dir = "/"
	}
	code := 0
	if err := cmd.Run(); err != nil {
		code = 125
		if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() >= 0 {
			code = cmd.ProcessState.ExitCode()
		}
	}
	if err := control(ctlMsg{Op: "exit", Unit: unit, Slice: inv.slice}); err != nil {
		fmt.Fprintln(os.Stderr, "fake systemd-run:", err)
		return 125
	}
	if !inv.wait && !inv.scope {
		return 0 // without --wait the unit's status is not reported
	}
	return code
}

// launch is the unit's first process: it asks the test to place its pid in the slice, then execs the command,
// keeping the pid, as systemd's service child does.
func launch(argv []string) int {
	var env []string
	pathEnv := ""
	for _, e := range withoutHelperEnv(os.Environ()) {
		if p, ok := strings.CutPrefix(e, "PATH="); ok {
			pathEnv = p
		}
		env = append(env, e)
	}
	if err := control(ctlMsg{Op: "place", Pid: os.Getpid(), Unit: os.Getenv(unitEnv), Slice: os.Getenv(sliceEnv)}); err != nil {
		fmt.Fprintln(os.Stderr, "fake unit:", err)
		return 125
	}
	bin := argv[0]
	if !strings.ContainsRune(bin, '/') {
		for dir := range strings.SplitSeq(pathEnv, ":") {
			if _, err := os.Stat(filepath.Join(dir, bin)); err == nil {
				bin = filepath.Join(dir, bin)
				break
			}
		}
	}
	err := syscall.Exec(bin, argv, env)
	fmt.Fprintf(os.Stderr, "fake unit: exec %s: %v\n", argv[0], err)
	return 203 // systemd's EXIT_EXEC
}

// ---- payload ----

type payloadSpec struct {
	Out   string `json:"out"`             // report file
	Exit  int    `json:"exit,omitempty"`  // exit code
	Wait  string `json:"wait,omitempty"`  // stay alive until this file exists
	Stdin bool   `json:"stdin,omitempty"` // copy stdin to stdout
}

type payloadReport struct {
	Pid  int      `json:"pid"`
	Argv []string `json:"argv"` // after the spec
	Env  []string `json:"env"`
}

func payload(rawSpec string) int {
	var spec payloadSpec
	if err := json.Unmarshal([]byte(rawSpec), &spec); err != nil {
		fmt.Fprintln(os.Stderr, "payload:", err)
		return 125
	}
	b, err := json.Marshal(payloadReport{Pid: os.Getpid(), Argv: os.Args[3:], Env: os.Environ()})
	if err != nil {
		return 125
	}
	if err := os.WriteFile(spec.Out+".tmp", b, 0o600); err != nil {
		return 125
	}
	if err := os.Rename(spec.Out+".tmp", spec.Out); err != nil {
		return 125
	}
	if spec.Stdin {
		if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
			return 125
		}
	}
	if spec.Wait != "" {
		deadline := time.Now().Add(90 * time.Second) // never outlive a broken test
		for {
			if _, err := os.Stat(spec.Wait); err == nil {
				break
			}
			if time.Now().After(deadline) {
				return 124
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	return spec.Exit
}
