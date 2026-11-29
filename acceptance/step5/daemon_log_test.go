package acceptance_test

// FR-92: `hostres daemon` writes one JSON object per line to stderr (log/slog) with ts, level and msg: a start line,
// then one line per committed event carrying its epoch, seq and the ids that apply.

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDaemonLogsJSONLinesToStderr(t *testing.T) {
	t.Parallel()
	w := newDaemonWorld(t)
	w.config(slotsConfig)
	p, _ := w.start()
	api := w.api()
	s := api.open("adhoc", 600, false)
	L := api.submit(s, leaseReq("L", "work", 1, 0, "none"))
	if r := api.release(s, L, "success"); r.status != 200 {
		t.Fatalf("release: %v", r)
	}
	evs := api.events()
	terminate(p)

	_, stderr := p.output()
	var lines []map[string]any
	for _, line := range strings.Split(stderr, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("stderr line is not one JSON object (FR-92): %v\n%s", err, line)
		}
		for _, k := range []string{"ts", "level", "msg"} {
			if v, ok := m[k].(string); !ok || v == "" {
				t.Errorf("stderr line without %s: %s", k, line)
			}
		}
		lines = append(lines, m)
	}
	if len(lines) == 0 {
		t.Fatal("no log line on stderr")
	}
	seqLines := map[int64][]map[string]any{}
	for _, m := range lines {
		if n, ok := m["seq"].(float64); ok {
			seqLines[int64(n)] = append(seqLines[int64(n)], m)
		}
	}
	if len(evs) == 0 {
		t.Fatal("no events committed")
	}
	for _, ev := range evs {
		n, _ := ev["seq"].(json.Number).Int64()
		got := seqLines[n]
		if len(got) != 1 {
			t.Errorf("event %d (%v) has %d log lines, want one", n, ev["kind"], len(got))
			continue
		}
		if _, ok := got[0]["epoch"].(float64); !ok {
			t.Errorf("log line of event %d has no epoch: %v", n, got[0])
		}
		if id, ok := ev["lease_id"].(string); ok && got[0]["lease_id"] != id {
			t.Errorf("log line of event %d: lease_id %v, want %s", n, got[0]["lease_id"], id)
		}
		if id, ok := ev["session_id"].(string); ok && got[0]["session_id"] != id {
			t.Errorf("log line of event %d: session_id %v, want %s", n, got[0]["session_id"], id)
		}
	}
}
