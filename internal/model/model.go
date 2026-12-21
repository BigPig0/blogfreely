// Package model contains the data types shared by the store and HTTP layers.
// Timestamps are RFC3339 strings in UTC so they round-trip through SQLite
// without driver-specific parsing.
package model

import (
	"fmt"
	"time"
)

// User is an account. Every user may own one or more blogs.
type User struct {
	ID             int64
	Username       string
	Email          string
	PasswordHash   string
	DisplayName    string
	Role           string // admin | author
	Status         string // active | disabled
	Language       string
	EmailVerified  bool
	CanCreateBlogs bool
	MaxBlogs       int
	CreatedByAdmin bool
	CreatedAt      string
	UpdatedAt      string
	LastLoginAt    string
}

func (u *User) IsAdmin() bool { return u != nil && u.Role == "admin" }
func (u *User) Name() string {
	if u == nil {
		return ""
	}
	if u.DisplayName != "" {
		return u.DisplayName
	}
	return u.Username
}

// Blog is a collection of posts, and the ActivityPub actor.
type Blog struct {
	ID           int64
	OwnerID      int64
	Alias        string
	Title        string
	Description  string
	Theme        string
	CustomCSS    string
	Language     string
	APEnabled    bool
	APPrivateKey string
	APPublicKey  string
	CreatedAt    string
	UpdatedAt    string

	// Per-blog comment switches. CommentsSet distinguishes a new blog whose
	// explicit switches are all off from one that was not configured yet
	// (for example a model.Blog literal in older code); CreateBlog applies
	// the historic defaults when it is false.
	CommentsEnabled    bool
	CommentsGuest      bool
	CommentsModeration bool
	CommentsSet        bool

	// Joined fields
	OwnerName  string
	PostCount  int
	Followers  int
	OwnerEmail string
}

// Post is a Markdown article in a blog.
type Post struct {
	ID            int64
	BlogID        int64
	AuthorID      int64
	Slug          string
	Title         string
	Summary       string
	ContentMD     string
	ContentHTML   string
	ContentText   string
	Status        string // draft | published
	Pinned        bool
	PublishedAt   string
	ScheduledAt   string
	CreatedAt     string
	UpdatedAt     string
	APID          string
	APDeliveredAt string

	// Joined fields
	BlogAlias  string
	BlogTitle  string
	AuthorName string
	Tags       []string
	Comments   int
}

func (p *Post) IsPublished() bool { return p != nil && p.Status == "published" }

// Path returns the canonical public path for a post:
// /{blog}/{YYYY}/{MM}/{DD}/{id}. The date comes from the publication time and
// falls back to the creation time for drafts and legacy rows.
func (p *Post) Path() string {
	if p == nil {
		return ""
	}
	return PostPath(p.BlogAlias, p.ID, p.PublishedAt, p.CreatedAt)
}

// PostPath builds a post permalink. Timestamp parsing is deliberately lenient:
// an imported post without a usable date still gets a stable, routable path.
func PostPath(alias string, id int64, publishedAt, createdAt string) string {
	ts := publishedAt
	if ts == "" {
		ts = createdAt
	}
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		t = time.Unix(0, 0)
	}
	y, m, d := t.UTC().Date()
	return fmt.Sprintf("/%s/%04d/%02d/%02d/%d", alias, y, int(m), d, id)
}

// PostRevision stores the previous content of a post so an accidental edit can
// be inspected and restored.
type PostRevision struct {
	ID          int64
	PostID      int64
	AuthorID    int64
	Title       string
	Summary     string
	ContentMD   string
	ContentHTML string
	ContentText string
	CreatedAt   string
}

// Comment is a threaded comment.
type Comment struct {
	ID          int64
	PostID      int64
	ParentID    int64
	UserID      int64
	AuthorName  string
	AuthorEmail string
	AuthorURL   string
	Content     string
	Status      string // pending | approved | spam
	IP          string
	UserAgent   string
	APID        string
	CreatedAt   string
	UpdatedAt   string

	// Joined fields
	PostTitle       string
	PostSlug        string
	PostPublishedAt string
	PostCreatedAt   string
	BlogAlias       string
	Children        []*Comment
	Depth           int
}

// PostPath returns the canonical path of the post this comment belongs to.
func (c *Comment) PostPath() string {
	if c == nil {
		return ""
	}
	return PostPath(c.BlogAlias, c.PostID, c.PostPublishedAt, c.PostCreatedAt)
}

// Session is a server-side login session. Only the hash of the cookie token
// is stored.
type Session struct {
	TokenHash string
	UserID    int64
	CSRFToken string
	IP        string
	UserAgent string
	CreatedAt string
	ExpiresAt string
}

// Subscriber is a newsletter subscriber (double opt-in).
type Subscriber struct {
	ID          int64
	Email       string
	Name        string
	Status      string // pending | confirmed | unsubscribed
	CreatedAt   string
	ConfirmedAt string
	UnsubAt     string
}

// Newsletter is an admin-composed email.
type Newsletter struct {
	ID         int64
	Subject    string
	BodyMD     string
	BodyHTML   string
	Status     string // draft | sending | sent
	CreatedAt  string
	SentAt     string
	Recipients int
	Failures   int
}

// Media is an uploaded file.
type Media struct {
	ID         int64
	UploaderID int64
	Filename   string
	Path       string
	MIME       string
	Size       int64
	CreatedAt  string
	Uploader   string
}

// Follower is a remote ActivityPub follower.
type Follower struct {
	ID          int64
	BlogID      int64
	ActorID     string
	Inbox       string
	SharedInbox string
	FollowID    string
	CreatedAt   string
}

// Delivery is a queued outbound ActivityPub POST.
type Delivery struct {
	ID       int64
	BlogID   int64
	Inbox    string
	Activity string
	Attempts int
	NextAt   string
	LastErr  string
}
