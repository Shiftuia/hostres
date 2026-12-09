//go:build linux

package daemon

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/internal/livewait"
	"github.com/Shiftuia/hostres/store"
)

func TestLeaseGrantSwapLimit(t *testing.T) {
	for _, mode := range []contractv1.Mode{contractv1.ModeCgroup, contractv1.ModeSlots} {
		for _, mem := range []int{0, 128} {
			t.Run(fmt.Sprintf("%s/%dMiB", mode, mem), func(t *testing.T) {
				h := newR6CgroupHarness(t)
				h.cfg.Mode = mode
				var mu sync.Mutex
				starts := make(map[string][]UnitProperty)
				h.host.startHook = func(_ context.Context, name string, props []UnitProperty, _ chan<- string) (bool, error) {
					mu.Lock()
					defer mu.Unlock()
					starts[name] = slices.Clone(props)
					return false, nil
				}
				h.mustStartCgroup()
				_, secret := h.openClient(300)
				code, view := h.submitLeaseJSON(secret, map[string]any{
					"request_id": "lease-memory", "class": "work", "cpu_tokens": 1, "mem_mib": mem, "gpu": "none",
				})
				grant, ok := view["grant"].(map[string]any)
				if code != http.StatusCreated || view["state"] != "granted" || !ok {
					t.Fatalf("submit: HTTP %d state %v, want 201 and a grant", code, view["state"])
				}

				mu.Lock()
				defer mu.Unlock()
				if mode == contractv1.ModeSlots {
					if grant["slice"] != nil || len(starts) != 0 {
						t.Errorf("slots grant slice = %v with %d transient unit starts, want nil and zero starts", grant["slice"], len(starts))
					}
					return
				}
				slice, _ := grant["slice"].(string)
				props, ok := starts[slice]
				if !ok {
					t.Fatalf("no StartTransientUnit call for grant slice %q", slice)
				}
				assertLeaseSwapLimit(t, props)
			})
		}
	}
}

func TestReclaimedLeaseSliceSwapLimit(t *testing.T) {
	for _, mem := range []int64{0, 128} {
		t.Run(fmt.Sprintf("%dMiB", mem), func(t *testing.T) {
			lease := store.Lease{
				MemMib:     mem,
				MemHighMib: sql.NullInt64{Int64: mem, Valid: mem > 0},
				MemMaxMib:  sql.NullInt64{Int64: mem * 3 / 2, Valid: mem > 0},
			}
			props, _ := expectedSlicePropsForLease(lease, 200)
			assertLeaseSwapLimit(t, props.props)
		})
	}
}

func assertLeaseSwapLimit(t *testing.T, props []UnitProperty) {
	t.Helper()
	for _, prop := range props {
		if prop.Name == "MemorySwapMax" {
			if got, ok := prop.Value.(uint64); !ok || got != 0 {
				t.Errorf("MemorySwapMax = %v (%T), want uint64(0)", prop.Value, prop.Value)
			}
			return
		}
	}
	t.Error("MemorySwapMax missing from lease slice properties, want uint64(0)")
}

func TestSliceNameParseAndPath(t *testing.T) {
	id := "0193a5c0-0000-7000-8000-00000000cafe"
	name := leaseSliceName(enum.ClassWork, id)
	if name != "res-work-L0193a5c000007000800000000000cafe.slice" {
		t.Fatalf("leaseSliceName = %q", name)
	}
	cls, parsedID, ok := parseLeaseSliceName(name)
	if !ok || cls != enum.ClassWork || parsedID != id {
		t.Fatalf("parseLeaseSliceName(%q) = (%q, %q, %v)", name, cls, parsedID, ok)
	}
	if _, _, ok := parseLeaseSliceName("res-work.slice"); ok {
		t.Fatal("class slice parsed as lease slice")
	}
	if _, _, ok := parseLeaseSliceName("res.slice"); ok {
		t.Fatal("res.slice parsed as lease slice")
	}
	wantPath := "res.slice/res-work.slice/" + name
	if got := sliceRelPath(name); got != wantPath {
		t.Fatalf("sliceRelPath = %q, want %q", got, wantPath)
	}
}

