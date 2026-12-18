package replica

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"blogfreely/internal/db"
)

func TestMediaSyncDetectsSameSizeChangesAndDeletions(t *testing.T) {
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	src := t.TempDir()
	cfg := replicaConfig(src, srv.URL)
	database, err := db.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	mediaFile := filepath.Join(cfg.MediaDir(), "img.bin")
	if err := os.MkdirAll(filepath.Dir(mediaFile), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mediaFile, []byte("aaaa"), 0o600); err != nil {
		t.Fatal(err)
	}
	engine, err := NewEngine(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Upload(context.Background(), database); err != nil {
		t.Fatal(err)
	}
	key := "blog/media/img.bin"
	fake.mu.Lock()
	got := string(fake.objects[key])
	fake.mu.Unlock()
	if got != "aaaa" {
		t.Fatalf("uploaded media = %q", got)
	}

	// Same size, different bytes: size alone would skip this change.
	if err := os.WriteFile(mediaFile, []byte("bbbb"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Upload(context.Background(), database); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	got = string(fake.objects[key])
	fake.mu.Unlock()
	if got != "bbbb" {
		t.Fatalf("changed media was not re-uploaded: %q", got)
	}

	// Deleting locally propagates to the bucket.
	if err := os.Remove(mediaFile); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Upload(context.Background(), database); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	_, exists := fake.objects[key]
	fake.mu.Unlock()
	if exists {
		t.Fatal("deleted media still exists in the bucket")
	}
}

func TestPruneRemovesSnapshotChecksumSidecar(t *testing.T) {
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	dir := t.TempDir()
	cfg := replicaConfig(dir, srv.URL)
	cfg.Backup.Retention = 1
	engine, err := NewEngine(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	oldKey := "db/20200101T000000Z-deadbeef0000.db"
	fake.set("blog/"+oldKey, []byte("old"))
	fake.set("blog/"+oldKey+".sha256", []byte(strings.Repeat("a", 64)))
	keep := "db/20260101T000000Z-cafebabe0000.db"
	fake.set("blog/"+keep, []byte("new"))
	fake.set("blog/"+keep+".sha256", []byte(strings.Repeat("b", 64)))

	engine.prune(context.Background(), keep)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if _, ok := fake.objects["blog/"+oldKey]; ok {
		t.Fatal("old snapshot was not pruned")
	}
	if _, ok := fake.objects["blog/"+oldKey+".sha256"]; ok {
		t.Fatal("old checksum sidecar was not pruned")
	}
	if _, ok := fake.objects["blog/"+keep]; !ok {
		t.Fatal("kept snapshot was deleted")
	}
}
