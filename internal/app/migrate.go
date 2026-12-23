package app

import (
	"crypto/aes"
	"crypto/cipher"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"blogfreely/internal/federation"
	"blogfreely/internal/model"
	"blogfreely/internal/security"
)

var hashtagRe = regexp.MustCompile(`(?:^|[\s(（\[【>])#([\p{L}\p{N}_-]{1,64})`)

// MigrateWriteFreely imports users, collections, posts and newsletter
// subscribers from a WriteFreely SQLite database. keysDir may point at the
// WriteFreely keys directory so encrypted e-mail addresses can be recovered;
// when empty, <db dir>/keys is tried.
func (a *App) MigrateWriteFreely(path, keysDir string, dryRun bool) error {
	src, err := openSource(path)
	if err != nil {
		return err
	}
	defer src.Close()

	if keysDir == "" {
		keysDir = filepath.Join(filepath.Dir(path), "keys")
	}
	emailKey, _ := os.ReadFile(filepath.Join(keysDir, "email.aes256"))

	// users
	rows, err := src.Query(`SELECT id, username, password, email, status FROM users ORDER BY id`)
	if err != nil {
		return fmt.Errorf("read users: %w", err)
	}
	type wfUser struct {
		id       int64
		username string
		password string
		email    []byte
		status   int
	}
	var users []wfUser
	for rows.Next() {
		var u wfUser
		var email sql.RawBytes
		if err := rows.Scan(&u.id, &u.username, &u.password, &email, &u.status); err != nil {
			rows.Close()
			return err
		}
		u.email = append([]byte(nil), email...)
		users = append(users, u)
	}
	rows.Close()

	lang := "zh-CN"
	for _, u := range users {
		if v := a.wfAttribute(src, u.id, "language"); v != "" {
			lang = v
			break
		}
	}

	userMap := map[int64]int64{}
	created, skipped := 0, 0
	for i, u := range users {
		username := sanitizeUsername(u.username)
		if username == "" {
			skipped++
			continue
		}
		email := strings.ToLower(strings.TrimSpace(decryptEmail(u.email, emailKey)))
		importedWithoutEmail := false
		if !validEmail(email) {
			email = fmt.Sprintf("%s@import.invalid", username)
			importedWithoutEmail = true
		}
		role := "author"
		if i == 0 {
			role = "admin"
		}
		status := "active"
		if u.status != 0 {
			status = "disabled"
		}
		if dryRun {
			note := ""
			if importedWithoutEmail {
				note = " (email unavailable, placeholder used)"
			}
			fmt.Printf("user %-20s -> %s (%s)%s\n", u.username, email, role, note)
			userMap[u.id] = -1
			created++
			continue
		}
		if existing, err := a.store.UserByUsername(username); err == nil {
			userMap[u.id] = existing.ID
			skipped++
			continue
		}
		if existing, err := a.store.UserByEmail(email); err == nil {
			userMap[u.id] = existing.ID
			skipped++
			continue
		}
		hash := u.password
		if !usablePasswordHash(hash) {
			var err error
			hash, err = randomPasswordHash()
			if err != nil {
				a.log.Warn("migrate user", "username", username, "err", err)
				skipped++
				continue
			}
			status = "disabled"
			a.log.Warn("imported user has no usable password hash; account disabled until an administrator resets it",
				"username", username)
		}
		nu := &model.User{Username: username, Email: email, PasswordHash: hash, DisplayName: username,
			Role: role, Status: status, Language: lang, EmailVerified: true,
			CreatedByAdmin: true}
		if err := a.initNewUserProfile(nu); err != nil {
			a.log.Warn("migrate user profile", "username", username, "err", err)
		}
		id, err := a.store.CreateUser(nu)
		if err != nil {
			a.log.Warn("migrate user", "username", username, "err", err)
			skipped++
			continue
		}
		userMap[u.id] = id
		created++
		if importedWithoutEmail {
			a.log.Warn("imported user has no recoverable e-mail; set one in the admin UI",
				"username", username)
		}
	}

	// collections (blogs)
	rows, err = src.Query(`SELECT id, COALESCE(alias,''), title, COALESCE(description,''),
		COALESCE(style_sheet,''), privacy, owner_id FROM collections ORDER BY id`)
	if err != nil {
		return fmt.Errorf("read collections: %w", err)
	}
	type wfCollection struct {
		id        int64
		alias     string
		title     string
		desc      string
		customCSS string
		privacy   int
		owner     int64
	}
	var collections []wfCollection
	for rows.Next() {
		var c wfCollection
		if err := rows.Scan(&c.id, &c.alias, &c.title, &c.desc, &c.customCSS, &c.privacy, &c.owner); err != nil {
			rows.Close()
			return err
		}
		collections = append(collections, c)
	}
	rows.Close()

	// ActivityPub keys, when present, preserve the actor identity.
	type actorKey struct{ pub, priv string }
	actorKeys := map[int64]actorKey{}
	if krows, err := src.Query(`SELECT collection_id, public_key, private_key FROM collectionkeys`); err == nil {
		for krows.Next() {
			var id int64
			var pub, priv []byte
			if err := krows.Scan(&id, &pub, &priv); err == nil {
				actorKeys[id] = actorKey{pub: string(pub), priv: string(priv)}
			}
		}
		krows.Close()
	}

	profileMap := map[int64]int64{}
	profilesCreated := 0
	updatedUsers := map[int64]bool{}
	for _, c := range collections {
		ownerID, ok := userMap[c.owner]
		if !ok {
			skipped++
			continue
		}
		alias := sanitizeUsername(c.alias)
		if alias == "" {
			alias = sanitizeUsername(c.title)
		}
		if alias == "" {
			alias = fmt.Sprintf("user-%d", ownerID)
		}
		if !aliasAvailable(alias) {
			alias = fmt.Sprintf("user-%d", ownerID)
		}
		profileMap[c.id] = ownerID
		if updatedUsers[ownerID] {
			continue
		}
		updatedUsers[ownerID] = true
		profilesCreated++
		if dryRun {
			fmt.Printf("profile %-20s -> /%s/ (%q)\n", c.alias, alias, c.title)
			continue
		}
		// Move the account to the collection alias when possible; if another
		// account already owns that username, keep the original username.
		if alias != "" {
			if existing, err := a.store.UserByUsername(alias); err != nil || existing.ID == ownerID {
				if _, err := a.store.DB().Exec(`UPDATE users SET username=? WHERE id=?`, alias, ownerID); err != nil {
					a.log.Warn("migrate profile username", "alias", alias, "err", err)
				}
			}
		}
		priv, pub := "", ""
		if a.cfg.Federation.Enabled {
			if k, ok := actorKeys[c.id]; ok && strings.Contains(k.priv, "PRIVATE KEY") && strings.Contains(k.pub, "PUBLIC KEY") {
				priv, pub = k.priv, k.pub
			} else if p, q, err := federation.GenerateKeyPair(); err == nil {
				priv, pub = p, q
			}
		}
		if _, err := a.store.DB().Exec(`UPDATE users SET display_name=?, description=?, custom_css=?,
			language=?, ap_enabled=?, ap_private_key=?, ap_public_key=?, updated_at=? WHERE id=?`,
			c.title, c.desc, c.customCSS, lang, boolString(a.cfg.Federation.Enabled), priv, pub, time.Now().UTC().Format(time.RFC3339), ownerID); err != nil {
			a.log.Warn("migrate profile", "owner", ownerID, "err", err)
			skipped++
		}
	}

	// Remote ActivityPub followers. Older databases may not have these
	// tables, so failure is non-fatal.
	followersImported := 0
	if frows, err := src.Query(`SELECT rf.collection_id, ru.actor_id, ru.inbox, COALESCE(ru.shared_inbox,'')
		FROM remotefollows rf JOIN remoteusers ru ON ru.id = rf.remote_user_id`); err == nil {
		for frows.Next() {
			var cid int64
			var actorID, inbox, shared string
			if err := frows.Scan(&cid, &actorID, &inbox, &shared); err != nil {
				continue
			}
			blogID, ok := profileMap[cid]
			if !ok || actorID == "" || inbox == "" {
				continue
			}
			if dryRun {
				fmt.Printf("follower %s -> profile %d\n", actorID, blogID)
				followersImported++
				continue
			}
			if err := a.store.SaveFollower(&model.Follower{BlogID: blogID, ActorID: actorID,
				Inbox: inbox, SharedInbox: shared}); err == nil {
				followersImported++
			}
		}
		frows.Close()
	}

	// posts
	rows, err = src.Query(`SELECT id, COALESCE(slug,''), title, content, privacy,
		collection_id, owner_id, created, updated, pinned_position FROM posts ORDER BY created`)
	if err != nil {
		return fmt.Errorf("read posts: %w", err)
	}
	postsCreated := 0
	for rows.Next() {
		var (
			oldID      string
			slug, ttl  string
			content    string
			privacy    int
			collection sql.NullInt64
			owner      sql.NullInt64
			created    sql.NullString
			updated    sql.NullString
			pinned     sql.NullInt64
		)
		if err := rows.Scan(&oldID, &slug, &ttl, &content, &privacy, &collection, &owner,
			&created, &updated, &pinned); err != nil {
			rows.Close()
			return err
		}
		if !collection.Valid || !owner.Valid {
			skipped++
			continue
		}
		profileID, ok := profileMap[collection.Int64]
		if !ok {
			skipped++
			continue
		}
		if slug == "" {
			slug = slugify(ttl)
		}
		if dryRun {
			fmt.Printf("post %-16s %q\n", oldID, ttl)
			postsCreated++
			continue
		}
		slug = a.uniqueSlug(profileID, slug, 0)
		html, text := a.md.Render(content)
		status := "published"
		if privacy >= 2 {
			status = "draft"
			if slug != "" {
				// keep draft out of public listings but preserve the slug
			}
		}
		p := &model.Post{BlogID: profileID, AuthorID: profileID, Slug: slug, Title: ttl,
			ContentMD: content, ContentHTML: html, ContentText: text, Status: status,
			Pinned: pinned.Valid, PublishedAt: parseWFTime(created.String),
			CreatedAt: parseOldTime(created.String), UpdatedAt: parseOldTime(updated.String)}
		if p.CreatedAt == "" {
			p.CreatedAt = p.PublishedAt
		}
		if status == "published" && p.PublishedAt == "" {
			p.PublishedAt = p.CreatedAt
		}
		newID, err := a.store.CreatePost(p)
		if err != nil {
			a.log.Warn("migrate post", "slug", slug, "err", err)
			skipped++
			continue
		}
		if tags := extractHashtags(content); len(tags) > 0 {
			_ = a.store.SetPostTags(newID, tags)
		}
		postsCreated++
	}
	rows.Close()

	// newsletter subscribers
	rows, err = src.Query(`SELECT collection_id, email, subscribed, confirmed FROM emailsubscribers
		WHERE email IS NOT NULL AND email <> ''`)
	if err != nil {
		// Older databases may lack the table.
		a.log.Warn("migrate subscribers skipped", "err", err)
	} else {
		subs := 0
		for rows.Next() {
			var cid int64
			var email, subscribed string
			var confirmed int
			if err := rows.Scan(&cid, &email, &subscribed, &confirmed); err != nil {
				break
			}
			if !validEmail(email) {
				continue
			}
			if dryRun {
				fmt.Printf("subscriber %s (%v)\n", email, confirmed == 1)
				subs++
				continue
			}
			status := "pending"
			confirmedAt := ""
			if confirmed == 1 {
				status = "confirmed"
				confirmedAt = parseOldTime(subscribed)
			}
			token, _ := security.RandomToken(32)
			_, _ = a.store.DB().Exec(`INSERT INTO subscribers(email,name,token_hash,status,created_at,confirmed_at)
				VALUES(?,?,?,?,?,?) ON CONFLICT(email) DO UPDATE SET status=excluded.status,
				confirmed_at=excluded.confirmed_at`,
				strings.ToLower(email), "", security.TokenHash(token), status,
				parseOldTime(subscribed), confirmedAt)
			subs++
		}
		rows.Close()
		postsCreated += 0
		if !dryRun {
			fmt.Printf("subscribers imported: %d\n", subs)
		}
	}

	fmt.Printf("WriteFreely import%s: users +%d, profiles +%d, posts +%d, followers +%d, skipped %d\n",
		dryLabel(dryRun), created, profilesCreated, postsCreated, followersImported, skipped)
	return nil
}

