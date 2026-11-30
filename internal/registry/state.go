package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

const stateSchema = `
PRAGMA journal_mode = WAL;
PRAGMA synchronous = NORMAL;
PRAGMA busy_timeout = 5000;

CREATE TABLE IF NOT EXISTS index_snapshots (
	source_url TEXT PRIMARY KEY,
	raw_json   BLOB NOT NULL,
	updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS gc_marks (
	blob_key  TEXT PRIMARY KEY,
	marked_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS landing_releases (
	sha256       TEXT PRIMARY KEY,
	completed_at INTEGER NOT NULL
);
`

// StateDB stores all persistent runtime state (index snapshots, blob GC grace marks,
// and completed landing release records) in a single SQLite database.
type StateDB struct {
	db *sql.DB
}

func OpenStateDB(path string) (*StateDB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	// Single connection serializes writes cleanly without SQLITE_BUSY contention.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err := db.Exec(stateSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init sqlite schema %s: %w", path, err)
	}
	return &StateDB{db: db}, nil
}

func (s *StateDB) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *StateDB) SaveIndexSnapshot(ctx context.Context, sourceURL string, raw []byte, updatedAt time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO index_snapshots (source_url, raw_json, updated_at)
		 VALUES (?, ?, ?)
		 ON CONFLICT(source_url) DO UPDATE SET raw_json = excluded.raw_json, updated_at = excluded.updated_at`,
		sourceURL, raw, updatedAt.UTC().UnixNano(),
	)
	return err
}

func (s *StateDB) LoadIndexSnapshot(ctx context.Context, sourceURL string) ([]byte, time.Time, bool, error) {
	var raw []byte
	var updatedNano int64
	err := s.db.QueryRowContext(ctx,
		`SELECT raw_json, updated_at FROM index_snapshots WHERE source_url = ?`,
		sourceURL,
	).Scan(&raw, &updatedNano)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, time.Time{}, false, nil
	}
	if err != nil {
		return nil, time.Time{}, false, err
	}
	return raw, time.Unix(0, updatedNano).UTC(), true, nil
}

func (s *StateDB) LoadGCMarks(ctx context.Context) (map[string]time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT blob_key, marked_at FROM gc_marks`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	marks := make(map[string]time.Time)
	for rows.Next() {
		var key string
		var markedNano int64
		if err := rows.Scan(&key, &markedNano); err != nil {
			return nil, err
		}
		marks[key] = time.Unix(0, markedNano).UTC()
	}
	return marks, rows.Err()
}

func (s *StateDB) ReplaceGCMarks(ctx context.Context, marks map[string]time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM gc_marks`); err != nil {
		return err
	}
	if len(marks) > 0 {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO gc_marks (blob_key, marked_at) VALUES (?, ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for k, t := range marks {
			if _, err := stmt.ExecContext(ctx, k, t.UTC().UnixNano()); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (s *StateDB) MarkLandingRelease(ctx context.Context, sha256 string, completedAt time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO landing_releases (sha256, completed_at)
		 VALUES (?, ?)
		 ON CONFLICT(sha256) DO UPDATE SET completed_at = excluded.completed_at`,
		sha256, completedAt.UTC().UnixNano(),
	)
	return err
}

func (s *StateDB) HasLandingRelease(ctx context.Context, sha256 string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM landing_releases WHERE sha256 = ?`,
		sha256,
	).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s *StateDB) DeleteLandingRelease(ctx context.Context, sha256 string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM landing_releases WHERE sha256 = ?`, sha256)
	return err
}
