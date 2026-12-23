package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"blogfreely/internal/db"
	"blogfreely/internal/model"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	st := New(database)
	t.Cleanup(func() { st.Close() })
	return st
}

func testUser(t *testing.T, st *Store, username string) *model.User {
	t.Helper()
	u := &model.User{
		Username: username, Email: username + "@example.com",
		PasswordHash: "hash", DisplayName: username, Role: "author",
		Status: "active", Language: "en",
	}
	id, err := st.CreateUser(u)
	if err != nil {
		t.Fatal(err)
	}
	u.ID = id
	return u
}

// testBlog updates the account's merged profile so its username/alias is
// the given handle and returns the profile as a *model.Blog.
func testBlog(t *testing.T, st *Store, ownerID int64, alias string) *model.Blog {
	t.Helper()
	u, err := st.UserByID(ownerID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`UPDATE users SET username=?, display_name=? WHERE id=?`, alias, alias, ownerID); err != nil {
		t.Fatal(err)
	}
	u.Username = alias
	u.DisplayName = alias
	return u
}

func TestUserLifecycle(t *testing.T) {
	st := newTestStore(t)
	u := testUser(t, st, "alice")

	if _, err := st.CreateUser(&model.User{
		Username: "alice", Email: "other@example.com", PasswordHash: "hash",
	}); err == nil {
		t.Fatal("expected a duplicate username error")
	}

	for name, got := range map[string]*model.User{
		"username": mustUser(st.UserByUsername("alice")),
		"email":    mustUser(st.UserByEmail("alice@example.com")),
		"login":    mustUser(st.UserByLogin("alice")),
		"id":       mustUser(st.UserByID(u.ID)),
	} {
		if got == nil || got.ID != u.ID {
			t.Fatalf("%s lookup returned %+v", name, got)
		}
	}
	if got := mustUser(st.UserByLogin("alice@example.com")); got.ID != u.ID {
		t.Fatal("login lookup by email failed")
	}
	if n, err := st.CountUsers(); err != nil || n != 1 {
		t.Fatalf("CountUsers = %d, %v", n, err)
	}

	if err := st.UpdateUserProfile(u.ID, "Alice", "alice2@example.com", "zh-CN"); err != nil {
		t.Fatal(err)
	}
	updated := mustUser(st.UserByID(u.ID))
	if updated.DisplayName != "Alice" || updated.Email != "alice2@example.com" || updated.Language != "zh-CN" {
		t.Fatalf("profile = %+v", updated)
	}
	if err := st.SetPassword(u.ID, "newhash"); err != nil {
		t.Fatal(err)
	}
	if got := mustUser(st.UserByID(u.ID)).PasswordHash; got != "newhash" {
		t.Fatalf("password = %q", got)
	}
	if err := st.SetUserRoleStatus(u.ID, "admin", "disabled"); err != nil {
		t.Fatal(err)
	}
	updated = mustUser(st.UserByID(u.ID))
	if updated.Role != "admin" || updated.Status != "disabled" {
		t.Fatalf("role/status = %q/%q", updated.Role, updated.Status)
	}
	if err := st.SetEmailVerified(u.ID); err != nil {
		t.Fatal(err)
	}
	if !mustUser(st.UserByID(u.ID)).EmailVerified {
		t.Fatal("email is still unverified")
	}
	st.TouchLogin(u.ID)
	if mustUser(st.UserByID(u.ID)).LastLoginAt == "" {
		t.Fatal("last_login_at was not set")
	}
	users, err := st.ListUsers()
	if err != nil || len(users) != 1 {
		t.Fatalf("ListUsers = %d, %v", len(users), err)
	}
	if err := st.DeleteUser(u.ID); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.CountUsers(); n != 0 {
		t.Fatalf("users remain: %d", n)
	}
}

func mustUser(u *model.User, err error) *model.User {
	if err != nil {
		panic(err)
	}
	return u
}

