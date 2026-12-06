// Package db opens SQLite and applies the embedded schema.
package db

import (
	"database/sql"
	_ "embed"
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
	if _, err := database.Exec(`INSERT INTO schema_meta(key, value) VALUES('version','1')
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`); err != nil {
		database.Close()
		return nil, err
	}
	return database, nil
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
