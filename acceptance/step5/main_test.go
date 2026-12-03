package acceptance_test

// The CLI tests run the real binary. This test binary also plays three parts for them, chosen in TestMain:
//   - systemd-run: a fake on the CLI's PATH. It reports its argv to the test and runs the command in the "unit"
//     (a launcher that places its pid in the slice, then execs the command). A service has its own process group,
//     outlives its systemd-run and, as in systemd, reports success when its main process dies of SIGHUP, SIGINT,
//     SIGTERM or SIGPIPE. A scope is the systemd-run process itself.
//   - systemctl: a fake on the same PATH, for stopping or signalling a unit (units_test.go).
//   - the payload: it records its argv, env and pids, echoes stdin and exits with a chosen code; it can trap
//     SIGINT and SIGTERM.

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/internal/livewait"
)

const (
	helperEnv  = "HR5_HELPER"
	controlEnv = "HR5_CONTROL"
	unitEnv    = "HR5_UNIT"
	sliceEnv   = "HR5_SLICE"
	scopeEnv   = "HR5_SCOPE"
	// unitMarkerEnv marks every process of one unit, as its cgroup would. The payload inherits it.
	unitMarkerEnv = "HRTEST_CGROUP"
	payloadArg    = "hr5-payload"
	launchArg     = "hr5-launch"
)

var buildDir string // holds the built hostres binary; removed after the run

func TestMain(m *testing.M) {
	switch os.Getenv(helperEnv) {
	case "systemd-run":
		os.Exit(fakeSystemdRun(os.Args[1:]))
	case "systemctl":
		os.Exit(fakeSystemctl(os.Args[1:]))
	}
	if len(os.Args) > 2 && os.Args[1] == launchArg {
		os.Exit(launch(os.Args[2:]))
	}
	if len(os.Args) > 2 && os.Args[1] == payloadArg {
		os.Exit(payload(os.Args[2]))
	}
	// A test run started with SIGHUP or SIGINT ignored (nohup, a background shell) would pass that on to every
	// child, and the signal tests need the default disposition.
	ignored := make(chan os.Signal, 1)
	for _, sig := range []os.Signal{syscall.SIGHUP, syscall.SIGINT} {
		if signal.Ignored(sig) {
			signal.Notify(ignored, sig)
		}
	}
	code := m.Run()
	if buildDir != "" {
		_ = os.RemoveAll(buildDir)
	}
	os.Exit(code)
}

// ---- control protocol ----

type ctlMsg struct {
	Op     string   `json:"op"` // run, place, wait, systemctl, bad
	Args   []string `json:"args,omitempty"`
	Pid    int      `json:"pid,omitempty"`
	Unit   string   `json:"unit,omitempty"`
	Slice  string   `json:"slice,omitempty"`
	Scope  bool     `json:"scope,omitempty"`
	Marker string   `json:"marker,omitempty"`
	Err    string   `json:"err,omitempty"`
}

type ctlAck struct {
	Code int `json:"code"` // systemctl's exit code
}

func control(msg ctlMsg) (ctlAck, error) {
	var ack ctlAck
	conn, err := net.Dial("unix", os.Getenv(controlEnv))
	if err != nil {
		return ack, err
	}
	defer func() { _ = conn.Close() }()
	if err := json.NewEncoder(conn).Encode(msg); err != nil {
		return ack, err
	}
	err = json.NewDecoder(conn).Decode(&ack)
	return ack, err
}

// ---- fake systemctl ----

