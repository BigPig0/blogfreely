package app

import (
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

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
	id, err := site.store.CreatePost(post)
	if err != nil {
		t.Fatal(err)
	}
	post.ID = id
	post.BlogAlias = blog.Alias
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
	_, post := publishPost(t, site, "hello", "Hello")
	if err := site.store.SetSetting("comments_guest", "1"); err != nil {
		t.Fatal(err)
	}

	client := freshClient()
	resp, body := getWith(t, client, site.server.URL+post.Path(), nil)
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

func TestPageCacheByteBudgetEvictsLRU(t *testing.T) {
	c := newPageCache()
	c.maxEntries = 10
	c.maxBytes = 1000
	cp := c.checkpointFor("/")
	add := func(key string, n int) {
		c.put(key, &cachedPage{
			header:  http.Header{},
			body:    []byte(strings.Repeat("x", n)),
			etag:    `"e"`,
			expires: time.Now().Add(time.Minute),
		}, cp)
	}
	add("a", 300)
	add("b", 300)
	add("c", 300) // exceeds the byte budget, evicting the oldest entry
	if _, ok := c.get("a"); ok {
		t.Fatal("an entry over the cache byte budget was not evicted")
	}
	if _, ok := c.get("b"); !ok {
		t.Fatal("b was evicted too early")
	}
	c.get("b") // touch b so c becomes least recently used
	add("d", 300)
	if _, ok := c.get("c"); ok {
		t.Fatal("least recently used entry was not evicted")
	}
	if _, ok := c.get("b"); !ok {
		t.Fatal("recently used entry b was evicted")
	}
	if _, ok := c.get("d"); !ok {
		t.Fatal("new entry d was not cached")
	}
}

func TestPageCacheScopedInvalidation(t *testing.T) {
	c := newPageCache()
	put := func(key, path string) {
		c.put(key, &cachedPage{
			header:  http.Header{},
			body:    []byte("body"),
			etag:    `"e"`,
			expires: time.Now().Add(time.Minute),
		}, c.checkpointFor(path))
	}
	put("alpha", "/alpha/")
	put("alpha-post", "/alpha/hello")
	put("beta", "/beta/")
	put("beta-post", "/beta/hello")
	put("home", "/")
	put("feed", "/feed.xml")
	put("sitemap", "/sitemap.xml")

	c.invalidateBlog("alpha")
	for _, key := range []string{"alpha", "alpha-post", "home", "feed", "sitemap"} {
		if _, ok := c.get(key); ok {
			t.Fatalf("blog invalidation kept %q", key)
		}
	}
	for _, key := range []string{"beta", "beta-post"} {
		if _, ok := c.get(key); !ok {
			t.Fatalf("blog invalidation dropped unrelated %q", key)
		}
	}

	put("home", "/")
	put("alpha", "/alpha/")
	c.invalidateContent()
	if _, ok := c.get("home"); ok {
		t.Fatal("content invalidation kept the home page")
	}
	if _, ok := c.get("alpha"); !ok {
		t.Fatal("content invalidation dropped a blog page")
	}
}

func TestPublicCacheKeyNormalisationAndSearchBypass(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	blog, _ := publishPost(t, site, "hello", "Hello")
	client := freshClient()
	base := site.server.URL

	first, _ := getWith(t, client, base+"/"+blog.Alias+"/?utm_source=feed&utm_medium=rss", nil)
	if got := first.Header.Get("X-Page-Cache"); got != "MISS" {
		t.Fatalf("first request = %q, want MISS", got)
	}
	second, _ := getWith(t, client, base+"/"+blog.Alias+"/", nil)
	if got := second.Header.Get("X-Page-Cache"); got != "HIT" {
		t.Fatalf("tracking parameters created a separate cache key: %q", got)
	}

	for i := 0; i < 2; i++ {
		resp, _ := getWith(t, client, base+"/search?q=body", nil)
		if got := resp.Header.Get("X-Page-Cache"); got != "" {
			t.Fatalf("search result page went through the page cache: %q", got)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("search result Cache-Control = %q, want no-store", cc)
		}
	}
	empty1, _ := getWith(t, client, base+"/search", nil)
	if got := empty1.Header.Get("X-Page-Cache"); got != "MISS" {
		t.Fatalf("empty search page = %q, want MISS", got)
	}
	empty2, _ := getWith(t, client, base+"/search", nil)
	if got := empty2.Header.Get("X-Page-Cache"); got != "HIT" {
		t.Fatalf("empty search page = %q, want HIT", got)
	}
}

func TestCommentInvalidatesOnlyItsBlogCache(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	blogs, err := site.store.BlogsByOwner(user.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatalf("blogs: %v", err)
	}
	blogA := blogs[0]
	blogB := &model.Blog{OwnerID: user.ID, Alias: "second", Title: "Second", Language: "en"}
	id, err := site.store.CreateBlog(blogB)
	if err != nil {
		t.Fatal(err)
	}
	blogB.ID = id
	postA := &model.Post{
		BlogID: blogA.ID, AuthorID: user.ID, Slug: "a-post", Title: "A",
		ContentHTML: "<p>a</p>", ContentText: "a", Status: "published",
		PublishedAt: "2026-02-03T04:05:06Z",
	}
	postAID, err := site.store.CreatePost(postA)
	if err != nil {
		t.Fatal(err)
	}
	postA.ID = postAID
	postA.BlogAlias = blogA.Alias
	postB := &model.Post{
		BlogID: blogB.ID, AuthorID: user.ID, Slug: "b-post", Title: "B",
		ContentHTML: "<p>b</p>", ContentText: "b", Status: "published",
		PublishedAt: "2026-02-03T04:05:06Z",
	}
	postBID, err := site.store.CreatePost(postB)
	if err != nil {
		t.Fatal(err)
	}
	postB.ID = postBID
	postB.BlogAlias = blogB.Alias

	site.login(t)
	resp, body := site.get(t, postA.Path())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post page = %d", resp.StatusCode)
	}
	csrf := csrfValue(t, body)

	anon := freshClient()
	cachePath := func(path string) {
		if r, _ := getWith(t, anon, site.server.URL+path, nil); r.Header.Get("X-Page-Cache") != "MISS" {
			t.Fatalf("%s was not a miss first", path)
		}
		if r, _ := getWith(t, anon, site.server.URL+path, nil); r.Header.Get("X-Page-Cache") != "HIT" {
			t.Fatalf("%s was not cached", path)
		}
	}
	cachePath("/" + blogA.Alias + "/")
	cachePath("/" + blogB.Alias + "/")
	cachePath("/")

	commentResp, _ := site.postForm(t, "/comment/"+blogA.Alias+"/"+strconv.FormatInt(postA.ID, 10), url.Values{
		"csrf":    {csrf},
		"content": {"a comment"},
	})
	if commentResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("comment status = %d", commentResp.StatusCode)
	}

	if r, _ := getWith(t, anon, site.server.URL+"/"+blogA.Alias+"/", nil); r.Header.Get("X-Page-Cache") != "MISS" {
		t.Fatalf("commented blog was not invalidated: %q", r.Header.Get("X-Page-Cache"))
	}
	if r, _ := getWith(t, anon, site.server.URL+"/"+blogB.Alias+"/", nil); r.Header.Get("X-Page-Cache") != "HIT" {
		t.Fatalf("unrelated blog cache was dropped: %q", r.Header.Get("X-Page-Cache"))
	}
	if r, _ := getWith(t, anon, site.server.URL+"/", nil); r.Header.Get("X-Page-Cache") != "MISS" {
		t.Fatalf("home page was not invalidated: %q", r.Header.Get("X-Page-Cache"))
	}
}

