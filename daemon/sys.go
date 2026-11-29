//go:build linux

package daemon

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

const maxTokenFileBytes = 4096

type hostFacts struct {
	bootID            string
	memTotalMiB       int64
	memAvailMiB       int64
	hasGPU            bool
	renderMinor       *int
	hasManager        bool
	managerPID        int64
	managerStartTicks int64
	modePrereqsOK     bool
}

type memSnapshot struct {
	totalMiB int64
	availMiB int64
}

type peerCred struct {
	uid int
	pid int
	pin *peerPin
}

func isLowerHexByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
}

// isValidUUID checks canonical lowercase 8-4-4-4-12 UUID format without regex (R4-20, NFR-17).
func isValidUUID(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	for i := range len(s) {
		if i != 8 && i != 13 && i != 18 && i != 23 && !isLowerHexByte(s[i]) {
			return false
		}
	}
	return true
}

func readBootID(procFS fs.FS) (string, error) {
	data, err := readFileBounded(procFS, "sys/kernel/random/boot_id", maxCgroupFileBytes)
	if err != nil {
		return "", fmt.Errorf("read boot_id: %w", err)
	}
	id := strings.ToLower(strings.TrimSpace(string(data)))
	if !isValidUUID(id) {
		return "", fmt.Errorf("invalid boot_id %q", id)
	}
	return id, nil
}

func readMemInfo(procFS fs.FS) (memSnapshot, error) {
	data, err := readFileBounded(procFS, "meminfo", maxProcFileBytes)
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

func validateTokenStat(st unix.Stat_t, ownUID int) error {
	if (st.Mode & unix.S_IFMT) != unix.S_IFREG {
		return errors.New("token file is not a regular file")
	}
	if (st.Mode & 0o7777) != 0o600 {
		return fmt.Errorf("token file mode %04o must be 0600", st.Mode&0o7777)
	}
	if int(st.Uid) != ownUID {
		return fmt.Errorf("token file uid %d does not match daemon uid %d", st.Uid, ownUID)
	}
	if st.Size < 0 || st.Size > maxTokenFileBytes {
		return fmt.Errorf("token file size %d exceeds %d bytes", st.Size, maxTokenFileBytes)
	}
	return nil
}

// readTenantTokenHash opens $STATE_DIR/tokens/<tenant> without following symlinks,
// verifies regular file / 0600 / ownUID / <= 4 KiB on the opened fd, and returns its SHA-256 digest (R4-12).
func readTenantTokenHash(stateDir, tenant string, ownUID int) ([]byte, error) {
	if tenant == "" || len(tenant) > 255 || strings.ContainsAny(tenant, "/\\.\x00") {
		return nil, errors.New("invalid tenant name")
	}
	tokDir := filepath.Join(stateDir, "tokens")
	dirFD, err := unix.Open(tokDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open token dir: %w", err)
	}
	defer func() { _ = unix.Close(dirFD) }()

	fd, err := unix.Openat(dirFD, tenant, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open token file: %w", err)
	}
	f := os.NewFile(uintptr(fd), tenant)
	defer func() { _ = f.Close() }()

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, fmt.Errorf("stat token file: %w", err)
	}
	if err := validateTokenStat(st, ownUID); err != nil {
		return nil, err
	}

	data, err := io.ReadAll(io.LimitReader(f, maxTokenFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read token file: %w", err)
	}
	if len(data) > maxTokenFileBytes {
		return nil, fmt.Errorf("token file exceeds %d bytes", maxTokenFileBytes)
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil, errors.New("empty token file")
	}
	sum := sha256.Sum256([]byte(trimmed))
	return sum[:], nil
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

// uuidv7Source mints UUIDv7 strings from a 256-bit OS CSPRNG seed drawn outside write transactions (R4-22).
type uuidv7Source struct {
	seed    [32]byte
	counter uint64
}

func newUUIDv7Source(randRead func([]byte) (int, error)) (*uuidv7Source, error) {
	if randRead == nil {
		randRead = rand.Read
	}
	var src uuidv7Source
	if _, err := randRead(src.seed[:]); err != nil {
		return nil, fmt.Errorf("read entropy for UUIDv7 source: %w", err)
	}
	return &src, nil
}

func (s *uuidv7Source) Next(wallMs int64) string {
	var in [40]byte
	copy(in[:32], s.seed[:])
	binary.BigEndian.PutUint64(in[32:], s.counter)
	s.counter++
	digest := sha256.Sum256(in[:])

	var b [16]byte
	ms := uint64(max(0, wallMs))
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	copy(b[6:], digest[:10])
	b[6] = (b[6] & 0x0f) | 0x70
	b[8] = (b[8] & 0x3f) | 0x80
	return uuid.UUID(b).String()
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
