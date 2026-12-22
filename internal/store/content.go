package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"blogfreely/internal/model"
)

// ---------- blogs ----------

const blogCols = `b.id,b.owner_id,b.alias,b.title,b.description,b.theme,b.custom_css,b.language,
	b.ap_enabled,b.ap_private_key,b.ap_public_key,b.created_at,b.updated_at,
	b.comments_enabled,b.comments_guest,b.comments_moderation,
	COALESCE(NULLIF(u.display_name,''),u.username),u.email,
	(SELECT COUNT(*) FROM posts p WHERE p.blog_id=b.id AND p.status='published'),
	(SELECT COUNT(*) FROM blog_follows f WHERE f.blog_id=b.id)`

func scanBlog(sc scanner) (*model.Blog, error) {
	var b model.Blog
	var ap, ce, cg, cm int
	err := sc.Scan(&b.ID, &b.OwnerID, &b.Alias, &b.Title, &b.Description, &b.Theme,
		&b.CustomCSS, &b.Language, &ap, &b.APPrivateKey, &b.APPublicKey,
		&b.CreatedAt, &b.UpdatedAt, &ce, &cg, &cm,
		&b.OwnerName, &b.OwnerEmail, &b.PostCount, &b.Followers)
	if err != nil {
		return nil, err
	}
	b.APEnabled = ap == 1
	b.CommentsEnabled = ce == 1
	b.CommentsGuest = cg == 1
	b.CommentsModeration = cm == 1
	b.CommentsSet = true
	return &b, nil
}

