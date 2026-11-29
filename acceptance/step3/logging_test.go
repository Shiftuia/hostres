package acceptance_test

// FR-92: the daemon logs JSON lines through log/slog. The harness injects the logger through
// daemon.Options.Logger (*slog.Logger); the field is set by reflection (setLogger in helpers_test.go), so this file
// compiles before the field exists and the test then fails with a clear message. Step 5's
// TestDaemonLogsJSONLinesToStderr checks the real binary's stderr, where the key is ts.

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync"
	"testing"
)

// syncBuffer is a concurrency-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// lines parses every line as one JSON object; a line that is not one fails the test.
func (b *syncBuffer) lines(t testing.TB) []map[string]any {
	t.Helper()
	b.mu.Lock()
	text := b.buf.String()
	b.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not one JSON object (FR-92): %v\n%s", err, line)
		}
		out = append(out, m)
	}
	return out
}

func logNum(m map[string]any, key string) (int64, bool) {
	f, ok := m[key].(float64)
	return int64(f), ok
}

// TestDaemonLogsJSONLines: every line is a JSON object with level and msg; the start is logged; each committed
// event has exactly one line with its seq, epoch and the ids that apply; an injected commit failure logs a commit
// error line and a fatal exit line at level ERROR. The ts member is the daemon handler's job and is checked on the
// real binary in step 5. Spec: FR-92; docs/ARCHITECTURE.md (Read surfaces: logs); D-093; D-109.
func TestDaemonLogsJSONLines(t *testing.T) {
	sink := &syncBuffer{}
	h := newStoppedHarness(t)
	h.logSink = sink
	h.start()

	f := h.open("faro", 600)
	L := str(t, h.submitOK(f, leaseReq("L", "work", 2, 0, "none")), "lease_id")
	leaseSeq := num(t, h.getLease(f, L), "seq")
	ok2xx(t, h.release(f, L, "success"), "release")

	lines := sink.lines(t)
	if len(lines) == 0 {
		t.Fatal("the daemon logged nothing; want a start line and one line per committed event (FR-92)")
	}
	started := false
	for _, m := range lines {
		if _, ok := m["level"].(string); !ok {
			t.Errorf("log line without level: %v", m)
		}
		msg, ok := m["msg"].(string)
		if !ok || msg == "" {
			t.Errorf("log line without msg: %v", m)
		}
		started = started || strings.Contains(strings.ToLower(msg), "start")
	}
	if !started {
		t.Errorf("no log line whose msg mentions the start (FR-92): %v", lines)
	}

	evs := h.allEvents()
	if len(evs) == 0 {
		t.Fatal("no events committed")
	}
	for _, ev := range evs {
		seq := num(t, ev, "seq")
		var got []map[string]any
		for _, m := range lines {
			if n, ok := logNum(m, "seq"); ok && n == seq {
				got = append(got, m)
			}
		}
		if len(got) != 1 {
			t.Errorf("event seq %d (%v) has %d log lines, want exactly one (FR-92)", seq, ev["kind"], len(got))
			continue
		}
		m := got[0]
		if _, ok := logNum(m, "epoch"); !ok {
			t.Errorf("log line of event %d has no epoch: %v", seq, m)
		}
		if id, has := ev["lease_id"].(string); has {
			if m["lease_id"] != id {
				t.Errorf("log line of event %d: lease_id %v, want %s", seq, m["lease_id"], id)
			}
			if id == L {
				if n, ok := logNum(m, "lease_seq"); !ok || n != leaseSeq {
					t.Errorf("log line of event %d: lease_seq %v, want %d", seq, m["lease_seq"], leaseSeq)
				}
			}
		}
		if id, has := ev["session_id"].(string); has && m["session_id"] != id {
			t.Errorf("log line of event %d: session_id %v, want %s", seq, m["session_id"], id)
		}
	}

	// A commit failure: one commit-error line and one fatal-exit line, both at level ERROR (D-093).
	L2 := str(t, h.submitOK(f, leaseReq("L2", "work", 1, 0, "none")), "lease_id")
	h.st.FailNextCommit(errInjected)
	wantErr(t, h.release(f, L2, "success"), "internal")
	h.awaitFatal()
	var commit, fatal bool
	for _, m := range sink.lines(t) {
		msg, _ := m["msg"].(string)
		if m["level"] != "ERROR" {
			continue
		}
		commit = commit || strings.Contains(strings.ToLower(msg), "commit")
		fatal = fatal || strings.Contains(strings.ToLower(msg), "fatal")
	}
	if !commit || !fatal {
		t.Errorf("after an injected commit failure: ERROR commit line %v, ERROR fatal line %v, want both (msg contains \"commit\" and \"fatal\")", commit, fatal)
	}
}