// MigrateArtalk imports users and comments from an Artalk SQLite database.
func (a *App) MigrateArtalk(path string, dryRun bool) error {
	src, err := openSource(path)
	if err != nil {
		return err
	}
	defer src.Close()

	rows, err := src.Query(`SELECT id, COALESCE(name,''), COALESCE(email,''), COALESCE(link,''),
		COALESCE(password,''), COALESCE(is_admin,0), COALESCE(deleted_at,'') FROM users ORDER BY id`)
	if err != nil {
		return fmt.Errorf("read Artalk users: %w", err)
	}
	type artalkUser struct {
		id      int64
		name    string
		email   string
		link    string
		pass    string
		isAdmin int
		deleted string
	}
	var ausers []artalkUser
	for rows.Next() {
		var u artalkUser
		if err := rows.Scan(&u.id, &u.name, &u.email, &u.link, &u.pass, &u.isAdmin, &u.deleted); err != nil {
			rows.Close()
			return err
		}
		ausers = append(ausers, u)
	}
	rows.Close()

	userMap := map[int64]int64{}
	created, skipped := 0, 0
	for _, u := range ausers {
		if u.deleted != "" {
			skipped++
			continue
		}
		email := strings.ToLower(strings.TrimSpace(u.email))
		if validEmail(email) {
			if existing, err := a.store.UserByEmail(email); err == nil {
				userMap[u.id] = existing.ID
				skipped++
				continue
			}
		}
		username := sanitizeUsername(u.name)
		if username == "" {
			username = fmt.Sprintf("artalk-%d", u.id)
		}
		for i := 2; i < 50; i++ {
			if _, err := a.store.UserByUsername(username); err != nil {
				break
			}
			username = fmt.Sprintf("%s-%d", sanitizeUsername(u.name), i)
		}
		if !validEmail(email) {
			email = fmt.Sprintf("%s@import.invalid", username)
		}
		role := "author"
		if u.isAdmin == 1 {
			role = "admin"
		}
		if dryRun {
			fmt.Printf("user %-20s -> %s (%s)\n", u.name, email, role)
			created++
			continue
		}
		hash := strings.TrimPrefix(u.pass, "(bcrypt)")
		status := "active"
		if !usablePasswordHash(hash) {
			var err error
			hash, err = randomPasswordHash()
			if err != nil {
				a.log.Warn("migrate Artalk user", "name", u.name, "err", err)
				skipped++
				continue
			}
			status = "disabled"
			a.log.Warn("imported Artalk user has no usable password hash; account disabled until an administrator resets it",
				"name", u.name)
		}
		nu := &model.User{Username: username, Email: email, PasswordHash: hash, DisplayName: u.name,
			Role: role, Status: status, Language: a.defaultLang(), EmailVerified: true,
			CreatedByAdmin: true}
		id, err := a.store.CreateUser(nu)
		if err != nil {
			a.log.Warn("migrate Artalk user", "name", u.name, "err", err)
			skipped++
			continue
		}
		userMap[u.id] = id
		created++
	}

	rows, err = src.Query(`SELECT c.id, COALESCE(c.content,''), COALESCE(c.page_key,''),
		COALESCE(c.user_id,0), COALESCE(c.rid,0), COALESCE(c.is_pending,0),
		COALESCE(c.deleted_at,''), COALESCE(c.created_at,''), COALESCE(c.updated_at,''),
		COALESCE(c.ip,''), COALESCE(c.ua,''), COALESCE(u.name,''), COALESCE(u.email,''), COALESCE(u.link,'')
		FROM comments c LEFT JOIN users u ON u.id=c.user_id ORDER BY c.created_at, c.id`)
	if err != nil {
		return fmt.Errorf("read Artalk comments: %w", err)
	}
	commentMap := map[int64]int64{}
	commentsCreated, commentsSkipped := 0, 0
	type pendingComment struct {
		oldID   int64
		postID  int64
		parent  int64
		name    string
		email   string
		link    string
		body    string
		status  string
		ip      string
		ua      string
		created string
		updated string
	}
	var pending []pendingComment
	for rows.Next() {
		var (
			c       pendingComment
			pageKey string
			userID  int64
			rid     int64
			isPend  int
			deleted string
			authorN string
			authorE string
			authorL string
		)
		if err := rows.Scan(&c.oldID, &c.body, &pageKey, &userID, &rid, &isPend,
			&deleted, &c.created, &c.updated, &c.ip, &c.ua,
			&authorN, &authorE, &authorL); err != nil {
			rows.Close()
			return err
		}
		if deleted != "" || strings.TrimSpace(c.body) == "" {
			commentsSkipped++
			continue
		}
		alias, slug := artalkPagePath(pageKey)
		if alias == "" || slug == "" {
			commentsSkipped++
			continue
		}
		post, err := a.store.PostBySlug(alias, slug)
		if err != nil {
			commentsSkipped++
			continue
		}
		c.postID = post.ID
		c.parent = rid
		c.name = authorN
		if c.name == "" {
			c.name = "Guest"
		}
		c.email = authorE
		c.link = authorL
		c.status = "approved"
		if isPend == 1 {
			c.status = "pending"
		}
		pending = append(pending, c)
	}
	rows.Close()

	for _, c := range pending {
		parent := int64(0)
		if c.parent > 0 {
			parent = commentMap[c.parent]
		}
		if dryRun {
			fmt.Printf("comment #%d on post %d\n", c.oldID, c.postID)
			commentsCreated++
			continue
		}
		cm := &model.Comment{PostID: c.postID, ParentID: parent, AuthorName: trim(c.name, 80),
			AuthorEmail: strings.ToLower(c.email), AuthorURL: c.link,
			Content: a.md.SanitizeHTML(c.body), Status: c.status, IP: c.ip,
			UserAgent: trim(c.ua, 300), CreatedAt: parseOldTime(c.created), UpdatedAt: parseOldTime(c.updated)}
		id, err := a.store.CreateComment(cm)
		if err != nil {
			a.log.Warn("migrate comment", "id", c.oldID, "err", err)
			commentsSkipped++
			continue
		}
		commentMap[c.oldID] = id
		commentsCreated++
	}

	fmt.Printf("Artalk import%s: users +%d, comments +%d, skipped %d/%d\n",
		dryLabel(dryRun), created, commentsCreated, skipped, commentsSkipped)
	return nil
}