func TestFeedAndSitemapCacheAndRevalidate(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	blog, _ := publishPost(t, site, "hello", "Hello Feed")
	client := freshClient()

	for _, path := range []string{"/feed.xml", "/sitemap.xml", "/" + blog.Alias + "/feed/"} {
		resp, _ := getWith(t, client, site.server.URL+path, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d", path, resp.StatusCode)
		}
		etag := resp.Header.Get("ETag")
		if etag == "" || !strings.Contains(resp.Header.Get("Cache-Control"), "s-maxage") {
			t.Fatalf("%s headers ETag=%q Cache-Control=%q", path, etag, resp.Header.Get("Cache-Control"))
		}
		if got := resp.Header.Get("X-Page-Cache"); got != "MISS" {
			t.Fatalf("%s first request = %q, want MISS", path, got)
		}
		cached, _ := getWith(t, client, site.server.URL+path, nil)
		if got := cached.Header.Get("X-Page-Cache"); got != "HIT" {
			t.Fatalf("%s second request = %q, want HIT", path, got)
		}
		revalidated, _ := getWith(t, client, site.server.URL+path,
			http.Header{"If-None-Match": {etag}})
		if revalidated.StatusCode != http.StatusNotModified {
			t.Fatalf("%s revalidation = %d, want 304", path, revalidated.StatusCode)
		}
		if got := revalidated.Header.Get("X-Page-Cache"); got != "HIT" {
			t.Fatalf("%s revalidation = %q, want HIT", path, got)
		}
	}
}

