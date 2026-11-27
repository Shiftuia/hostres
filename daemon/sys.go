package daemon

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

type hostFacts struct {
	bootID      string
	memTotalMiB int64
	memAvailMiB int64
	hasGPU      bool
	renderMinor *int
}

type memSnapshot struct {
	totalMiB int64
	availMiB int64
}

type peerCred struct {
	uid int
	pid int
}

func readBootID(procFS fs.FS) (string, error) {
	data, err := fs.ReadFile(procFS, "sys/kernel/random/boot_id")
	if err != nil {
		return "", fmt.Errorf("read boot_id: %w", err)
	}
	id := strings.ToLower(strings.TrimSpace(string(data)))
	if len(id) != 36 {
		return "", fmt.Errorf("invalid boot_id %q", id)
	}
	return id, nil
}

func readMemInfo(procFS fs.FS) (memSnapshot, error) {
	data, err := fs.ReadFile(procFS, "meminfo")
	if err != nil {
		return memSnapshot{}, fmt.Errorf("read meminfo: %w", err)
	}
	var totalKB, availKB int64
	var gotTotal, gotAvail bool
	for line := range strings.SplitSeq(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "MemTotal:"); ok {
			if v, ok2 := parseMemInfoKB(rest); ok2 {
				totalKB = v
				gotTotal = true
			}
		} else if rest, ok := strings.CutPrefix(line, "MemAvailable:"); ok {
			if v, ok2 := parseMemInfoKB(rest); ok2 {
				availKB = v
				gotAvail = true
			}
		}
	}
	if !gotTotal || !gotAvail {
		return memSnapshot{}, errors.New("meminfo missing MemTotal or MemAvailable")
	}
	return memSnapshot{
		totalMiB: totalKB / 1024,
		availMiB: availKB / 1024,
	}, nil
}

func parseMemInfoKB(s string) (int64, bool) {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return 0, false
	}
	v, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}

func readGPU(devFS fs.FS) (bool, *int) {
	entries, err := fs.ReadDir(devFS, "dri")
	if err != nil {
		return false, nil
	}
	minMinor := -1
	for _, e := range entries {
		name := e.Name()
		rest, ok := strings.CutPrefix(name, "renderD")
		if !ok || rest == "" {
			continue
		}
		n, err := strconv.Atoi(rest)
		if err != nil || n < 128 || n > 255 {
			continue
		}
		if minMinor < 0 || n < minMinor {
			minMinor = n
		}
	}
	if minMinor < 0 {
		return false, nil
	}
	return true, &minMinor
}

func readTenantToken(stateDir, tenant string) (string, error) {
	if tenant == "" || strings.ContainsAny(tenant, "/\\.") {
		return "", errors.New("invalid tenant name")
	}
	p := filepath.Join(stateDir, "tokens", tenant)
	data, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func acquireFlock(stateDir string) (*os.File, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state_dir: %w", err)
	}
	lockPath := filepath.Join(stateDir, "hostres.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("acquire flock on %s: %w", lockPath, err)
	}
	return f, nil
}

func releaseFlock(f *os.File) {
	if f == nil {
		return
	}
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	_ = f.Close()
}

func newUUIDv7(wallMs int64) string {
	var b [16]byte
	ms := uint64(max(0, wallMs))
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	_, _ = rand.Read(b[6:])
	b[6] = (b[6] & 0x0f) | 0x70
	b[8] = (b[8] & 0x3f) | 0x80
	return uuid.UUID(b).String()
}

func newSecret() (string, []byte, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", nil, err
	}
	s := hex.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(s))
	return s, sum[:], nil
}

func hashSecret(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}
