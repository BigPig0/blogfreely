package app

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"blogfreely/internal/model"
	"blogfreely/internal/store"
)

func TestPostSlugValidation(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	site.login(t)
	user, err := site.store.UserByUsername(testAdminUser)
	if err != nil {
		t.Fatal(err)
	}
	blogs, err := site.store.BlogsByOwner(user.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatalf("blogs: %v", err)
	}
	blog := blogs[0]

	postFormValues := func(csrf, slug, title string) url.Values {
		return url.Values{
			"csrf":       {csrf},
			"title":      {title},
			"slug":       {slug},
			"content_md": {"body text"},
			"status":     {"draft"},
			"blog_id":    {strconv.FormatInt(blog.ID, 10)},
		}
	}

	csrf := site.csrfFrom(t, "/me/posts/new")
	resp, _ := site.postForm(t, "/me/posts", postFormValues(csrf, "Bad_Slug", "Invalid"))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid slug create = %d, want 400", resp.StatusCode)
	}
	posts, err := site.store.ListPosts(blog.ID, "", 0, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(posts) != 0 {
		t.Fatalf("invalid slug post was created: %+v", posts[0])
	}

	resp, _ = site.postForm(t, "/me/posts", postFormValues(csrf, "good-slug", "Good"))
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("valid slug create = %d, want 303", resp.StatusCode)
	}

	// A legacy post with a non-conforming slug must remain editable while
	// its slug is unchanged.
	legacy := &model.Post{
		BlogID: blog.ID, AuthorID: user.ID, Slug: "Legacy_Slug", Title: "Legacy",
		ContentHTML: "<p>body</p>", ContentText: "body", Status: "draft",
	}
	if _, err := site.store.CreatePost(legacy); err != nil {
		t.Fatal(err)
	}
	update := func(slug string) int {
		form := postFormValues(csrf, slug, "Edited")
		resp, _ := site.postForm(t, "/me/posts/"+strconv.FormatInt(legacy.ID, 10), form)
		return resp.StatusCode
	}
	if got := update("Legacy_Slug"); got != http.StatusSeeOther {
		t.Fatalf("legacy slug update = %d, want 303", got)
	}
	if got := update("Still Bad"); got != http.StatusBadRequest {
		t.Fatalf("invalid slug change = %d, want 400", got)
	}
	got, err := site.store.PostByID(legacy.ID)
	if err != nil || got.Slug != "Legacy_Slug" {
		t.Fatalf("legacy slug changed: %+v, %v", got, err)
	}
}

func TestStaleSessionCookieIsNeverCached(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	blog, post := publishPost(t, site, "hello", "Hello")

	anon := freshClient()
	path := site.server.URL + "/" + blog.Alias + "/" + post.Slug
	first, _ := getWith(t, anon, path, nil)
	if got := first.Header.Get("X-Page-Cache"); got != "MISS" {
		t.Fatalf("first request = %q", got)
	}
	fresh, _ := getWith(t, anon, path, nil)
	if got := fresh.Header.Get("X-Page-Cache"); got != "HIT" {
		t.Fatalf("fresh request = %q", got)
	}

	stale, body := getWith(t, anon, path, http.Header{"Cookie": {"bf_session=not-a-real-session"}})
	if stale.StatusCode != http.StatusOK {
		t.Fatalf("stale session status = %d", stale.StatusCode)
	}
	if stale.Header.Get("Set-Cookie") == "" {
		t.Fatal("stale session did not clear its cookie")
	}
	if cc := stale.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("stale session Cache-Control = %q, want no-store", cc)
	}
	if strings.Contains(body, "bf_session") {
		t.Fatal("response with Set-Cookie was stored/leaked")
	}
	// The shared anonymous cache is still usable and does not carry the
	// cookie-clearing header.
	after, _ := getWith(t, anon, path, nil)
	if got := after.Header.Get("X-Page-Cache"); got != "HIT" {
		t.Fatalf("cache after stale request = %q", got)
	}
	if c := after.Header.Get("Set-Cookie"); c != "" {
		t.Fatalf("cached response carries Set-Cookie: %q", c)
	}
}

func TestSanitizeNextRejectsOpenRedirects(t *testing.T) {
	bad := []string{
		"", "https://evil.example/", "//evil.example", "/\\evil.example",
		"/\r\nLocation: https://evil.example", "/ok\nnext", "javascript:alert(1)",
	}
	for _, in := range bad {
		if got := sanitizeNext(in); got != "" {
			t.Errorf("sanitizeNext(%q) = %q, want empty", in, got)
		}
	}
	for _, in := range []string{"/", "/admin/posts?page=2", "/zh/?q=1"} {
		if got := sanitizeNext(in); got != in {
			t.Errorf("sanitizeNext(%q) = %q", in, got)
		}
	}

	site := newTestSite(t)
	req := httptest.NewRequest(http.MethodGet, "http://example.test//evil.example?lang=en", nil)
	rec := httptest.NewRecorder()
	site.app.langMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("lang redirect fell through")
	})).ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("lang redirect status = %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/" {
		t.Fatalf("lang redirect Location = %q, want /", loc)
	}
}

