package replica

import (
	"os"
	"path/filepath"
	"testing"

	"blogfreely/internal/db"
)

func makeSnapshotDB(t *testing.T, path, key, value string) {
	t.Helper()
	database, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO settings(key, value) VALUES(?, ?)`, key, value); err != nil {
		database.Close()
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
}

func readSetting(t *testing.T, path, key string) string {
	t.Helper()
	database, err := db.OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	var value string
	if err := database.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestInstallDatabaseCheckpointsAndCleansStaleSidecars(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, "blogfreely.db")
	staged := filepath.Join(dir, "snapshot.db")
	makeSnapshotDB(t, live, "old", "value")
	makeSnapshotDB(t, staged, "new", "value")

	// Simulate stale WAL/SHM/journal files left by an earlier database.
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := os.WriteFile(live+suffix, []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := InstallDatabase(live, staged); err != nil {
		t.Fatalf("InstallDatabase: %v", err)
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatalf("staged file still exists: %v", err)
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Stat(live + suffix); err == nil {
			t.Fatalf("stale sidecar %s was not removed", suffix)
		}
	}
	if got := readSetting(t, live, "new"); got != "value" {
		t.Fatalf("new setting = %q", got)
	}
	if got := readSetting(t, live+".pre-replica", "old"); got != "value" {
		t.Fatalf("previous database was not preserved: %q", got)
	}
}

func TestInstallDatabaseCheckpointFailureAborts(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, "blogfreely.db")
	staged := filepath.Join(dir, "snapshot.db")
	if err := os.WriteFile(live, []byte("this is not a sqlite database"), 0o600); err != nil {
		t.Fatal(err)
	}
	makeSnapshotDB(t, staged, "new", "value")

	if err := InstallDatabase(live, staged); err == nil {
		t.Fatal("InstallDatabase succeeded with an unreadable live database")
	}
	if b, err := os.ReadFile(live); err != nil || string(b) != "this is not a sqlite database" {
		t.Fatalf("live database was modified: %q, %v", b, err)
	}
	if _, err := os.Stat(staged); err != nil {
		t.Fatalf("staged snapshot was consumed on failure: %v", err)
	}
}

func TestInstallDatabaseCapturesUncheckpointedWAL(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, "blogfreely.db")
	staged := filepath.Join(dir, "snapshot.db")
	makeSnapshotDB(t, live, "seed", "value")
	makeSnapshotDB(t, staged, "new", "value")

	// Write without closing the handle so the row may still live in the WAL.
	database, err := db.Open(live)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO settings(key, value) VALUES('wal_only', 'kept')`); err != nil {
		database.Close()
		t.Fatal(err)
	}
	if err := InstallDatabase(live, staged); err != nil {
		database.Close()
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	if got := readSetting(t, live, "new"); got != "value" {
		t.Fatalf("new database not installed: %q", got)
	}
	if got := readSetting(t, live+".pre-replica", "wal_only"); got != "kept" {
		t.Fatalf("uncheckpointed WAL transaction was lost from the preserved database: %q", got)
	}
}
