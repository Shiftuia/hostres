package acceptance_test

import (
	"context"
	"strings"
	"testing"

	"github.com/Shiftuia/hostres/store"
)

func TestMigratedSwitchActorBounds(t *testing.T) {
	s, _ := migratedStore(t)
	ctx := context.Background()
	for _, c := range []struct {
		name, actor string
		valid       bool
	}{
		{"free name", "client-a", true},
		{"minimum", "x", true},
		{"character ceiling", strings.Repeat("a", 64), true},
		{"byte ceiling", strings.Repeat("🧪", 63) + "界", true},
		{"empty", "", false},
		{"too many characters", strings.Repeat("a", 65), false},
		{"too many bytes", strings.Repeat("🧪", 64), false},
		{"dot", "client.a", false},
		{"slash", "client/a", false},
		{"backslash", `client\a`, false},
		{"nul", "client\x00a", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := s.Write(ctx, func(tx store.Tx) error {
				_, err := tx.ExecContext(ctx, `INSERT INTO switches (key, value, actor, reason_code, at_ms)
					VALUES ('pause_bg', 1, ?, 'test', 1000)`, c.actor)
				return err
			})
			if (err == nil) != c.valid {
				t.Errorf("insert actor %q: %v, want accepted = %t", c.actor, err, c.valid)
			}
		})
	}
}
