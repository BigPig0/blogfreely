package store

import (
	"blogfreely/internal/model"
)

// revisionLimit caps how many historical versions are kept per post. Old
// revisions are dropped when a new one is saved.
const revisionLimit = 20

const revisionCols = `id,post_id,COALESCE(author_id,0),title,summary,content_md,content_html,content_text,created_at`

func scanRevision(sc scanner) (*model.PostRevision, error) {
	var r model.PostRevision
	err := sc.Scan(&r.ID, &r.PostID, &r.AuthorID, &r.Title, &r.Summary,
		&r.ContentMD, &r.ContentHTML, &r.ContentText, &r.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// SaveRevision stores a previous version of a post. Versions identical to the
// newest stored one are skipped so repeated saves do not fill the history.
func (s *Store) SaveRevision(r *model.PostRevision) error {
	if r == nil || r.PostID == 0 {
		return nil
	}
	var (
		title, summary, contentMD string
	)
	err := s.DB().QueryRow(`SELECT title,summary,content_md FROM post_revisions
		WHERE post_id=? ORDER BY id DESC LIMIT 1`, r.PostID).Scan(&title, &summary, &contentMD)
	if err == nil && title == r.Title && summary == r.Summary && contentMD == r.ContentMD {
		return nil
	}
	now := nowRFC()
	var author any
	if r.AuthorID > 0 {
		author = r.AuthorID
	}
	res, err := s.DB().Exec(`INSERT INTO post_revisions(post_id,author_id,title,summary,
		content_md,content_html,content_text,created_at) VALUES(?,?,?,?,?,?,?,?)`,
		r.PostID, author, r.Title, r.Summary, r.ContentMD, r.ContentHTML, r.ContentText, now)
	if err != nil {
		return err
	}
	id, _ := res.LastInsertId()
	r.ID = id
	r.CreatedAt = now
	_, err = s.DB().Exec(`DELETE FROM post_revisions WHERE post_id=? AND id NOT IN (
		SELECT id FROM post_revisions WHERE post_id=? ORDER BY id DESC LIMIT ?)`,
		r.PostID, r.PostID, revisionLimit)
	return err
}

// ListRevisions returns a post's history, newest first.
func (s *Store) ListRevisions(postID int64) ([]*model.PostRevision, error) {
	rows, err := s.DB().Query(`SELECT `+revisionCols+` FROM post_revisions
		WHERE post_id=? ORDER BY id DESC`, postID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.PostRevision
	for rows.Next() {
		r, err := scanRevision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PostRevisionByID loads one revision and checks that it belongs to postID.
func (s *Store) PostRevisionByID(postID, revisionID int64) (*model.PostRevision, error) {
	return scanRevision(s.DB().QueryRow(`SELECT `+revisionCols+` FROM post_revisions
		WHERE id=? AND post_id=?`, revisionID, postID))
}
