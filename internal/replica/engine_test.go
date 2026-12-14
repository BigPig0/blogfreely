package replica

import (
	"context"
	"database/sql"
	"encoding/json"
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

// TestPrimaryStandbyPromoteDrill exercises the documented two-node drill:
// primary upload, standby restore, promote, new writes on the promoted node,
// the old primary rejoining as a standby, and a clean reinstall from the
// latest snapshot.
func TestPrimaryStandbyPromoteDrill(t *testing.T) {
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	ctx := context.Background()

	primaryDir := t.TempDir()
	primaryCfg := replicaConfig(primaryDir, srv.URL)
	primaryCfg.BaseURL = "http://127.0.0.1:8080"
	primaryCfg.Backup.Retention = 2
	primaryDB, err := db.Open(primaryCfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	seedBaseContent(t, primaryDB, primaryCfg)
	primary, err := NewEngine(primaryCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	first, err := primary.Upload(ctx, primaryDB)
	if err != nil {
		t.Fatal(err)
	}
	if err := primaryDB.Close(); err != nil {
		t.Fatal(err)
	}

	// Standby B pulls the first snapshot and must be able to open it locally.
	standbyDir := t.TempDir()
	standbyCfg := replicaConfig(standbyDir, srv.URL)
	standbyCfg.BaseURL = primaryCfg.BaseURL
	standbyCfg.Backup.Role = "standby"
	standbyCfg.Backup.Retention = 2
	cfgPath := filepath.Join(standbyDir, "blogfreely.json")
	writeDrillConfig(t, cfgPath, standbyCfg)
	if err := config.SetBackupRole(cfgPath, "standby", true, standbyCfg.Backup.S3.Bucket); err != nil {
		t.Fatal(err)
	}
	standby, err := NewEngine(standbyCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	manifest, changed, err := standby.DownloadLatest(ctx, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if !changed || manifest.Latest.Key != first.Latest.Key {
		t.Fatalf("standby restored %q changed=%v, want %q", manifest.Latest.Key, changed, first.Latest.Key)
	}
	checkDrillContent(t, standbyCfg, "v1", 1, 1, 1)

	// Promote B: verify, flip the role in the config, and reload it the way
	// `blogfreely promote` followed by `blogfreely serve` would.
	if err := db.Verify(standbyCfg.DBPath); err != nil {
		t.Fatal(err)
	}
	if err := config.SetBackupRole(cfgPath, "primary", true, standbyCfg.Backup.S3.Bucket); err != nil {
		t.Fatal(err)
	}
	promotedCfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if promotedCfg.Backup.Role != "primary" || !promotedCfg.Backup.Enabled {
		t.Fatalf("promoted backup config = %+v", promotedCfg.Backup)
	}
	if promotedCfg.DBPath != standbyCfg.DBPath || promotedCfg.DataDir != standbyCfg.DataDir {
		t.Fatalf("promote changed data paths: db=%q dir=%q", promotedCfg.DBPath, promotedCfg.DataDir)
	}

	promotedDB, err := db.Open(promotedCfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	addSecondPost(t, promotedDB, promotedCfg)
	promoted, err := NewEngine(promotedCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := promoted.Upload(ctx, promotedDB)
	if err != nil {
		t.Fatal(err)
	}
	if err := promotedDB.Close(); err != nil {
		t.Fatal(err)
	}
	if second.Latest.Key == first.Latest.Key {
		t.Fatal("promoted node uploaded the same snapshot key")
	}

	// The old primary rejoins as a standby and catches up directly to v2.
	rejoinCfg := primaryCfg
	rejoinCfg.Backup.Role = "standby"
	rejoin, err := NewEngine(rejoinCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	manifest, changed, err = rejoin.DownloadLatest(ctx, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if !changed || manifest.Latest.Key != second.Latest.Key {
		t.Fatalf("rejoined node restored %q changed=%v, want %q", manifest.Latest.Key, changed, second.Latest.Key)
	}
	checkDrillContent(t, rejoinCfg, "v2", 2, 2, 2)

	// A clean reinstall restores articles, comments, media, users, settings
	// and the federation keys from the latest snapshot alone.
	freshDir := t.TempDir()
	freshCfg := replicaConfig(freshDir, srv.URL)
	freshCfg.Backup.Role = "standby"
	fresh, err := NewEngine(freshCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, changed, err := fresh.DownloadLatest(ctx, true, false); err != nil {
		t.Fatal(err)
	} else if !changed {
		t.Fatal("fresh node did not restore the snapshot")
	}
	checkDrillContent(t, freshCfg, "v2", 2, 2, 2)
	if _, changed, err := fresh.DownloadLatest(ctx, true, false); err != nil {
		t.Fatal(err)
	} else if changed {
		t.Fatal("second restore on the fresh node was not a no-op")
	}
}

func writeDrillConfig(t *testing.T, path string, cfg config.Config) {
	t.Helper()
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func seedBaseContent(t *testing.T, database *sql.DB, cfg config.Config) {
	t.Helper()
	stmts := []string{
		`INSERT INTO users(username,email,password_hash,display_name,created_at,updated_at)
		 VALUES('alice','alice@example.com','$2a$10$dummyhash','Alice','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`,
		`INSERT INTO blogs(owner_id,alias,title,ap_private_key,ap_public_key,created_at,updated_at)
		 SELECT id,'alice','Alice Blog','private-key-v1','public-key-v1','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z'
		 FROM users WHERE username='alice'`,
		`INSERT INTO posts(blog_id,author_id,slug,title,content_md,content_html,content_text,status,published_at,created_at,updated_at)
		 SELECT id,owner_id,'hello','Hello','# Hello','<h1>Hello</h1>','Hello','published','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z'
		 FROM blogs WHERE alias='alice'`,
		`INSERT INTO comments(post_id,author_name,content,status,created_at,updated_at)
		 SELECT id,'Bob','Nice post','approved','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z'
		 FROM posts WHERE slug='hello'`,
		`INSERT INTO media(uploader_id,filename,path,mime,size,created_at)
		 SELECT id,'a.png','images/a.png','image/png',9,'2026-01-01T00:00:00Z'
		 FROM users WHERE username='alice'`,
		`INSERT INTO settings(key,value) VALUES('drill_marker','v1')`,
	}
	for _, stmt := range stmts {
		if _, err := database.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	writeDrillMedia(t, cfg, "images/a.png", "png-bytes")
}

func addSecondPost(t *testing.T, database *sql.DB, cfg config.Config) {
	t.Helper()
	stmts := []string{
		`UPDATE settings SET value='v2' WHERE key='drill_marker'`,
		`INSERT INTO posts(blog_id,author_id,slug,title,content_md,content_html,content_text,status,published_at,created_at,updated_at)
		 SELECT id,owner_id,'second','Second','# Second','<h1>Second</h1>','Second','published','2026-01-02T00:00:00Z','2026-01-02T00:00:00Z','2026-01-02T00:00:00Z'
		 FROM blogs WHERE alias='alice'`,
		`INSERT INTO comments(post_id,author_name,content,status,created_at,updated_at)
		 SELECT id,'Bob','Second comment','approved','2026-01-02T00:00:00Z','2026-01-02T00:00:00Z'
		 FROM posts WHERE slug='second'`,
		`INSERT INTO media(uploader_id,filename,path,mime,size,created_at)
		 SELECT id,'b.png','images/b.png','image/png',10,'2026-01-02T00:00:00Z'
		 FROM users WHERE username='alice'`,
	}
	for _, stmt := range stmts {
		if _, err := database.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	writeDrillMedia(t, cfg, "images/b.png", "png2-bytes")
}

func writeDrillMedia(t *testing.T, cfg config.Config, name, content string) {
	t.Helper()
	path := filepath.Join(cfg.MediaDir(), filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func checkDrillContent(t *testing.T, cfg config.Config, marker string, posts, comments, media int) {
	t.Helper()
	database, err := db.OpenReadOnly(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	var gotMarker string
	if err := database.QueryRow(`SELECT value FROM settings WHERE key='drill_marker'`).Scan(&gotMarker); err != nil {
		t.Fatal(err)
	}
	if gotMarker != marker {
		t.Fatalf("marker = %q, want %q", gotMarker, marker)
	}
	counts := []struct {
		table string
		want  int
	}{
		{"posts", posts},
		{"comments", comments},
		{"media", media},
		{"users", 1},
	}
	for _, c := range counts {
		var got int
		if err := database.QueryRow(`SELECT COUNT(*) FROM ` + c.table).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != c.want {
			t.Fatalf("%s count = %d, want %d", c.table, got, c.want)
		}
	}
	var privateKey string
	if err := database.QueryRow(`SELECT ap_private_key FROM blogs WHERE alias='alice'`).Scan(&privateKey); err != nil {
		t.Fatal(err)
	}
	if privateKey != "private-key-v1" {
		t.Fatalf("federation key = %q", privateKey)
	}
	var hash string
	if err := database.QueryRow(`SELECT password_hash FROM users WHERE username='alice'`).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if hash != "$2a$10$dummyhash" {
		t.Fatalf("password hash = %q", hash)
	}

	files := 0
	if err := filepath.WalkDir(cfg.MediaDir(), func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			files++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if files != media {
		t.Fatalf("media files on disk = %d, want %d", files, media)
	}
}