func (s *Store) CreateBlog(b *model.Blog) (int64, error) {
	now := nowRFC()
	if b.Theme == "" {
		b.Theme = "default"
	}
	if !b.CommentsSet {
		b.CommentsEnabled = true
		b.CommentsGuest = false
		b.CommentsModeration = true
		b.CommentsSet = true
	}
	res, err := s.DB().Exec(`INSERT INTO blogs(owner_id,alias,title,description,theme,custom_css,
		language,ap_enabled,ap_private_key,ap_public_key,comments_enabled,comments_guest,
		comments_moderation,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		b.OwnerID, b.Alias, b.Title, b.Description, b.Theme, b.CustomCSS,
		b.Language, boolInt(b.APEnabled), b.APPrivateKey, b.APPublicKey,
		boolInt(b.CommentsEnabled), boolInt(b.CommentsGuest), boolInt(b.CommentsModeration),
		now, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) BlogByAlias(alias string) (*model.Blog, error) {
	return scanBlog(s.DB().QueryRow(`SELECT `+blogCols+` FROM blogs b JOIN users u ON u.id=b.owner_id WHERE b.alias=?`, alias))
}

func (s *Store) BlogByID(id int64) (*model.Blog, error) {
	return scanBlog(s.DB().QueryRow(`SELECT `+blogCols+` FROM blogs b JOIN users u ON u.id=b.owner_id WHERE b.id=?`, id))
}

func (s *Store) BlogsByOwner(ownerID int64) ([]*model.Blog, error) {
	rows, err := s.DB().Query(`SELECT `+blogCols+` FROM blogs b JOIN users u ON u.id=b.owner_id WHERE b.owner_id=? ORDER BY b.id`, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Blog
	for rows.Next() {
		b, err := scanBlog(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Store) ListBlogs() ([]*model.Blog, error) {
	rows, err := s.DB().Query(`SELECT ` + blogCols + ` FROM blogs b JOIN users u ON u.id=b.owner_id ORDER BY b.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Blog
	for rows.Next() {
		b, err := scanBlog(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Store) UpdateBlog(b *model.Blog) error {
	_, err := s.DB().Exec(`UPDATE blogs SET title=?, description=?, theme=?, custom_css=?,
		language=?, ap_enabled=?, comments_enabled=?, comments_guest=?, comments_moderation=?,
		updated_at=? WHERE id=?`,
		b.Title, b.Description, b.Theme, b.CustomCSS, b.Language, boolInt(b.APEnabled),
		boolInt(b.CommentsEnabled), boolInt(b.CommentsGuest), boolInt(b.CommentsModeration),
		nowRFC(), b.ID)
	return err
}

func (s *Store) SetBlogKeys(id int64, privatePEM, publicPEM string) error {
	_, err := s.DB().Exec(`UPDATE blogs SET ap_private_key=?, ap_public_key=?, updated_at=? WHERE id=?`,
		privatePEM, publicPEM, nowRFC(), id)
	return err
}

func (s *Store) SetBlogTheme(id int64, theme, css string) error {
	_, err := s.DB().Exec(`UPDATE blogs SET theme=?, custom_css=?, updated_at=? WHERE id=?`, theme, css, nowRFC(), id)
	return err
}

func (s *Store) DeleteBlog(id int64) error {
	_, err := s.DB().Exec(`DELETE FROM blogs WHERE id=?`, id)
	return err
}

// ---------- posts ----------

const postCols = `p.id,p.blog_id,p.author_id,p.slug,p.title,p.summary,p.content_md,p.content_html,
	p.content_text,p.status,p.pinned,p.published_at,p.scheduled_at,p.created_at,p.updated_at,p.ap_id,p.ap_delivered_at,
	b.alias,b.title,b.title,
	(SELECT COUNT(*) FROM comments c WHERE c.post_id=p.id AND c.status='approved')`

const postFrom = ` FROM posts p JOIN blogs b ON b.id=p.blog_id JOIN users u ON u.id=p.author_id `

func scanPost(sc scanner) (*model.Post, error) {
	var p model.Post
	var pinned int
	err := sc.Scan(&p.ID, &p.BlogID, &p.AuthorID, &p.Slug, &p.Title, &p.Summary,
		&p.ContentMD, &p.ContentHTML, &p.ContentText, &p.Status, &pinned,
		&p.PublishedAt, &p.ScheduledAt, &p.CreatedAt, &p.UpdatedAt, &p.APID, &p.APDeliveredAt,
		&p.BlogAlias, &p.BlogTitle, &p.AuthorName, &p.Comments)
	if err != nil {
		return nil, err
	}
	p.Pinned = pinned == 1
	return &p, nil
}

func (s *Store) CreatePost(p *model.Post) (int64, error) {
	now := nowRFC()
	if p.CreatedAt == "" {
		p.CreatedAt = now
	}
	p.UpdatedAt = now
	if p.Status == "published" && p.PublishedAt == "" {
		p.PublishedAt = now
	}
	tx, err := s.DB().Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT INTO posts(blog_id,author_id,slug,title,summary,content_md,
		content_html,content_text,status,pinned,published_at,scheduled_at,created_at,updated_at,ap_id)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		p.BlogID, p.AuthorID, p.Slug, p.Title, p.Summary, p.ContentMD, p.ContentHTML,
		p.ContentText, p.Status, boolInt(p.Pinned), p.PublishedAt, p.ScheduledAt,
		p.CreatedAt, p.UpdatedAt, p.APID)
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	// A new post owns its slug. Drop a historical redirect from a renamed
	// post so the live article wins over the old one.
	if _, err := tx.Exec(`DELETE FROM post_slugs WHERE blog_id=? AND slug=?`, p.BlogID, p.Slug); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	p.ID = id
	return id, nil
}

func (s *Store) UpdatePost(p *model.Post) error {
	now := nowRFC()
	if p.Status == "published" && p.PublishedAt == "" {
		p.PublishedAt = now
	}
	tx, err := s.DB().Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var oldSlug string
	var oldBlogID int64
	if err := tx.QueryRow(`SELECT slug, blog_id FROM posts WHERE id=?`, p.ID).Scan(&oldSlug, &oldBlogID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE posts SET blog_id=?,slug=?,title=?,summary=?,content_md=?,content_html=?,
		content_text=?,status=?,pinned=?,published_at=?,scheduled_at=?,updated_at=? WHERE id=?`,
		p.BlogID, p.Slug, p.Title, p.Summary, p.ContentMD, p.ContentHTML, p.ContentText,
		p.Status, boolInt(p.Pinned), p.PublishedAt, p.ScheduledAt, now, p.ID); err != nil {
		return err
	}
	if p.Slug != oldSlug || p.BlogID != oldBlogID {
		// The post now owns its new slug; an older redirect must not shadow
		// it. The previous URL keeps working through post_slugs.
		if _, err := tx.Exec(`DELETE FROM post_slugs WHERE blog_id=? AND slug=?`, p.BlogID, p.Slug); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO post_slugs(blog_id,post_id,slug,created_at) VALUES(?,?,?,?)
			ON CONFLICT(blog_id,slug) DO UPDATE SET post_id=excluded.post_id, created_at=excluded.created_at`,
			oldBlogID, p.ID, oldSlug, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DueScheduledPosts returns drafts whose scheduled publication time has
// passed. The scheduler publishes them one by one.
func (s *Store) DueScheduledPosts(now string, limit int) ([]*model.Post, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := s.DB().Query(`SELECT `+postCols+postFrom+`
		WHERE p.status='draft' AND p.scheduled_at<>'' AND p.scheduled_at<=?
		ORDER BY p.scheduled_at LIMIT ?`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Post
	for rows.Next() {
		p, err := scanPost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// PublishScheduledPost marks a scheduled draft as published. It deliberately
// repeats the due-time condition so two workers cannot publish one post twice.
func (s *Store) PublishScheduledPost(id int64, now string) (bool, error) {
	res, err := s.DB().Exec(`UPDATE posts SET status='published', published_at=?, scheduled_at='', updated_at=?
		WHERE id=? AND status='draft' AND scheduled_at<>'' AND scheduled_at<=?`,
		now, now, id, now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *Store) PostBySlug(blogAlias, slug string) (*model.Post, error) {
	return scanPost(s.DB().QueryRow(`SELECT `+postCols+postFrom+` WHERE b.alias=? AND p.slug=?`, blogAlias, slug))
}

// PostByOldSlug resolves a slug that a post used before it was renamed. The
// returned post is the live article, so callers can redirect to its current
// URL. Current slugs always win because PostBySlug is checked first.
func (s *Store) PostByOldSlug(blogAlias, slug string) (*model.Post, error) {
	return scanPost(s.DB().QueryRow(`SELECT `+postCols+postFrom+`
		JOIN post_slugs ps ON ps.post_id=p.id
		JOIN blogs pb ON pb.id=ps.blog_id
		WHERE pb.alias=? AND ps.slug=? LIMIT 1`, blogAlias, slug))
}

func (s *Store) PostByID(id int64) (*model.Post, error) {
	return scanPost(s.DB().QueryRow(`SELECT `+postCols+postFrom+` WHERE p.id=?`, id))
}

// SlugExists reports whether a slug is already used in a blog.
func (s *Store) SlugExists(blogID int64, slug string, excludeID int64) bool {
	var n int
	err := s.DB().QueryRow(`SELECT COUNT(*) FROM posts WHERE blog_id=? AND slug=? AND id<>?`,
		blogID, slug, excludeID).Scan(&n)
	return err == nil && n > 0
}

func (s *Store) PostByAPID(apID string) (*model.Post, error) {
	return scanPost(s.DB().QueryRow(`SELECT `+postCols+postFrom+` WHERE p.ap_id=?`, apID))
}

func (s *Store) SetPostAPID(id int64, apID string) error {
	_, err := s.DB().Exec(`UPDATE posts SET ap_id=? WHERE id=?`, apID, id)
	return err
}

func (s *Store) MarkPostDelivered(id int64) error {
	_, err := s.DB().Exec(`UPDATE posts SET ap_delivered_at=? WHERE id=?`, nowRFC(), id)
	return err
}

func (s *Store) DeletePost(id int64) error {
	_, err := s.DB().Exec(`DELETE FROM posts WHERE id=?`, id)
	return err
}

func pageArgs(offset, limit int) (int, int) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}
	return offset, limit
}

// ListPosts returns posts filtered by blog (0 = all), status ("" = all) and
// author (0 = all), newest first. Tags are attached in a second query.
func (s *Store) ListPosts(blogID int64, status string, authorID int64, offset, limit int) ([]*model.Post, error) {
	offset, limit = pageArgs(offset, limit)
	var where []string
	var args []any
	if blogID > 0 {
		where = append(where, "p.blog_id=?")
		args = append(args, blogID)
	}
	if status != "" {
		where = append(where, "p.status=?")
		args = append(args, status)
	}
	if authorID > 0 {
		where = append(where, "p.author_id=?")
		args = append(args, authorID)
	}
	cond := "1=1"
	if len(where) > 0 {
		cond = strings.Join(where, " AND ")
	}
	q := `SELECT ` + postCols + postFrom + ` WHERE ` + cond +
		` ORDER BY p.pinned DESC, COALESCE(NULLIF(p.published_at,''),p.created_at) DESC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)
	rows, err := s.DB().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Post
	for rows.Next() {
		p, err := scanPost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.attachTags(out); err != nil {
		return nil, err
	}
	return out, nil
}

// CountPostsByAuthorSince counts posts an author created after the given
// time. Drafts count too: the quota limits writing, not publishing.
func (s *Store) CountPostsByAuthorSince(authorID int64, since string) (int, error) {
	var n int
	err := s.DB().QueryRow(`SELECT COUNT(*) FROM posts WHERE author_id=? AND created_at>=?`,
		authorID, since).Scan(&n)
	return n, err
}

func (s *Store) CountPosts(blogID int64, status string, authorID int64) (int, error) {
	var where []string
	var args []any
	if blogID > 0 {
		where = append(where, "blog_id=?")
		args = append(args, blogID)
	}
	if status != "" {
		where = append(where, "status=?")
		args = append(args, status)
	}
	if authorID > 0 {
		where = append(where, "author_id=?")
		args = append(args, authorID)
	}
	cond := "1=1"
	if len(where) > 0 {
		cond = strings.Join(where, " AND ")
	}
	var n int
	err := s.DB().QueryRow(`SELECT COUNT(*) FROM posts WHERE `+cond, args...).Scan(&n)
	return n, err
}

func (s *Store) CountBlogs() (int, error) {
	var n int
	err := s.DB().QueryRow(`SELECT COUNT(*) FROM blogs`).Scan(&n)
	return n, err
}

// HotPosts returns published posts with the most approved comments, newest
// first as a tie-breaker. It powers the "trending" section on the home page.
func (s *Store) HotPosts(limit int) ([]*model.Post, error) {
	if limit <= 0 || limit > 50 {
		limit = 6
	}
	rows, err := s.DB().Query(`SELECT `+postCols+postFrom+`
		WHERE p.status='published'
		ORDER BY (SELECT COUNT(*) FROM comments c WHERE c.post_id=p.id AND c.status='approved') DESC,
			COALESCE(NULLIF(p.published_at,''),p.created_at) DESC
		LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Post
	for rows.Next() {
		p, err := scanPost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.attachTags(out); err != nil {
		return nil, err
	}
	return out, nil
}

// RandomPosts returns a random sample of published posts.
func (s *Store) RandomPosts(limit int) ([]*model.Post, error) {
	if limit <= 0 || limit > 50 {
		limit = 6
	}
	rows, err := s.DB().Query(`SELECT `+postCols+postFrom+`
		WHERE p.status='published' ORDER BY RANDOM() LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Post
	for rows.Next() {
		p, err := scanPost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.attachTags(out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListFollowedPosts returns the newest posts from blogs the user follows.
func (s *Store) ListFollowedPosts(userID int64, offset, limit int) ([]*model.Post, error) {
	offset, limit = pageArgs(offset, limit)
	rows, err := s.DB().Query(`SELECT `+postCols+postFrom+`
		JOIN blog_follows bf ON bf.blog_id=p.blog_id AND bf.user_id=?
		WHERE p.status='published'
		ORDER BY COALESCE(NULLIF(p.published_at,''),p.created_at) DESC LIMIT ? OFFSET ?`,
		userID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Post
	for rows.Next() {
		p, err := scanPost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.attachTags(out); err != nil {
		return nil, err
	}
	return out, nil
}

// CountFollowedPosts counts posts from blogs the user follows.
func (s *Store) CountFollowedPosts(userID int64) (int, error) {
	var n int
	err := s.DB().QueryRow(`SELECT COUNT(*) FROM posts p
		JOIN blog_follows bf ON bf.blog_id=p.blog_id AND bf.user_id=?
		WHERE p.status='published'`, userID).Scan(&n)
	return n, err
}

func (s *Store) PublishedYears() ([]map[string]any, error) {
	return s.publishedYears(0)
}

// PublishedYearsForBlog returns the archive year counts for one blog.
func (s *Store) PublishedYearsForBlog(blogID int64) ([]map[string]any, error) {
	return s.publishedYears(blogID)
}

func (s *Store) publishedYears(blogID int64) ([]map[string]any, error) {
	q := `SELECT substr(published_at,1,4) AS y, COUNT(*) FROM posts
		WHERE status='published' AND published_at<>''`
	var args []any
	if blogID > 0 {
		q += ` AND blog_id=?`
		args = append(args, blogID)
	}
	q += ` GROUP BY y ORDER BY y DESC`
	rows, err := s.DB().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var y string
		var n int
		if err := rows.Scan(&y, &n); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"year": y, "count": n})
	}
	return out, rows.Err()
}

// ---------- tags ----------

func TagSlug(name string) string {
	var b strings.Builder
	last := true
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			last = false
		default:
			if !last {
				b.WriteByte('-')
				last = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

func normalizeTags(names []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if len([]rune(n)) > 40 {
			n = string([]rune(n)[:40])
		}
		key := strings.ToLower(n)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, n)
	}
	return out
}

// SetPostTags replaces a post's tags, creating missing tag rows.
func (s *Store) SetPostTags(postID int64, names []string) error {
	names = normalizeTags(names)
	tx, err := s.DB().Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM post_tags WHERE post_id=?`, postID); err != nil {
		return err
	}
	for _, name := range names {
		slug := TagSlug(name)
		if slug == "" {
			continue
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO tags(name,slug) VALUES(?,?)`, name, slug); err != nil {
			return err
		}
		var tagID int64
		err := tx.QueryRow(`SELECT id FROM tags WHERE name=?`, name).Scan(&tagID)
		if errors.Is(err, sql.ErrNoRows) {
			// The slug is already owned by a different display name. Keep
			// both tags by giving this one a unique slug.
			if _, err := tx.Exec(`INSERT OR IGNORE INTO tags(name,slug) VALUES(?,?)`,
				name, slug+"-"+strconv.FormatInt(postID, 10)); err != nil {
				return err
			}
			err = tx.QueryRow(`SELECT id FROM tags WHERE name=?`, name).Scan(&tagID)
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO post_tags(post_id,tag_id) VALUES(?,?)`, postID, tagID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) TagsForPost(postID int64) ([]string, error) {
	rows, err := s.DB().Query(`SELECT t.name FROM tags t JOIN post_tags pt ON pt.tag_id=t.id
		WHERE pt.post_id=? ORDER BY t.name`, postID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Store) attachTags(posts []*model.Post) error {
	if len(posts) == 0 {
		return nil
	}
	ids := make([]any, 0, len(posts))
	ph := make([]string, 0, len(posts))
	for _, p := range posts {
		ids = append(ids, p.ID)
		ph = append(ph, "?")
	}
	q := `SELECT pt.post_id, t.name FROM post_tags pt JOIN tags t ON t.id=pt.tag_id
		WHERE pt.post_id IN (` + strings.Join(ph, ",") + `) ORDER BY t.name`
	rows, err := s.DB().Query(q, ids...)
	if err != nil {
		return err
	}
	defer rows.Close()
	byID := map[int64][]string{}
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return err
		}
		byID[id] = append(byID[id], name)
	}
	for _, p := range posts {
		p.Tags = byID[p.ID]
	}
	return rows.Err()
}

func (s *Store) ListTags(limit int) ([]map[string]any, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.DB().Query(`SELECT t.name, t.slug, COUNT(pt.post_id)
		FROM tags t JOIN post_tags pt ON pt.tag_id=t.id JOIN posts p ON p.id=pt.post_id
		WHERE p.status='published' GROUP BY t.id ORDER BY COUNT(pt.post_id) DESC, t.name LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var name, slug string
		var n int
		if err := rows.Scan(&name, &slug, &n); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"name": name, "slug": slug, "count": n})
	}
	return out, rows.Err()
}

func (s *Store) PostsByTag(blogID int64, tagSlug string, offset, limit int) ([]*model.Post, error) {
	offset, limit = pageArgs(offset, limit)
	args := []any{tagSlug}
	cond := ""
	if blogID > 0 {
		cond = " AND p.blog_id=?"
		args = append(args, blogID)
	}
	args = append(args, limit, offset)
	rows, err := s.DB().Query(`SELECT `+postCols+postFrom+`
		JOIN post_tags pt ON pt.post_id=p.id JOIN tags t ON t.id=pt.tag_id
		WHERE t.slug=? AND p.status='published'`+cond+`
		ORDER BY p.published_at DESC LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Post
	for rows.Next() {
		p, err := scanPost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.attachTags(out); err != nil {
		return nil, err
	}
	return out, nil
}

// RelatedPosts returns published posts in the same blog that share tags with
// postID, most shared tags first, so article pages link to sibling content.
func (s *Store) RelatedPosts(blogID, postID int64, limit int) ([]*model.Post, error) {
	if limit <= 0 || limit > 10 {
		limit = 4
	}
	rows, err := s.DB().Query(`SELECT `+postCols+postFrom+`
		JOIN post_tags pt ON pt.post_id=p.id
		JOIN tags t ON t.id=pt.tag_id
		WHERE p.blog_id=? AND p.status='published' AND p.id<>?
			AND t.id IN (SELECT tag_id FROM post_tags WHERE post_id=?)
		GROUP BY p.id
		ORDER BY COUNT(DISTINCT t.id) DESC,
			COALESCE(NULLIF(p.published_at,''),p.created_at) DESC, p.id DESC
		LIMIT ?`, blogID, postID, postID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Post
	for rows.Next() {
		p, err := scanPost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.attachTags(out); err != nil {
		return nil, err
	}
	return out, nil
}

// AdjacentPosts returns the published neighbours of a post in its blog:
// older is the previous post, newer the next one. Missing neighbours are nil.
func (s *Store) AdjacentPosts(blogID int64, publishedAt string, id int64) (older, newer *model.Post, err error) {
	const key = `COALESCE(NULLIF(p.published_at,''),p.created_at)`
	scan := func(q string, args ...any) (*model.Post, error) {
		p, err := scanPost(s.DB().QueryRow(q, args...))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return p, err
	}
	older, err = scan(`SELECT `+postCols+postFrom+`
		WHERE p.blog_id=? AND p.status='published' AND p.id<>?
			AND (`+key+` < ? OR (`+key+` = ? AND p.id < ?))
		ORDER BY `+key+` DESC, p.id DESC LIMIT 1`, blogID, id, publishedAt, publishedAt, id)
	if err != nil {
		return nil, nil, err
	}
	newer, err = scan(`SELECT `+postCols+postFrom+`
		WHERE p.blog_id=? AND p.status='published' AND p.id<>?
			AND (`+key+` > ? OR (`+key+` = ? AND p.id > ?))
		ORDER BY `+key+` ASC, p.id ASC LIMIT 1`, blogID, id, publishedAt, publishedAt, id)
	if err != nil {
		return nil, nil, err
	}
	return older, newer, nil
}

func (s *Store) CountPostsByTag(blogID int64, tagSlug string) (int, error) {
	var n int
	args := []any{tagSlug}
	cond := ""
	if blogID > 0 {
		cond = " AND p.blog_id=?"
		args = append(args, blogID)
	}
	err := s.DB().QueryRow(`SELECT COUNT(*) FROM posts p JOIN post_tags pt ON pt.post_id=p.id
		JOIN tags t ON t.id=pt.tag_id WHERE t.slug=? AND p.status='published'`+cond, args...).Scan(&n)
	return n, err
}

// ---------- search ----------

// SearchResult is a post plus a highlighted excerpt.
type SearchResult struct {
	Post    *model.Post
	Snippet string
}

const (
	ftsSnippet = `snippet(posts_fts, 2, char(1), char(2), '…', 28)`

	// SearchMaxQueryRunes bounds the work a single search request can ask
	// SQLite to do. Anything longer is truncated by NormalizeSearchQuery.
	SearchMaxQueryRunes = 200
	searchMaxTerms      = 8
)

// NormalizeSearchQuery trims, collapses whitespace and caps both the number of
// terms and the total length. Results and counts must use the same normalized
// string so pagination does not skip or repeat matches.
func NormalizeSearchQuery(q string) string {
	q = strings.TrimSpace(q)
	if q == "" {
		return ""
	}
	terms := strings.Fields(q)
	if len(terms) > searchMaxTerms {
		terms = terms[:searchMaxTerms]
	}
	q = strings.Join(terms, " ")
	if r := []rune(q); len(r) > SearchMaxQueryRunes {
		q = strings.TrimSpace(string(r[:SearchMaxQueryRunes]))
	}
	return q
}

// Search uses FTS5 trigram matching for queries of three or more characters
// and falls back to LIKE for one/two-character CJK queries, which trigram
// cannot index.
func (s *Store) Search(q string, limit int) ([]SearchResult, error) {
	out, _, err := s.SearchPage(q, 0, limit, 0)
	return out, err
}

// SearchBlog runs the same search restricted to a single blog.
func (s *Store) SearchBlog(q string, blogID int64, limit int) ([]SearchResult, error) {
	out, _, err := s.SearchPage(q, blogID, limit, 0)
	return out, err
}

// SearchPage returns one page of matches together with the total number of
// matches, so handlers can render pagination without a second query.
func (s *Store) SearchPage(q string, blogID int64, limit, offset int) ([]SearchResult, int, error) {
	q = NormalizeSearchQuery(q)
	if q == "" {
		return nil, 0, nil
	}
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}
	blogCond := ""
	if blogID > 0 {
		blogCond = " AND p.blog_id=?"
	}
	tokens := strings.Fields(q)
	useFTS := true
	for _, t := range tokens {
		if utf8.RuneCountInString(t) < 3 {
			useFTS = false
			break
		}
	}
	if useFTS {
		phrases := make([]string, 0, len(tokens))
		for _, t := range tokens {
			phrases = append(phrases, `"`+strings.ReplaceAll(t, `"`, `""`)+`"`)
		}
		match := strings.Join(phrases, " AND ")
		if total, err := s.countFTS(match, blogID); err == nil {
			out, err := s.selectFTS(match, blogID, blogCond, limit, offset)
			if err == nil {
				return out, total, nil
			}
		}
		// Fall through to LIKE on FTS syntax or schema errors.
	}

	like := "%" + escapeLike(q) + "%"
	total, err := s.countLike(like, blogID)
	if err != nil {
		return nil, 0, err
	}
	out, err := s.selectLike(q, like, blogID, blogCond, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

func (s *Store) countFTS(match string, blogID int64) (int, error) {
	args := []any{match}
	cond := ""
	if blogID > 0 {
		cond = " AND p.blog_id=?"
		args = append(args, blogID)
	}
	var n int
	err := s.DB().QueryRow(`SELECT COUNT(*) FROM posts_fts
		JOIN posts p ON p.id=posts_fts.rowid
		WHERE posts_fts MATCH ? AND p.status='published'`+cond, args...).Scan(&n)
	return n, err
}

func (s *Store) selectFTS(match string, blogID int64, blogCond string, limit, offset int) ([]SearchResult, error) {
	args := []any{match}
	if blogID > 0 {
		args = append(args, blogID)
	}
	args = append(args, limit, offset)
	rows, err := s.DB().Query(`SELECT `+postCols+`,`+ftsSnippet+postFrom+`
		JOIN posts_fts ON posts_fts.rowid=p.id
		WHERE posts_fts MATCH ? AND p.status='published'`+blogCond+`
		ORDER BY bm25(posts_fts, 8.0, 3.0, 1.0) LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SearchResult
	for rows.Next() {
		var p model.Post
		var pinned int
		var snip string
		err := rows.Scan(&p.ID, &p.BlogID, &p.AuthorID, &p.Slug, &p.Title, &p.Summary,
			&p.ContentMD, &p.ContentHTML, &p.ContentText, &p.Status, &pinned,
			&p.PublishedAt, &p.ScheduledAt, &p.CreatedAt, &p.UpdatedAt, &p.APID, &p.APDeliveredAt,
			&p.BlogAlias, &p.BlogTitle, &p.AuthorName, &p.Comments, &snip)
		if err != nil {
			return nil, err
		}
		p.Pinned = pinned == 1
		out = append(out, SearchResult{Post: &p, Snippet: snip})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	posts := make([]*model.Post, len(out))
	for i := range out {
		posts[i] = out[i].Post
	}
	_ = s.attachTags(posts)
	return out, nil
}

func (s *Store) countLike(like string, blogID int64) (int, error) {
	args := []any{like, like}
	cond := ""
	if blogID > 0 {
		cond = " AND p.blog_id=?"
		args = append(args, blogID)
	}
	var n int
	err := s.DB().QueryRow(`SELECT COUNT(*) FROM posts p
		WHERE p.status='published' AND (p.title LIKE ? ESCAPE '\' OR p.content_text LIKE ? ESCAPE '\')`+cond,
		args...).Scan(&n)
	return n, err
}

func (s *Store) selectLike(q, like string, blogID int64, blogCond string, limit, offset int) ([]SearchResult, error) {
	args := []any{like, like}
	if blogID > 0 {
		args = append(args, blogID)
	}
	args = append(args, limit, offset)
	rows, err := s.DB().Query(`SELECT `+postCols+postFrom+`
		WHERE p.status='published' AND (p.title LIKE ? ESCAPE '\' OR p.content_text LIKE ? ESCAPE '\')`+blogCond+`
		ORDER BY p.published_at DESC LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SearchResult
	for rows.Next() {
		p, err := scanPost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, SearchResult{Post: p, Snippet: matchSnippet(p.ContentText, q, 180)})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	posts := make([]*model.Post, len(out))
	for i := range out {
		posts[i] = out[i].Post
	}
	_ = s.attachTags(posts)
	return out, nil
}

func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

func matchSnippet(text, q string, n int) string {
	lower := strings.ToLower(text)
	idx := strings.Index(lower, strings.ToLower(q))
	if idx < 0 {
		return excerpt(text, n)
	}
	start := idx - n/3
	if start < 0 {
		start = 0
	}
	// Byte index may fall inside a UTF-8 sequence; step forward.
	for start < len(text) && (text[start]&0xC0) == 0x80 {
		start++
	}
	end := start + n
	if end > len(text) {
		end = len(text)
	}
	for end < len(text) && (text[end]&0xC0) == 0x80 {
		end++
	}
	pre := ""
	if start > 0 {
		pre = "…"
	}
	post := ""
	if end < len(text) {
		post = "…"
	}
	return pre + text[start:end] + post
}

func excerpt(text string, n int) string {
	r := []rune(strings.Join(strings.Fields(text), " "))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}

// ---------- comments ----------

const commentCols = `c.id,c.post_id,COALESCE(c.parent_id,0),COALESCE(c.user_id,0),
	c.author_name,c.author_email,c.author_url,c.content,c.status,c.ip,c.user_agent,
	c.ap_id,c.created_at,c.updated_at`

func scanComment(sc scanner) (*model.Comment, error) {
	var c model.Comment
	err := sc.Scan(&c.ID, &c.PostID, &c.ParentID, &c.UserID, &c.AuthorName,
		&c.AuthorEmail, &c.AuthorURL, &c.Content, &c.Status, &c.IP, &c.UserAgent,
		&c.APID, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *Store) CreateComment(c *model.Comment) (int64, error) {
	now := nowRFC()
	if c.CreatedAt == "" {
		c.CreatedAt = now
	}
	if c.UpdatedAt == "" {
		c.UpdatedAt = c.CreatedAt
	}
	var parent any
	if c.ParentID > 0 {
		parent = c.ParentID
	}
	var user any
	if c.UserID > 0 {
		user = c.UserID
	}
	res, err := s.DB().Exec(`INSERT INTO comments(post_id,parent_id,user_id,author_name,author_email,
		author_url,content,status,ip,user_agent,ap_id,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		c.PostID, parent, user, c.AuthorName, c.AuthorEmail, c.AuthorURL, c.Content,
		c.Status, c.IP, c.UserAgent, c.APID, c.CreatedAt, c.UpdatedAt)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// DuplicateComment reports whether the same address already submitted the
// same comment body on a post within the given window.
func (s *Store) DuplicateComment(postID int64, ip, content, since string) (bool, error) {
	var n int
	err := s.DB().QueryRow(`SELECT COUNT(*) FROM comments
		WHERE post_id=? AND ip=? AND content=? AND created_at>=?`,
		postID, ip, content, since).Scan(&n)
	return n > 0, err
}

func (s *Store) CommentByID(id int64) (*model.Comment, error) {
	return scanComment(s.DB().QueryRow(`SELECT `+commentCols+` FROM comments c WHERE c.id=?`, id))
}

func (s *Store) CommentByAPID(apID string) (*model.Comment, error) {
	return scanComment(s.DB().QueryRow(`SELECT `+commentCols+` FROM comments c WHERE c.ap_id=?`, apID))
}

func (s *Store) ApprovedCommentsForPost(postID int64) ([]*model.Comment, error) {
	rows, err := s.DB().Query(`SELECT `+commentCols+` FROM comments c
		WHERE c.post_id=? AND c.status='approved' ORDER BY c.created_at ASC`, postID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Comment
	for rows.Next() {
		c, err := scanComment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) ListComments(status string, offset, limit int) ([]*model.Comment, error) {
	offset, limit = pageArgs(offset, limit)
	where := "1=1"
	var args []any
	if status != "" {
		where = "c.status=?"
		args = append(args, status)
	}
	args = append(args, limit, offset)
	rows, err := s.DB().Query(`SELECT `+commentCols+`,p.title,p.slug,p.published_at,p.created_at,b.alias
		FROM comments c JOIN posts p ON p.id=c.post_id JOIN blogs b ON b.id=p.blog_id
		WHERE `+where+` ORDER BY c.created_at DESC LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Comment
	for rows.Next() {
		var c model.Comment
		err := rows.Scan(&c.ID, &c.PostID, &c.ParentID, &c.UserID, &c.AuthorName,
			&c.AuthorEmail, &c.AuthorURL, &c.Content, &c.Status, &c.IP, &c.UserAgent,
			&c.APID, &c.CreatedAt, &c.UpdatedAt, &c.PostTitle, &c.PostSlug, &c.PostPublishedAt, &c.PostCreatedAt, &c.BlogAlias)
		if err != nil {
			return nil, err
		}
		out = append(out, &c)
	}
	return out, rows.Err()
}

func (s *Store) CountComments(status string) (int, error) {
	q := `SELECT COUNT(*) FROM comments`
	var args []any
	if status != "" {
		q += ` WHERE status=?`
		args = append(args, status)
	}
	var n int
	err := s.DB().QueryRow(q, args...).Scan(&n)
	return n, err
}

// ListCommentsByAuthor lists comments left on posts written by authorID.
func (s *Store) ListCommentsByAuthor(authorID int64, status string, offset, limit int) ([]*model.Comment, error) {
	offset, limit = pageArgs(offset, limit)
	where := "p.author_id=?"
	args := []any{authorID}
	if status != "" {
		where += " AND c.status=?"
		args = append(args, status)
	}
	args = append(args, limit, offset)
	rows, err := s.DB().Query(`SELECT `+commentCols+`,p.title,p.slug,p.published_at,p.created_at,b.alias
		FROM comments c JOIN posts p ON p.id=c.post_id JOIN blogs b ON b.id=p.blog_id
		WHERE `+where+` ORDER BY c.created_at DESC LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Comment
	for rows.Next() {
		var c model.Comment
		err := rows.Scan(&c.ID, &c.PostID, &c.ParentID, &c.UserID, &c.AuthorName,
			&c.AuthorEmail, &c.AuthorURL, &c.Content, &c.Status, &c.IP, &c.UserAgent,
			&c.APID, &c.CreatedAt, &c.UpdatedAt, &c.PostTitle, &c.PostSlug, &c.PostPublishedAt, &c.PostCreatedAt, &c.BlogAlias)
		if err != nil {
			return nil, err
		}
		out = append(out, &c)
	}
	return out, rows.Err()
}

// CountCommentsByAuthor counts comments left on posts written by authorID.
func (s *Store) CountCommentsByAuthor(authorID int64, status string) (int, error) {
	q := `SELECT COUNT(*) FROM comments c JOIN posts p ON p.id=c.post_id WHERE p.author_id=?`
	args := []any{authorID}
	if status != "" {
		q += ` AND c.status=?`
		args = append(args, status)
	}
	var n int
	err := s.DB().QueryRow(q, args...).Scan(&n)
	return n, err
}

func (s *Store) SetCommentStatus(id int64, status string) error {
	_, err := s.DB().Exec(`UPDATE comments SET status=?, updated_at=? WHERE id=?`, status, nowRFC(), id)
	return err
}

func (s *Store) DeleteComment(id int64) error {
	_, err := s.DB().Exec(`DELETE FROM comments WHERE id=?`, id)
	return err
}

func (s *Store) RecentComments(limit int) ([]*model.Comment, error) {
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	rows, err := s.DB().Query(`SELECT `+commentCols+`,p.title,p.slug,p.published_at,p.created_at,b.alias
		FROM comments c JOIN posts p ON p.id=c.post_id JOIN blogs b ON b.id=p.blog_id
		WHERE c.status='approved' ORDER BY c.created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Comment
	for rows.Next() {
		var c model.Comment
		err := rows.Scan(&c.ID, &c.PostID, &c.ParentID, &c.UserID, &c.AuthorName,
			&c.AuthorEmail, &c.AuthorURL, &c.Content, &c.Status, &c.IP, &c.UserAgent,
			&c.APID, &c.CreatedAt, &c.UpdatedAt, &c.PostTitle, &c.PostSlug, &c.PostPublishedAt, &c.PostCreatedAt, &c.BlogAlias)
		if err != nil {
			return nil, err
		}
		out = append(out, &c)
	}
	return out, rows.Err()
}

// ParentBelongsToPost verifies a reply target before inserting.
func (s *Store) ParentBelongsToPost(parentID, postID int64) bool {
	var n int
	err := s.DB().QueryRow(`SELECT COUNT(*) FROM comments WHERE id=? AND post_id=?`, parentID, postID).Scan(&n)
	return err == nil && n > 0
}

// ---------- small helpers ----------

func (s *Store) CountAll(table string) (int, error) {
	switch table {
	case "posts", "comments", "users", "blogs", "subscribers", "media", "newsletters":
	default:
		return 0, fmt.Errorf("invalid table %q", table)
	}
	var n int
	err := s.DB().QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n)
	return n, err
}