func TestIsCallerInSliceS2dCases(t *testing.T) {
	root := "/user.slice/user-1000.slice/user@1000.service"
	slice := leaseSliceName(enum.ClassWork, "0193a5c0-0000-7000-8000-000000000001")
	otherSlice := leaseSliceName(enum.ClassWork, "0193a5c0-0000-7000-8000-000000000002")
	sliceCG := root + "/" + sliceRelPath(slice)

	if !isCallerInSlice(root, slice, sliceCG+"/worker-run.service") {
		t.Fatal("unit inside lease slice should be accepted")
	}
	rejected := []string{
		sliceCG,
		root + "/app.slice/acceptance-test.service",
		root + "/" + sliceRelPath(otherSlice) + "/hs-worker-1.scope",
		root + "/res.slice/res-work.slice/x.service",
		sliceCG + "x/worker-run.service",
		"/user.slice/user-1001.slice/user@1001.service/" + sliceRelPath(slice) + "/worker-run.service",
	}
	for _, cg := range rejected {
		if isCallerInSlice(root, slice, cg) {
			t.Errorf("caller cgroup %q unexpectedly accepted for slice %s", cg, slice)
		}
	}
}

func TestReadSliceUsageAndResetFallback(t *testing.T) {
	slice := leaseSliceName(enum.ClassWork, "0193a5c0-0000-7000-8000-000000000003")
	dir := sliceRelPath(slice)
	m := fstest.MapFS{
		dir + "/cpu.stat":        &fstest.MapFile{Data: []byte("usage_usec 12345\n")},
		dir + "/memory.peak":     &fstest.MapFile{Data: []byte("65536\n")},
		dir + "/memory.events":   &fstest.MapFile{Data: []byte("low 0\nhigh 2\nmax 1\noom_kill 0\n")},
		dir + "/cpu.pressure":    &fstest.MapFile{Data: []byte("some avg10=0.00 avg60=0.00 avg300=0.00 total=77\n")},
		dir + "/memory.pressure": &fstest.MapFile{Data: []byte("some avg10=0.00 avg60=0.00 avg300=0.00 total=88\n")},
	}
	u := readSliceUsage(m, slice)
	if !u.measured || u.cpuUsec != 12345 || u.memPeakBytes != 65536 || u.memHighEvents != 2 || u.memMaxEvents != 1 || u.cpuPressureSomeUsec != 77 || u.memPressureSomeUsec != 88 {
		t.Fatalf("unexpected usage: %+v", u)
	}
	delete(m, dir+"/cpu.stat")
	u2 := readSliceUsage(m, slice)
	if u2.measured {
		t.Fatalf("expected reset receipt when cpu.stat is missing, got %+v", u2)
	}
}

// miniCgroupHost is a minimal thread-safe in-package fake for cgroup-mode daemon tests.
type miniCgroupHost struct {
	mu      sync.Mutex
	root    string
	bootID  string
	caller  string
	units   map[string]map[string]any
	cgFiles map[string]string
	events  chan CgroupEvent
}

func newMiniCgroupHost() *miniCgroupHost {
	root := "/user.slice/user-1000.slice/user@1000.service"
	return &miniCgroupHost{
		root:   root,
		bootID: regBootID1,
		caller: root + "/app.slice/test.service",
		units:  make(map[string]map[string]any),
		cgFiles: map[string]string{
			"cgroup.controllers":      "cpu memory pids\n",
			"cgroup.subtree_control":  "cpu memory pids\n",
			"init.scope/cgroup.procs": "100\n",
		},
		events: make(chan CgroupEvent, 64),
	}
}

func (m *miniCgroupHost) setCaller(cg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.caller = cg
}

