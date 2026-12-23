package store

import (
	"database/sql"
	"time"

	"blogfreely/internal/model"
)

// ---------- newsletter subscribers ----------

// UpsertSubscriber creates or refreshes a pending subscription. Existing
// confirmed subscribers are left untouched. The caller stores only the hash
// of the opt-in token.
func (s *Store) UpsertSubscriber(email, name, tokenHash string) (id int64, status string, created bool, err error) {
	row := s.DB().QueryRow(`SELECT id,status FROM subscribers WHERE email=?`, email)
	var existingID int64
	var existingStatus string
	err = row.Scan(&existingID, &existingStatus)
	switch {
	case err == sql.ErrNoRows:
		res, ierr := s.DB().Exec(`INSERT INTO subscribers(email,name,token_hash,status,created_at)
			VALUES(?,?,?,'pending',?)`, email, name, tokenHash, nowRFC())
		if ierr != nil {
			return 0, "", false, ierr
		}
		id, _ = res.LastInsertId()
		return id, "pending", true, nil
	case err != nil:
		return 0, "", false, err
	}
	if existingStatus == "confirmed" {
		return existingID, "confirmed", false, nil
	}
	_, err = s.DB().Exec(`UPDATE subscribers SET name=?, token_hash=?, status='pending',
		confirmed_at='', unsubscribed_at='' WHERE id=?`, name, tokenHash, existingID)
	if err != nil {
		return 0, "", false, err
	}
	return existingID, "pending", false, nil
}

func (s *Store) ConfirmSubscriber(tokenHash string) (string, error) {
	var email string
	err := s.DB().QueryRow(`SELECT email FROM subscribers WHERE token_hash=? AND status='pending'`, tokenHash).Scan(&email)
	if err != nil {
		return "", err
	}
	_, err = s.DB().Exec(`UPDATE subscribers SET status='confirmed', confirmed_at=? WHERE token_hash=? AND status='pending'`,
		nowRFC(), tokenHash)
	return email, err
}

func (s *Store) Unsubscribe(tokenHash string) (string, error) {
	var email string
	err := s.DB().QueryRow(`SELECT email FROM subscribers WHERE token_hash=? AND status<>'unsubscribed'`, tokenHash).Scan(&email)
	if err != nil {
		return "", err
	}
	_, err = s.DB().Exec(`UPDATE subscribers SET status='unsubscribed', unsubscribed_at=? WHERE token_hash=?`,
		nowRFC(), tokenHash)
	return email, err
}

// ConfirmSubscriberByID lets an admin approve a pending subscription.
func (s *Store) ConfirmSubscriberByID(id int64) error {
	_, err := s.DB().Exec(`UPDATE subscribers SET status='confirmed', confirmed_at=?
		WHERE id=? AND status='pending'`, nowRFC(), id)
	return err
}

func (s *Store) UnsubscribeByID(id int64) error {
	_, err := s.DB().Exec(`UPDATE subscribers SET status='unsubscribed', unsubscribed_at=? WHERE id=?`,
		nowRFC(), id)
	return err
}

func (s *Store) SubscriberByEmail(email string) (*model.Subscriber, error) {
	var sub model.Subscriber
	err := s.DB().QueryRow(`SELECT id,email,name,status,created_at,confirmed_at,unsubscribed_at
		FROM subscribers WHERE email=?`, email).
		Scan(&sub.ID, &sub.Email, &sub.Name, &sub.Status, &sub.CreatedAt, &sub.ConfirmedAt, &sub.UnsubAt)
	if err != nil {
		return nil, err
	}
	return &sub, nil
}