func fakeSystemctl(args []string) int {
	ack, err := control(ctlMsg{Op: "systemctl", Args: args})
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake systemctl:", err)
		return 1
	}
	return ack.Code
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
		_, _ = control(ctlMsg{Op: "bad", Args: args, Err: err.Error()})
		fmt.Fprintln(os.Stderr, "fake systemd-run:", err)
		return 125
	}
	unit := inv.unit
	if unit == "" {
		unit = "run-r" + strconv.Itoa(os.Getpid()) + ".scope"
	}
	if _, err := control(ctlMsg{Op: "run", Args: args, Unit: unit, Slice: inv.slice}); err != nil {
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
	env = append(env, controlEnv+"="+os.Getenv(controlEnv), unitEnv+"="+unit, sliceEnv+"="+inv.slice,
		unitMarkerEnv+"="+unit+"@"+os.Getenv(controlEnv))
	argv := append([]string{launchArg}, inv.cmd...)
	if inv.scope {
		// The real systemd-run --scope execs the command: its pid, signals and exit status are the command's.
		if inv.workDir != "" {
			if err := os.Chdir(inv.workDir); err != nil {
				return 125
			}
		}
		err := syscall.Exec(self, append([]string{self}, argv...), append(env, scopeEnv+"=1"))
		fmt.Fprintln(os.Stderr, "fake systemd-run:", err)
		return 125
	}
	cmd := exec.Command(self, argv...)
	cmd.Env = env
	// The user manager starts a service: a signal to the caller's process group does not reach it, and it keeps
	// running when systemd-run dies.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if inv.pipe {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	}
	switch {
	case inv.workDir != "":
		cmd.Dir = inv.workDir
	case !inv.sameDir:
		cmd.Dir = "/"
	}
	code := 0
	if err := cmd.Run(); err != nil {
		code = serviceStatus(cmd.ProcessState)
	}
	// --wait returns once the unit is inactive, its cgroup empty.
	if _, err := control(ctlMsg{Op: "wait", Unit: unit}); err != nil {
		fmt.Fprintln(os.Stderr, "fake systemd-run:", err)
		return 125
	}
	if !inv.wait {
		return 0 // without --wait the unit's status is not reported
	}
	return code
}

// serviceStatus is what systemd-run --wait reports for a service whose main process failed or died of a signal.
// systemd counts death by SIGHUP, SIGINT, SIGTERM or SIGPIPE as success (systemd.service(5), SuccessExitStatus=).
func serviceStatus(ps *os.ProcessState) int {
	if ps == nil {
		return 125
	}
	if code := ps.ExitCode(); code >= 0 {
		return code
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		switch ws.Signal() {
		case syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGPIPE:
			return 0
		default:
		}
	}
	return 125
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
	if _, err := control(ctlMsg{Op: "place", Pid: os.Getpid(), Unit: os.Getenv(unitEnv), Slice: os.Getenv(sliceEnv),
		Scope: os.Getenv(scopeEnv) == "1", Marker: os.Getenv(unitMarkerEnv)}); err != nil {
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
	// Trap catches SIGINT and SIGTERM while waiting, records the first one and exits TrapExit: at once, or with
	// Linger only once the Wait file exists.
	Trap     bool `json:"trap,omitempty"`
	TrapExit int  `json:"trap_exit,omitempty"`
	Linger   bool `json:"linger,omitempty"`
}

type payloadReport struct {
	Pid  int      `json:"pid"`
	PPid int      `json:"ppid"`
	Argv []string `json:"argv"` // after the spec
	Env  []string `json:"env"`
}

func payload(rawSpec string) int {
	var spec payloadSpec
	if err := json.Unmarshal([]byte(rawSpec), &spec); err != nil {
		fmt.Fprintln(os.Stderr, "payload:", err)
		return 125
	}
	sigs := make(chan os.Signal, 8)
	if spec.Trap { // before the report: the test signals as soon as it sees it
		signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	}
	b, err := json.Marshal(payloadReport{Pid: os.Getpid(), PPid: os.Getppid(), Argv: os.Args[3:], Env: os.Environ()})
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
	trapped := false
	if spec.Wait != "" {
		deadline := time.Now().Add(livewait.Limit()) // never outlive a broken test
		for {
			if _, err := os.Stat(spec.Wait); err == nil {
				break
			}
			if time.Now().After(deadline) {
				return 124
			}
			select {
			case sig := <-sigs:
				if !trapped {
					if err := os.WriteFile(spec.Out+".sig", []byte(sig.String()), 0o600); err != nil {
						return 125
					}
				}
				trapped = true
				if !spec.Linger {
					return spec.TrapExit
				}
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	if trapped {
		return spec.TrapExit
	}
	return spec.Exit
}