func (m *miniCgroupHost) placeUnit(slice, unit string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	dir := sliceRelPath(slice)
	m.cgFiles[dir+"/cgroup.events"] = "populated 1\nfrozen 0\n"
	m.cgFiles[dir+"/"+unit+"/cgroup.procs"] = "200\n"
}

func (m *miniCgroupHost) StartTransientUnit(_ context.Context, name, _ string, props []UnitProperty, ch chan<- string) (int, error) {
	m.mu.Lock()
	if _, exists := m.units[name]; exists {
		m.mu.Unlock()
		return 0, ErrUnitExists
	}
	pm := map[string]any{
		"ActiveState":   "active",
		"LoadState":     "loaded",
		"FragmentPath":  "",
		"CPUWeight":     uint64(100),
		"MemoryHigh":    uint64(math.MaxUint64),
		"MemoryMax":     uint64(math.MaxUint64),
		"MemorySwapMax": uint64(math.MaxUint64),
	}
	for _, p := range props {
		pm[p.Name] = p.Value
	}
	m.units[name] = pm
	dir := sliceRelPath(name)
	m.cgFiles[dir+"/cgroup.events"] = "populated 0\nfrozen 0\n"
	m.cgFiles[dir+"/memory.events"] = "low 0\nhigh 0\nmax 0\noom_kill 0\n"
	m.cgFiles[dir+"/cpu.stat"] = "usage_usec 0\n"
	m.cgFiles[dir+"/memory.peak"] = "0\n"
	m.cgFiles[dir+"/cpu.pressure"] = "some avg10=0.00 avg60=0.00 avg300=0.00 total=0\n"
	m.cgFiles[dir+"/memory.pressure"] = "some avg10=0.00 avg60=0.00 avg300=0.00 total=0\n"
	m.writeLimitsLocked(dir, pm)
	m.mu.Unlock()
	if ch != nil {
		ch <- "done"
	}
	return 1, nil
}

func (m *miniCgroupHost) writeLimitsLocked(dir string, pm map[string]any) {
	if cw, ok := uint64Prop(pm, "CPUWeight"); ok {
		m.cgFiles[dir+"/cpu.weight"] = fmt.Sprintf("%d\n", cw)
	}
	for prop, file := range map[string]string{"MemoryHigh": "memory.high", "MemoryMax": "memory.max", "MemorySwapMax": "memory.swap.max"} {
		if v, ok := uint64Prop(pm, prop); ok {
			if v == systemdUnsetUint64 {
				m.cgFiles[dir+"/"+file] = "max\n"
			} else {
				m.cgFiles[dir+"/"+file] = fmt.Sprintf("%d\n", v)
			}
		}
	}
}

func (m *miniCgroupHost) StopUnit(_ context.Context, name, _ string, ch chan<- string) (int, error) {
	m.mu.Lock()
	delete(m.units, name)
	prefix := sliceRelPath(name) + "/"
	for k := range m.cgFiles {
		if strings.HasPrefix(k, prefix) {
			delete(m.cgFiles, k)
		}
	}
	m.mu.Unlock()
	if ch != nil {
		ch <- "done"
	}
	return 2, nil
}

func (m *miniCgroupHost) SetUnitProperties(_ context.Context, name string, _ bool, props ...UnitProperty) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	pm, ok := m.units[name]
	if !ok {
		return fs.ErrNotExist
	}
	for _, p := range props {
		pm[p.Name] = p.Value
	}
	m.writeLimitsLocked(sliceRelPath(name), pm)
	return nil
}

func (m *miniCgroupHost) GetUnitProperties(_ context.Context, name string) (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pm, ok := m.units[name]
	if !ok {
		return nil, fs.ErrNotExist
	}
	cp := make(map[string]any, len(pm))
	for k, v := range pm {
		cp[k] = v
	}
	return cp, nil
}

func (m *miniCgroupHost) ResetFailedUnit(_ context.Context, name string) error {
	return fmt.Errorf("org.freedesktop.systemd1.NoSuchUnit: %s", name)
}

