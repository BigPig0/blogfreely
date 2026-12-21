// Package db opens SQLite and applies the embedded schema.
package db

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "github.com/mattn/go-sqlite3"
)

//go:embed schema.sql
var schema string

// SchemaVersion is the current on-disk schema version. Snapshots created by a
// different version are rejected before they replace a live database.
const SchemaVersion = "1"

// Open creates the database file if needed, enables WAL and applies the
// schema. The path may be relative.
func Open(path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := recoverInterruptedRestore(abs); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("_busy_timeout", "5000")
	q.Set("_journal_mode", "WAL")
	q.Set("_synchronous", "NORMAL")
	q.Set("_foreign_keys", "on")
	dsn := "file:" + abs + "?" + q.Encode()
	database, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}
	database.SetMaxOpenConns(4)
	database.SetMaxIdleConns(2)
	if err := database.Ping(); err != nil {
		database.Close()
		return nil, err
	}
	if _, err := database.Exec(schema); err != nil {
		database.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	if err := migrate(database); err != nil {
		database.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	if _, err := database.Exec(`INSERT INTO schema_meta(key, value) VALUES('version',?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, SchemaVersion); err != nil {
		database.Close()
		return nil, err
	}
	return database, nil
}

// OpenReadOnly opens an existing database without applying the schema or
// writing to it. It is used to snapshot a live database from a command that
// must not run DDL while another process is serving.
func OpenReadOnly(path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(abs); err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("mode", "ro")
	q.Set("_busy_timeout", "5000")
	database, err := sql.Open("sqlite3", "file:"+abs+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	database.SetMaxOpenConns(1)
	database.SetMaxIdleConns(1)
	if err := database.Ping(); err != nil {
		database.Close()
		return nil, err
	}
	return database, nil
}

// Checkpoint flushes the write-ahead log of an existing database into the
// main file. It is used before preserving a copy of the old database during a
// restore. The database must not be opened by another process.
func Checkpoint(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if _, err := os.Stat(abs); err != nil {
		return err
	}
	q := url.Values{}
	q.Set("mode", "rw")
	q.Set("_busy_timeout", "5000")
	database, err := sql.Open("sqlite3", "file:"+abs+"?"+q.Encode())
	if err != nil {
		return err
	}
	defer database.Close()
	_, err = database.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return err
}

// recoverInterruptedRestore restores a database preserved by replica's
// installDB when the process died between moving the old database aside and
// installing the new one. On Unix the replacement is atomic, so this only
// matters on platforms that cannot rename over an existing file. A leftover
// .pre-replica file from a successful restore is kept for manual rollback and
// does not trigger recovery because the live file exists.
func recoverInterruptedRestore(path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	backup := path + ".pre-replica"
	if _, err := os.Stat(backup); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		src := backup + suffix
		if _, err := os.Stat(src); err != nil {
			continue
		}
		if err := os.Rename(src, path+suffix); err != nil {
			return fmt.Errorf("recover interrupted restore: %w", err)
		}
	}
	return nil
}

// migrate adds columns introduced after the initial schema. CREATE TABLE IF
// NOT EXISTS does not alter existing databases, so new user policy columns
// are added explicitly when missing.
func migrate(database *sql.DB) error {
	for _, m := range []struct {
		table, column, definition string
	}{
		{"users", "can_create_blogs", `INTEGER NOT NULL DEFAULT 0`},
		{"users", "max_blogs", `INTEGER NOT NULL DEFAULT 1`},
		{"users", "created_by_admin", `INTEGER NOT NULL DEFAULT 0`},
		{"posts", "scheduled_at", `TEXT NOT NULL DEFAULT ''`},
		{"blogs", "comments_enabled", `INTEGER NOT NULL DEFAULT 1`},
		{"blogs", "comments_guest", `INTEGER NOT NULL DEFAULT 0`},
		{"blogs", "comments_moderation", `INTEGER NOT NULL DEFAULT 1`},
		{"api_tokens", "token_value", `TEXT NOT NULL DEFAULT ''`},
	} {
		added, err := addColumnIfMissing(database, m.table, m.column, m.definition)
		if err != nil {
			return err
		}
		// The comment switches used to be site-wide settings. Existing blogs
		// inherit the value that was in effect until they get their own.
		if added && m.table == "blogs" {
			if _, err := database.Exec(`UPDATE blogs SET `+m.column+` = CAST((
				SELECT value FROM settings WHERE key=?
			) AS INTEGER) WHERE EXISTS (SELECT 1 FROM settings WHERE key=?)`,
				m.column, m.column); err != nil {
				return err
			}
		}
	}
	return nil
}

// addColumnIfMissing applies an additive migration. CREATE TABLE IF NOT
// EXISTS never changes existing tables, so columns added after the first
// release are created here. It reports whether the column was added.
func addColumnIfMissing(database *sql.DB, table, column, definition string) (bool, error) {
	rows, err := database.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, err
	}
	cols := map[string]bool{}
	for rows.Next() {
		var (
			cid, notnull, pk int
			name, ctype      string
			dflt             sql.NullString
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return false, err
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, err
	}
	rows.Close()
	if cols[column] {
		return false, nil
	}
	_, err = database.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` ` + definition)
	return err == nil, err
}

// Verify opens path read-only and checks SQLite integrity, foreign keys and
// the presence of Blogfreely's schema at the expected version. It is used
// before a downloaded snapshot replaces the live database.
func Verify(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	q := url.Values{}
	q.Set("mode", "ro")
	q.Set("_busy_timeout", "5000")
	database, err := sql.Open("sqlite3", "file:"+abs+"?"+q.Encode())
	if err != nil {
		return err
	}
	defer database.Close()

	rows, err := database.Query(`PRAGMA integrity_check`)
	if err != nil {
		return err
	}
	ok := false
	for rows.Next() {
		var result string
		if err := rows.Scan(&result); err != nil {
			rows.Close()
			return err
		}
		if result != "ok" {
			rows.Close()
			return fmt.Errorf("integrity check: %s", result)
		}
		ok = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if !ok {
		return errors.New("integrity check returned no result")
	}

	for _, table := range []string{
		"schema_meta", "users", "blogs", "posts", "comments", "settings", "media",
	} {
		var n int
		if err := database.QueryRow(`SELECT count(*) FROM sqlite_master
			WHERE type='table' AND name=?`, table).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("snapshot is missing the %s table", table)
		}
	}

	var version string
	if err := database.QueryRow(`SELECT value FROM schema_meta WHERE key='version'`).Scan(&version); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("snapshot has no schema version")
		}
		return err
	}
	if version != SchemaVersion {
		return fmt.Errorf("snapshot schema version %q, want %q", version, SchemaVersion)
	}

	fk, err := database.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		return err
	}
	defer fk.Close()
	if fk.Next() {
		var (
			table  string
			rowid  sql.NullInt64
			parent string
			fkid   int64
		)
		if err := fk.Scan(&table, &rowid, &parent, &fkid); err != nil {
			return err
		}
		if rowid.Valid {
			return fmt.Errorf("foreign key violation in %s row %d", table, rowid.Int64)
		}
		return fmt.Errorf("foreign key violation in %s", table)
	}
	return fk.Err()
}

// RebuildSearch regenerates the FTS index from the posts table.
func RebuildSearch(database *sql.DB) error {
	_, err := database.Exec(`INSERT INTO posts_fts(posts_fts) VALUES('rebuild')`)
	return err
}

// IsUnique reports whether err is a UNIQUE constraint violation.
func IsUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}