func dryLabel(dry bool) string {
	if dry {
		return " (dry-run)"
	}
	return ""
}

func openSource(path string) (*sql.DB, error) {
	abs := path
	if u, err := url.Parse(path); err == nil && u.Scheme == "file" {
		abs = path
	}
	db, err := sql.Open("sqlite3", "file:"+strings.TrimPrefix(abs, "file:")+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		return nil, err
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("open source database: %w", err)
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func (a *App) wfAttribute(src *sql.DB, userID int64, name string) string {
	var v string
	_ = src.QueryRow(`SELECT value FROM userattributes WHERE user_id=? AND attribute=?`, userID, name).Scan(&v)
	return v
}

// decryptEmail decrypts a WriteFreely AES-GCM e-mail blob. When the value is
// plain text or the key is unavailable the raw value is returned.
func decryptEmail(raw, key []byte) string {
	if len(raw) == 0 {
		return ""
	}
	if len(key) == 32 {
		if block, err := aes.NewCipher(key); err == nil {
			if gcm, err := cipher.NewGCM(block); err == nil && len(raw) > gcm.NonceSize() {
				if pt, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil); err == nil {
					return string(pt)
				}
			}
		}
	}
	return string(raw)
}

// extractHashtags returns de-duplicated hashtags from Markdown content. It is
// intentionally simple: migration only needs the same tags the author typed.
func extractHashtags(body string) []string {
	matches := hashtagRe.FindAllStringSubmatch(body, -1)
	seen := map[string]bool{}
	var out []string
	for _, m := range matches {
		tag := strings.TrimSpace(m[1])
		key := strings.ToLower(tag)
		if tag == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, tag)
		if len(out) >= 50 {
			break
		}
	}
	return out
}

