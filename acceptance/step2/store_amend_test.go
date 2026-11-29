package acceptance_test

// Amendment 2c (brief docs/archive/plan/f2-02c-acceptance-amend.md): store cases from code review 0007 (R3-3, R3-8, R3-9).

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/store"
)

// TestReaderCannotTurnOffQueryOnly: R3-3. A Read callback that runs PRAGMA query_only=0 and then an INSERT still
// fails, on every reader connection and after the pool reuses them, and nothing is written. The fix the review
// names is a reader pool opened with the SQLite URI parameter mode=ro; query_only alone is a mutable connection
// setting. This is a behaviour test, so any spelling of the URI passes. Spec: docs/SPEC.md NFR-2 (the daemon is the only
// writer); NFR-2; review 0007 R3-3.
func TestReaderCannotTurnOffQueryOnly(t *testing.T) {
	ctx := context.Background()
	s, _ := migratedStore(t)
	const insert = `INSERT INTO switches (key, value, actor, reason_code, at_ms) VALUES ('pause_bg', 1, 'cli', 'test', 1)`
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Go(func() {
			errs[i] = s.Read(ctx, func(tx store.Tx) error {
				_, _ = tx.ExecContext(ctx, "PRAGMA query_only=0") // it may fail too; the INSERT must fail regardless
				_, err := tx.ExecContext(ctx, insert)
				return err
			})
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err == nil {
			t.Errorf("Read %d: PRAGMA query_only=0 followed by an INSERT succeeded; the reader pool must open with mode=ro", i)
		}
	}
	for i := range 4 { // reused connections: the pragma must not have survived
		if err := s.Read(ctx, func(tx store.Tx) error { _, err := tx.ExecContext(ctx, insert); return err }); err == nil {
			t.Errorf("plain INSERT through Read %d after the pragma attempts succeeded", i)
		}
	}
	if n := countRows(t, s, "switches"); n != 0 {
		t.Errorf("switches rows = %d after write attempts through Read, want 0", n)
	}
}

// TestOpenRelativePath: R3-8. Open with a relative path ("hostres.db", "sub/hostres.db") creates the file relative
// to the working directory, migrates, writes, and opens again with the same relative path, its data intact.
// Spec: README store interface (Open creates the file if missing); review 0007 R3-8.
func TestOpenRelativePath(t *testing.T) {
	ctx := context.Background()
	for _, rel := range []string{"hostres.db", filepath.Join("sub", "hostres.db")} {
		t.Run(filepath.ToSlash(rel), func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Chdir(dir)
			s, err := store.Open(ctx, rel)
			if err != nil {
				t.Fatalf("Open(%q): %v", rel, err)
			}
			if err := s.MigrateUp(ctx); err != nil {
				_ = s.Close()
				t.Fatalf("MigrateUp: %v", err)
			}
			insertSwitch(t, s, "pause_bg", 1)
			if err := s.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, rel)); err != nil {
				t.Fatalf("Open(%q) did not create %s: %v", rel, filepath.Join(dir, rel), err)
			}
			s, err = store.Open(ctx, rel)
			if err != nil {
				t.Fatalf("reopen Open(%q): %v", rel, err)
			}
			defer func() { _ = s.Close() }()
			if v, err := s.SchemaVersion(ctx); err != nil || v != 1 {
				t.Errorf("after reopen: SchemaVersion = %d, %v; want 1", v, err)
			}
			if n := countRows(t, s, "switches"); n != 1 {
				t.Errorf("after reopen: switches rows = %d, want 1", n)
			}
		})
	}
}

// TestFailNextCommitHitsTheNextWriteToStart: R3-9. Write A is inside its callback when FailNextCommit(e) is armed;
// Write B is called after that. A was already running, so it commits; B is the next Write to start, so it fails
// with e and leaves nothing visible; the Write after B commits. Spec: README store interface (FailNextCommit: "the
// next Write"); docs/ARCHITECTURE.md §9; review 0007 R3-9.
func TestFailNextCommitHitsTheNextWriteToStart(t *testing.T) {
	ctx := context.Background()
	s, _ := migratedStore(t)
	inside, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	aDone, bDone := make(chan error, 1), make(chan error, 1)
	go func() {
		aDone <- s.Write(ctx, func(tx store.Tx) error {
			defer once.Do(func() { close(inside) })
			if _, err := insertSwitchTx(ctx, tx, "pause_bg", 1); err != nil {
				return err
			}
			once.Do(func() { close(inside) })
			<-release
			return nil
		})
	}()
	wait := func(what string, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(60 * time.Second): // hang guard only (step 3j audit)
			t.Fatalf("timed out waiting for %s", what)
		}
	}
	wait("Write A to enter its callback", inside)
	injected := errors.New("disk full (injected while A runs)")
	s.FailNextCommit(injected)
	go func() {
		bDone <- s.Write(ctx, func(tx store.Tx) error {
			_, err := insertSwitchTx(ctx, tx, "pause_work", 1)
			return err
		})
	}()
	close(release)
	result := func(what string, ch <-chan error) error {
		t.Helper()
		select {
		case err := <-ch:
			return err
		case <-time.After(60 * time.Second): // hang guard only (step 3j audit)
			t.Fatalf("timed out waiting for %s", what)
			return nil
		}
	}
	if err := result("Write A", aDone); err != nil {
		t.Errorf("Write A = %v; it was already running when the fault was armed, so it must commit (R3-9)", err)
	}
	if err := result("Write B", bDone); !errors.Is(err, injected) {
		t.Errorf("Write B = %v; it is the next Write to start after FailNextCommit, so it must fail with the injected error", err)
	}
	insertSwitch(t, s, "pause_prod", 1) // the Write after B commits
	var keys []string
	err := s.Read(ctx, func(tx store.Tx) error {
		rows, err := tx.QueryContext(ctx, "SELECT key FROM switches ORDER BY seq")
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				return err
			}
			keys = append(keys, k)
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("read switches: %v", err)
	}
	if strings.Join(keys, ",") != "pause_bg,pause_prod" {
		t.Errorf("committed switches %v, want [pause_bg pause_prod] (A and the Write after B; B rolled back)", keys)
	}
}
