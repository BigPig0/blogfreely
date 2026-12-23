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
	testAdminUser     = "boss"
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
	if err := s.app.Bootstrap("Test Site", testAdminUser, testAdminPassword); err != nil {
		t.Fatal(err)
	}
	// Mirror a migrated deployment: the admin account lives in admins (no
	// email), while an ordinary site account with its own profile may share
	// the same username.
	hash, err := security.HashPassword(testAdminPassword)
	if err != nil {
		t.Fatal(err)
	}
	u := &model.User{
		Username: testAdminUser, Email: testAdminEmail, PasswordHash: hash,
		DisplayName: "Test Site", Role: "author", Status: "active",
		Language: "zh-CN", EmailVerified: true, CreatedByAdmin: true,
	}
	if err := s.app.initNewUserProfile(u); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.CreateUser(u); err != nil {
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
	s.adminLogin(t)
}

// adminLogin signs into the separate back-office account system. Its cookie
// is independent from the site user session.
func (s *testSite) adminLogin(t *testing.T) {
	t.Helper()
	csrf := s.csrfFrom(t, "/admin/login")
	resp, body := s.postForm(t, "/admin/login", url.Values{
		"csrf":     {csrf},
		"username": {testAdminUser},
		"password": {testAdminPassword},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("admin login status %d: %s", resp.StatusCode, body)
	}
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

// createBlog sets the account's merged profile username/name/description and
// returns it as a *model.Blog for the profile/blog API.
func (s *testSite) createBlog(t *testing.T, ownerID int64, alias, title, description string) *model.Blog {
	t.Helper()
	if _, err := s.store.DB().Exec(`UPDATE users SET username=?, display_name=?, description=?, language='en' WHERE id=?`,
		alias, title, description, ownerID); err != nil {
		t.Fatal(err)
	}
	b, err := s.store.UserByID(ownerID)
	if err != nil {
		t.Fatal(err)
	}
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
	post.BlogAlias = blog.Username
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
	if loc := resp.Header.Get("Location"); loc != "/admin/login" {
		t.Fatalf("location = %q, want /admin/login", loc)
	}
}

func TestLoginLogoutFlowAndSeparateSessions(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)

	// Site login alone never opens the back office.
	site.loginAs(t, testAdminUser, testAdminPassword)
	resp, _ := site.get(t, "/admin")
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin/login" {
		t.Fatalf("site session on /admin = %d %q, want 303 /admin/login", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Separate admin login opens /admin without sharing the site session.
	site.adminLogin(t)
	resp, body := site.get(t, "/admin")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin status = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "Test Site") {
		t.Fatal("admin page does not show the site name")
	}
	if strings.Contains(body, `class="site-header"`) {
		t.Fatal("admin page still renders the public site header")
	}
	// Public pages never link to the admin console.
	for _, path := range []string{"/", "/" + testAdminUser + "/", "/login", "/archive"} {
		_, page := site.get(t, path)
		if strings.Contains(page, `href="/admin`) || strings.Contains(page, "管理后台") {
			t.Fatalf("site page %s links to the admin area", path)
		}
	}

	// Site logout does not sign out the independent admin session.
	csrf := site.csrfFrom(t, "/me/posts")
	resp, _ = site.postForm(t, "/logout", url.Values{"csrf": {csrf}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("site logout status = %d", resp.StatusCode)
	}
	if resp, _ = site.get(t, "/admin"); resp.StatusCode != http.StatusOK {
		t.Fatalf("admin after site logout = %d, want 200", resp.StatusCode)
	}
	// Admin login alone does not open the member writing area.
	site.client.Jar, _ = cookiejar.New(nil)
	site.adminLogin(t)
	if resp, _ := site.get(t, "/me/posts"); resp.StatusCode != http.StatusSeeOther || strings.HasPrefix(resp.Header.Get("Location"), "/me") {
		t.Fatalf("admin session on /me/posts = %d %q, want login redirect", resp.StatusCode, resp.Header.Get("Location"))
	}
	// Restore both sessions to test admin logout independently.
	site.loginAs(t, testAdminUser, testAdminPassword)

	// Admin logout ends the admin session only.
	adminCSRF := site.csrfFrom(t, "/admin")
	if resp, _ = site.postForm(t, "/admin/logout", url.Values{"csrf": {adminCSRF}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("admin logout = %d", resp.StatusCode)
	}
	if resp, _ = site.get(t, "/admin"); resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin/login" {
		t.Fatalf("admin after admin logout = %d %q", resp.StatusCode, resp.Header.Get("Location"))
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
		"password":  {"password123"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("setup status = %d: %s", resp.StatusCode, body)
	}
	admin, err := site.store.AdminByUsername("owner")
	if err != nil {
		t.Fatal(err)
	}
	if admin.PasswordHash == "" {
		t.Fatal("admin password hash missing")
	}
	// Admin accounts are not site accounts and have no email.
	if _, err := site.store.UserByUsername("owner"); err == nil {
		t.Fatal("setup created a site user for the admin account")
	}
	if got := site.store.Setting("site_name", ""); got != "My Blog" {
		t.Fatalf("site_name = %q", got)
	}
	if resp, _ := site.get(t, "/admin"); resp.StatusCode != http.StatusOK {
		t.Fatalf("setup did not establish admin session: %d", resp.StatusCode)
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
		"blog":   blogs[0].Username,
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
	if !strings.HasPrefix(created.URL, "/"+blogs[0].Username+"/") ||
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
	legacy, _ := site.get(t, "/"+blogs[0].Username+"/"+created.Slug)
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
	post.BlogAlias = blog.Username
	site.login(t)
	path := post.Path()
	csrf := site.csrfFrom(t, path)
	resp, body := site.postForm(t, "/comment/"+blog.Username+"/"+strconv.FormatInt(id, 10), url.Values{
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
	post.BlogAlias = blog.Username
	// Fetch the page first so a CSRF cookie exists; the missing token, not the
	// missing cookie, must be what rejects the request.
	if resp, _ := site.get(t, post.Path()); resp.StatusCode != http.StatusOK {
		t.Fatalf("post page status = %d", resp.StatusCode)
	}
	resp, _ := site.postForm(t, "/comment/"+blog.Username+"/"+strconv.FormatInt(id, 10), url.Values{
		"content": {"forged"},
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("comment without a token = %d, want 403", resp.StatusCode)
	}
}

func TestMemberCanChangeOwnProfileCommentSettings(t *testing.T) {
	site := newTestSite(t)
	admin := site.bootstrap(t)
	member := site.createMember(t, "member", "member-password")
	blog := site.createBlog(t, member.ID, "member-blog", "Member Blog", "Old description")
	if !blog.CommentsEnabled || blog.CommentsGuest || !blog.CommentsModeration {
		t.Fatalf("new profile comment defaults = enabled:%v guest:%v moderation:%v",
			blog.CommentsEnabled, blog.CommentsGuest, blog.CommentsModeration)
	}
	site.loginAs(t, "member-blog", "member-password")
	csrf := site.csrfFrom(t, "/me/profile")
	resp, body := site.postForm(t, "/me/profile", url.Values{
		"csrf":                {csrf},
		"settings_form":       {"1"},
		"display_name":        {"Member Blog"},
		"email":               {"member@example.com"},
		"language":            {"en"},
		"theme":               {"dark"},
		"description":         {"New description"},
		"custom_css":          {""},
		"comments_enabled":    {"0"},
		"comments_guest":      {"1"},
		"comments_moderation": {"0"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("update profile status = %d: %s", resp.StatusCode, body)
	}
	updated, err := site.store.BlogByID(blog.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Description != "New description" || updated.Theme != "dark" || updated.CommentsEnabled ||
		!updated.CommentsGuest || updated.CommentsModeration {
		t.Fatalf("updated profile = %+v", updated)
	}
	// Another account's profile was untouched.
	unchanged, err := site.store.BlogByID(admin.ID)
	if err != nil {
		t.Fatal(err)
	}
	if unchanged.Name() == "Hijacked" || !unchanged.CommentsEnabled {
		t.Fatalf("admin profile changed %+v", unchanged)
	}
}

func TestProfileCommentSettingsControlEachAccount(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	blogs, err := site.store.BlogsByOwner(user.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatalf("blogs: %v", err)
	}
	openBlog := blogs[0]
	quietMember := site.createMember(t, "quietuser", "quiet-password")
	quietBlog := site.createBlog(t, quietMember.ID, "quiet", "Quiet Blog", "")
	openPost := site.createPost(t, openBlog, user.ID, "open-post", "Open post")
	quietPost := site.createPost(t, quietBlog, quietMember.ID, "quiet-post", "Quiet post")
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
		t.Fatal("post on profile with guest comments disabled still renders a guest form token")
	}

	resp, body = site.postForm(t, "/comment/"+openBlog.Username+"/"+strconv.FormatInt(openPost.ID, 10), url.Values{
		"csrf":         {csrf[1]},
		"author_name":  {"Guest"},
		"author_email": {"guest@example.com"},
		"content":      {"approved right away"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("open profile comment status = %d: %s", resp.StatusCode, body)
	}
	var status string
	if err := site.store.DB().QueryRow(`SELECT status FROM comments WHERE post_id=?`, openPost.ID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "approved" {
		t.Fatalf("open profile comment status = %q, want approved", status)
	}

	resp, _ = site.postForm(t, "/comment/"+quietBlog.Username+"/"+strconv.FormatInt(quietPost.ID, 10), url.Values{
		"csrf":         {csrf[1]},
		"author_name":  {"Guest"},
		"author_email": {"guest@example.com"},
		"content":      {"should be rejected"},
	})
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(resp.Header.Get("Location"), "post.comment_closed") {
		t.Fatalf("closed profile comment redirect = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	var n int
	if err := site.store.DB().QueryRow(`SELECT COUNT(*) FROM comments WHERE post_id=?`, quietPost.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("closed profile stored %d comments", n)
	}
}

func TestFooterShowsCurrentBlogIdentity(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	second := site.createBlog(t, user.ID, "second", "Second Blog", "Second description")
	post := site.createPost(t, second, user.ID, "second-post", "Second post")

	client := freshClient()
	for _, path := range []string{"/" + second.Username + "/", post.Path()} {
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
	oldName := "Old Nick"
	if err := site.store.UpdateUserProfile(user.ID, oldName, user.Email, "en"); err != nil {
		t.Fatal(err)
	}
	second := site.createBlog(t, user.ID, "second", "Second Blog", "")
	post := site.createPost(t, second, user.ID, "authored", "Authored")
	got, err := site.store.PostByID(post.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.AuthorName != second.Name() {
		t.Fatalf("Post.AuthorName = %q, want blog title %q", got.AuthorName, second.Name())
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
		"blog": second.Username, "title": "API authored", "body": "body", "status": "published",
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
	if strings.Contains(body, `"name":"`+oldName+`"`) {
		t.Fatal("post author leaked the previous account display name")
	}
}

func TestCommentsUseAccountNickname(t *testing.T) {
	site := newTestSite(t)
	admin := site.bootstrap(t)
	blogs, err := site.store.BlogsByOwner(admin.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatalf("admin blogs: %v", err)
	}
	blog := blogs[0]
	post := site.createPost(t, blog, admin.ID, "nickname-post", "Nickname post")
	if err := site.store.UpdateUserProfile(admin.ID, "老编", admin.Email, "zh-CN"); err != nil {
		t.Fatal(err)
	}

	site.login(t)
	resp, body := site.get(t, post.Path())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post status = %d", resp.StatusCode)
	}
	if strings.Contains(body, `name="blog_id"`) {
		t.Fatal("comment form must not offer a blog identity anymore")
	}
	csrf := csrfInput.FindStringSubmatch(body)
	if len(csrf) != 2 {
		t.Fatal("no CSRF token on post page")
	}
	endpoint := "/comment/" + blog.Username + "/" + strconv.FormatInt(post.ID, 10)
	resp, body = site.postForm(t, endpoint, url.Values{
		"csrf":    {csrf[1]},
		"blog_id": {strconv.FormatInt(blog.ID, 10)}, // ignored: comments use the account nickname
		"content": {"comment as nickname"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("comment status = %d: %s", resp.StatusCode, body)
	}
	var commentID int64
	var author string
	if err := site.store.DB().QueryRow(
		`SELECT id, author_name FROM comments WHERE post_id=? ORDER BY id DESC LIMIT 1`,
		post.ID).Scan(&commentID, &author); err != nil {
		t.Fatal(err)
	}
	if author != "老编" {
		t.Fatalf("comment author = %q, want account nickname 老编", author)
	}

	// Admin replies are also signed with the nickname.
	replyCSRF := site.csrfFrom(t, "/me/comments")
	resp, body = site.postForm(t, "/me/comments/"+strconv.FormatInt(commentID, 10)+"/reply", url.Values{
		"csrf":    {replyCSRF},
		"content": {"reply as nickname"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("reply status = %d: %s", resp.StatusCode, body)
	}
	var replyAuthor string
	if err := site.store.DB().QueryRow(
		`SELECT author_name FROM comments WHERE parent_id=? ORDER BY id DESC LIMIT 1`,
		commentID).Scan(&replyAuthor); err != nil {
		t.Fatal(err)
	}
	if replyAuthor != "老编" {
		t.Fatalf("reply author = %q, want account nickname 老编", replyAuthor)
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
	user.APEnabled = true
	if err := site.store.UpdateUserSettings(user); err != nil {
		t.Fatal(err)
	}
	post := &model.Post{
		BlogID: user.ID, AuthorID: user.ID, Slug: "secret", Title: "Secret draft",
		ContentHTML: "<p>not published</p>", ContentText: "not published",
		Status: "draft",
	}
	postID, err := site.store.CreatePost(post)
	if err != nil {
		t.Fatal(err)
	}
	resp, _ := site.get(t, "/ap/"+user.Username+"/activities/create-"+strconv.FormatInt(postID, 10))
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
	if loc := resp.Header.Get("Location"); loc != "/admin/login" {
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
	post.BlogAlias = blog.Username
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
	post.BlogAlias = blog.Username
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
	post.BlogAlias = blog.Username
	setBlogComments(t, site, blog, true, true, true)
	path := post.Path()
	csrf := site.csrfFrom(t, path)
	content := "buy http://a.example http://b.example http://c.example http://d.example"
	resp, body := site.postForm(t, "/comment/"+blog.Username+"/"+strconv.FormatInt(id, 10), url.Values{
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
	post.BlogAlias = blog.Username
	setBlogComments(t, site, blog, true, true, true)
	csrf := site.csrfFrom(t, post.Path())
	values := url.Values{
		"csrf":         {csrf},
		"author_name":  {"Guest"},
		"author_email": {"guest@example.com"},
		"content":      {"same words"},
	}
	for i := 0; i < 2; i++ {
		resp, body := site.postForm(t, "/comment/"+blog.Username+"/"+strconv.FormatInt(id, 10), values)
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
		"blog":  blogs[0].Username,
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
	if err := site.store.SetUserTheme(adminBlog.ID, "dark", adminCSS); err != nil {
		t.Fatal(err)
	}
	member := site.createMember(t, "member", "member-password")
	memberBlog := site.createBlog(t, member.ID, "member-blog", "Member Blog", "")
	if err := site.store.SetUserTheme(memberBlog.ID, "paper", ""); err != nil {
		t.Fatal(err)
	}

	// Anonymous visitor sees the blog's own theme and custom CSS.
	resp, anon := site.get(t, "/"+adminBlog.Username+"/")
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
	site.loginAs(t, "member-blog", "member-password")
	_, memberHome := site.get(t, "/")
	if strings.Contains(memberHome, "/themes/paper.css") || !strings.Contains(memberHome, "/themes/default.css") {
		t.Fatalf("member home page should use the site default theme, not their blog theme")
	}
	_, memberView := site.get(t, "/"+adminBlog.Username+"/")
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
	_, settings := site.get(t, "/me/profile")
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

func TestSiteIdentitySettingsAndLogo(t *testing.T) {
	site := newTestSite(t)
	// Code defaults are Blogfreely, independent of any deployment's old name.
	if got := site.app.siteName(); got != "Blogfreely" {
		t.Fatalf("default site name = %q, want Blogfreely", got)
	}
	if got := site.app.siteDescription(); got != config.Default().SiteDescription {
		t.Fatalf("default site description = %q", got)
	}
	site.bootstrap(t)
	site.login(t)

	_, form := site.get(t, "/admin/settings")
	for _, want := range []string{
		"站点信息", "站点名称", "站点简介", "站点 Logo", `name="site_name"`,
		`name="site_description"`, `name="logo_file"`, `enctype="multipart/form-data"`,
	} {
		if !strings.Contains(form, want) {
			t.Errorf("settings form missing %q", want)
		}
	}

	csrf := site.csrfFrom(t, "/admin/settings")
	save := func(logo string) url.Values {
		return url.Values{
			"csrf":                     {csrf},
			"site_name":                {"我的站"},
			"site_description":         {"一句话简介"},
			"site_logo":                {logo},
			"registration_daily_limit": {"30"},
			"daily_post_limit":         {"100"},
		}
	}
	// invalid logo is rejected
	resp, _ := site.postForm(t, "/admin/settings", save("javascript:alert(1)"))
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(resp.Header.Get("Location"), "err=admin.invalid_logo") {
		t.Fatalf("invalid logo redirect = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	// empty name is rejected
	bad := save("")
	bad.Set("site_name", "  ")
	resp, _ = site.postForm(t, "/admin/settings", bad)
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(resp.Header.Get("Location"), "err=admin.invalid_site_name") {
		t.Fatalf("empty site name redirect = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	// save name, description and a logo URL
	resp, _ = site.postForm(t, "/admin/settings", save("/media/2026/12/logo.png"))
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(resp.Header.Get("Location"), "ok=admin.saved") {
		t.Fatalf("save settings redirect = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if site.app.siteName() != "我的站" || site.app.siteDescription() != "一句话简介" || site.app.siteLogo() != "/media/2026/12/logo.png" {
		t.Fatalf("settings not saved: name=%q desc=%q logo=%q", site.app.siteName(), site.app.siteDescription(), site.app.siteLogo())
	}
	_, home := site.get(t, "/")
	if !strings.Contains(home, `<img class="brand-logo" src="/media/2026/12/logo.png"`) ||
		!strings.Contains(home, "我的站") || !strings.Contains(home, "一句话简介") {
		t.Fatalf("home header/footer does not show the site identity")
	}

	// upload a logo image via the multipart settings form
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("csrf", csrf)
	_ = mw.WriteField("site_name", "我的站")
	_ = mw.WriteField("site_description", "一句话简介")
	_ = mw.WriteField("registration_daily_limit", "30")
	_ = mw.WriteField("daily_post_limit", "100")
	fw, err := mw.CreateFormFile("logo_file", "logo.png")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write([]byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0})
	_ = mw.Close()
	req, err := http.NewRequest(http.MethodPost, site.server.URL+"/admin/settings", &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	upResp, err := site.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	upResp.Body.Close()
	if upResp.StatusCode != http.StatusSeeOther || !strings.Contains(upResp.Header.Get("Location"), "ok=admin.saved") {
		t.Fatalf("logo upload redirect = %d %q", upResp.StatusCode, upResp.Header.Get("Location"))
	}
	logo := site.app.siteLogo()
	if !strings.HasPrefix(logo, "/media/") {
		t.Fatalf("uploaded logo setting = %q", logo)
	}
	if _, err := os.Stat(filepath.Join(site.app.cfg.MediaDir(), strings.TrimPrefix(logo, "/media/"))); err != nil {
		t.Fatalf("uploaded logo file missing: %v", err)
	}

	// clearing the logo falls back to the site name's first letter
	clear := save(logo)
	clear.Set("clear_logo", "1")
	resp, _ = site.postForm(t, "/admin/settings", clear)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("clear logo redirect = %d", resp.StatusCode)
	}
	if site.app.siteLogo() != "" {
		t.Fatalf("logo not cleared: %q", site.app.siteLogo())
	}
	_, home = site.get(t, "/")
	if strings.Contains(home, "brand-logo") || !strings.Contains(home, `<span class="brand-mark">我</span>`) {
		t.Fatalf("header did not fall back to the site initial")
	}
}

func TestBlogListingDoesNotRepeatAuthorBadge(t *testing.T) {
	site := newTestSite(t)
	admin := site.bootstrap(t)
	blogs, err := site.store.BlogsByOwner(admin.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatal(err)
	}
	blog := blogs[0]
	post := site.createPost(t, blog, admin.ID, "badge-post", "Badge Post")

	// Inside the blog's own listing the blog name is already the heading, so
	// the per-post author badge is hidden (same-blog marker + CSS).
	_, blogPage := site.get(t, "/"+blog.Username+"/")
	if !strings.Contains(blogPage, `class="post-list same-blog"`) {
		t.Fatal("blog listing missing the same-blog marker")
	}
	if strings.Contains(blogPage, `<a class="badge" href="/`+blog.Username+`/">`) {
		t.Fatal("blog listing repeats the blog/author badge on every post")
	}

	// Cross-blog listings still show which blog (author) each post is from.
	_, home := site.get(t, "/")
	if !strings.Contains(home, `<a class="badge" href="/`+blog.Username+`/">`) {
		t.Fatal("home feed lost the author badge")
	}
	// The post page keeps its author byline badge.
	_, postPage := site.get(t, post.Path())
	if !strings.Contains(postPage, `<a class="badge" href="/`+blog.Username+`/">`) {
		t.Fatal("post page lost the author byline badge")
	}
}
