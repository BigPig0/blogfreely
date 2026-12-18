package app

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"blogfreely/internal/model"
	"blogfreely/internal/webassets"
)

// freshClient returns a client with no cookies, i.e. a first-time visitor.
func freshClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// publishPost creates a published post on the bootstrap blog.
func publishPost(t *testing.T, site *testSite, slug, title string) (*model.Blog, *model.Post) {
	t.Helper()
	user, err := site.store.UserByUsername(testAdminUser)
	if err != nil {
		t.Fatal(err)
	}
	blogs, err := site.store.BlogsByOwner(user.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatalf("blogs: %v", err)
	}
	blog := blogs[0]
	post := &model.Post{
		BlogID: blog.ID, AuthorID: user.ID, Slug: slug, Title: title,
		ContentHTML: "<p>body</p>", ContentText: "body",
		Status: "published", PublishedAt: "2026-02-03T04:05:06Z",
	}
	if _, err := site.store.CreatePost(post); err != nil {
		t.Fatal(err)
	}
	return blog, post
}

func getWith(t *testing.T, client *http.Client, url string, header http.Header) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, vv := range header {
		for _, v := range vv {
			req.Header.Add(k, v)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

func TestPublicPageIsSharedBetweenVisitors(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	blog, _ := publishPost(t, site, "hello", "Hello")

	client := freshClient()
	first, body := getWith(t, client, site.server.URL+"/"+blog.Alias+"/", nil)
	if first.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", first.StatusCode)
	}
	if cc := first.Header.Get("Cache-Control"); !strings.Contains(cc, "s-maxage=300") {
		t.Fatalf("anonymous page is not shareable: %q", cc)
	}
	if first.Header.Get("ETag") == "" {
		t.Fatal("anonymous page has no ETag")
	}
	if got := first.Header.Get("X-Page-Cache"); got != "MISS" {
		t.Fatalf("first request = %q, want MISS", got)
	}
	// A per-visitor cookie would make the page uncacheable (and leak a token).
	if c := first.Header.Get("Set-Cookie"); c != "" {
		t.Fatalf("anonymous public page set a cookie: %q", c)
	}
	if strings.Contains(body, `name="csrf"`) {
		t.Fatal("anonymous public page embeds a CSRF token")
	}

	second, again := getWith(t, client, site.server.URL+"/"+blog.Alias+"/", nil)
	if got := second.Header.Get("X-Page-Cache"); got != "HIT" {
		t.Fatalf("second request = %q, want HIT", got)
	}
	if again != body {
		t.Fatal("cached page differs from the rendered page")
	}

	etag := first.Header.Get("ETag")
	revalidated, _ := getWith(t, client, site.server.URL+"/"+blog.Alias+"/",
		http.Header{"If-None-Match": {etag}})
	if revalidated.StatusCode != http.StatusNotModified {
		t.Fatalf("revalidation = %d, want 304", revalidated.StatusCode)
	}
	if revalidated.Header.Get("ETag") != etag {
		t.Fatalf("304 lost the ETag: %q", revalidated.Header.Get("ETag"))
	}
}

func TestSignedInPagesAreNeverCached(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	blog, _ := publishPost(t, site, "hello", "Hello")
	site.login(t)

	resp, _ := site.get(t, "/"+blog.Alias+"/")
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("signed-in page Cache-Control = %q, want no-store", cc)
	}
	if got := resp.Header.Get("X-Page-Cache"); got != "" {
		t.Fatalf("signed-in page went through the page cache: %q", got)
	}
}

func TestWritesDropCachedPages(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	blog, _ := publishPost(t, site, "hello", "Hello")

	client := freshClient()
	path := site.server.URL + "/" + blog.Alias + "/"
	if resp, _ := getWith(t, client, path, nil); resp.Header.Get("X-Page-Cache") != "MISS" {
		t.Fatal("first request was not a miss")
	}
	if resp, _ := getWith(t, client, path, nil); resp.Header.Get("X-Page-Cache") != "HIT" {
		t.Fatal("page was not cached before the write")
	}

	// A failed login must not let an anonymous client flush the cache.
	form := url.Values{"login": {"nobody"}, "password": {"wrong"}}
	csrfResp, csrfBody := getWith(t, client, site.server.URL+"/login", nil)
	if csrfResp.StatusCode != http.StatusOK {
		t.Fatalf("login page = %d", csrfResp.StatusCode)
	}
	form.Set("csrf", csrfValue(t, csrfBody))
	post, err := client.PostForm(site.server.URL+"/login", form)
	if err != nil {
		t.Fatal(err)
	}
	post.Body.Close()

	if resp, _ := getWith(t, client, path, nil); resp.Header.Get("X-Page-Cache") != "HIT" {
		t.Fatalf("failed login flushed the page cache: %q", resp.Header.Get("X-Page-Cache"))
	}

	// A successful write invalidates the cached pages.
	site.login(t)
	if resp, _ := getWith(t, client, path, nil); resp.Header.Get("X-Page-Cache") != "MISS" {
		t.Fatalf("successful write did not invalidate the page cache: %q", resp.Header.Get("X-Page-Cache"))
	}
}

func csrfValue(t *testing.T, body string) string {
	t.Helper()
	m := csrfInput.FindStringSubmatch(body)
	if len(m) != 2 {
		t.Fatal("no CSRF token in response")
	}
	return m[1]
}

func TestStaticAssetsAreImmutableWhenVersioned(t *testing.T) {
	site := newTestSite(t)
	client := freshClient()

	hash := webassets.Hash("static/app.css")
	if hash == "" {
		t.Fatal("embedded app.css not found")
	}
	versioned, _ := getWith(t, client, site.server.URL+"/static/app.css?v="+hash, nil)
	if cc := versioned.Header.Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("versioned asset Cache-Control = %q", cc)
	}
	if versioned.Header.Get("ETag") == "" {
		t.Fatal("versioned asset has no ETag")
	}
	if c := versioned.Header.Get("Set-Cookie"); c != "" {
		t.Fatalf("static asset set a cookie: %q", c)
	}

	plain, _ := getWith(t, client, site.server.URL+"/static/app.css", nil)
	if cc := plain.Header.Get("Cache-Control"); strings.Contains(cc, "immutable") {
		t.Fatalf("unversioned asset is immutable: %q", cc)
	}

	// The rendered page must use the versioned URL.
	_, body := getWith(t, client, site.server.URL+"/", nil)
	if !strings.Contains(body, "/static/app.css?v="+hash) {
		t.Fatal("page does not reference the versioned asset")
	}
}

func TestGuestCommentsKeepPublicPagesUncached(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	blog, _ := publishPost(t, site, "hello", "Hello")
	if err := site.store.SetSetting("comments_guest", "1"); err != nil {
		t.Fatal(err)
	}

	client := freshClient()
	resp, body := getWith(t, client, site.server.URL+"/"+blog.Alias+"/hello", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("guest comment page Cache-Control = %q, want no-store", cc)
	}
	if !strings.Contains(body, `name="csrf" value="`) {
		t.Fatal("guest comment form lost its CSRF token")
	}
}

func TestAdminPagesKeepNonceAndNoStore(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	site.login(t)

	resp, body := site.get(t, "/admin/backup")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("admin Cache-Control = %q, want no-store", cc)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self' 'nonce-") {
		t.Fatalf("admin CSP has no nonce: %q", csp)
	}
	if !strings.Contains(body, `nonce="`) {
		t.Fatal("admin page lost its inline script nonce")
	}
	if got := resp.Header.Get("X-Page-Cache"); got != "" {
		t.Fatalf("admin page went through the public page cache: %q", got)
	}
}
