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
	if err := site.store.CreateAPIToken(user.ID, "test", security.TokenHash(raw)); err != nil {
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

func TestMemberCannotChangeSiteCommentSettings(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	site.createMember(t, "member", "member-password")
	site.loginAs(t, "member", "member-password")
	csrf := site.csrfFrom(t, "/me/blogs")
	resp, _ := site.postForm(t, "/me/blogs/comments", url.Values{
		"csrf":             {csrf},
		"comments_enabled": {"0"},
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("member comment settings status = %d, want 403", resp.StatusCode)
	}
	if got := site.store.Setting("comments_enabled", ""); got != "1" {
		t.Fatalf("comments_enabled = %q, want unchanged", got)
	}
}

func TestAdminCanChangeSiteCommentSettings(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	site.login(t)
	csrf := site.csrfFrom(t, "/me/blogs")
	resp, _ := site.postForm(t, "/me/blogs/comments", url.Values{
		"csrf":             {csrf},
		"comments_enabled": {"0"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("admin comment settings status = %d", resp.StatusCode)
	}
	if got := site.store.Setting("comments_enabled", ""); got != "0" {
		t.Fatalf("comments_enabled = %q", got)
	}
}

func TestDisabledUserAPITokenIsRejected(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	user := site.createMember(t, "apiuser", "apiuser-password")
	raw := "disabled-token"
	if err := site.store.CreateAPIToken(user.ID, "cli", security.TokenHash(raw)); err != nil {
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
	if err := site.store.SetSetting("comments_guest", "1"); err != nil {
		t.Fatal(err)
	}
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
	if err := site.store.SetSetting("comments_guest", "1"); err != nil {
		t.Fatal(err)
	}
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
	if err := site.store.CreateAPIToken(user.ID, "test", security.TokenHash(raw)); err != nil {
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
