package db

import (
	"os"
	"path/filepath"
	"testing"
)

func openTestDB(t *testing.T) (string, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "blogfreely.db")
	database, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO settings(key, value) VALUES('marker','original')
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`); err != nil {
		database.Close()
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	return path, "original"
}

func TestOpenReadOnlyDoesNotCreate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.db")
	if _, err := OpenReadOnly(path); err == nil {
		t.Fatal("expected an error for a missing database")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("OpenReadOnly created %s", path)
	}
}

func TestVerifyAcceptsCurrentSchema(t *testing.T) {
	path, _ := openTestDB(t)
	if err := Verify(path); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

func TestVerifyRejectsWrongVersion(t *testing.T) {
	path, _ := openTestDB(t)
	database, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`UPDATE schema_meta SET value='0' WHERE key='version'`); err != nil {
		database.Close()
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	if err := Verify(path); err == nil {
		t.Fatal("expected a schema version mismatch")
	}
}

func TestVerifyRejectsMissingTable(t *testing.T) {
	path, _ := openTestDB(t)
	database, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`DROP TABLE settings`); err != nil {
		database.Close()
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	if err := Verify(path); err == nil {
		t.Fatal("expected a missing table error")
	}
}

func TestOpenRecoversInterruptedRestore(t *testing.T) {
	path, marker := openTestDB(t)
	backup := path + ".pre-replica"
	if err := os.Rename(path, backup); err != nil {
		t.Fatal(err)
	}
	database, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	var value string
	if err := database.QueryRow(`SELECT value FROM settings WHERE key='marker'`).Scan(&value); err != nil {
		t.Fatal(err)
	}
	if value != marker {
		t.Fatalf("marker = %q, want %q", value, marker)
	}
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatal("recovery left the .pre-replica file behind")
	}
}

func TestOpenKeepsLiveDatabaseWhenBackupExists(t *testing.T) {
	path, marker := openTestDB(t)
	backup := path + ".pre-replica"
	if err := os.WriteFile(backup, []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	database, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	var value string
	if err := database.QueryRow(`SELECT value FROM settings WHERE key='marker'`).Scan(&value); err != nil {
		t.Fatal(err)
	}
	if value != marker {
		t.Fatalf("marker = %q, want %q", value, marker)
	}
	if _, err := os.Stat(backup); err != nil {
		t.Fatalf("backup should be left in place: %v", err)
	}
}

func TestOpenCreatesOptimizationIndexes(t *testing.T) {
	path, _ := openTestDB(t)
	database, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	for _, name := range []string{
		"posts_scheduled", "posts_status_updated", "post_slugs_post",
		"comments_user", "media_uploader",
	} {
		var n int
		if err := database.QueryRow(`SELECT COUNT(*) FROM sqlite_master
			WHERE type='index' AND name=?`, name).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("index %s was not created", name)
		}
	}
}

func TestOpenReadOnlySnapshotsLiveWALDatabase(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "live.db")
	live, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	if _, err := live.Exec(`INSERT INTO settings(key, value) VALUES('marker','wal')`); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	dst := filepath.Join(dir, "copy.db")
	if _, err := ro.Exec(`VACUUM INTO '` + dst + `'`); err != nil {
		t.Fatalf("snapshot a live WAL database read-only: %v", err)
	}
	copyDB, err := OpenReadOnly(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer copyDB.Close()
	var value string
	if err := copyDB.QueryRow(`SELECT value FROM settings WHERE key='marker'`).Scan(&value); err != nil {
		t.Fatal(err)
	}
	if value != "wal" {
		t.Fatalf("marker = %q, want wal", value)
	}
}

func TestOpenMigratesBlogCommentSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	database, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO users(username,email,password_hash,role,status,created_at,updated_at)
		VALUES('legacy','legacy@example.com','hash','admin','active','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`); err != nil {
		database.Close()
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO blogs(owner_id,alias,title,created_at,updated_at)
		VALUES(1,'legacy','Legacy Blog','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`); err != nil {
		database.Close()
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"comments_enabled": "0", "comments_guest": "1", "comments_moderation": "0",
	} {
		if _, err := database.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value); err != nil {
			database.Close()
			t.Fatal(err)
		}
	}
	for _, column := range []string{"comments_enabled", "comments_guest", "comments_moderation"} {
		if _, err := database.Exec(`ALTER TABLE blogs DROP COLUMN ` + column); err != nil {
			database.Close()
			t.Fatalf("prepare legacy schema (drop %s): %v", column, err)
		}
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	database, err = Open(path)
	if err != nil {
		t.Fatalf("reopen legacy database: %v", err)
	}
	defer database.Close()
	var enabled, guest, moderation int
	if err := database.QueryRow(`SELECT comments_enabled, comments_guest, comments_moderation
		FROM blogs WHERE alias='legacy'`).Scan(&enabled, &guest, &moderation); err != nil {
		t.Fatal(err)
	}
	if enabled != 0 || guest != 1 || moderation != 0 {
		t.Fatalf("migrated comment settings = %d,%d,%d, want 0,1,0", enabled, guest, moderation)
	}
}