func (m *miniCgroupHost) KillUnit(_ context.Context, name, _ string, _ int32) error {
	return fmt.Errorf("org.freedesktop.systemd1.NoSuchUnit: %s", name)
}

func (m *miniCgroupHost) ListUnits(_ context.Context) ([]UnitStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]UnitStatus, 0, len(m.units))
	for name, pm := range m.units {
		as, _ := pm["ActiveState"].(string)
		ls, _ := pm["LoadState"].(string)
		out = append(out, UnitStatus{Name: name, LoadState: ls, ActiveState: as})
	}
	return out, nil
}

func (m *miniCgroupHost) Add(_ string) error         { return nil }
func (m *miniCgroupHost) Remove(_ string) error      { return nil }
func (m *miniCgroupHost) Events() <-chan CgroupEvent { return m.events }

type miniCgroupFS struct{ h *miniCgroupHost }

func (f miniCgroupFS) Open(name string) (fs.File, error) {
	f.h.mu.Lock()
	snap := make(fstest.MapFS, len(f.h.cgFiles))
	for k, v := range f.h.cgFiles {
		snap[k] = &fstest.MapFile{Data: []byte(v)}
	}
	f.h.mu.Unlock()
	return snap.Open(name)
}

type miniProcFS struct{ h *miniCgroupHost }

func (f miniProcFS) Open(name string) (fs.File, error) {
	f.h.mu.Lock()
	caller := f.h.caller
	bootID := f.h.bootID
	f.h.mu.Unlock()
	pidStr := strconv.Itoa(os.Getpid())
	snap := fstest.MapFS{
		"sys/kernel/random/boot_id": {Data: []byte(bootID + "\n")},
		"meminfo":                   {Data: []byte("MemTotal:       47185920 kB\nMemAvailable:   40960000 kB\n")},
		"100/stat":                  {Data: []byte("100 (systemd) S 1 100 100 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 12345 0 0\n")},
		pidStr + "/cgroup":          {Data: []byte("0::" + caller + "\n")},
	}
	return snap.Open(name)
}

func (f miniProcFS) ReadLink(name string) (string, error) { return "", fs.ErrNotExist }
func (f miniProcFS) Lstat(name string) (fs.FileInfo, error) {
	file, err := f.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return file.Stat()
}