func TestSettings(t *testing.T) {
	st := newTestStore(t)
	if got := st.Setting("missing", "fallback"); got != "fallback" {
		t.Fatalf("default = %q", got)
	}
	if err := st.SetSetting("site_name", "Blog"); err != nil {
		t.Fatal(err)
	}
	if got := st.Setting("site_name", ""); got != "Blog" {
		t.Fatalf("setting = %q", got)
	}
	if err := st.SetSettings(map[string]string{"comments_enabled": "0", "page_size": "25"}); err != nil {
		t.Fatal(err)
	}
	if st.BoolSetting("comments_enabled", true) {
		t.Fatal("comments_enabled should be false")
	}
	if got := st.IntSetting("page_size", 10); got != 25 {
		t.Fatalf("page_size = %d", got)
	}
	if got := st.IntSetting("missing_int", 7); got != 7 {
		t.Fatalf("default int = %d", got)
	}
	all, err := st.Settings()
	if err != nil {
		t.Fatal(err)
	}
	if all["site_name"] != "Blog" || all["comments_enabled"] != "0" {
		t.Fatalf("settings = %v", all)
	}
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func TestSessionsAndTokens(t *testing.T) {
	st := newTestStore(t)
	u := testUser(t, st, "bob")
	token := "session-token"
	sess := &model.Session{
		TokenHash: hashToken(token), UserID: u.ID, CSRFToken: "csrf",
		ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	}
	if err := st.CreateSession(sess); err != nil {
		t.Fatal(err)
	}
	got, gotUser, err := st.SessionWithUser(hashToken(token))
	if err != nil {
		t.Fatal(err)
	}
	if got.CSRFToken != "csrf" || gotUser.ID != u.ID {
		t.Fatalf("session = %+v user = %+v", got, gotUser)
	}
	if err := st.DeleteSession(hashToken(token)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SessionWithUser(hashToken(token)); err == nil {
		t.Fatal("deleted session still resolves")
	}

	if err := st.CreateToken(u.ID, "reset_password", hashToken("reset"), time.Hour); err != nil {
		t.Fatal(err)
	}
	if id, err := st.PeekToken(hashToken("reset"), "reset_password"); err != nil || id != u.ID {
		t.Fatalf("peek = %d, %v", id, err)
	}
	if id, err := st.ConsumeToken(hashToken("reset"), "reset_password"); err != nil || id != u.ID {
		t.Fatalf("consume = %d, %v", id, err)
	}
	if _, err := st.ConsumeToken(hashToken("reset"), "reset_password"); err == nil {
		t.Fatal("token was not single-use")
	}

	if err := st.CreateAPIToken(u.ID, "cli", hashToken("api"), "api-raw"); err != nil {
		t.Fatal(err)
	}
	apiUser, err := st.UserByAPIToken(hashToken("api"))
	if err != nil || apiUser.ID != u.ID {
		t.Fatalf("api user = %+v, %v", apiUser, err)
	}
	tokens, err := st.ListAPITokens(u.ID)
	if err != nil || len(tokens) != 1 || tokens[0]["name"] != "cli" {
		t.Fatalf("tokens = %v, %v", tokens, err)
	}
	if err := st.DeleteAPIToken(u.ID, "cli"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UserByAPIToken(hashToken("api")); err == nil {
		t.Fatal("deleted API token still resolves")
	}
}

func TestBlogPostCommentsAndSearch(t *testing.T) {
	st := newTestStore(t)
	u := testUser(t, st, "carol")
	blog := testBlog(t, st, u.ID, "carol-blog")

	if got, err := st.BlogByAlias("carol-blog"); err != nil || got.ID != blog.ID {
		t.Fatalf("BlogByAlias = %+v, %v", got, err)
	}
	if got, err := st.BlogByID(blog.ID); err != nil || got.Username != "carol-blog" {
		t.Fatalf("BlogByID = %+v, %v", got, err)
	}
	blogs, err := st.BlogsByOwner(u.ID)
	if err != nil || len(blogs) != 1 {
		t.Fatalf("BlogsByOwner = %d, %v", len(blogs), err)
	}
	blog.Description = "updated"
	if err := st.UpdateBlog(blog); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.BlogByID(blog.ID); got.Description != "updated" {
		t.Fatalf("description = %q", got.Description)
	}

	p := &model.Post{
		BlogID: blog.ID, AuthorID: u.ID, Slug: "hello-world", Title: "Hello world",
		Summary: "intro", ContentMD: "# Hello", ContentHTML: "<h1>Hello</h1>",
		ContentText: "Hello there, this is searchable text.", Status: "published",
	}
	if _, err := st.CreatePost(p); err != nil {
		t.Fatal(err)
	}
	if !st.SlugExists(blog.ID, "hello-world", 0) {
		t.Fatal("SlugExists = false")
	}
	if st.SlugExists(blog.ID, "hello-world", p.ID) {
		t.Fatal("SlugExists should ignore the post itself")
	}
	got, err := st.PostBySlug("carol-blog", "hello-world")
	if err != nil || got.ID != p.ID || got.BlogAlias != "carol-blog" {
		t.Fatalf("PostBySlug = %+v, %v", got, err)
	}
	if err := st.SetPostTags(p.ID, []string{"Go", "SQLite"}); err != nil {
		t.Fatal(err)
	}
	tags, err := st.TagsForPost(p.ID)
	if err != nil || len(tags) != 2 || tags[0] != "Go" {
		t.Fatalf("tags = %v, %v", tags, err)
	}
	if posts, err := st.ListPosts(blog.ID, "published", 0, 0, 10); err != nil || len(posts) != 1 {
		t.Fatalf("ListPosts = %d, %v", len(posts), err)
	}
	if n, err := st.CountPosts(blog.ID, "published", 0); err != nil || n != 1 {
		t.Fatalf("CountPosts = %d, %v", n, err)
	}
	results, err := st.SearchBlog("Hello", blog.ID, 10)
	if err != nil || len(results) != 1 {
		t.Fatalf("SearchBlog = %d, %v", len(results), err)
	}
	if got, err := st.CountAll("posts"); err != nil || got != 1 {
		t.Fatalf("CountAll(posts) = %d, %v", got, err)
	}
	if _, err := st.CountAll("users; DROP TABLE users"); err == nil {
		t.Fatal("CountAll accepted an invalid table")
	}

	c := &model.Comment{
		PostID: p.ID, AuthorName: "Visitor", AuthorEmail: "v@example.com",
		Content: "<p>Nice</p>", Status: "pending",
	}
	id, err := st.CreateComment(c)
	if err != nil {
		t.Fatal(err)
	}
	c.ID = id
	if got, err := st.CommentByID(id); err != nil || got.Content != "<p>Nice</p>" {
		t.Fatalf("CommentByID = %+v, %v", got, err)
	}
	if _, err := st.ApprovedCommentsForPost(p.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := st.CountComments("pending"); err != nil || n != 1 {
		t.Fatalf("CountComments = %d, %v", n, err)
	}
	if err := st.SetCommentStatus(id, "approved"); err != nil {
		t.Fatal(err)
	}
	approved, err := st.ApprovedCommentsForPost(p.ID)
	if err != nil || len(approved) != 1 {
		t.Fatalf("approved = %d, %v", len(approved), err)
	}
	if err := st.DeleteComment(id); err != nil {
		t.Fatal(err)
	}
}

func TestFollowMediaAndSubscribers(t *testing.T) {
	st := newTestStore(t)
	u := testUser(t, st, "dave")
	blog := testBlog(t, st, u.ID, "dave-blog")

	if err := st.FollowBlog(u.ID, blog.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.IsFollowing(u.ID, blog.ID); err != nil || !ok {
		t.Fatalf("IsFollowing = %v, %v", ok, err)
	}
	if ids, err := st.FollowedBlogIDs(u.ID); err != nil || len(ids) != 1 {
		t.Fatalf("FollowedBlogIDs = %v, %v", ids, err)
	}
	if blogs, err := st.ListFollowedBlogs(u.ID); err != nil || len(blogs) != 1 {
		t.Fatalf("ListFollowedBlogs = %d, %v", len(blogs), err)
	}
	if err := st.UnfollowBlog(u.ID, blog.ID); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.IsFollowing(u.ID, blog.ID); ok {
		t.Fatal("still following after unfollow")
	}

	m := &model.Media{
		UploaderID: u.ID, Filename: "pic.png", MIME: "image/png",
		Size: 123, Path: "2026/01/pic.png",
	}
	mid, err := st.CreateMedia(m)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := st.MediaByID(mid); err != nil || got.Filename != "pic.png" {
		t.Fatalf("MediaByID = %+v, %v", got, err)
	}
	if n, err := st.CountMediaByUploader(u.ID); err != nil || n != 1 {
		t.Fatalf("CountMediaByUploader = %d, %v", n, err)
	}
	if deleted, err := st.DeleteMedia(mid); err != nil || deleted.Path != "2026/01/pic.png" {
		t.Fatalf("DeleteMedia = %+v, %v", deleted, err)
	}

	if _, _, created, err := st.UpsertSubscriber("sub@example.com", "Sub", hashToken("sub")); err != nil || !created {
		t.Fatalf("UpsertSubscriber = %v, %v", created, err)
	}
	if _, _, created, err := st.UpsertSubscriber("sub@example.com", "Sub", hashToken("sub")); err != nil || created {
		t.Fatalf("second UpsertSubscriber created = %v, %v", created, err)
	}
	if email, err := st.ConfirmSubscriber(hashToken("sub")); err != nil || email != "sub@example.com" {
		t.Fatalf("ConfirmSubscriber = %q, %v", email, err)
	}
	if got, err := st.CountSubscribers("confirmed"); err != nil || got != 1 {
		t.Fatalf("confirmed subscribers = %d, %v", got, err)
	}
	if email, err := st.Unsubscribe(hashToken("sub")); err != nil || email != "sub@example.com" {
		t.Fatalf("Unsubscribe = %q, %v", email, err)
	}
}

func TestScheduledPostPublishing(t *testing.T) {
	st := newTestStore(t)
	u := testUser(t, st, "scheduler")
	b := testBlog(t, st, u.ID, "scheduled")
	p := &model.Post{
		BlogID: b.ID, AuthorID: u.ID, Slug: "later", Title: "Later",
		ContentHTML: "<p>later</p>", ContentText: "later", Status: "draft",
		ScheduledAt: "2026-01-01T00:00:00Z",
	}
	id, err := st.CreatePost(p)
	if err != nil {
		t.Fatal(err)
	}
	due, err := st.DueScheduledPosts("2025-12-31T23:59:59Z", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 0 {
		t.Fatalf("post published before its time: %v", due)
	}
	due, err = st.DueScheduledPosts("2026-01-01T00:00:01Z", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[0].ID != id {
		t.Fatalf("due = %v", due)
	}
	ok, err := st.PublishScheduledPost(id, "2026-01-01T00:00:01Z")
	if err != nil || !ok {
		t.Fatalf("publish = %v, %v", ok, err)
	}
	// The same call must not publish it twice.
	ok, err = st.PublishScheduledPost(id, "2026-01-01T00:00:02Z")
	if err != nil || ok {
		t.Fatalf("second publish = %v, %v", ok, err)
	}
	got, err := st.PostByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "published" || got.PublishedAt == "" || got.ScheduledAt != "" {
		t.Fatalf("post after publish = %+v", got)
	}
}

func TestPostRevisions(t *testing.T) {
	st := newTestStore(t)
	u := testUser(t, st, "reviser")
	b := testBlog(t, st, u.ID, "rev")
	p := &model.Post{BlogID: b.ID, AuthorID: u.ID, Slug: "p", Title: "First", Status: "draft"}
	if _, err := st.CreatePost(p); err != nil {
		t.Fatal(err)
	}
	rev := &model.PostRevision{PostID: p.ID, AuthorID: u.ID, Title: "First", ContentMD: "one"}
	if err := st.SaveRevision(rev); err != nil {
		t.Fatal(err)
	}
	// An unchanged save is skipped.
	if err := st.SaveRevision(&model.PostRevision{PostID: p.ID, Title: "First", ContentMD: "one"}); err != nil {
		t.Fatal(err)
	}
	list, err := st.ListRevisions(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ContentMD != "one" {
		t.Fatalf("revisions = %+v", list)
	}
	got, err := st.PostRevisionByID(p.ID, list[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "First" || got.CreatedAt == "" {
		t.Fatalf("revision = %+v", got)
	}
	if _, err := st.PostRevisionByID(p.ID+1, list[0].ID); err == nil {
		t.Fatal("a revision was readable through the wrong post")
	}
}

func TestSelfRegistrationCounter(t *testing.T) {
	st := newTestStore(t)
	self := testUser(t, st, "self")
	adminMade := &model.User{
		Username: "invited", Email: "invited@example.com", PasswordHash: "hash",
		DisplayName: "invited", Role: "author", Status: "active", Language: "en",
		CreatedByAdmin: true,
	}
	id, err := st.CreateUser(adminMade)
	if err != nil {
		t.Fatal(err)
	}
	adminMade.ID = id
	loaded, err := st.UserByID(adminMade.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.CreatedByAdmin {
		t.Fatal("created_by_admin was not persisted")
	}
	n, err := st.CountSelfRegisteredUsersSince("1970-01-01T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("self registrations = %d, want 1 (admin-created excluded)", n)
	}
	if again, _ := st.CountSelfRegisteredUsersSince("2999-01-01T00:00:00Z"); again != 0 {
		t.Fatalf("future window = %d", again)
	}
	_ = self
}

func TestTagSlugCollisionKeepsBothTags(t *testing.T) {
	st := newTestStore(t)
	u := testUser(t, st, "tagger")
	b := testBlog(t, st, u.ID, "tagger")
	p := &model.Post{BlogID: b.ID, AuthorID: u.ID, Slug: "one", Title: "One", Status: "published"}
	if _, err := st.CreatePost(p); err != nil {
		t.Fatal(err)
	}
	if err := st.SetPostTags(p.ID, []string{"C++", "C#"}); err != nil {
		t.Fatalf("SetPostTags: %v", err)
	}
	tags, err := st.TagsForPost(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tags) != 2 {
		t.Fatalf("tags = %v, want both colliding tags", tags)
	}
	// A second post using the same tags must reuse the existing rows.
	p2 := &model.Post{BlogID: b.ID, AuthorID: u.ID, Slug: "two", Title: "Two", Status: "published"}
	if _, err := st.CreatePost(p2); err != nil {
		t.Fatal(err)
	}
	if err := st.SetPostTags(p2.ID, []string{"C++", "C#"}); err != nil {
		t.Fatalf("SetPostTags second post: %v", err)
	}
}

func TestUpdatePostKeepsAuthorProfile(t *testing.T) {
	st := newTestStore(t)
	u := testUser(t, st, "mover")
	b := testBlog(t, st, u.ID, "mover")
	p := &model.Post{BlogID: b.ID, AuthorID: u.ID, Slug: "moved", Title: "Moved", Status: "published"}
	if _, err := st.CreatePost(p); err != nil {
		t.Fatal(err)
	}
	// Accounts and blogs are merged: updating a post cannot move it to
	// another profile.
	p.BlogID = 999
	p.BlogAlias = "elsewhere"
	if err := st.UpdatePost(p); err != nil {
		t.Fatal(err)
	}
	got, err := st.PostByID(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.AuthorID != u.ID || got.BlogAlias != "mover" {
		t.Fatalf("post author/alias = %d/%q, want %d/mover", got.AuthorID, got.BlogAlias, u.ID)
	}
}

func TestSearchPaginationAndNormalization(t *testing.T) {
	st := newTestStore(t)
	u := testUser(t, st, "searcher")
	blog := testBlog(t, st, u.ID, "searcher")
	for i := 0; i < 25; i++ {
		p := &model.Post{
			BlogID: blog.ID, AuthorID: u.ID,
			Slug: fmt.Sprintf("search-%02d", i), Title: fmt.Sprintf("Search %02d", i),
			ContentHTML: "<p>分页</p>",
			ContentText: fmt.Sprintf("pagination marker 分页 article %d", i),
			Status:      "published",
			PublishedAt: time.Date(2026, 1, 1, 0, 0, i, 0, time.UTC).Format(time.RFC3339),
		}
		if _, err := st.CreatePost(p); err != nil {
			t.Fatal(err)
		}
	}
	draft := &model.Post{
		BlogID: blog.ID, AuthorID: u.ID, Slug: "draft", Title: "Draft",
		ContentText: "pagination marker draft", Status: "draft",
	}
	if _, err := st.CreatePost(draft); err != nil {
		t.Fatal(err)
	}

	results, total, err := st.SearchPage("pagination", 0, 10, 0)
	if err != nil || total != 25 || len(results) != 10 {
		t.Fatalf("first page = %d results, total %d, err %v", len(results), total, err)
	}
	results, total, err = st.SearchPage("pagination", 0, 10, 20)
	if err != nil || total != 25 || len(results) != 5 {
		t.Fatalf("last page = %d results, total %d, err %v", len(results), total, err)
	}
	_, total, err = st.SearchPage("pagination", blog.ID, 10, 0)
	if err != nil || total != 25 {
		t.Fatalf("blog search total = %d, err %v", total, err)
	}

	// Two-character CJK queries use the LIKE fallback; its total must match.
	results, total, err = st.SearchPage("分页", 0, 20, 0)
	if err != nil || total != 25 || len(results) != 20 {
		t.Fatalf("LIKE page = %d results, total %d, err %v", len(results), total, err)
	}
	_, total, err = st.SearchPage("分页", blog.ID, 20, 20)
	if err != nil || total != 25 {
		t.Fatalf("LIKE blog total = %d, err %v", total, err)
	}

	if got := NormalizeSearchQuery("  a   b  "); got != "a b" {
		t.Fatalf("NormalizeSearchQuery spacing = %q", got)
	}
	if got := NormalizeSearchQuery("1 2 3 4 5 6 7 8 9"); got != "1 2 3 4 5 6 7 8" {
		t.Fatalf("NormalizeSearchQuery term cap = %q", got)
	}
	long := NormalizeSearchQuery(strings.Repeat("x", SearchMaxQueryRunes+50))
	if utf8.RuneCountInString(long) != SearchMaxQueryRunes {
		t.Fatalf("NormalizeSearchQuery length = %d", utf8.RuneCountInString(long))
	}
}

func TestSessionManagement(t *testing.T) {
	st := newTestStore(t)
	u1 := testUser(t, st, "sess1")
	u2 := testUser(t, st, "sess2")
	now := time.Now().UTC()
	mk := func(uid int64, hash, ua string, exp time.Time) {
		t.Helper()
		sess := &model.Session{
			TokenHash: hash, UserID: uid, CSRFToken: "secret-" + hash,
			IP: "192.0.2.1", UserAgent: ua, ExpiresAt: exp.Format(time.RFC3339),
		}
		if err := st.CreateSession(sess); err != nil {
			t.Fatal(err)
		}
	}
	mk(u1.ID, "a", "ua-a", now.Add(time.Hour))
	mk(u1.ID, "b", "ua-b", now.Add(time.Hour))
	mk(u1.ID, "expired", "ua-expired", now.Add(-time.Hour))
	mk(u2.ID, "other", "ua-other", now.Add(time.Hour))

	sessions, err := st.ListSessions(u1.ID)
	if err != nil || len(sessions) != 2 {
		t.Fatalf("ListSessions = %d, %v", len(sessions), err)
	}
	for _, s := range sessions {
		if s.UserID != u1.ID || s.CSRFToken != "" {
			t.Fatalf("session = %+v", s)
		}
		if s.TokenHash != "a" && s.TokenHash != "b" {
			t.Fatalf("unexpected session %q", s.TokenHash)
		}
	}

	// A user cannot delete somebody else's session through their own list.
	if err := st.DeleteSessionForUser(u1.ID, "other"); err != nil {
		t.Fatal(err)
	}
	other, err := st.ListSessions(u2.ID)
	if err != nil || len(other) != 1 || other[0].TokenHash != "other" {
		t.Fatalf("other user's session was deleted: %d, %v", len(other), err)
	}

	// Signing out other devices keeps the current one and clears expired rows.
	n, err := st.DeleteOtherSessions(u1.ID, "a")
	if err != nil || n != 2 {
		t.Fatalf("DeleteOtherSessions = %d, %v", n, err)
	}
	sessions, err = st.ListSessions(u1.ID)
	if err != nil || len(sessions) != 1 || sessions[0].TokenHash != "a" {
		t.Fatalf("remaining sessions = %d, %v", len(sessions), err)
	}
	if err := st.DeleteSessionForUser(u1.ID, "a"); err != nil {
		t.Fatal(err)
	}
	if sessions, _ := st.ListSessions(u1.ID); len(sessions) != 0 {
		t.Fatalf("sessions after delete = %d", len(sessions))
	}
}

func TestPostSlugHistory(t *testing.T) {
	st := newTestStore(t)
	u := testUser(t, st, "renamer")
	b := testBlog(t, st, u.ID, "renamer")
	p := &model.Post{BlogID: b.ID, AuthorID: u.ID, Slug: "first", Title: "Post", Status: "published"}
	if _, err := st.CreatePost(p); err != nil {
		t.Fatal(err)
	}
	p.Slug = "second"
	if err := st.UpdatePost(p); err != nil {
		t.Fatal(err)
	}
	p.Slug = "third"
	if err := st.UpdatePost(p); err != nil {
		t.Fatal(err)
	}
	for _, slug := range []string{"first", "second"} {
		old, err := st.PostByOldSlug(b.Username, slug)
		if err != nil || old.ID != p.ID || old.Slug != "third" {
			t.Fatalf("old slug %q resolved to %+v, %v", slug, old, err)
		}
	}
	if _, err := st.PostByOldSlug(b.Username, "third"); err == nil {
		t.Fatal("the current slug was also stored as history")
	}

	// Reusing an old slug clears its redirect so the new post wins.
	reused := &model.Post{BlogID: b.ID, AuthorID: u.ID, Slug: "first", Title: "New", Status: "published"}
	if _, err := st.CreatePost(reused); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PostByOldSlug(b.Username, "first"); err == nil {
		t.Fatal("reused slug still had a redirect entry")
	}
	if got, err := st.PostBySlug(b.Username, "first"); err != nil || got.ID != reused.ID {
		t.Fatalf("reused slug lookup = %+v, %v", got, err)
	}

	// Deleting a post removes its historical redirects through the cascade.
	if err := st.DeletePost(p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PostByOldSlug(b.Username, "second"); err == nil {
		t.Fatal("deleted post still resolved from its old slug")
	}
}

func TestImportedCommentKeepsTimestamp(t *testing.T) {
	st := newTestStore(t)
	u := testUser(t, st, "commenter")
	b := testBlog(t, st, u.ID, "commenter")
	p := &model.Post{BlogID: b.ID, AuthorID: u.ID, Slug: "post", Title: "Post", Status: "published"}
	if _, err := st.CreatePost(p); err != nil {
		t.Fatal(err)
	}
	c := &model.Comment{PostID: p.ID, AuthorName: "Old", Content: "old comment", Status: "approved",
		CreatedAt: "2020-01-02T03:04:05Z", UpdatedAt: "2020-01-02T03:04:05Z"}
	if id, err := st.CreateComment(c); err != nil {
		t.Fatal(err)
	} else {
		c.ID = id
	}
	var created string
	if err := st.DB().QueryRow(`SELECT created_at FROM comments WHERE id=?`, c.ID).Scan(&created); err != nil {
		t.Fatal(err)
	}
	if created != "2020-01-02T03:04:05Z" {
		t.Fatalf("created_at = %q, imported timestamp was overwritten", created)
	}
}

func TestAllSubscribersNotTruncated(t *testing.T) {
	st := newTestStore(t)
	for i := 0; i < 25; i++ {
		if _, err := st.DB().Exec(`INSERT INTO subscribers(email,name,token_hash,status,created_at)
			VALUES(?,?,?,?,?)`, fmt.Sprintf("user%d@example.com", i), "User", fmt.Sprintf("hash-%d", i), "confirmed", "2026-01-01T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	page, err := st.ListSubscribers("", 0, 5000)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 20 {
		t.Fatalf("paged list = %d, expected the pageArgs cap of 20", len(page))
	}
	all, err := st.AllSubscribers("")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 25 {
		t.Fatalf("all subscribers = %d, want 25", len(all))
	}
}
