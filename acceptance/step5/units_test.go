package acceptance_test

// The running units of the fake user manager: which processes belong to one, when it ends, and what
// `systemctl --user stop|kill` does to it. A unit's processes are those carrying its marker variable, which
// stands in for the cgroup: it survives a new process group and the death of the unit's first process.

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// stopTimeout is the fake's TimeoutStopSec: a unit that ignores the stop signal is then killed.
const stopTimeout = 10 * time.Second

type liveUnit struct {
	name, slice, marker string
	scope               bool
	main                int
	start               string        // main's start time, so that a reused pid is not taken for it
	done                chan struct{} // closed once the unit has no process left
}

// procState reads the state and start time from /proc/<pid>/stat.
func procState(pid int) (state, start string, ok bool) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return "", "", false
	}
	i := strings.LastIndexByte(string(b), ')')
	if i < 0 {
		return "", "", false
	}
	fields := strings.Fields(string(b[i+1:]))
	if len(fields) < 20 {
		return "", "", false
	}
	return fields[0], fields[19], true
}

func (u *liveUnit) mainAlive() bool {
	state, start, ok := procState(u.main)
	return ok && start == u.start && state != "Z" && state != "X"
}

func (u *liveUnit) members() []int {
	var pids []int
	if u.mainAlive() {
		pids = append(pids, u.main)
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return pids
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == u.main {
			continue
		}
		env, err := os.ReadFile("/proc/" + e.Name() + "/environ") // empty for a zombie
		if err != nil {
			continue
		}
		if slices.Contains(strings.Split(string(env), "\x00"), unitMarkerEnv+"="+u.marker) {
			pids = append(pids, pid)
		}
	}
	return pids
}

// signal sends sig to the first process, or to every process of the unit.
func (u *liveUnit) signal(sig syscall.Signal, mainOnly bool) {
	if mainOnly {
		if u.mainAlive() {
			_ = syscall.Kill(u.main, sig)
		}
		return
	}
	for _, pid := range u.members() {
		_ = syscall.Kill(pid, sig)
	}
}

// place puts a unit's first process in its slice and watches the unit until it ends.
func (c *controlServer) place(h *harness, msg ctlMsg) {
	_, start, ok := procState(msg.Pid)
	if !ok {
		c.problem("placed process " + strconv.Itoa(msg.Pid) + " is not running")
		return
	}
	u := &liveUnit{name: msg.Unit, slice: msg.Slice, marker: msg.Marker, scope: msg.Scope, main: msg.Pid,
		start: start, done: make(chan struct{})}
	if u.slice != "" {
		h.host.PlaceUnit(u.slice, u.name, u.main)
	}
	c.mu.Lock()
	c.units = append(c.units, msg)
	c.live = append(c.live, u)
	c.mu.Unlock()
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		defer close(u.done)
		var listed []int
		for {
			select {
			case <-c.closing:
				u.signal(syscall.SIGKILL, false)
				return
			case <-time.After(10 * time.Millisecond):
			}
			if pids := u.members(); u.slice != "" && !slices.Equal(pids, listed) {
				listed = pids
				h.host.SetProcs(u.slice, u.name, pids)
			}
			if u.mainAlive() {
				continue
			}
			if !u.scope { // KillMode=control-group: a service ends with its main process
				u.signal(syscall.SIGKILL, false)
			}
			if len(u.members()) == 0 {
				if u.slice != "" {
					h.host.UnitExits(u.slice, u.name)
				}
				return
			}
		}
	}()
}

// stopForDaemon is the user manager stopping a unit for StopUnit over D-Bus: SIGTERM to every process, SIGKILL
// after the stop timeout. done closes once the unit has no process left.
func (c *controlServer) stopForDaemon(name string) (<-chan struct{}, bool) {
	u := c.unit(name)
	if u == nil || len(u.members()) == 0 {
		return nil, false
	}
	c.mu.Lock()
	c.daemonStops = append(c.daemonStops, name)
	c.mu.Unlock()
	u.signal(syscall.SIGTERM, false)
	go func() { // not in c.wg: the daemon may stop a unit while the test's cleanup already waits
		select {
		case <-u.done:
		case <-c.closing:
		case <-time.After(stopTimeout):
			u.signal(syscall.SIGKILL, false)
		}
	}()
	return u.done, true
}