func TestRenamedPostOldSlugRedirects(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	blog, post := publishPost(t, site, "old-slug", "Old Link")
	client := freshClient()
	base := site.server.URL + "/" + blog.Alias + "/"

	canonical := post.Path()
	resp, _ := getWith(t, client, site.server.URL+canonical, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("canonical page status = %d", resp.StatusCode)
	}
	original, _ := getWith(t, client, base+"old-slug?reply=2", nil)
	if original.StatusCode != http.StatusMovedPermanently || original.Header.Get("Location") != canonical+"?reply=2" {
		t.Fatalf("legacy slug redirect = %d %q", original.StatusCode, original.Header.Get("Location"))
	}

	site.login(t)
	csrf := site.csrfFrom(t, "/me/posts/"+strconv.FormatInt(post.ID, 10)+"/edit")
	renamed, _ := site.postForm(t, "/me/posts/"+strconv.FormatInt(post.ID, 10), url.Values{
		"csrf":       {csrf},
		"title":      {post.Title},
		"slug":       {"new-slug"},
		"content_md": {"body"},
		"status":     {"published"},
		"blog_id":    {strconv.FormatInt(blog.ID, 10)},
	})
	if renamed.StatusCode != http.StatusSeeOther {
		t.Fatalf("rename status = %d", renamed.StatusCode)
	}
	moved, _ := getWith(t, client, base+"new-slug", nil)
	if moved.StatusCode != http.StatusMovedPermanently {
		t.Fatalf("renamed slug status = %d, want 301", moved.StatusCode)
	}
	if loc := moved.Header.Get("Location"); loc != canonical {
		t.Fatalf("renamed slug redirect = %q", loc)
	}
	withQuery, _ := getWith(t, client, base+"new-slug?reply=2", nil)
	if loc := withQuery.Header.Get("Location"); loc != canonical+"?reply=2" {
		t.Fatalf("renamed slug query redirect = %q", loc)
	}
	current, _ := getWith(t, client, site.server.URL+canonical, nil)
	if current.StatusCode != http.StatusOK {
		t.Fatalf("canonical post after rename status = %d", current.StatusCode)
	}

	// Creating a new post with the old slug makes the live article win.
	reused := &model.Post{
		BlogID: blog.ID, AuthorID: post.AuthorID, Slug: "old-slug", Title: "Reused",
		ContentHTML: "<p>reused</p>", ContentText: "reused", Status: "published",
		PublishedAt: "2026-03-04T05:06:07Z",
	}
	reusedID, err := site.store.CreatePost(reused)
	if err != nil {
		t.Fatal(err)
	}
	reused.ID = reusedID
	reused.BlogAlias = blog.Alias
	live, _ := getWith(t, client, base+"old-slug", nil)
	if live.StatusCode != http.StatusMovedPermanently || live.Header.Get("Location") != reused.Path() {
		t.Fatalf("reused slug redirect = %d %q, want %q", live.StatusCode, live.Header.Get("Location"), reused.Path())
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