func sanitizeUsername(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
			lastDash = false
		case r == '-' || r == ' ' || r == '.':
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 32 {
		out = out[:32]
	}
	if len(out) < 2 {
		return ""
	}
	return out
}

// artalkPagePath extracts the blog alias and post slug from a page_key such
// as https://blog.example.com/blog/slug.
func artalkPagePath(pageKey string) (string, string) {
	u, err := url.Parse(pageKey)
	if err != nil {
		return "", ""
	}
	path := strings.Trim(u.Path, "/")
	if path == "" {
		path = strings.Trim(pageKey, "/")
	}
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		return "", ""
	}
	return parts[len(parts)-2], parts[len(parts)-1]
}

// parseOldTime normalises common SQLite/WriteFreely timestamp formats to
// RFC3339 UTC.
func parseOldTime(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Format(time.RFC3339)
		}
	}
	return ""
}

func parseWFTime(s string) string {
	return parseOldTime(s)
}

// usablePasswordHash reports whether hash is in a format VerifyPassword can
// check. Anything else cannot be used to authenticate the imported account.
func usablePasswordHash(hash string) bool {
	return strings.HasPrefix(hash, "$2") || strings.HasPrefix(hash, "$argon2")
}

// randomPasswordHash creates a password nobody knows, for accounts whose
// original password hash cannot be migrated. The account is disabled so the
// random value is never a usable login by itself.
func randomPasswordHash() (string, error) {
	token, err := security.RandomToken(32)
	if err != nil {
		return "", err
	}
	return security.HashPassword(token)
}
