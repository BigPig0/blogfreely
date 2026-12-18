package remotepush

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"blogfreely/internal/db"
)

// TestPushRestoresReceiver runs the restore chain end to end: a backup
// site pushes its snapshot and media to an in-process receiver and the
// receiver verifies and applies them. A second push transfers nothing
// (everything already matches), and a partial staging file is resumed.
func TestPushRestoresReceiver(t *testing.T) {
	// ---- backup site data ----
	bakDir := t.TempDir()
	bakDB := filepath.Join(bakDir, "blogfreely.db")
	database, err := db.Open(bakDB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(
		`INSERT INTO settings (key, value) VALUES ('restore_test', 'yes')`); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(bakDir, "media", "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bakDir, "media", "a.txt"), []byte("alpha"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bakDir, "media", "sub", "b.txt"), []byte("bravo"), 0o600); err != nil {
		t.Fatal(err)
	}

	// ---- receiver (redeployed primary) ----
	primaryDir := t.TempDir()
	receiver, err := NewReceiver(ReceiverConfig{
		Token:    "boot",
		DataDir:  primaryDir,
		DBPath:   filepath.Join(primaryDir, "blogfreely.db"),
		MediaDir: filepath.Join(primaryDir, "media"),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(receiver)
	defer srv.Close()

	// simulate an interrupted transfer: a correct prefix of the database is
	// already staged, so the push must resume from those bytes.
	source, err := os.ReadFile(bakDB)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(primaryDir, "sync-staging"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(primaryDir, "sync-staging", "snapshot.part"),
		source[:len(source)/3], 0o600); err != nil {
		t.Fatal(err)
	}

	push := PushOptions{
		BaseURL:   srv.URL,
		Token:     "boot",
		DBPath:    bakDB,
		MediaDir:  filepath.Join(bakDir, "media"),
		ChunkSize: 7, // tiny chunks exercise the chunk loop
	}
	res, err := Push(context.Background(), push, slog.Default())
	if err != nil {
		t.Fatalf("push: %v", err)
	}
	if !res.SnapshotPushed || res.SnapshotSkipped {
		t.Fatalf("snapshot result unexpected: %+v", res)
	}
	if res.MediaFiles != 2 {
		t.Fatalf("media files = %d, want 2", res.MediaFiles)
	}

	// receiver applied a verified database with the backup's content
	if err := db.Verify(filepath.Join(primaryDir, "blogfreely.db")); err != nil {
		t.Fatalf("verify restored db: %v", err)
	}
	ro, err := db.OpenReadOnly(filepath.Join(primaryDir, "blogfreely.db"))
	if err != nil {
		t.Fatal(err)
	}
	var v string
	if err := ro.QueryRow(
		`SELECT value FROM settings WHERE key='restore_test'`).Scan(&v); err != nil {
		t.Fatalf("query restored db: %v", err)
	}
	ro.Close()
	if v != "yes" {
		t.Fatalf("restored db content mismatch: %q", v)
	}
	for name, want := range map[string]string{
		"a.txt": "alpha", filepath.Join("sub", "b.txt"): "bravo",
	} {
		got, err := os.ReadFile(filepath.Join(primaryDir, "media", filepath.FromSlash(name)))
		if err != nil || string(got) != want {
			t.Fatalf("media %s: %q, %v", name, got, err)
		}
	}

	// second push transfers nothing
	res2, err := Push(context.Background(), push, slog.Default())
	if err != nil {
		t.Fatalf("second push: %v", err)
	}
	if !res2.SnapshotSkipped || !res2.MediaSkipped {
		t.Fatalf("second push should skip everything: %+v", res2)
	}

	// wrong token is rejected
	bad := push
	bad.Token = "wrong"
	if _, err := Push(context.Background(), bad, slog.Default()); err == nil {
		t.Fatalf("push with wrong token succeeded")
	}
}

func TestPushFromOpenDBIncludesWALTransactions(t *testing.T) {
	bakDir := t.TempDir()
	bakDB := filepath.Join(bakDir, "blogfreely.db")
	database, err := db.Open(bakDB)
	if err != nil {
		t.Fatal(err)
	}
	// Keep the handle open: the committed row may still be in the WAL only.
	if _, err := database.Exec(
		`INSERT INTO settings (key, value) VALUES ('wal_row', 'committed')`); err != nil {
		database.Close()
		t.Fatal(err)
	}
	defer database.Close()
	mediaDir := filepath.Join(bakDir, "media")
	if err := os.MkdirAll(mediaDir, 0o750); err != nil {
		t.Fatal(err)
	}

	primaryDir := t.TempDir()
	receiver, err := NewReceiver(ReceiverConfig{
		Token:    "boot",
		DataDir:  primaryDir,
		DBPath:   filepath.Join(primaryDir, "blogfreely.db"),
		MediaDir: filepath.Join(primaryDir, "media"),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(receiver)
	defer srv.Close()

	res, err := Push(context.Background(), PushOptions{
		BaseURL:  srv.URL,
		Token:    "boot",
		DBPath:   bakDB,
		DB:       database,
		MediaDir: mediaDir,
	}, slog.Default())
	if err != nil {
		t.Fatalf("push: %v", err)
	}
	if !res.SnapshotPushed {
		t.Fatalf("snapshot not pushed: %+v", res)
	}
	ro, err := db.OpenReadOnly(filepath.Join(primaryDir, "blogfreely.db"))
	if err != nil {
		t.Fatal(err)
	}
	var v string
	if err := ro.QueryRow(`SELECT value FROM settings WHERE key='wal_row'`).Scan(&v); err != nil {
		ro.Close()
		t.Fatalf("WAL transaction missing from restored snapshot: %v", err)
	}
	ro.Close()
	if v != "committed" {
		t.Fatalf("restored value = %q", v)
	}

	// A later push with new data must not get stuck on the previously
	// staged snapshot file.
	if _, err := database.Exec(
		`INSERT INTO settings (key, value) VALUES ('second_push', 'works')`); err != nil {
		t.Fatal(err)
	}
	res2, err := Push(context.Background(), PushOptions{
		BaseURL:  srv.URL,
		Token:    "boot",
		DBPath:   bakDB,
		DB:       database,
		MediaDir: mediaDir,
	}, slog.Default())
	if err != nil {
		t.Fatalf("second push: %v", err)
	}
	if !res2.SnapshotPushed {
		t.Fatalf("second snapshot not pushed: %+v", res2)
	}
	ro2, err := db.OpenReadOnly(filepath.Join(primaryDir, "blogfreely.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ro2.Close()
	var v2 string
	if err := ro2.QueryRow(`SELECT value FROM settings WHERE key='second_push'`).Scan(&v2); err != nil {
		t.Fatalf("second push content missing: %v", err)
	}
	if v2 != "works" {
		t.Fatalf("second push value = %q", v2)
	}
}
