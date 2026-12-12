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

// Open creates the database file if needed, enables WAL and applies the
// schema. The path may be relative.
func Open(path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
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
	if _, err := database.Exec(`INSERT INTO schema_meta(key, value) VALUES('version','1')
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`); err != nil {
		database.Close()
		return nil, err
	}
	return database, nil
}

// migrate adds columns introduced after the initial schema. CREATE TABLE IF
// NOT EXISTS does not alter existing databases, so new user policy columns
// are added explicitly when missing.
func migrate(database *sql.DB) error {
	rows, err := database.Query(`PRAGMA table_info(users)`)
	if err != nil {
		return err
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
			return err
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if !cols["can_create_blogs"] {
		if _, err := database.Exec(`ALTER TABLE users ADD COLUMN can_create_blogs INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if !cols["max_blogs"] {
		if _, err := database.Exec(`ALTER TABLE users ADD COLUMN max_blogs INTEGER NOT NULL DEFAULT 1`); err != nil {
			return err
		}
	}
	return nil
}

// Verify opens path read-only and checks SQLite integrity and the presence of
// Blogfreely's schema. It is used before a downloaded snapshot is promoted to
// the live database.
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
	defer rows.Close()
	ok := false
	for rows.Next() {
		var result string
		if err := rows.Scan(&result); err != nil {
			return err
		}
		if result != "ok" {
			return fmt.Errorf("integrity check: %s", result)
		}
		ok = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !ok {
		return errors.New("integrity check returned no result")
	}
	if err := rows.Close(); err != nil {
		return err
	}
	var n int
	if err := database.QueryRow(`SELECT count(*) FROM sqlite_master
		WHERE type='table' AND name='schema_meta'`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return errors.New("snapshot is not a Blogfreely database")
	}
	return nil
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