func (s *Store) ListSubscribers(status string, offset, limit int) ([]*model.Subscriber, error) {
	offset, limit = pageArgs(offset, limit)
	q := `SELECT id,email,name,status,created_at,confirmed_at,unsubscribed_at FROM subscribers`
	var args []any
	if status != "" {
		q += ` WHERE status=?`
		args = append(args, status)
	}
	q += ` ORDER BY created_at DESC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)
	rows, err := s.DB().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Subscriber
	for rows.Next() {
		var sub model.Subscriber
		if err := rows.Scan(&sub.ID, &sub.Email, &sub.Name, &sub.Status, &sub.CreatedAt, &sub.ConfirmedAt, &sub.UnsubAt); err != nil {
			return nil, err
		}
		out = append(out, &sub)
	}
	return out, rows.Err()
}

// AllSubscribers returns every subscriber matching status without pagination.
// It is used by the CSV export, which must not silently truncate large lists.
func (s *Store) AllSubscribers(status string) ([]*model.Subscriber, error) {
	q := `SELECT id,email,name,status,created_at,confirmed_at,unsubscribed_at FROM subscribers`
	var args []any
	if status != "" {
		q += ` WHERE status=?`
		args = append(args, status)
	}
	q += ` ORDER BY created_at DESC`
	rows, err := s.DB().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Subscriber
	for rows.Next() {
		var sub model.Subscriber
		if err := rows.Scan(&sub.ID, &sub.Email, &sub.Name, &sub.Status, &sub.CreatedAt, &sub.ConfirmedAt, &sub.UnsubAt); err != nil {
			return nil, err
		}
		out = append(out, &sub)
	}
	return out, rows.Err()
}

func (s *Store) CountSubscribers(status string) (int, error) {
	q := `SELECT COUNT(*) FROM subscribers`
	var args []any
	if status != "" {
		q += ` WHERE status=?`
		args = append(args, status)
	}
	var n int
	err := s.DB().QueryRow(q, args...).Scan(&n)
	return n, err
}

func (s *Store) DeleteSubscriber(id int64) error {
	_, err := s.DB().Exec(`DELETE FROM subscribers WHERE id=?`, id)
	return err
}

func (s *Store) ConfirmedSubscribers() ([]*model.Subscriber, error) {
	rows, err := s.DB().Query(`SELECT id,email,name,status,created_at,confirmed_at,unsubscribed_at
		FROM subscribers WHERE status='confirmed' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Subscriber
	for rows.Next() {
		var sub model.Subscriber
		if err := rows.Scan(&sub.ID, &sub.Email, &sub.Name, &sub.Status, &sub.CreatedAt, &sub.ConfirmedAt, &sub.UnsubAt); err != nil {
			return nil, err
		}
		out = append(out, &sub)
	}
	return out, rows.Err()
}

// ---------- newsletters ----------

func (s *Store) CreateNewsletter(subject, md, html string) (int64, error) {
	res, err := s.DB().Exec(`INSERT INTO newsletters(subject,body_md,body_html,status,created_at)
		VALUES(?,?,?,'draft',?)`, subject, md, html, nowRFC())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) UpdateNewsletter(id int64, subject, md, html string) error {
	_, err := s.DB().Exec(`UPDATE newsletters SET subject=?,body_md=?,body_html=? WHERE id=? AND status='draft'`,
		subject, md, html, id)
	return err
}

func (s *Store) NewsletterByID(id int64) (*model.Newsletter, error) {
	var n model.Newsletter
	err := s.DB().QueryRow(`SELECT id,subject,body_md,body_html,status,created_at,sent_at,recipients,failures
		FROM newsletters WHERE id=?`, id).
		Scan(&n.ID, &n.Subject, &n.BodyMD, &n.BodyHTML, &n.Status, &n.CreatedAt, &n.SentAt, &n.Recipients, &n.Failures)
	if err != nil {
		return nil, err
	}
	return &n, nil
}

