package replica

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"blogfreely/internal/config"
	"blogfreely/internal/db"
)

func replicaConfig(dir, endpoint string) config.Config {
	return config.Config{
		DataDir: dir,
		DBPath:  filepath.Join(dir, "blogfreely.db"),
		Backup: config.Backup{
			Enabled:         true,
			Role:            "primary",
			IntervalMinutes: 1,
			PollSeconds:     5,
			Retention:       3,
			S3: config.S3{
				Endpoint:  endpoint,
				Region:    "us-east-1",
				Bucket:    "bucket",
				Prefix:    "blog",
				AccessKey: "AKID",
				SecretKey: "SECRET",
			},
		},
	}
}

func TestUploadAndRestore(t *testing.T) {
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()

	src := t.TempDir()
	cfg := replicaConfig(src, srv.URL)
	database, err := db.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO settings(key, value) VALUES('site_name','Replicated Site')`); err != nil {
		t.Fatal(err)
	}
	mediaFile := filepath.Join(cfg.MediaDir(), "images", "a.png")
	if err := os.MkdirAll(filepath.Dir(mediaFile), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mediaFile, []byte("png-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	engine, err := NewEngine(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := engine.Upload(context.Background(), database)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(manifest.Latest.Key, "db/") || manifest.Latest.SHA256 == "" {
		t.Fatalf("manifest = %+v", manifest)
	}
	if left, _ := filepath.Glob(filepath.Join(src, ".replica-tmp-*")); len(left) != 0 {
		t.Fatalf("temporary directories left behind: %v", left)
	}
	stateData, err := os.ReadFile(filepath.Join(src, "replica-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stateData), "last_upload_key") ||
		!strings.Contains(string(stateData), manifest.Latest.Key) {
		t.Fatalf("upload state = %s", stateData)
	}

	dst := t.TempDir()
	dstCfg := replicaConfig(dst, srv.URL)
	dstEngine, err := NewEngine(dstCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	restored, changed, err := dstEngine.DownloadLatest(context.Background(), true, false)
	if err != nil {
		t.Fatal(err)
	}
	if !changed || restored.Latest.Key != manifest.Latest.Key {
		t.Fatalf("restored = %+v changed=%v", restored, changed)
	}
	if err := db.Verify(dstCfg.DBPath); err != nil {
		t.Fatal(err)
	}
	stateData, err = os.ReadFile(filepath.Join(dst, "replica-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stateData), "applied_key") ||
		!strings.Contains(string(stateData), manifest.Latest.Key) {
		t.Fatalf("restore state = %s", stateData)
	}
	restoredDB, err := db.Open(dstCfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	var site string
	if err := restoredDB.QueryRow(`SELECT value FROM settings WHERE key='site_name'`).Scan(&site); err != nil {
		t.Fatal(err)
	}
	restoredDB.Close()
	if site != "Replicated Site" {
		t.Fatalf("site_name = %q", site)
	}
	data, err := os.ReadFile(filepath.Join(dstCfg.MediaDir(), "images", "a.png"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "png-bytes" {
		t.Fatalf("media = %q", data)
	}
	if _, changed, err = dstEngine.DownloadLatest(context.Background(), true, false); err != nil {
		t.Fatal(err)
	} else if changed {
		t.Fatal("second download should be a no-op")
	}
	if _, changed, err = dstEngine.DownloadLatest(context.Background(), true, true); err != nil {
		t.Fatal(err)
	} else if !changed {
		t.Fatal("forced download should replace the database")
	}

	third := t.TempDir()
	thirdCfg := replicaConfig(third, srv.URL)
	thirdEngine, err := NewEngine(thirdCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := thirdEngine.RestoreSnapshot(context.Background(), manifest.Latest.Key, true); err != nil {
		t.Fatal(err)
	}
	if err := db.Verify(thirdCfg.DBPath); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(thirdCfg.MediaDir(), "images", "a.png")); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadRejectsCorruptSnapshot(t *testing.T) {
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()

	src := t.TempDir()
	cfg := replicaConfig(src, srv.URL)
	database, err := db.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	engine, err := NewEngine(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := engine.Upload(context.Background(), database)
	if err != nil {
		t.Fatal(err)
	}
	database.Close()
	fake.set("blog/"+manifest.Latest.Key, []byte("not a database"))

	dst := t.TempDir()
	dstCfg := replicaConfig(dst, srv.URL)
	dstEngine, err := NewEngine(dstCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = dstEngine.DownloadLatest(context.Background(), false, false)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("error = %v, want checksum mismatch", err)
	}
	if _, statErr := os.Stat(dstCfg.DBPath); !os.IsNotExist(statErr) {
		t.Fatalf("database should not be installed, stat err = %v", statErr)
	}
}

func (f *fakeS3) set(key string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = data
}

func makeDB(t *testing.T, path, marker string) {
	t.Helper()
	database, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO settings(key, value) VALUES('marker',?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, marker); err != nil {
		database.Close()
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
}

func readMarker(t *testing.T, path string) string {
	t.Helper()
	database, err := db.OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	var value string
	if err := database.QueryRow(`SELECT value FROM settings WHERE key='marker'`).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestInstallDBReplacesAtomicallyAndKeepsBackup(t *testing.T) {
	dir := t.TempDir()
	cfg := replicaConfig(dir, "http://127.0.0.1:1")
	engine, err := NewEngine(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	makeDB(t, cfg.DBPath, "old")
	snapshot := filepath.Join(dir, "snapshot.db")
	makeDB(t, snapshot, "new")

	if err := engine.installDB(snapshot); err != nil {
		t.Fatal(err)
	}
	if got := readMarker(t, cfg.DBPath); got != "new" {
		t.Fatalf("live marker = %q, want new", got)
	}
	if got := readMarker(t, cfg.DBPath+".pre-replica"); got != "old" {
		t.Fatalf("backup marker = %q, want old", got)
	}
	if _, err := os.Stat(snapshot); !os.IsNotExist(err) {
		t.Fatal("snapshot was not moved into place")
	}
}

func TestInstallDBFailureKeepsOldDatabase(t *testing.T) {
	dir := t.TempDir()
	cfg := replicaConfig(dir, "http://127.0.0.1:1")
	engine, err := NewEngine(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	makeDB(t, cfg.DBPath, "old")

	if err := engine.installDB(filepath.Join(dir, "missing.db")); err == nil {
		t.Fatal("expected an error when the snapshot is missing")
	}
	if got := readMarker(t, cfg.DBPath); got != "old" {
		t.Fatalf("live marker = %q, want old", got)
	}
}
