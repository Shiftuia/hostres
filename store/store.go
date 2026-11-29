// Package store owns the hostres SQLite database, goose migrations, single-writer serialization,
// read-only query path, and commit fault-injection seam (docs/ARCHITECTURE.md §4).
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"path/filepath"
	"strings"
	"sync"

	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite"

	"github.com/Shiftuia/hostres/db"
)

// Tx is the transaction query surface exposed to store callers.
type Tx interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// txView wraps a *sql.Tx so callers cannot type-assert a raw database handle out of Tx.
type txView struct {
	tx *sql.Tx
}

func (v txView) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return v.tx.ExecContext(ctx, query, args...)
}

func (v txView) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	return v.tx.PrepareContext(ctx, query)
}

func (v txView) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return v.tx.QueryContext(ctx, query, args...)
}

func (v txView) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return v.tx.QueryRowContext(ctx, query, args...)
}

type txOnlyDBTX struct {
	Tx
}

func (txOnlyDBTX) PrepareContext(context.Context, string) (*sql.Stmt, error) {
	return nil, errors.New("store: PrepareContext not supported by Tx")
}

// NewQueries returns sqlc Queries bound to tx.
func NewQueries(tx Tx) *Queries {
	if d, ok := tx.(DBTX); ok {
		return New(d)
	}
	return New(txOnlyDBTX{Tx: tx})
}

// Store is the single-writer SQLite handle for hostres.
type Store struct {
	writeMu  sync.Mutex
	writeDB  *sql.DB
	readDB   *sql.DB
	provider *goose.Provider

	failMu        sync.Mutex
	nextCommitErr error
}

func sqliteDSN(absPath string, readOnly bool) string {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(absPath)}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(1)")
	if readOnly {
		q.Add("mode", "ro")
		q.Add("_pragma", "query_only(1)")
	} else {
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "synchronous(NORMAL)")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// Open opens or creates the SQLite database at path (absolute or relative to cwd) in WAL mode
// without running migrations.
func Open(ctx context.Context, path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("store: database path must not be empty")
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("store: resolve path: %w", err)
	}
	writeDB, err := sql.Open("sqlite", sqliteDSN(absPath, false))
	if err != nil {
		return nil, fmt.Errorf("store: open writer: %w", err)
	}
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)

	if err := writeDB.PingContext(ctx); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("store: ping writer: %w", err)
	}
	var journalMode string
	if err := writeDB.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("store: verify journal_mode: %w", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		_ = writeDB.Close()
		return nil, fmt.Errorf("store: journal_mode = %q, want wal", journalMode)
	}

	readDB, err := sql.Open("sqlite", sqliteDSN(absPath, true))
	if err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("store: open reader: %w", err)
	}
	readDB.SetMaxOpenConns(4)
	if err := readDB.PingContext(ctx); err != nil {
		_ = readDB.Close()
		_ = writeDB.Close()
		return nil, fmt.Errorf("store: ping reader: %w", err)
	}

	migrationsFS, err := fs.Sub(db.Migrations, "migrations")
	if err != nil {
		_ = readDB.Close()
		_ = writeDB.Close()
		return nil, fmt.Errorf("store: embedded migrations: %w", err)
	}
	provider, err := goose.NewProvider(
		goose.DialectSQLite3,
		writeDB,
		migrationsFS,
		goose.WithLogger(goose.NopLogger()),
		goose.WithDisableGlobalRegistry(true),
	)
	if err != nil {
		_ = readDB.Close()
		_ = writeDB.Close()
		return nil, fmt.Errorf("store: init goose provider: %w", err)
	}

	return &Store{
		writeDB:  writeDB,
		readDB:   readDB,
		provider: provider,
	}, nil
}

// Close closes both the reader and writer pools.
func (s *Store) Close() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return errors.Join(s.readDB.Close(), s.writeDB.Close())
}

// MigrateUp runs goose up to the latest embedded migration version.
func (s *Store) MigrateUp(ctx context.Context) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.provider.Up(ctx)
	return err
}

// MigrateDown rolls back the most recent goose migration by one version.
func (s *Store) MigrateDown(ctx context.Context) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.provider.Down(ctx)
	return err
}

// SchemaVersion returns the current goose schema version (0 on a fresh or fully-down file).
func (s *Store) SchemaVersion(ctx context.Context) (int64, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var exists int
	err := s.writeDB.QueryRowContext(
		ctx,
		"SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = 'goose_db_version'",
	).Scan(&exists)
	if err != nil {
		return 0, err
	}
	if exists == 0 {
		return 0, nil
	}
	return s.provider.GetDBVersion(ctx)
}

// FailNextCommit arms a one-shot commit failure for the next Write to start (docs/ARCHITECTURE.md §9, R3-9).
// A Write claims any pending fault when it starts; that claimed fault is consumed by that Write
// even if its callback returns an error (in which case nothing commits either way).
func (s *Store) FailNextCommit(err error) {
	s.failMu.Lock()
	s.nextCommitErr = err
	s.failMu.Unlock()
}

// Write runs fn inside a serialized SQLite write transaction.
func (s *Store) Write(ctx context.Context, fn func(tx Tx) error) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.failMu.Lock()
	injected := s.nextCommitErr
	s.nextCommitErr = nil
	s.failMu.Unlock()

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	if err := fn(txView{tx: tx}); err != nil {
		return err
	}

	if injected != nil {
		return fmt.Errorf("store: commit failed: %w", injected)
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

// Read runs fn inside a read-only SQLite transaction; any write inside fn fails.
func (s *Store) Read(ctx context.Context, fn func(tx Tx) error) error {
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback()
	}()
	return fn(txView{tx: tx})
}