func TestTagLinksUseSlugsAndUnknownTagIs404(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	blog, post := publishPost(t, site, "tagged", "Tagged")
	if err := site.store.SetPostTags(post.ID, []string{"Go 语言"}); err != nil {
		t.Fatal(err)
	}
	slug := store.TagSlug("Go 语言")
	if slug != "go-语言" {
		t.Fatalf("tag slug = %q", slug)
	}
	resp, body := site.get(t, "/"+blog.Alias+"/"+post.Slug)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post page status = %d", resp.StatusCode)
	}
	rawHref := "/" + blog.Alias + "/tag/" + slug
	escapedHref := "/" + blog.Alias + "/tag/" + strings.ToLower(url.PathEscape(slug))
	if !strings.Contains(body, `href="`+rawHref+`"`) && !strings.Contains(body, `href="`+escapedHref+`"`) {
		t.Fatalf("post page missing tag link %q (or %q)", rawHref, escapedHref)
	}
	resp, _ = site.get(t, "/"+blog.Alias+"/tag/"+url.PathEscape(slug))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tag page status = %d", resp.StatusCode)
	}
	resp, _ = site.get(t, "/"+blog.Alias+"/tag/does-not-exist")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown tag status = %d, want 404", resp.StatusCode)
	}
}

func TestPageCacheGenerationRejectsStaleRender(t *testing.T) {
	c := newPageCache()
	gen := c.snapshotGeneration()
	e := &cachedPage{header: http.Header{}, body: []byte("old"), expires: time.Now().Add(time.Minute)}
	c.flush()
	c.put("k", e, gen)
	if _, ok := c.get("k"); ok {
		t.Fatal("entry rendered before a flush was stored")
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				key := "k" + strconv.Itoa(i%3)
				gen := c.snapshotGeneration()
				c.put(key, &cachedPage{header: http.Header{}, body: []byte("x"), expires: time.Now().Add(time.Minute)}, gen)
				c.get(key)
				if j%50 == 0 {
					c.flush()
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestSyncHistoryConcurrentWritesDoNotLoseEntries(t *testing.T) {
	site := newTestSite(t)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			site.app.recordSync("测试", "entry-"+strconv.Itoa(i))
		}(i)
	}
	wg.Wait()
	entries := site.app.readHistory()
	if len(entries) != 16 {
		t.Fatalf("history entries = %d, want 16", len(entries))
	}
}

func TestExportMediaConfinedAndRejectsSymlinks(t *testing.T) {
	site := newTestSite(t)
	media := site.app.cfg.MediaDir()
	if err := os.MkdirAll(media, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(media, "ok.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(media, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(media, "dir-link")); err != nil {
		t.Fatal(err)
	}

	if _, err := confinedMediaPath(media, "ok.txt"); err != nil {
		t.Fatalf("normal file rejected: %v", err)
	}
	for _, bad := range []string{"link.txt", "dir-link/secret.txt", "../secret.txt", "/etc/passwd", "", "ok/"} {
		if got, err := confinedMediaPath(media, bad); err == nil {
			t.Fatalf("path %q accepted as %q", bad, got)
		}
	}

	if err := site.app.updateSyncConfig(func(c *localSyncConfig) {
		c.BackupMode = true
		c.BackupToken = "backup-key"
	}); err != nil {
		t.Fatal(err)
	}
	do := func(path string) (*http.Response, string) {
		req, err := http.NewRequest(http.MethodGet, site.server.URL+"/api/v1/export/media/file?path="+url.QueryEscape(path), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer backup-key")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}
	resp, body := do("ok.txt")
	if resp.StatusCode != http.StatusOK || body != "hello" {
		t.Fatalf("media export = %d %q", resp.StatusCode, body)
	}
	sum := sha256.Sum256([]byte("hello"))
	if got := resp.Header.Get("X-Media-SHA256"); got != hex.EncodeToString(sum[:]) {
		t.Fatalf("X-Media-SHA256 = %q", got)
	}
	if resp, _ := do("link.txt"); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("symlink export status = %d, want 400", resp.StatusCode)
	}
}

func TestMediaHandlerConfinesAndCaches(t *testing.T) {
	site := newTestSite(t)
	media := site.app.cfg.MediaDir()
	if err := os.MkdirAll(media, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(media, "ok.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(media, "link.txt")); err != nil {
		t.Fatal(err)
	}

	resp, body := site.get(t, "/media/ok.txt")
	if resp.StatusCode != http.StatusOK || body != "hello" {
		t.Fatalf("media response = %d %q", resp.StatusCode, body)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("existing media Cache-Control = %q", cc)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
		t.Fatalf("existing media CSP = %q", csp)
	}

	for _, path := range []string{"/media/missing.txt", "/media/link.txt"} {
		resp, body := site.get(t, path)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s status = %d, want 404", path, resp.StatusCode)
		}
		if strings.Contains(body, "secret") {
			t.Fatalf("%s leaked outside content", path)
		}
		if cc := resp.Header.Get("Cache-Control"); strings.Contains(cc, "immutable") || !strings.Contains(cc, "no-store") {
			t.Fatalf("%s Cache-Control = %q, want no-store without immutable", path, cc)
		}
	}
}
