package db

import (
	"database/sql"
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

func TestOpenMergesLegacyUsersAndBlogs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	legacy := []string{
		`CREATE TABLE users (id INTEGER PRIMARY KEY AUTOINCREMENT, username TEXT NOT NULL UNIQUE COLLATE NOCASE,
			email TEXT NOT NULL UNIQUE COLLATE NOCASE, password_hash TEXT NOT NULL, display_name TEXT NOT NULL DEFAULT '',
			role TEXT NOT NULL DEFAULT 'author', status TEXT NOT NULL DEFAULT 'active', language TEXT NOT NULL DEFAULT '',
			email_verified INTEGER NOT NULL DEFAULT 0, can_create_blogs INTEGER NOT NULL DEFAULT 0,
			max_blogs INTEGER NOT NULL DEFAULT 1, created_by_admin INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL, last_login_at TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE blogs (id INTEGER PRIMARY KEY AUTOINCREMENT, owner_id INTEGER NOT NULL,
			alias TEXT NOT NULL UNIQUE COLLATE NOCASE, title TEXT NOT NULL, description TEXT NOT NULL DEFAULT '',
			theme TEXT NOT NULL DEFAULT 'default', custom_css TEXT NOT NULL DEFAULT '', language TEXT NOT NULL DEFAULT '',
			ap_enabled INTEGER NOT NULL DEFAULT 1, ap_private_key TEXT NOT NULL DEFAULT '',
			ap_public_key TEXT NOT NULL DEFAULT '', comments_enabled INTEGER NOT NULL DEFAULT 1,
			comments_guest INTEGER NOT NULL DEFAULT 0, comments_moderation INTEGER NOT NULL DEFAULT 1,
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL)`,
		`CREATE TABLE posts (id INTEGER PRIMARY KEY AUTOINCREMENT, blog_id INTEGER NOT NULL, author_id INTEGER NOT NULL,
			slug TEXT NOT NULL, title TEXT NOT NULL, summary TEXT NOT NULL DEFAULT '', content_md TEXT NOT NULL DEFAULT '',
			content_html TEXT NOT NULL DEFAULT '', content_text TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'draft', pinned INTEGER NOT NULL DEFAULT 0,
			published_at TEXT NOT NULL DEFAULT '', scheduled_at TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL, ap_id TEXT NOT NULL DEFAULT '',
			ap_delivered_at TEXT NOT NULL DEFAULT '', UNIQUE (blog_id, slug))`,
		`CREATE TABLE post_slugs (id INTEGER PRIMARY KEY AUTOINCREMENT, blog_id INTEGER NOT NULL,
			post_id INTEGER NOT NULL, slug TEXT NOT NULL, created_at TEXT NOT NULL, UNIQUE (blog_id, slug))`,
		`CREATE TABLE blog_follows (user_id INTEGER NOT NULL, blog_id INTEGER NOT NULL, created_at TEXT NOT NULL,
			PRIMARY KEY (user_id, blog_id))`,
		`CREATE TABLE ap_followers (id INTEGER PRIMARY KEY AUTOINCREMENT, blog_id INTEGER NOT NULL,
			actor_id TEXT NOT NULL, inbox TEXT NOT NULL, shared_inbox TEXT NOT NULL DEFAULT '',
			follow_id TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, UNIQUE (blog_id, actor_id))`,
		`CREATE TABLE ap_queue (id INTEGER PRIMARY KEY AUTOINCREMENT, blog_id INTEGER NOT NULL,
			inbox TEXT NOT NULL, activity TEXT NOT NULL, attempts INTEGER NOT NULL DEFAULT 0,
			next_at TEXT NOT NULL, last_error TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL)`,
		`CREATE TABLE ap_inbox (id INTEGER PRIMARY KEY AUTOINCREMENT, blog_id INTEGER NOT NULL,
			activity_id TEXT NOT NULL DEFAULT '', actor_id TEXT NOT NULL DEFAULT '', type TEXT NOT NULL DEFAULT '',
			payload TEXT NOT NULL, created_at TEXT NOT NULL)`,
		`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
		`INSERT INTO users(id,username,email,password_hash,display_name,role,status,created_at,updated_at)
			VALUES(1,'root','root@example.com','h','Root','admin','active','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z'),
			(2,'legacy','legacy@example.com','h','old name','author','active','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`,
		`INSERT INTO blogs(id,owner_id,alias,title,description,language,comments_enabled,comments_guest,comments_moderation,created_at,updated_at)
			VALUES(1,2,'legacy','Legacy Blog','legacy description','zh-CN',0,1,0,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`,
		`INSERT INTO posts(id,blog_id,author_id,slug,title,content_text,status,published_at,created_at,updated_at)
			VALUES(1,1,1,'hello','Hello','searchable body','published','2026-01-02T00:00:00Z','2026-01-02T00:00:00Z','2026-01-02T00:00:00Z')`,
		`INSERT INTO post_slugs(id,blog_id,post_id,slug,created_at) VALUES(1,1,1,'old-hello','2026-01-01T00:00:00Z')`,
		`INSERT INTO blog_follows(user_id,blog_id,created_at) VALUES(1,1,'2026-01-01T00:00:00Z')`,
		`INSERT INTO ap_followers(blog_id,actor_id,inbox,created_at) VALUES(1,'https://remote/u','https://remote/inbox','2026-01-01T00:00:00Z')`,
	}
	for _, q := range legacy {
		if _, err := raw.Exec(q); err != nil {
			raw.Close()
			t.Fatalf("legacy schema %q: %v", q[:30], err)
		}
	}
	raw.Close()

	database, err := Open(path)
	if err != nil {
		t.Fatalf("open legacy database: %v", err)
	}
	defer database.Close()
	var blogs int
	if err := database.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='blogs'`).Scan(&blogs); err != nil || blogs != 0 {
		t.Fatalf("blogs table remains: %d, %v", blogs, err)
	}
	var display, desc string
	var enabled, guest, moderation int
	if err := database.QueryRow(`SELECT display_name,description,comments_enabled,comments_guest,comments_moderation
		FROM users WHERE id=2`).Scan(&display, &desc, &enabled, &guest, &moderation); err != nil {
		t.Fatal(err)
	}
	if display != "Legacy Blog" || desc != "legacy description" || enabled != 0 || guest != 1 || moderation != 0 {
		t.Fatalf("merged profile = %q %q %d %d %d", display, desc, enabled, guest, moderation)
	}
	var postAuthor int64
	if err := database.QueryRow(`SELECT author_id FROM posts WHERE id=1`).Scan(&postAuthor); err != nil {
		t.Fatal(err)
	}
	if postAuthor != 2 {
		t.Fatalf("post author = %d, want blog owner 2", postAuthor)
	}
	var followee int64
	if err := database.QueryRow(`SELECT followee_id FROM follows WHERE follower_id=1`).Scan(&followee); err != nil || followee != 2 {
		t.Fatalf("follow = %d, %v", followee, err)
	}
	var slugUser int64
	if err := database.QueryRow(`SELECT user_id FROM post_slugs WHERE id=1`).Scan(&slugUser); err != nil || slugUser != 2 {
		t.Fatalf("slug user = %d, %v", slugUser, err)
	}
	var found int
	if err := database.QueryRow(`SELECT COUNT(*) FROM posts_fts WHERE posts_fts MATCH 'searchable'`).Scan(&found); err != nil || found != 1 {
		t.Fatalf("fts after merge = %d, %v", found, err)
	}
	var adminHash string
	if err := database.QueryRow(`SELECT password_hash FROM admins WHERE username='root'`).Scan(&adminHash); err != nil || adminHash != "h" {
		t.Fatalf("legacy admin not migrated to separate admins table: %q, %v", adminHash, err)
	}
	var roles int
	if err := database.QueryRow(`SELECT COUNT(*) FROM users WHERE role='admin'`).Scan(&roles); err != nil || roles != 0 {
		t.Fatalf("site users still hold admin role: %d, %v", roles, err)
	}
	if err := Verify(path); err != nil {
		t.Fatalf("verify migrated db: %v", err)
	}
}