// stateForDaemon is a running unit's ActiveState over D-Bus: deactivating once the daemon stopped it while
// processes remain, active otherwise; no unit once it has no process left.
func (c *controlServer) stateForDaemon(name string) (string, bool) {
	u := c.unit(name)
	if u == nil || len(u.members()) == 0 {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if slices.Contains(c.daemonStops, name) {
		return "deactivating", true
	}
	return "active", true
}

// unit returns the latest unit of that name, or nil.
func (c *controlServer) unit(name string) *liveUnit {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := len(c.live) - 1; i >= 0; i-- {
		if c.live[i].name == name {
			return c.live[i]
		}
	}
	return nil
}

func (c *controlServer) mustUnit(t *testing.T, name string) *liveUnit {
	t.Helper()
	u := c.unit(name)
	if u == nil {
		t.Fatalf("no unit %q was started (units: %+v)", name, c.placements())
	}
	return u
}

// awaitUnitGone waits until no process of the unit is left.
func (c *controlServer) awaitUnitGone(t *testing.T, name string) {
	t.Helper()
	u := c.mustUnit(t, name)
	select {
	case <-u.done:
	case <-time.After(livenessLimit):
		t.Fatalf("unit %s still runs (pids %v, systemctl calls %v)", name, u.members(), c.systemctlCalls())
	}
}

func (c *controlServer) systemctlCalls() [][]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.calls)
}

var signalNames = map[string]syscall.Signal{
	"HUP": syscall.SIGHUP, "INT": syscall.SIGINT, "QUIT": syscall.SIGQUIT, "KILL": syscall.SIGKILL,
	"USR1": syscall.SIGUSR1, "USR2": syscall.SIGUSR2, "PIPE": syscall.SIGPIPE, "TERM": syscall.SIGTERM,
}

func parseSignal(s string) (syscall.Signal, bool) {
	if n, err := strconv.Atoi(s); err == nil {
		return syscall.Signal(n), n > 0 && n < 65
	}
	sig, ok := signalNames[strings.TrimPrefix(s, "SIG")]
	return sig, ok
}

// systemctl understands --user [--quiet|-q] [--no-block] [--no-ask-password] with
// stop <unit>..., kill [--signal=S|-s S] [--kill-whom=main|all] <unit>... and reset-failed. Anything else fails
// the test. It returns the exit code (5: unit not loaded).
func (c *controlServer) systemctl(args []string) int {
	c.mu.Lock()
	c.calls = append(c.calls, args)
	c.mu.Unlock()
	bad := func(why string) int {
		c.problem("systemctl " + strings.Join(args, " ") + ": " + why)
		return 1
	}
	var user, noBlock, mainOnly bool
	sig := syscall.SIGTERM
	var words []string
	for i := 0; i < len(args); i++ {
		name, val, hasVal := args[i], "", false
		if strings.HasPrefix(name, "--") {
			name, val, hasVal = strings.Cut(name, "=")
		} else if strings.HasPrefix(name, "-s") && len(name) > 2 {
			name, val, hasVal = "-s", name[2:], true
		}
		take := func() string {
			if hasVal || i+1 >= len(args) {
				return val
			}
			i++
			return args[i]
		}
		switch name {
		case "--user":
			user = true
		case "--quiet", "-q", "--no-ask-password", "--no-pager":
		case "--no-block":
			noBlock = true
		case "--signal", "-s":
			s, ok := parseSignal(take())
			if !ok {
				return bad("unknown signal")
			}
			sig = s
		case "--kill-whom", "--kill-who":
			switch take() {
			case "main":
				mainOnly = true
			case "all":
			default:
				return bad("the fake knows --kill-whom=main and all")
			}
		default:
			if strings.HasPrefix(name, "-") {
				return bad("unknown option")
			}
			words = append(words, args[i])
		}
	}
	if !user {
		return bad("without --user this would address the system manager")
	}
	if len(words) == 0 {
		return bad("no verb")
	}
	verb, names := words[0], words[1:]
	switch verb {
	case "reset-failed":
		return 0
	case "stop", "kill":
	default:
		return bad("the fake knows stop, kill and reset-failed")
	}
	if len(names) == 0 {
		return bad("no unit")
	}
	code := 0
	for _, name := range names {
		if !strings.HasSuffix(name, ".service") && !strings.HasSuffix(name, ".scope") && !strings.HasSuffix(name, ".slice") {
			name += ".service"
		}
		u := c.unit(name)
		if u == nil || len(u.members()) == 0 {
			code = 5
			continue
		}
		if verb == "kill" {
			u.signal(sig, mainOnly)
			continue
		}
		u.signal(syscall.SIGTERM, false)
		if noBlock {
			continue
		}
		select {
		case <-u.done:
		case <-c.closing:
		case <-time.After(stopTimeout):
			u.signal(syscall.SIGKILL, false)
		}
	}
	return code
}
