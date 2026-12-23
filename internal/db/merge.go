package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// migrateAdmins moves legacy role=admin accounts into the separate admins
// account system. Their API tokens move to admin_tokens as well; the old
// site user row stays as an ordinary site account (role=author).
func migrateAdmins(database *sql.DB) (bool, error) {
	rows, err := database.Query(`SELECT id, username, password_hash, created_at, updated_at, last_login_at FROM users WHERE role='admin'`)
	if err != nil {
		return false, err
	}
	type legacyAdmin struct {
		id                   int64
		username, hash       string
		createdAt, updatedAt string
		lastLoginAt          string
	}
	var legacy []legacyAdmin
	for rows.Next() {
		var a legacyAdmin
		if err := rows.Scan(&a.id, &a.username, &a.hash, &a.createdAt, &a.updatedAt, &a.lastLoginAt); err != nil {
			rows.Close()
			return false, err
		}
		legacy = append(legacy, a)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, err
	}
	rows.Close()
	if len(legacy) == 0 {
		return false, nil
	}
	tx, err := database.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	for _, a := range legacy {
		if _, err := tx.Exec(`INSERT INTO admins(username,password_hash,created_at,updated_at,last_login_at)
			VALUES(?,?,?,?,?)
			ON CONFLICT(username) DO NOTHING`, a.username, a.hash, a.createdAt, a.updatedAt, a.lastLoginAt); err != nil {
			return false, err
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO admin_tokens(token_hash,admin_id,name,created_at,last_used_at,token_value)
			SELECT t.token_hash,a.id,t.name,t.created_at,t.last_used_at,t.token_value
			FROM api_tokens t JOIN admins a ON a.username=? WHERE t.user_id=?`, a.username, a.id); err != nil {
			return false, err
		}
		if _, err := tx.Exec(`DELETE FROM api_tokens WHERE user_id=?`, a.id); err != nil {
			return false, err
		}
	}
	if _, err := tx.Exec(`UPDATE users SET role='author' WHERE role='admin'`); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// legacySchema reports whether this database still uses the old separate
// users + blogs layout.
func legacySchema(database *sql.DB) (bool, error) {
	hasBlogs := false
	var n int
	if err := database.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='blogs'`).Scan(&n); err != nil {
		return false, err
	}
	hasBlogs = n > 0
	if !hasBlogs {
		return false, nil
	}
	var users int
	if err := database.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='users'`).Scan(&users); err != nil {
		return false, err
	}
	return users > 0, nil
}

// mergeLegacySchema folds each account's blog fields into its users row and
// rewrites posts, slug history, follows and ActivityPub tables to reference
// the merged account directly. Current production data is 1:1; when an old
// account owned several blogs, the blog matching the username is chosen.
func mergeLegacySchema(database *sql.DB) (bool, error) {
	old, err := legacySchema(database)
	if err != nil || !old {
		return false, err
	}
	ctx := context.Background()
	conn, err := database.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
		return false, err
	}
	defer func() { _, _ = conn.ExecContext(ctx, `PRAGMA foreign_keys=ON`) }()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	exec := func(stmts ...string) error {
		for _, q := range stmts {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return fmt.Errorf("%s: %w", strings.SplitN(strings.TrimSpace(q), "\n", 2)[0], err)
			}
		}
		return nil
	}

	if err := exec(
		`DROP TRIGGER IF EXISTS posts_ai`,
		`DROP TRIGGER IF EXISTS posts_ad`,
		`DROP TRIGGER IF EXISTS posts_au`,
		`DROP TABLE IF EXISTS posts_fts`,
		`DROP TABLE IF EXISTS follows`,
		`CREATE TABLE users_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			username TEXT NOT NULL UNIQUE COLLATE NOCASE,
			email TEXT NOT NULL UNIQUE COLLATE NOCASE,
			password_hash TEXT NOT NULL,
			display_name TEXT NOT NULL DEFAULT '',
			role TEXT NOT NULL DEFAULT 'author' CHECK (role IN ('admin','author')),
			status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','disabled')),
			language TEXT NOT NULL DEFAULT '',
			email_verified INTEGER NOT NULL DEFAULT 0,
			created_by_admin INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			last_login_at TEXT NOT NULL DEFAULT '',
			description TEXT NOT NULL DEFAULT '',
			theme TEXT NOT NULL DEFAULT 'default',
			custom_css TEXT NOT NULL DEFAULT '',
			ap_enabled INTEGER NOT NULL DEFAULT 1,
			ap_private_key TEXT NOT NULL DEFAULT '',
			ap_public_key TEXT NOT NULL DEFAULT '',
			comments_enabled INTEGER NOT NULL DEFAULT 1,
			comments_guest INTEGER NOT NULL DEFAULT 0,
			comments_moderation INTEGER NOT NULL DEFAULT 1
		)`,
		`INSERT INTO users_new (id,username,email,password_hash,display_name,role,status,language,
			email_verified,created_by_admin,created_at,updated_at,last_login_at,
			description,theme,custom_css,ap_enabled,ap_private_key,ap_public_key,
			comments_enabled,comments_guest,comments_moderation)
		SELECT u.id,u.username,u.email,u.password_hash,
			COALESCE(NULLIF(b.title,''),NULLIF(u.display_name,''),u.username),
			u.role,u.status,u.language,u.email_verified,u.created_by_admin,
			u.created_at,u.updated_at,u.last_login_at,
			COALESCE(b.description,''),COALESCE(NULLIF(b.theme,''),'default'),COALESCE(b.custom_css,''),
			COALESCE(b.ap_enabled,1),COALESCE(b.ap_private_key,''),COALESCE(b.ap_public_key,''),
			COALESCE(b.comments_enabled,1),COALESCE(b.comments_guest,0),COALESCE(b.comments_moderation,1)
		FROM users u LEFT JOIN blogs b ON b.id=COALESCE(
			(SELECT id FROM blogs WHERE owner_id=u.id AND alias=u.username ORDER BY id LIMIT 1),
			(SELECT id FROM blogs WHERE owner_id=u.id ORDER BY id LIMIT 1))`,
		`CREATE TABLE posts_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			author_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			slug TEXT NOT NULL,
			title TEXT NOT NULL,
			summary TEXT NOT NULL DEFAULT '',
			content_md TEXT NOT NULL DEFAULT '',
			content_html TEXT NOT NULL DEFAULT '',
			content_text TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'draft' CHECK (status IN ('draft','published')),
			pinned INTEGER NOT NULL DEFAULT 0,
			published_at TEXT NOT NULL DEFAULT '',
			scheduled_at TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			ap_id TEXT NOT NULL DEFAULT '',
			ap_delivered_at TEXT NOT NULL DEFAULT '',
			UNIQUE (author_id, slug)
		)`,
		`INSERT INTO posts_new (id,author_id,slug,title,summary,content_md,content_html,content_text,
			status,pinned,published_at,scheduled_at,created_at,updated_at,ap_id,ap_delivered_at)
		SELECT p.id,COALESCE(b.owner_id,p.author_id),p.slug,p.title,p.summary,p.content_md,p.content_html,
			p.content_text,p.status,p.pinned,p.published_at,p.scheduled_at,p.created_at,p.updated_at,
			p.ap_id,p.ap_delivered_at
		FROM posts p LEFT JOIN blogs b ON b.id=p.blog_id`,
		`CREATE TABLE post_slugs_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			post_id INTEGER NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
			slug TEXT NOT NULL,
			created_at TEXT NOT NULL,
			UNIQUE (user_id, slug)
		)`,
		`INSERT INTO post_slugs_new (id,user_id,post_id,slug,created_at)
		SELECT ps.id,COALESCE(b.owner_id,(SELECT author_id FROM posts WHERE id=ps.post_id)),
			ps.post_id,ps.slug,ps.created_at
		FROM post_slugs ps LEFT JOIN blogs b ON b.id=ps.blog_id`,
		`CREATE TABLE follows_new (
			follower_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			followee_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			created_at TEXT NOT NULL,
			PRIMARY KEY (follower_id, followee_id)
		)`,
		`INSERT OR IGNORE INTO follows_new (follower_id,followee_id,created_at)
		SELECT f.user_id,b.owner_id,f.created_at
		FROM blog_follows f JOIN blogs b ON b.id=f.blog_id
		WHERE f.user_id<>b.owner_id`,
		`CREATE TABLE ap_followers_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			actor_id TEXT NOT NULL,
			inbox TEXT NOT NULL,
			shared_inbox TEXT NOT NULL DEFAULT '',
			follow_id TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			UNIQUE (user_id, actor_id)
		)`,
		`INSERT OR IGNORE INTO ap_followers_new (id,user_id,actor_id,inbox,shared_inbox,follow_id,created_at)
		SELECT f.id,b.owner_id,f.actor_id,f.inbox,f.shared_inbox,f.follow_id,f.created_at
		FROM ap_followers f JOIN blogs b ON b.id=f.blog_id`,
		`CREATE TABLE ap_queue_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			inbox TEXT NOT NULL,
			activity TEXT NOT NULL,
			attempts INTEGER NOT NULL DEFAULT 0,
			next_at TEXT NOT NULL,
			last_error TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL
		)`,
		`INSERT INTO ap_queue_new (id,user_id,inbox,activity,attempts,next_at,last_error,created_at)
		SELECT q.id,b.owner_id,q.inbox,q.activity,q.attempts,q.next_at,q.last_error,q.created_at
		FROM ap_queue q JOIN blogs b ON b.id=q.blog_id`,
		`CREATE TABLE ap_inbox_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			activity_id TEXT NOT NULL DEFAULT '',
			actor_id TEXT NOT NULL DEFAULT '',
			type TEXT NOT NULL DEFAULT '',
			payload TEXT NOT NULL,
			created_at TEXT NOT NULL
		)`,
		`INSERT OR IGNORE INTO ap_inbox_new (id,user_id,activity_id,actor_id,type,payload,created_at)
		SELECT i.id,b.owner_id,i.activity_id,i.actor_id,i.type,i.payload,i.created_at
		FROM ap_inbox i JOIN blogs b ON b.id=i.blog_id`,
		`DROP TABLE ap_inbox`,
		`DROP TABLE ap_queue`,
		`DROP TABLE ap_followers`,
		`DROP TABLE blog_follows`,
		`DROP TABLE post_slugs`,
		`DROP TABLE posts`,
		`DROP TABLE blogs`,
		`DROP TABLE users`,
		`ALTER TABLE users_new RENAME TO users`,
		`ALTER TABLE posts_new RENAME TO posts`,
		`ALTER TABLE post_slugs_new RENAME TO post_slugs`,
		`ALTER TABLE follows_new RENAME TO follows`,
		`ALTER TABLE ap_followers_new RENAME TO ap_followers`,
		`ALTER TABLE ap_queue_new RENAME TO ap_queue`,
		`ALTER TABLE ap_inbox_new RENAME TO ap_inbox`,
	); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
