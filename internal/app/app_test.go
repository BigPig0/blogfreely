package app

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"blogfreely/internal/config"
	"blogfreely/internal/db"
	"blogfreely/internal/model"
	"blogfreely/internal/security"
	"blogfreely/internal/store"
)

const (
	testAdminUser     = "admin"
	testAdminEmail    = "admin@example.com"
	testAdminPassword = "password123"
)

type testSite struct {
	app    *App
	store  *store.Store
	server *httptest.Server
	client *http.Client
}

func newTestSite(t *testing.T) *testSite {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.BaseURL = "http://example.test"
	cfg.DataDir = dir
	cfg.DBPath = filepath.Join(dir, "blogfreely.db")
	cfg.Federation.Enabled = false
	cfg.BehindProxy = false

	database, err := db.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(database)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	application, err := New(cfg, st, log)
	if err != nil {
		st.Close()
		t.Fatal(err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	server := httptest.NewServer(application.Handler())
	site := &testSite{app: application, store: st, server: server, client: client}
	t.Cleanup(func() {
		server.Close()
		application.Close()
		st.Close()
	})
	return site
}

func (s *testSite) bootstrap(t *testing.T) *model.User {
	t.Helper()
	if err := s.app.Bootstrap("Test Site", testAdminUser, testAdminEmail, testAdminPassword); err != nil {
		t.Fatal(err)
	}
	user, err := s.store.UserByUsername(testAdminUser)
	if err != nil {
		t.Fatal(err)
	}
	return user
}

func (s *testSite) get(t *testing.T, path string) (*http.Response, string) {
	t.Helper()
	resp, err := s.client.Get(s.server.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

func (s *testSite) postForm(t *testing.T, path string, values url.Values) (*http.Response, string) {
	t.Helper()
	resp, err := s.client.PostForm(s.server.URL+path, values)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

func (s *testSite) postJSON(t *testing.T, path, token string, payload any) (*http.Response, string) {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, s.server.URL+path, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Token "+token)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

var csrfInput = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func (s *testSite) csrfFrom(t *testing.T, path string) string {
	t.Helper()
	resp, body := s.get(t, path)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d", path, resp.StatusCode)
	}
	match := csrfInput.FindStringSubmatch(body)
	if len(match) != 2 {
		t.Fatalf("no CSRF token on %s", path)
	}
	return match[1]
}

func (s *testSite) login(t *testing.T) {
	t.Helper()
	s.loginAs(t, testAdminUser, testAdminPassword)
}

func (s *testSite) loginAs(t *testing.T, username, password string) {
	t.Helper()
	csrf := s.csrfFrom(t, "/login")
	resp, body := s.postForm(t, "/login", url.Values{
		"csrf":     {csrf},
		"login":    {username},
		"password": {password},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login status %d: %s", resp.StatusCode, body)
	}
}

func (s *testSite) createMember(t *testing.T, username, password string) *model.User {
	t.Helper()
	hash, err := security.HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	u := &model.User{
		Username: username, Email: username + "@example.com", PasswordHash: hash,
		DisplayName: username, Role: "author", Status: "active",
		Language: "en", EmailVerified: true,
	}
	id, err := s.store.CreateUser(u)
	if err != nil {
		t.Fatal(err)
	}
	u.ID = id
	return u
}

func (s *testSite) createBlog(t *testing.T, ownerID int64, alias, title, description string) *model.Blog {
	t.Helper()
	b := &model.Blog{OwnerID: ownerID, Alias: alias, Title: title, Description: description, Language: "en"}
	id, err := s.store.CreateBlog(b)
	if err != nil {
		t.Fatal(err)
	}
	b.ID = id
	return b
}

func (s *testSite) createPost(t *testing.T, blog *model.Blog, authorID int64, slug, title string) *model.Post {
	t.Helper()
	post := &model.Post{
		BlogID: blog.ID, AuthorID: authorID, Slug: slug, Title: title,
		ContentHTML: "<p>body</p>", ContentText: "body",
		Status: "published", PublishedAt: "2026-01-01T00:00:00Z",
	}
	id, err := s.store.CreatePost(post)
	if err != nil {
		t.Fatal(err)
	}
	post.ID = id
	post.BlogAlias = blog.Alias
	return post
}

func setBlogComments(t *testing.T, site *testSite, blog *model.Blog, enabled, guest, moderation bool) {
	t.Helper()
	b, err := site.store.BlogByID(blog.ID)
	if err != nil {
		t.Fatal(err)
	}
	b.CommentsEnabled = enabled
	b.CommentsGuest = guest
	b.CommentsModeration = moderation
	if err := site.store.UpdateBlog(b); err != nil {
		t.Fatal(err)
	}
	blog.CommentsEnabled = enabled
	blog.CommentsGuest = guest
	blog.CommentsModeration = moderation
}

func TestHealthz(t *testing.T) {
	site := newTestSite(t)
	resp, body := site.get(t, "/healthz")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if strings.TrimSpace(body) != "ok" {
		t.Fatalf("body = %q", body)
	}
}

func TestAnonymousAdminIsRedirectedToLogin(t *testing.T) {
	site := newTestSite(t)
	resp, _ := site.get(t, "/admin")
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); !strings.HasPrefix(loc, "/login") {
		t.Fatalf("location = %q", loc)
	}
}

func TestLoginLogoutFlow(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)

	site.login(t)

	resp, body := site.get(t, "/admin")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin status = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "Test Site") {
		t.Fatal("admin page does not show the site name")
	}

	csrf := site.csrfFrom(t, "/me/posts")
	resp, _ = site.postForm(t, "/logout", url.Values{"csrf": {csrf}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("logout status = %d", resp.StatusCode)
	}
	resp, _ = site.get(t, "/admin")
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("admin after logout = %d, want 303", resp.StatusCode)
	}
}

func TestPostWithoutCSRFTokenIsRejected(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	resp, _ := site.postForm(t, "/login", url.Values{
		"login":    {testAdminUser},
		"password": {testAdminPassword},
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
}

func TestSetupCreatesFirstAdmin(t *testing.T) {
	site := newTestSite(t)
	csrf := site.csrfFrom(t, "/setup")
	resp, body := site.postForm(t, "/setup", url.Values{
		"csrf":      {csrf},
		"site_name": {"My Blog"},
		"username":  {"owner"},
		"email":     {"owner@example.com"},
		"password":  {"password123"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("setup status = %d: %s", resp.StatusCode, body)
	}
	user, err := site.store.UserByUsername("owner")
	if err != nil {
		t.Fatal(err)
	}
	if user.Role != "admin" {
		t.Fatalf("role = %q", user.Role)
	}
	if got := site.store.Setting("site_name", ""); got != "My Blog" {
		t.Fatalf("site_name = %q", got)
	}
}

func TestAPITokenCreatesPost(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	blogs, err := site.store.BlogsByOwner(user.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatalf("blogs: %v (%d)", err, len(blogs))
	}
	raw := "test-token-value"
	if err := site.store.CreateAPIToken(user.ID, "test", security.TokenHash(raw), raw); err != nil {
		t.Fatal(err)
	}

	resp, body := site.postJSON(t, "/api/v1/posts", raw, map[string]any{
		"blog":   blogs[0].Alias,
		"title":  "Hello API",
		"body":   "This is a **test**.",
		"status": "published",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d: %s", resp.StatusCode, body)
	}
	var created struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
		URL  string `json:"url"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(created.URL, "/"+blogs[0].Alias+"/") ||
		!strings.HasSuffix(created.URL, "/"+strconv.FormatInt(created.ID, 10)) {
		t.Fatalf("unexpected canonical post url %q", created.URL)
	}

	resp, body = site.get(t, created.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("public post status = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "Hello API") {
		t.Fatal("public post page does not contain the title")
	}
	legacy, _ := site.get(t, "/"+blogs[0].Alias+"/"+created.Slug)
	if legacy.StatusCode != http.StatusMovedPermanently || legacy.Header.Get("Location") != created.URL {
		t.Fatalf("legacy slug redirect = %d %q, want 301 %q", legacy.StatusCode, legacy.Header.Get("Location"), created.URL)
	}
}

func TestCommentFlow(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	blogs, err := site.store.BlogsByOwner(user.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatalf("blogs: %v", err)
	}
	blog := blogs[0]
	post := &model.Post{
		BlogID: blog.ID, AuthorID: user.ID, Slug: "comment-target",
		Title: "Comment target", ContentHTML: "<p>body</p>", ContentText: "body",
		Status: "published", PublishedAt: "2026-01-01T00:00:00Z",
	}
	id, err := site.store.CreatePost(post)
	if err != nil {
		t.Fatal(err)
	}
	post.ID = id
	post.BlogAlias = blog.Alias
	site.login(t)
	path := post.Path()
	csrf := site.csrfFrom(t, path)
	resp, body := site.postForm(t, "/comment/"+blog.Alias+"/"+strconv.FormatInt(id, 10), url.Values{
		"csrf":    {csrf},
		"content": {"a useful comment"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("comment status = %d: %s", resp.StatusCode, body)
	}
	resp, body = site.get(t, path)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post status = %d", resp.StatusCode)
	}
	if !strings.Contains(body, "a useful comment") {
		t.Fatal("approved comment is not rendered on the post page")
	}
}

func TestUploadRejectsNonImage(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	site.login(t)
	csrf := site.csrfFrom(t, "/me/media")

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	if err := writer.WriteField("csrf", csrf); err != nil {
		t.Fatal(err)
	}
	part, err := writer.CreateFormFile("file", "note.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("plain text")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	req, err := http.NewRequest(http.MethodPost, site.server.URL+"/me/upload", &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := site.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303: %s", resp.StatusCode, body)
	}
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "err=error.upload_type") {
		t.Fatalf("location = %q, want an upload type error", loc)
	}
}

func TestMediaPathTraversalIsRejected(t *testing.T) {
	site := newTestSite(t)
	secret := filepath.Join(site.app.cfg.DataDir, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/media/secret.txt", nil)
	req.SetPathValue("path", "../secret.txt")
	rec := httptest.NewRecorder()
	site.app.media(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "secret") {
		t.Fatal("media handler served a file outside the media directory")
	}
}

func TestSanitizeNext(t *testing.T) {
	safe := map[string]string{
		"/posts/1":        "/posts/1",
		"/search?q=hello": "/search?q=hello",
	}
	for in, want := range safe {
		if got := sanitizeNext(in); got != want {
			t.Errorf("sanitizeNext(%q) = %q, want %q", in, got, want)
		}
	}
	for _, in := range []string{
		"", "https://evil.example", "//evil.example", "/\\evil.example",
		"/\nevil", "javascript:alert(1)",
	} {
		if got := sanitizeNext(in); got != "" {
			t.Errorf("sanitizeNext(%q) = %q, want empty", in, got)
		}
	}
}

func TestSanitizeCustomCSS(t *testing.T) {
	if _, ok := sanitizeCustomCSS("body { color: #333; } a > b { color: red; }"); !ok {
		t.Fatal("valid CSS was rejected")
	}
	for _, css := range []string{
		"</style><script>alert(1)</script>",
		"@import url(https://evil.example/x.css);",
		"body { width: expression(alert(1)); }",
		"a { background: url(javascript:alert(1)); }",
		"body { behavior: url(x.htc); }",
		"body\x00 { color: red }",
	} {
		if _, ok := sanitizeCustomCSS(css); ok {
			t.Errorf("unsafe CSS was accepted: %q", css)
		}
	}
}

func TestCSRFExemptionDoesNotCoverComments(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	blogs, err := site.store.BlogsByOwner(user.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatal(err)
	}
	blog := blogs[0]
	post := &model.Post{
		BlogID: blog.ID, AuthorID: user.ID, Slug: "inbox", Title: "Inbox",
		ContentHTML: "<p>body</p>", ContentText: "body", Status: "published",
		PublishedAt: "2026-01-01T00:00:00Z",
	}
	id, err := site.store.CreatePost(post)
	if err != nil {
		t.Fatal(err)
	}
	post.ID = id
	post.BlogAlias = blog.Alias
	// Fetch the page first so a CSRF cookie exists; the missing token, not the
	// missing cookie, must be what rejects the request.
	if resp, _ := site.get(t, post.Path()); resp.StatusCode != http.StatusOK {
		t.Fatalf("post page status = %d", resp.StatusCode)
	}
	resp, _ := site.postForm(t, "/comment/"+blog.Alias+"/"+strconv.FormatInt(id, 10), url.Values{
		"content": {"forged"},
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("comment without a token = %d, want 403", resp.StatusCode)
	}
}

func TestMemberCanChangeOwnBlogCommentSettings(t *testing.T) {
	site := newTestSite(t)
	admin := site.bootstrap(t)
	member := site.createMember(t, "member", "member-password")
	blog := site.createBlog(t, member.ID, "member-blog", "Member Blog", "Old description")
	if !blog.CommentsEnabled || blog.CommentsGuest || !blog.CommentsModeration {
		t.Fatalf("new blog comment defaults = enabled:%v guest:%v moderation:%v",
			blog.CommentsEnabled, blog.CommentsGuest, blog.CommentsModeration)
	}
	site.loginAs(t, "member", "member-password")
	csrf := site.csrfFrom(t, "/me/blogs")
	resp, body := site.postForm(t, "/me/blogs/"+strconv.FormatInt(blog.ID, 10), url.Values{
		"csrf":                {csrf},
		"title":               {"Member Blog"},
		"description":         {"New description"},
		"theme":               {"dark"},
		"language":            {"en"},
		"comments_enabled":    {"0"},
		"comments_guest":      {"1"},
		"comments_moderation": {"0"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("update blog status = %d: %s", resp.StatusCode, body)
	}
	updated, err := site.store.BlogByID(blog.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Description != "New description" || updated.CommentsEnabled ||
		!updated.CommentsGuest || updated.CommentsModeration {
		t.Fatalf("updated blog = %+v", updated)
	}

	adminBlogs, err := site.store.BlogsByOwner(admin.ID)
	if err != nil || len(adminBlogs) == 0 {
		t.Fatalf("admin blogs: %v", err)
	}
	resp, _ = site.postForm(t, "/me/blogs/"+strconv.FormatInt(adminBlogs[0].ID, 10), url.Values{
		"csrf":             {csrf},
		"title":            {"Hijacked"},
		"comments_enabled": {"0"},
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign blog update status = %d, want 403", resp.StatusCode)
	}
	unchanged, err := site.store.BlogByID(adminBlogs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if unchanged.Title == "Hijacked" || !unchanged.CommentsEnabled {
		t.Fatalf("foreign blog update changed %+v", unchanged)
	}
}

func TestBlogCommentSettingsControlEachBlog(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	blogs, err := site.store.BlogsByOwner(user.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatalf("blogs: %v", err)
	}
	openBlog := blogs[0]
	quietBlog := site.createBlog(t, user.ID, "quiet", "Quiet Blog", "")
	openPost := site.createPost(t, openBlog, user.ID, "open-post", "Open post")
	quietPost := site.createPost(t, quietBlog, user.ID, "quiet-post", "Quiet post")
	setBlogComments(t, site, openBlog, true, true, false)
	setBlogComments(t, site, quietBlog, false, true, false)

	client := site.client
	resp, body := getWith(t, client, site.server.URL+openPost.Path(), nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `name="csrf" value="`) {
		t.Fatalf("guest-open post status=%d csrf=%v", resp.StatusCode, strings.Contains(body, `name="csrf"`))
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("guest-open post Cache-Control = %q, want no-store", cc)
	}
	csrf := csrfInput.FindStringSubmatch(body)
	if len(csrf) != 2 {
		t.Fatal("guest-open post has no CSRF token")
	}
	resp, body = getWith(t, client, site.server.URL+quietPost.Path(), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("closed post status = %d", resp.StatusCode)
	}
	if strings.Contains(body, `name="csrf"`) {
		t.Fatal("post on blog with guest comments disabled still renders a guest form token")
	}

	resp, body = site.postForm(t, "/comment/"+openBlog.Alias+"/"+strconv.FormatInt(openPost.ID, 10), url.Values{
		"csrf":         {csrf[1]},
		"author_name":  {"Guest"},
		"author_email": {"guest@example.com"},
		"content":      {"approved right away"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("open blog comment status = %d: %s", resp.StatusCode, body)
	}
	var status string
	if err := site.store.DB().QueryRow(`SELECT status FROM comments WHERE post_id=?`, openPost.ID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "approved" {
		t.Fatalf("open blog comment status = %q, want approved", status)
	}

	resp, _ = site.postForm(t, "/comment/"+quietBlog.Alias+"/"+strconv.FormatInt(quietPost.ID, 10), url.Values{
		"csrf":         {csrf[1]},
		"author_name":  {"Guest"},
		"author_email": {"guest@example.com"},
		"content":      {"should be rejected"},
	})
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(resp.Header.Get("Location"), "post.comment_closed") {
		t.Fatalf("closed blog comment redirect = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	var n int
	if err := site.store.DB().QueryRow(`SELECT COUNT(*) FROM comments WHERE post_id=?`, quietPost.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("closed blog stored %d comments", n)
	}
}

func TestFooterShowsCurrentBlogIdentity(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	second := site.createBlog(t, user.ID, "second", "Second Blog", "Second description")
	post := site.createPost(t, second, user.ID, "second-post", "Second post")

	client := freshClient()
	for _, path := range []string{"/" + second.Alias + "/", post.Path()} {
		resp, body := getWith(t, client, site.server.URL+path, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d", path, resp.StatusCode)
		}
		if !strings.Contains(body, `<strong><a href="/second/">Second Blog</a></strong>`) ||
			!strings.Contains(body, `<p class="muted">Second description</p>`) {
			t.Fatalf("%s footer does not show the current blog identity", path)
		}
		if strings.Contains(body, `<strong>Test Site</strong>`) {
			t.Fatalf("%s footer still uses the site-wide first blog name", path)
		}
	}
	_, body := getWith(t, client, site.server.URL+"/", nil)
	if !strings.Contains(body, `<strong>Test Site</strong>`) {
		t.Fatal("home footer lost the site identity")
	}
}

func TestPostAuthorNameUsesBlogTitle(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	second := site.createBlog(t, user.ID, "second", "Second Blog", "")
	post := site.createPost(t, second, user.ID, "authored", "Authored")
	got, err := site.store.PostByID(post.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.AuthorName != second.Title {
		t.Fatalf("Post.AuthorName = %q, want blog title %q", got.AuthorName, second.Title)
	}
	client := freshClient()
	_, body := getWith(t, client, site.server.URL+post.Path(), nil)
	if !strings.Contains(body, `<meta property="article:author" content="Second Blog">`) ||
		!strings.Contains(body, `"name":"Second Blog"`) {
		t.Fatal("structured data author does not use the blog title")
	}

	raw := "author-token"
	if err := site.store.CreateAPIToken(user.ID, "test", security.TokenHash(raw), raw); err != nil {
		t.Fatal(err)
	}
	resp, body := site.postJSON(t, "/api/v1/posts", raw, map[string]any{
		"blog": second.Alias, "title": "API authored", "body": "body", "status": "published",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("API create status = %d: %s", resp.StatusCode, body)
	}
	var created struct {
		ID  int64  `json:"id"`
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatal(err)
	}
	_, body = getWith(t, client, site.server.URL+created.URL, nil)
	if !strings.Contains(body, `"name":"Second Blog"`) {
		t.Fatal("API-created post author does not use the blog title")
	}
	if strings.Contains(body, `"name":"`+user.Name()+`"`) {
		t.Fatal("post author leaked the account display name")
	}
}

func TestCommentIdentityUsesSelectedOwnedBlog(t *testing.T) {
	site := newTestSite(t)
	admin := site.bootstrap(t)
	second := site.createBlog(t, admin.ID, "second", "Second Blog", "")
	blogs, err := site.store.BlogsByOwner(admin.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatalf("admin blogs: %v", err)
	}
	var first *model.Blog
	for _, b := range blogs {
		if b.ID != second.ID {
			first = b
			break
		}
	}
	if first == nil {
		t.Fatal("bootstrap blog not found")
	}
	post := site.createPost(t, first, admin.ID, "identity-post", "Identity post")
	other := site.createMember(t, "other", "other-password")
	otherBlog := site.createBlog(t, other.ID, "other", "Other Blog", "")

	site.login(t)
	resp, body := site.get(t, post.Path())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post status = %d", resp.StatusCode)
	}
	if !strings.Contains(body, `<select name="blog_id">`) ||
		!strings.Contains(body, ">Second Blog</option>") ||
		!strings.Contains(body, ">"+first.Title+"</option>") {
		t.Fatal("comment form does not list the user's blogs")
	}
	if strings.Contains(body, ">Other Blog</option>") {
		t.Fatal("comment form lists another user's blog")
	}
	csrf := csrfInput.FindStringSubmatch(body)
	if len(csrf) != 2 {
		t.Fatal("no CSRF token on post page")
	}
	endpoint := "/comment/" + first.Alias + "/" + strconv.FormatInt(post.ID, 10)
	resp, body = site.postForm(t, endpoint, url.Values{
		"csrf":    {csrf[1]},
		"blog_id": {strconv.FormatInt(second.ID, 10)},
		"content": {"comment as second"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("comment status = %d: %s", resp.StatusCode, body)
	}
	resp, _ = site.postForm(t, endpoint, url.Values{
		"csrf":    {csrf[1]},
		"content": {"default identity"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("default identity comment status = %d", resp.StatusCode)
	}
	resp, _ = site.postForm(t, endpoint, url.Values{
		"csrf":    {csrf[1]},
		"blog_id": {strconv.FormatInt(otherBlog.ID, 10)},
		"content": {"forged identity"},
	})
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(resp.Header.Get("Location"), "error.forbidden") {
		t.Fatalf("forged identity redirect = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	rows, err := site.store.DB().Query(`SELECT id,author_name,content FROM comments WHERE post_id=? ORDER BY id`, post.ID)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	var firstCommentID int64
	for rows.Next() {
		var id int64
		var name, content string
		if err := rows.Scan(&id, &name, &content); err != nil {
			t.Fatal(err)
		}
		if firstCommentID == 0 {
			firstCommentID = id
		}
		names = append(names, name)
	}
	rows.Close()
	if len(names) != 2 || names[0] != second.Title || names[1] != first.Title {
		t.Fatalf("comment author names = %v, want [%s %s]", names, second.Title, first.Title)
	}

	// Admin reply uses the selected owned identity as well.
	replyCSRF := site.csrfFrom(t, "/me/comments")
	replyEndpoint := "/me/comments/" + strconv.FormatInt(firstCommentID, 10) + "/reply"
	resp, body = site.postForm(t, replyEndpoint, url.Values{
		"csrf":    {replyCSRF},
		"blog_id": {strconv.FormatInt(second.ID, 10)},
		"content": {"reply as second"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("reply status = %d: %s", resp.StatusCode, body)
	}
	resp, _ = site.postForm(t, replyEndpoint, url.Values{
		"csrf":    {replyCSRF},
		"blog_id": {strconv.FormatInt(otherBlog.ID, 10)},
		"content": {"forged reply"},
	})
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(resp.Header.Get("Location"), "error.forbidden") {
		t.Fatalf("forged reply redirect = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	var replyAuthor string
	if err := site.store.DB().QueryRow(`SELECT author_name FROM comments WHERE parent_id=?`, firstCommentID).Scan(&replyAuthor); err != nil {
		t.Fatal(err)
	}
	if replyAuthor != second.Title {
		t.Fatalf("reply author = %q, want %q", replyAuthor, second.Title)
	}
}

func TestBlogDeletionRemovesBlogContent(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	blogs, err := site.store.BlogsByOwner(user.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatal(err)
	}
	keep := blogs[0]
	keepPost := site.createPost(t, keep, user.ID, "keep", "Keep")
	doomed := site.createBlog(t, user.ID, "doomed", "Doomed Blog", "")
	post := site.createPost(t, doomed, user.ID, "doomed-post", "Doomed")
	commentID, err := site.store.CreateComment(&model.Comment{
		PostID: post.ID, UserID: user.ID, AuthorName: doomed.Title,
		Content: "<p>bye</p>", Status: "approved",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := site.store.FollowBlog(user.ID, doomed.ID); err != nil {
		t.Fatal(err)
	}

	site.login(t)
	csrf := site.csrfFrom(t, "/me/blogs")
	resp, body := site.postForm(t, "/me/blogs/"+strconv.FormatInt(doomed.ID, 10)+"/delete", url.Values{
		"csrf": {csrf},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("delete blog status = %d: %s", resp.StatusCode, body)
	}
	if loc := resp.Header.Get("Location"); loc != "/me/blogs?ok=admin.deleted" {
		t.Fatalf("delete redirect = %q", loc)
	}
	if _, err := site.store.BlogByID(doomed.ID); err == nil {
		t.Fatal("deleted blog still exists")
	}
	if _, err := site.store.PostByID(post.ID); err == nil {
		t.Fatal("deleted blog post still exists")
	}
	if _, err := site.store.CommentByID(commentID); err == nil {
		t.Fatal("deleted blog comment still exists")
	}
	if follows, err := site.store.IsFollowing(user.ID, doomed.ID); err != nil || follows {
		t.Fatalf("deleted blog follow = %v, %v", follows, err)
	}
	if _, err := site.store.PostByID(keepPost.ID); err != nil {
		t.Fatalf("unrelated post was deleted: %v", err)
	}
	resp, _ = site.get(t, "/doomed/")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("deleted blog page status = %d, want 404", resp.StatusCode)
	}
}

func TestBlogDeletionPermissions(t *testing.T) {
	site := newTestSite(t)
	admin := site.bootstrap(t)
	adminBlogs, err := site.store.BlogsByOwner(admin.ID)
	if err != nil || len(adminBlogs) == 0 {
		t.Fatal(err)
	}
	member := site.createMember(t, "member", "member-password")
	memberBlog := site.createBlog(t, member.ID, "member-blog", "Member Blog", "")
	site.loginAs(t, "member", "member-password")
	csrf := site.csrfFrom(t, "/me/blogs")

	resp, _ := site.postForm(t, "/me/blogs/"+strconv.FormatInt(adminBlogs[0].ID, 10)+"/delete", url.Values{
		"csrf": {csrf},
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("member deleting foreign blog status = %d, want 403", resp.StatusCode)
	}
	if _, err := site.store.BlogByID(adminBlogs[0].ID); err != nil {
		t.Fatalf("foreign blog was deleted: %v", err)
	}
	resp, _ = site.postForm(t, "/me/blogs/"+strconv.FormatInt(memberBlog.ID, 10)+"/delete", url.Values{
		"csrf": {csrf},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("member deleting own blog status = %d", resp.StatusCode)
	}
	if _, err := site.store.BlogByID(memberBlog.ID); err == nil {
		t.Fatal("member's own blog was not deleted")
	}
}

func TestDisabledUserAPITokenIsRejected(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	user := site.createMember(t, "apiuser", "apiuser-password")
	raw := "disabled-token"
	if err := site.store.CreateAPIToken(user.ID, "cli", security.TokenHash(raw), raw); err != nil {
		t.Fatal(err)
	}
	if err := site.store.SetUserRoleStatus(user.ID, "author", "disabled"); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodGet, site.server.URL+"/api/v1/me", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Token "+raw)
	resp, err := site.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
}

func TestActivityPubHidesDrafts(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	blog := &model.Blog{
		OwnerID: user.ID, Alias: "draft-blog", Title: "Drafts", APEnabled: true,
		Language: "en",
	}
	blogID, err := site.store.CreateBlog(blog)
	if err != nil {
		t.Fatal(err)
	}
	blog.ID = blogID
	post := &model.Post{
		BlogID: blog.ID, AuthorID: user.ID, Slug: "secret", Title: "Secret draft",
		ContentHTML: "<p>not published</p>", ContentText: "not published",
		Status: "draft",
	}
	postID, err := site.store.CreatePost(post)
	if err != nil {
		t.Fatal(err)
	}
	resp, _ := site.get(t, "/ap/draft-blog/activities/create-"+strconv.FormatInt(postID, 10))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("draft activity status = %d, want 404", resp.StatusCode)
	}
}

func TestCSVSafe(t *testing.T) {
	for _, value := range []string{"=cmd", "+1", "-1", "@SUM", "\tfoo", "\rfoo"} {
		if got := csvSafe(value); !strings.HasPrefix(got, "'") {
			t.Errorf("csvSafe(%q) = %q, want a leading quote", value, got)
		}
	}
	if got := csvSafe("normal@example.com"); got != "normal@example.com" {
		t.Errorf("csvSafe changed a safe value: %q", got)
	}
}

func TestAdminBackupStatusPage(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	site.login(t)
	resp, body := site.get(t, "/admin/backup")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	for _, want := range []string{"备份还原", "备份模式", "还原模式", "备份与还原历史"} {
		if !strings.Contains(body, want) {
			t.Errorf("backup page does not contain %q", want)
		}
	}
	// the old object-storage status table is gone
	if strings.Contains(body, "Retention") || strings.Contains(body, "Bucket") {
		t.Errorf("backup page still shows the removed object-storage status")
	}
}

func TestMemberCannotOpenBackupStatus(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	site.createMember(t, "member", "member-password")
	site.loginAs(t, "member", "member-password")
	resp, _ := site.get(t, "/admin/backup")
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("status = %d, want a redirect", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/me/posts" {
		t.Fatalf("location = %q", loc)
	}
}

func TestPostPageHasSocialMetadata(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	blogs, err := site.store.BlogsByOwner(user.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatal(err)
	}
	blog := blogs[0]
	post := &model.Post{
		BlogID: blog.ID, AuthorID: user.ID, Slug: "hello", Title: "Hello \"world\"",
		Summary: "A short summary", ContentHTML: "<p>body</p>", ContentText: "body",
		Status: "published", PublishedAt: "2026-02-03T04:05:06Z",
	}
	id, err := site.store.CreatePost(post)
	if err != nil {
		t.Fatal(err)
	}
	post.ID = id
	post.BlogAlias = blog.Alias
	resp, body := site.get(t, post.Path())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	for _, want := range []string{
		`<meta property="og:type" content="article">`,
		`<meta property="og:url" content="http://example.test/`,
		`<meta name="twitter:card" content="summary">`,
		`<script type="application/ld+json">`,
		`"@type":"BlogPosting"`,
		`"headline":"Hello \"world\""`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("post page does not contain %q", want)
		}
	}
	// Anonymous pages are shared between visitors, so the inline JSON-LD is
	// authorised by a hash of its content instead of a per-request nonce.
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self' 'sha256-") {
		t.Fatalf("CSP does not allow the JSON-LD hash: %q", csp)
	}
	if strings.Contains(body, `nonce="`) {
		t.Error("a shared page must not carry a per-request nonce")
	}
	if strings.Contains(body, "<script>") {
		t.Error("an inline script without a hash would be blocked by the CSP")
	}
}

func TestScheduledPostIsPublishedByWorker(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	blogs, err := site.store.BlogsByOwner(user.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatal(err)
	}
	blog := blogs[0]
	site.login(t)
	csrf := site.csrfFrom(t, "/me/posts/new")
	resp, body := site.postForm(t, "/me/posts", url.Values{
		"csrf":         {csrf},
		"title":        {"Scheduled"},
		"content_md":   {"later"},
		"status":       {"published"},
		"blog_id":      {strconv.FormatInt(blog.ID, 10)},
		"scheduled_at": {time.Now().UTC().Add(time.Hour).Format("2006-01-02T15:04")},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	posts, err := site.store.ListPosts(blog.ID, "", 0, 0, 10)
	if err != nil || len(posts) == 0 {
		t.Fatal(err)
	}
	p := posts[0]
	if p.Status != "draft" || p.ScheduledAt == "" || p.PublishedAt != "" {
		t.Fatalf("scheduled post = %+v", p)
	}
	// Move the due time into the past and run the worker once.
	p.ScheduledAt = time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	if err := site.store.UpdatePost(p); err != nil {
		t.Fatal(err)
	}
	site.app.publishDuePosts()
	p, err = site.store.PostByID(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if p.Status != "published" || p.ScheduledAt != "" || p.PublishedAt == "" {
		t.Fatalf("post after worker = %+v", p)
	}
}

func TestPostRevisionAndRestore(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	blogs, err := site.store.BlogsByOwner(user.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatal(err)
	}
	blog := blogs[0]
	post := &model.Post{
		BlogID: blog.ID, AuthorID: user.ID, Slug: "revised", Title: "Original",
		ContentMD: "first body", ContentHTML: "<p>first body</p>", ContentText: "first body",
		Status: "draft",
	}
	id, err := site.store.CreatePost(post)
	if err != nil {
		t.Fatal(err)
	}
	site.login(t)
	csrf := site.csrfFrom(t, "/admin/posts/"+strconv.FormatInt(id, 10)+"/edit")
	resp, body := site.postForm(t, "/admin/posts/"+strconv.FormatInt(id, 10), url.Values{
		"csrf":       {csrf},
		"title":      {"Rewritten"},
		"content_md": {"second body"},
		"status":     {"draft"},
		"blog_id":    {strconv.FormatInt(blog.ID, 10)},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("update status = %d: %s", resp.StatusCode, body)
	}
	revisions, err := site.store.ListRevisions(id)
	if err != nil || len(revisions) != 1 {
		t.Fatalf("revisions = %v, %v", revisions, err)
	}
	if revisions[0].Title != "Original" || revisions[0].ContentMD != "first body" {
		t.Fatalf("revision = %+v", revisions[0])
	}
	resp, body = site.postForm(t, "/admin/posts/"+strconv.FormatInt(id, 10)+"/revisions/"+
		strconv.FormatInt(revisions[0].ID, 10)+"/restore", url.Values{"csrf": {csrf}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("restore status = %d: %s", resp.StatusCode, body)
	}
	got, err := site.store.PostByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "Original" || got.ContentMD != "first body" {
		t.Fatalf("post after restore = %+v", got)
	}
	revisions, err = site.store.ListRevisions(id)
	if err != nil || len(revisions) != 2 {
		t.Fatalf("revisions after restore = %v, %v", revisions, err)
	}
	if revisions[0].ContentMD != "second body" {
		t.Fatalf("restored-away content was not kept: %+v", revisions[0])
	}
}

func TestPostOGImageUsesFirstImage(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	blogs, err := site.store.BlogsByOwner(user.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatal(err)
	}
	blog := blogs[0]
	post := &model.Post{
		BlogID: blog.ID, AuthorID: user.ID, Slug: "with-image", Title: "Image",
		ContentHTML: `<p><img src="/media/images/a.png" alt="a"></p>`,
		ContentText: "image", Status: "published", PublishedAt: "2026-01-01T00:00:00Z",
	}
	id, err := site.store.CreatePost(post)
	if err != nil {
		t.Fatal(err)
	}
	post.ID = id
	post.BlogAlias = blog.Alias
	_, body := site.get(t, post.Path())
	want := `<meta property="og:image" content="http://example.test/media/images/a.png">`
	if !strings.Contains(body, want) {
		t.Fatalf("og:image missing: %s", want)
	}
	if !strings.Contains(body, `<meta name="twitter:card" content="summary_large_image">`) {
		t.Fatal("twitter card was not upgraded for an image post")
	}
}

func TestGuestLinkFarmIsHeldForReview(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	blogs, err := site.store.BlogsByOwner(user.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatal(err)
	}
	blog := blogs[0]
	post := &model.Post{
		BlogID: blog.ID, AuthorID: user.ID, Slug: "spammy", Title: "Spammy",
		ContentHTML: "<p>body</p>", ContentText: "body", Status: "published",
		PublishedAt: "2026-01-01T00:00:00Z",
	}
	id, err := site.store.CreatePost(post)
	if err != nil {
		t.Fatal(err)
	}
	post.ID = id
	post.BlogAlias = blog.Alias
	setBlogComments(t, site, blog, true, true, true)
	path := post.Path()
	csrf := site.csrfFrom(t, path)
	content := "buy http://a.example http://b.example http://c.example http://d.example"
	resp, body := site.postForm(t, "/comment/"+blog.Alias+"/"+strconv.FormatInt(id, 10), url.Values{
		"csrf":         {csrf},
		"author_name":  {"Spammer"},
		"author_email": {"spam@example.com"},
		"content":      {content},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("comment status = %d: %s", resp.StatusCode, body)
	}
	var status string
	if err := site.store.DB().QueryRow(`SELECT status FROM comments WHERE post_id=?`, id).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "spam" {
		t.Fatalf("status = %q, want spam", status)
	}
}

func TestDuplicateGuestCommentIsIgnored(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	blogs, err := site.store.BlogsByOwner(user.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatal(err)
	}
	blog := blogs[0]
	post := &model.Post{
		BlogID: blog.ID, AuthorID: user.ID, Slug: "dupe", Title: "Dupe",
		ContentHTML: "<p>body</p>", ContentText: "body", Status: "published",
		PublishedAt: "2026-01-01T00:00:00Z",
	}
	id, err := site.store.CreatePost(post)
	if err != nil {
		t.Fatal(err)
	}
	post.ID = id
	post.BlogAlias = blog.Alias
	setBlogComments(t, site, blog, true, true, true)
	csrf := site.csrfFrom(t, post.Path())
	values := url.Values{
		"csrf":         {csrf},
		"author_name":  {"Guest"},
		"author_email": {"guest@example.com"},
		"content":      {"same words"},
	}
	for i := 0; i < 2; i++ {
		resp, body := site.postForm(t, "/comment/"+blog.Alias+"/"+strconv.FormatInt(id, 10), values)
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("comment %d status = %d: %s", i, resp.StatusCode, body)
		}
	}
	var n int
	if err := site.store.DB().QueryRow(`SELECT COUNT(*) FROM comments WHERE post_id=?`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("duplicate comment stored %d times", n)
	}
}

func TestRegistrationDailyLimitExcludesAdminCreatedUsers(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	if err := site.store.SetSetting("registration_open", "1"); err != nil {
		t.Fatal(err)
	}
	if err := site.store.SetSetting("registration_daily_limit", "1"); err != nil {
		t.Fatal(err)
	}
	// An administrator-created account must neither be limited nor consume
	// the public quota.
	if _, err := site.store.CreateUser(&model.User{
		Username: "invited", Email: "invited@example.com", PasswordHash: "hash",
		DisplayName: "invited", Role: "author", Status: "active", Language: "en",
		CreatedByAdmin: true,
	}); err != nil {
		t.Fatal(err)
	}
	register := func(username string) (*http.Response, string) {
		csrf := site.csrfFrom(t, "/register")
		return site.postForm(t, "/register", url.Values{
			"csrf":             {csrf},
			"username":         {username},
			"email":            {username + "@example.com"},
			"password":         {"registration-pass"},
			"password_confirm": {"registration-pass"},
		})
	}
	resp, body := register("first")
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("first registration = %d: %s", resp.StatusCode, body)
	}
	// Sign out so the register page is reachable for the next attempt.
	csrf := site.csrfFrom(t, "/")
	if resp, body := site.postForm(t, "/logout", url.Values{"csrf": {csrf}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("logout = %d: %s", resp.StatusCode, body)
	}
	resp, body = register("second")
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second registration = %d, want 429: %s", resp.StatusCode, body)
	}
}

func TestAdminUserCreateBypassesRegistrationLimit(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	if err := site.store.SetSetting("registration_daily_limit", "1"); err != nil {
		t.Fatal(err)
	}
	// Fill the public quota with a self-registered account.
	if _, err := site.store.CreateUser(&model.User{
		Username: "public", Email: "public@example.com", PasswordHash: "hash",
		DisplayName: "public", Role: "author", Status: "active", Language: "en",
	}); err != nil {
		t.Fatal(err)
	}
	site.login(t)
	csrf := site.csrfFrom(t, "/admin/users")
	resp, body := site.postForm(t, "/admin/users", url.Values{
		"csrf":     {csrf},
		"username": {"byadmin"},
		"email":    {"byadmin@example.com"},
		"password": {"admin-made-pass"},
		"role":     {"author"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("admin create = %d: %s", resp.StatusCode, body)
	}
	if _, err := site.store.UserByUsername("byadmin"); err != nil {
		t.Fatalf("admin-created user missing: %v", err)
	}
}

func TestDailyPostLimit(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	blogs, err := site.store.BlogsByOwner(user.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatal(err)
	}
	if err := site.store.SetSetting("daily_post_limit", "2"); err != nil {
		t.Fatal(err)
	}
	site.login(t)
	create := func(title string) (*http.Response, string) {
		csrf := site.csrfFrom(t, "/me/posts/new")
		return site.postForm(t, "/me/posts", url.Values{
			"csrf":       {csrf},
			"title":      {title},
			"content_md": {"body"},
			"status":     {"published"},
			"blog_id":    {strconv.FormatInt(blogs[0].ID, 10)},
		})
	}
	for i := 0; i < 2; i++ {
		resp, body := create("Post " + strconv.Itoa(i))
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("post %d = %d: %s", i, resp.StatusCode, body)
		}
	}
	resp, body := create("Too many")
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("third post = %d, want 429: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "上限") {
		t.Fatalf("limit message missing: %s", body)
	}
}

func TestAPIPostRespectsDailyLimit(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	blogs, err := site.store.BlogsByOwner(user.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatal(err)
	}
	if err := site.store.SetSetting("daily_post_limit", "1"); err != nil {
		t.Fatal(err)
	}
	post := &model.Post{
		BlogID: blogs[0].ID, AuthorID: user.ID, Slug: "first", Title: "First",
		ContentHTML: "<p>first</p>", ContentText: "first", Status: "draft",
	}
	if _, err := site.store.CreatePost(post); err != nil {
		t.Fatal(err)
	}
	raw := "limit-token"
	if err := site.store.CreateAPIToken(user.ID, "test", security.TokenHash(raw), raw); err != nil {
		t.Fatal(err)
	}
	resp, body := site.postJSON(t, "/api/v1/posts", raw, map[string]any{
		"blog":  blogs[0].Alias,
		"title": "Second",
		"body":  "second",
	})
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("API create = %d, want 429: %s", resp.StatusCode, body)
	}
}

func TestDailyLimitSettings(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	if got := site.store.Setting("registration_daily_limit", ""); got != "30" {
		t.Fatalf("default registration limit = %q, want 30", got)
	}
	if got := site.store.Setting("daily_post_limit", ""); got != "100" {
		t.Fatalf("default post limit = %q, want 100", got)
	}
	site.login(t)
	csrf := site.csrfFrom(t, "/admin/settings")
	resp, body := site.postForm(t, "/admin/settings", url.Values{
		"csrf":                     {csrf},
		"registration_open":        {"1"},
		"registration_daily_limit": {"0"},
		"daily_post_limit":         {"5"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("save = %d: %s", resp.StatusCode, body)
	}
	if got := site.store.Setting("registration_daily_limit", ""); got != "0" {
		t.Fatalf("registration limit = %q", got)
	}
	if got := site.store.Setting("daily_post_limit", ""); got != "5" {
		t.Fatalf("post limit = %q", got)
	}
	// Invalid input is rejected without changing the stored value.
	resp, _ = site.postForm(t, "/admin/settings", url.Values{
		"csrf":                     {csrf},
		"registration_open":        {"1"},
		"registration_daily_limit": {"many"},
		"daily_post_limit":         {"9"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("invalid save = %d", resp.StatusCode)
	}
	if got := site.store.Setting("daily_post_limit", ""); got != "5" {
		t.Fatalf("invalid input changed post limit to %q", got)
	}
}

func TestAPITokenShownInTableOnceAndCopyable(t *testing.T) {
	site := newTestSite(t)
	admin := site.bootstrap(t)
	site.login(t)

	csrf := site.csrfFrom(t, "/me/profile")
	resp, body := site.postForm(t, "/me/profile/tokens", url.Values{
		"csrf": {csrf},
		"name": {"agent"},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create token status = %d", resp.StatusCode)
	}
	// first render: the full token appears inside the tokens table row
	m := regexp.MustCompile(`class="token-value">([^<]+)<`).FindStringSubmatch(body)
	if len(m) != 2 {
		t.Fatalf("created token not shown in the table: %s", body)
	}
	full := m[1]
	if !strings.Contains(body, `data-copy="`+full+`"`) {
		t.Fatalf("table row lacks the copy button carrying the full token")
	}
	if !strings.Contains(body, "agent") {
		t.Fatalf("table row lacks the token name")
	}

	// later visits: only a partial form is visible, the copy button still
	// carries the full value
	_, later := site.get(t, "/me/profile")
	if strings.Contains(later, `class="token-value">`+full) {
		t.Fatalf("subsequent visit still shows the full token as text")
	}
	mask := full[:4] + "…" + full[len(full)-4:]
	if !strings.Contains(later, mask) {
		t.Fatalf("subsequent visit lacks the partial token %q", mask)
	}
	if !strings.Contains(later, `data-copy="`+full+`"`) {
		t.Fatalf("copy button lost the full token after reload")
	}

	// the token still authenticates API calls
	req, _ := http.NewRequest(http.MethodGet, site.server.URL+"/api/v1/me", nil)
	req.Header.Set("Authorization", "Bearer "+full)
	apiResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	apiResp.Body.Close()
	if apiResp.StatusCode != http.StatusOK {
		t.Fatalf("token auth status = %d", apiResp.StatusCode)
	}

	// legacy tokens (created before values were stored) cannot be copied
	if _, err := site.store.DB().Exec(
		`INSERT INTO api_tokens (token_hash,user_id,name,created_at) VALUES (?,?,?,?)`,
		security.TokenHash("legacy-raw"), admin.ID, "legacy", time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	_, withLegacy := site.get(t, "/me/profile")
	if !strings.Contains(withLegacy, "legacy") {
		t.Fatalf("legacy token row missing")
	}
	if n := strings.Count(withLegacy, "data-copy="); n != 1 {
		t.Fatalf("legacy token should render no copy button, copy buttons = %d", n)
	}
}

func TestBlogThemeIsPerBlogIndependentOfViewer(t *testing.T) {
	site := newTestSite(t)
	admin := site.bootstrap(t)
	blogs, err := site.store.BlogsByOwner(admin.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatalf("admin blogs: %v", err)
	}
	adminBlog := blogs[0]

	// Custom CSS must pass sanitization (no "<", "@import", etc.)
	adminCSS := ".custom-marker{color:red}"
	if err := site.store.SetBlogTheme(adminBlog.ID, "dark", adminCSS); err != nil {
		t.Fatal(err)
	}
	member := site.createMember(t, "member", "member-password")
	memberBlog := site.createBlog(t, member.ID, "member-blog", "Member Blog", "")
	if err := site.store.SetBlogTheme(memberBlog.ID, "paper", ""); err != nil {
		t.Fatal(err)
	}

	// Anonymous visitor sees the blog's own theme and custom CSS.
	resp, anon := site.get(t, "/"+adminBlog.Alias+"/")
	if resp.StatusCode != 200 {
		t.Fatalf("blog page = %d", resp.StatusCode)
	}
	if !strings.Contains(anon, "/themes/dark.css") || !strings.Contains(anon, adminCSS) {
		t.Fatalf("anonymous view does not use the blog's own theme/custom css")
	}

	// Signed-in admin sees another blog with that blog's theme, too.
	site.login(t)
	_, seen := site.get(t, "/member-blog/")
	if !strings.Contains(seen, "/themes/paper.css") {
		t.Fatalf("admin viewing member blog did not get paper theme")
	}

	// Site home never follows the viewer's own blog theme (site default only).
	_, home := site.get(t, "/")
	if strings.Contains(home, "/themes/paper.css") || strings.Contains(home, "/themes/dark.css") {
		t.Fatalf("home page leaked a personal blog theme")
	}
	if !strings.Contains(home, "/themes/default.css") {
		t.Fatalf("home page does not use the site default theme")
	}

	// Member's own view: home still site default, other blog still dark.
	site.client.Jar, _ = cookiejar.New(nil)
	site.loginAs(t, "member", "member-password")
	_, memberHome := site.get(t, "/")
	if strings.Contains(memberHome, "/themes/paper.css") || !strings.Contains(memberHome, "/themes/default.css") {
		t.Fatalf("member home page should use the site default theme, not their blog theme")
	}
	_, memberView := site.get(t, "/"+adminBlog.Alias+"/")
	if !strings.Contains(memberView, "/themes/dark.css") || !strings.Contains(memberView, adminCSS) {
		t.Fatalf("member viewing admin blog did not get dark theme + custom css")
	}
	_, ownView := site.get(t, "/member-blog/")
	if !strings.Contains(ownView, "/themes/paper.css") {
		t.Fatalf("member own blog should use its paper theme")
	}

	// Blog settings page explains the theme/custom CSS relationship and
	// offers the initial template (load button + view link).
	site.client.Jar, _ = cookiejar.New(nil)
	site.login(t)
	_, settings := site.get(t, "/me/blogs")
	for _, want := range []string{
		"博客主题", "自定义 CSS", "初始模板", "data-fill-theme-css",
		"data-theme-css-link", `href="/themes/dark.css"`, "载入所选主题 CSS 作为模板",
	} {
		if !strings.Contains(settings, want) {
			t.Errorf("blog settings page missing %q", want)
		}
	}

	// The theme stylesheet itself is available as the template.
	resp, css := site.get(t, "/themes/dark.css")
	if resp.StatusCode != 200 || !strings.Contains(css, "--bg") {
		t.Fatalf("theme css endpoint: status=%d len=%d", resp.StatusCode, len(css))
	}
}
