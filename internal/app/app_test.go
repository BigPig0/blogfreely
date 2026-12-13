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
	"strings"
	"testing"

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
	csrf := s.csrfFrom(t, "/login")
	resp, body := s.postForm(t, "/login", url.Values{
		"csrf":     {csrf},
		"login":    {testAdminUser},
		"password": {testAdminPassword},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login status %d: %s", resp.StatusCode, body)
	}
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
		Slug string `json:"slug"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatal(err)
	}

	resp, body = site.get(t, "/"+blogs[0].Alias+"/"+created.Slug)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("public post status = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "Hello API") {
		t.Fatal("public post page does not contain the title")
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
	if _, err := site.store.CreatePost(post); err != nil {
		t.Fatal(err)
	}
	site.login(t)
	path := "/" + blog.Alias + "/comment-target"
	csrf := site.csrfFrom(t, path)
	resp, body := site.postForm(t, "/comment/"+blog.Alias+"/comment-target", url.Values{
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