// TestS2dEndToEndReservationAndNotPlaced verifies end-to-end in cgroup mode:
//  1. In the s2Setup state (L: work 2 CPU granted, M: work 11 CPU queued on cpu_capacity),
//     submitting N (work 1 CPU) commits rev 1 queued with reserved_for_earlier on cpu blocked_by [M]
//     (safe first-fit in policy.Pass).
//  2. A parked long-poll on N wakes immediately when M is cancelled and N is granted (rev 2);
//     likewise a higher-class (prod 1 CPU) lease is granted ahead of M immediately.
//  3. Confirming L from all 5 unplaced caller cgroups (S-2d) returns 403 not_placed and leaves L unchanged.
func TestS2dEndToEndReservationAndNotPlaced(t *testing.T) {
	sockParent, err := os.MkdirTemp("", "hrcg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockParent) })
	sockDir := filepath.Join(sockParent, "s")
	stateDir := t.TempDir()
	tokDir := filepath.Join(stateDir, "tokens")
	if err := os.MkdirAll(tokDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokA := strings.Repeat("fa", 16)
	tokB := strings.Repeat("5d", 16)
	if err := os.WriteFile(filepath.Join(tokDir, "client-a"), []byte(tokA+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tokDir, "client-b"), []byte(tokB+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(context.Background(), filepath.Join(stateDir, "hostres.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	clk := newTestClock()
	host := newMiniCgroupHost()
	cfg := DefaultConfig()
	cfg.StrayGraceS = 86400 // these cases pin drains, not the stray stop (S-16)
	cfg.Mode = contractv1.ModeCgroup
	cfg.HostID = "cghost"
	cfg.StateDir = stateDir
	cfg.SocketDir = sockDir

	d, err := New(cfg, Options{
		Store:      st,
		Clock:      clk,
		ProcFS:     miniProcFS{h: host},
		DevFS:      fstest.MapFS{"dri/renderD128": {Mode: fs.ModeDevice | fs.ModeCharDevice}},
		Systemd:    host,
		CgroupFS:   miniCgroupFS{h: host},
		CgroupRoot: host.root,
		Watcher:    host,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), livewait.Limit())
	defer cancel()
	if err := d.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), livewait.Limit())
		defer stopCancel()
		_ = d.Stop(stopCtx)
	})

	cli := regUnixClient(filepath.Join(sockDir, "hostres.sock"))
	doJSON := func(method, path, secret string, body any) (int, map[string]any) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			rd = bytes.NewReader(b)
		}
		reqCtx, reqCancel := context.WithTimeout(context.Background(), livewait.Limit())
		defer reqCancel()
		req, err := http.NewRequestWithContext(reqCtx, method, "http://hostres"+path, rd)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(contractHdr, contractVal)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if secret != "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		}
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("%s %s (HTTP %d): invalid JSON %s: %v", method, path, resp.StatusCode, raw, err)
		}
		return resp.StatusCode, out
	}

	// Wait for Phase B recovery to complete.
	var health map[string]any
	if !livewait.Poll(context.Background(), livewait.Limit(), func() bool {
		var stCode int
		stCode, health = doJSON(http.MethodGet, "/v1/health", "", nil)
		return stCode == http.StatusOK && health["recovering"] == false
	}) {
		t.Fatalf("Phase B never completed: %v", health)
	}

	fCode, fSess := doJSON(http.MethodPost, "/v1/sessions", "", map[string]any{
		"tenant": "client-a", "tenant_token": tokA, "holder": "client-a", "ttl_s": 300,
	})
	if fCode != http.StatusCreated {
		t.Fatalf("open client-a session = HTTP %d %v", fCode, fSess)
	}
	fSec := fSess["secret"].(string)
	gCode, gSess := doJSON(http.MethodPost, "/v1/sessions", "", map[string]any{
		"tenant": "client-b", "tenant_token": tokB, "holder": "client-b", "ttl_s": 600,
	})
	if gCode != http.StatusCreated {
		t.Fatalf("open client-b session = HTTP %d %v", gCode, gSess)
	}
	gSec := gSess["secret"].(string)

	// 1. Exact s2Setup: L (work, 2 CPU) granted; M (work, 11 CPU) queued on cpu_capacity.
	code, lView := doJSON(http.MethodPost, "/v1/leases", fSec, map[string]any{
		"request_id": "run-L", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
	})
	if code != http.StatusCreated || lView["state"] != "granted" {
		t.Fatalf("L submit = HTTP %d %v, want 201 granted", code, lView)
	}
	lID := lView["lease_id"].(string)
	lSlice := lView["grant"].(map[string]any)["slice"].(string)

	code, mView := doJSON(http.MethodPost, "/v1/leases", gSec, map[string]any{
		"request_id": "job-M", "class": "work", "cpu_tokens": 11, "mem_mib": 0, "gpu": "none",
	})
	if code != http.StatusCreated || mView["state"] != "queued" {
		t.Fatalf("M submit = HTTP %d %v, want 201 queued", code, mView)
	}
	mID := mView["lease_id"].(string)

	// 2. Submit N (work, 1 CPU): safe first-fit requires N to stay queued
	//    with reserved_for_earlier on cpu blocked_by [M].
	code, nView := doJSON(http.MethodPost, "/v1/leases", gSec, map[string]any{
		"request_id": "N", "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none",
	})
	if code != http.StatusCreated || nView["state"] != "queued" {
		t.Fatalf("N submit = HTTP %d %v, want 201 queued", code, nView)
	}
	nID := nView["lease_id"].(string)
	nReasons := nView["wait"].(map[string]any)["reasons"].([]any)
	nPrimary := nReasons[0].(map[string]any)
	if nPrimary["reason"] != "reserved_for_earlier" || nPrimary["resource"] != "cpu" {
		t.Fatalf("N primary reason = %v, want reserved_for_earlier on cpu", nPrimary)
	}
	blockedBy := nPrimary["blocked_by"].([]any)
	if len(blockedBy) != 1 || blockedBy[0] != mID {
		t.Fatalf("N blocked_by = %v, want [%s]", blockedBy, mID)
	}

	// 3. A higher-class lease (prod, 1 CPU) orders ahead of M and is granted immediately.
	code, otherView := doJSON(http.MethodPost, "/v1/leases", gSec, map[string]any{
		"request_id": "other-prod", "class": "prod", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none",
	})
	if code != http.StatusCreated || otherView["state"] != "granted" {
		t.Fatalf("prod lease submit = HTTP %d %v, want 201 granted", code, otherView)
	}
	otherSlice := otherView["grant"].(map[string]any)["slice"].(string)

	// 4. Park a long-poll on N (since_rev=1&wait_s=60), then cancel M: long-poll must wake
	//    immediately (rev 2: grant_preparing, then rev 3: granted).
	lpDone := make(chan map[string]any, 1)
	lpErr := make(chan string, 1)
	go func() {
		sinceRev := 1
		for {
			stCode, obj := doJSON(http.MethodGet, fmt.Sprintf("/v1/leases/%s?since_rev=%d&wait_s=60", nID, sinceRev), gSec, nil)
			if stCode != http.StatusOK {
				lpErr <- fmt.Sprintf("HTTP %d %v", stCode, obj)
				return
			}
			if obj["state"] == "granted" {
				lpDone <- obj
				return
			}
			sinceRev = int(obj["rev"].(float64))
		}
	}()
	code, _ = doJSON(http.MethodPost, "/v1/leases/"+mID+"/release", gSec, map[string]any{"outcome": "abandoned"})
	if code != http.StatusOK {
		t.Fatalf("cancel M = HTTP %d, want 200", code)
	}
	select {
	case errMsg := <-lpErr:
		t.Fatalf("parked long-poll on N failed: %s", errMsg)
	case obj := <-lpDone:
		if obj["state"] != "granted" {
			t.Fatalf("parked long-poll on N = %v, want granted", obj)
		}
	case <-livewait.After():
		t.Fatal("parked long-poll on N did not wake after M was cancelled")
	}

	// 5. All 5 S-2d unplaced caller cgroups return 403 not_placed and leave L unchanged.
	host.placeUnit(otherSlice, "hs-worker-1.scope")
	host.placeUnit(lSlice, "worker-run.service")
	unplaced := []string{
		host.root + "/app.slice/acceptance-test.service",
		host.root + "/" + sliceRelPath(otherSlice) + "/hs-worker-1.scope",
		host.root + "/res.slice/res-work.slice/x.service",
		host.root + "/" + sliceRelPath(lSlice) + "x/worker-run.service",
		"/user.slice/user-1001.slice/user@1001.service/" + sliceRelPath(lSlice) + "/worker-run.service",
	}
	for _, cg := range unplaced {
		host.setCaller(cg)
		stCode, obj := doJSON(http.MethodPost, "/v1/leases/"+lID+"/confirm", "", nil)
		if stCode != http.StatusForbidden || obj["code"] != "not_placed" || obj["lease_id"] != lID || obj["lease_state"] != "granted" {
			t.Fatalf("confirm from %s = HTTP %d %v, want 403 not_placed for granted %s", cg, stCode, obj, lID)
		}
	}
	_, lAfter := doJSON(http.MethodGet, "/v1/leases/"+lID, fSec, nil)
	if lAfter["confirmed_at"] != nil || lAfter["rev"] != lView["rev"] {
		t.Fatalf("not_placed confirm mutated L: before=%v after=%v", lView, lAfter)
	}
}