func (s *Store) ListNewsletters(offset, limit int) ([]*model.Newsletter, error) {
	offset, limit = pageArgs(offset, limit)
	rows, err := s.DB().Query(`SELECT id,subject,body_md,body_html,status,created_at,sent_at,recipients,failures
		FROM newsletters ORDER BY id DESC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Newsletter
	for rows.Next() {
		var n model.Newsletter
		if err := rows.Scan(&n.ID, &n.Subject, &n.BodyMD, &n.BodyHTML, &n.Status, &n.CreatedAt, &n.SentAt, &n.Recipients, &n.Failures); err != nil {
			return nil, err
		}
		out = append(out, &n)
	}
	return out, rows.Err()
}

func (s *Store) MarkNewsletterSending(id int64) (bool, error) {
	res, err := s.DB().Exec(`UPDATE newsletters SET status='sending' WHERE id=? AND status='draft'`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *Store) MarkNewsletterSent(id int64, recipients, failures int) error {
	_, err := s.DB().Exec(`UPDATE newsletters SET status='sent', sent_at=?, recipients=?, failures=? WHERE id=?`,
		nowRFC(), recipients, failures, id)
	return err
}

func (s *Store) ResetNewsletterSending() error {
	_, err := s.DB().Exec(`UPDATE newsletters SET status='draft' WHERE status='sending'`)
	return err
}

func (s *Store) DeleteNewsletter(id int64) error {
	_, err := s.DB().Exec(`DELETE FROM newsletters WHERE id=? AND status<>'sending'`, id)
	return err
}

// ---------- media ----------

func (s *Store) CreateMedia(m *model.Media) (int64, error) {
	var uploader any
	if m.UploaderID > 0 {
		uploader = m.UploaderID
	}
	res, err := s.DB().Exec(`INSERT INTO media(uploader_id,filename,path,mime,size,created_at)
		VALUES(?,?,?,?,?,?)`, uploader, m.Filename, m.Path, m.MIME, m.Size, nowRFC())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) MediaByID(id int64) (*model.Media, error) {
	var m model.Media
	err := s.DB().QueryRow(`SELECT id,COALESCE(uploader_id,0),filename,path,mime,size,created_at FROM media WHERE id=?`, id).
		Scan(&m.ID, &m.UploaderID, &m.Filename, &m.Path, &m.MIME, &m.Size, &m.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &m, nil
}

func (s *Store) ListMedia(offset, limit int) ([]*model.Media, error) {
	offset, limit = pageArgs(offset, limit)
	rows, err := s.DB().Query(`SELECT m.id,COALESCE(m.uploader_id,0),m.filename,m.path,m.mime,m.size,m.created_at,
		COALESCE(NULLIF(u.display_name,''),u.username,'')
		FROM media m LEFT JOIN users u ON u.id=m.uploader_id ORDER BY m.id DESC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Media
	for rows.Next() {
		var m model.Media
		if err := rows.Scan(&m.ID, &m.UploaderID, &m.Filename, &m.Path, &m.MIME, &m.Size, &m.CreatedAt, &m.Uploader); err != nil {
			return nil, err
		}
		out = append(out, &m)
	}
	return out, rows.Err()
}

func (s *Store) ListMediaByUploader(uploaderID int64, offset, limit int) ([]*model.Media, error) {
	offset, limit = pageArgs(offset, limit)
	rows, err := s.DB().Query(`SELECT m.id,COALESCE(m.uploader_id,0),m.filename,m.path,m.mime,m.size,m.created_at,
		COALESCE(NULLIF(u.display_name,''),u.username,'')
		FROM media m LEFT JOIN users u ON u.id=m.uploader_id
		WHERE m.uploader_id=? ORDER BY m.id DESC LIMIT ? OFFSET ?`, uploaderID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Media
	for rows.Next() {
		var m model.Media
		if err := rows.Scan(&m.ID, &m.UploaderID, &m.Filename, &m.Path, &m.MIME, &m.Size, &m.CreatedAt, &m.Uploader); err != nil {
			return nil, err
		}
		out = append(out, &m)
	}
	return out, rows.Err()
}

func (s *Store) CountMediaByUploader(uploaderID int64) (int, error) {
	var n int
	err := s.DB().QueryRow(`SELECT COUNT(*) FROM media WHERE uploader_id=?`, uploaderID).Scan(&n)
	return n, err
}

func (s *Store) DeleteMedia(id int64) (*model.Media, error) {
	m, err := s.MediaByID(id)
	if err != nil {
		return nil, err
	}
	if _, err := s.DB().Exec(`DELETE FROM media WHERE id=?`, id); err != nil {
		return nil, err
	}
	return m, nil
}

// ---------- follows ----------

// FollowBlog subscribes a user to a profile's new posts. The target profile
// id is the account id (accounts and blogs are merged).
func (s *Store) FollowBlog(userID, profileID int64) error {
	_, err := s.DB().Exec(`INSERT OR IGNORE INTO follows(follower_id,followee_id,created_at)
		VALUES(?,?,?)`, userID, profileID, nowRFC())
	return err
}

func (s *Store) UnfollowBlog(userID, profileID int64) error {
	_, err := s.DB().Exec(`DELETE FROM follows WHERE follower_id=? AND followee_id=?`, userID, profileID)
	return err
}

func (s *Store) IsFollowing(userID, profileID int64) (bool, error) {
	var n int
	err := s.DB().QueryRow(`SELECT COUNT(*) FROM follows WHERE follower_id=? AND followee_id=?`,
		userID, profileID).Scan(&n)
	return n > 0, err
}

func (s *Store) FollowedBlogIDs(userID int64) ([]int64, error) {
	rows, err := s.DB().Query(`SELECT followee_id FROM follows WHERE follower_id=? ORDER BY created_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ListFollowedBlogs returns the profiles a user follows, newest follow first.
func (s *Store) ListFollowedBlogs(userID int64) ([]*model.Blog, error) {
	rows, err := s.DB().Query(`SELECT `+userCols+` FROM users u
		JOIN follows f ON f.followee_id=u.id WHERE f.follower_id=? ORDER BY f.created_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Blog
	for rows.Next() {
		b, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// ListPopularBlogs ranks profiles by local followers, then published posts.
func (s *Store) ListPopularBlogs(limit int) ([]*model.Blog, error) {
	if limit <= 0 || limit > 50 {
		limit = 6
	}
	rows, err := s.DB().Query(`SELECT `+userCols+` FROM users u
		WHERE EXISTS (SELECT 1 FROM posts p WHERE p.author_id=u.id AND p.status='published')
		ORDER BY (SELECT COUNT(*) FROM follows f WHERE f.followee_id=u.id) DESC,
			(SELECT COUNT(*) FROM posts p WHERE p.author_id=u.id AND p.status='published') DESC,
			u.id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Blog
	for rows.Next() {
		b, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// ---------- ActivityPub ----------

func (s *Store) SaveFollower(f *model.Follower) error {
	_, err := s.DB().Exec(`INSERT INTO ap_followers(user_id,actor_id,inbox,shared_inbox,follow_id,created_at)
		VALUES(?,?,?,?,?,?)
		ON CONFLICT(user_id,actor_id) DO UPDATE SET inbox=excluded.inbox,
		shared_inbox=excluded.shared_inbox, follow_id=excluded.follow_id`,
		f.BlogID, f.ActorID, f.Inbox, f.SharedInbox, f.FollowID, nowRFC())
	return err
}

func (s *Store) DeleteFollower(blogID int64, actorID string) error {
	_, err := s.DB().Exec(`DELETE FROM ap_followers WHERE user_id=? AND actor_id=?`, blogID, actorID)
	return err
}

func (s *Store) DeleteFollowerEverywhere(actorID string) error {
	_, err := s.DB().Exec(`DELETE FROM ap_followers WHERE actor_id=?`, actorID)
	return err
}

func (s *Store) Followers(blogID int64) ([]*model.Follower, error) {
	rows, err := s.DB().Query(`SELECT id,user_id,actor_id,inbox,shared_inbox,follow_id,created_at
		FROM ap_followers WHERE user_id=? ORDER BY id`, blogID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Follower
	for rows.Next() {
		var f model.Follower
		if err := rows.Scan(&f.ID, &f.BlogID, &f.ActorID, &f.Inbox, &f.SharedInbox, &f.FollowID, &f.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &f)
	}
	return out, rows.Err()
}

func (s *Store) CountFollowers(blogID int64) (int, error) {
	var n int
	err := s.DB().QueryRow(`SELECT
		(SELECT COUNT(*) FROM ap_followers WHERE user_id=?) +
		(SELECT COUNT(*) FROM follows WHERE followee_id=?)`, blogID, blogID).Scan(&n)
	return n, err
}

func (s *Store) EnqueueDelivery(blogID int64, inbox, activity string) error {
	_, err := s.DB().Exec(`INSERT INTO ap_queue(user_id,inbox,activity,attempts,next_at,created_at)
		VALUES(?,?,?,0,?,?)`, blogID, inbox, activity, nowRFC(), nowRFC())
	return err
}

func (s *Store) DueDeliveries(limit int) ([]*model.Delivery, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := s.DB().Query(`SELECT id,user_id,inbox,activity,attempts,next_at,last_error
		FROM ap_queue WHERE next_at <= ? ORDER BY id LIMIT ?`, nowRFC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Delivery
	for rows.Next() {
		var d model.Delivery
		if err := rows.Scan(&d.ID, &d.BlogID, &d.Inbox, &d.Activity, &d.Attempts, &d.NextAt, &d.LastErr); err != nil {
			return nil, err
		}
		out = append(out, &d)
	}
	return out, rows.Err()
}

func (s *Store) DeleteDelivery(id int64) error {
	_, err := s.DB().Exec(`DELETE FROM ap_queue WHERE id=?`, id)
	return err
}

func (s *Store) RetryDelivery(id int64, attempts int, lastErr string, delay time.Duration) error {
	_, err := s.DB().Exec(`UPDATE ap_queue SET attempts=?, last_error=?, next_at=? WHERE id=?`,
		attempts, lastErr, futureRFC(delay), id)
	return err
}

// LogInbox stores an inbound activity and reports whether it was new.
func (s *Store) LogInbox(blogID int64, activityID, actorID, typ, payload string) (bool, error) {
	res, err := s.DB().Exec(`INSERT OR IGNORE INTO ap_inbox(user_id,activity_id,actor_id,type,payload,created_at)
		VALUES(?,?,?,?,?,?)`, blogID, activityID, actorID, typ, payload, nowRFC())
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}
