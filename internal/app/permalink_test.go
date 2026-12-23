package app

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"blogfreely/internal/model"
)

func TestCanonicalPostPermalinkRoutes(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	blogs, err := site.store.BlogsByOwner(user.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatalf("blogs: %v", err)
	}
	blog := blogs[0]
	post := &model.Post{
		BlogID: blog.ID, AuthorID: user.ID, Slug: "hello-world", Title: "Hello World",
		ContentHTML: "<p>body</p>", ContentText: "body", Status: "published",
		PublishedAt: "2026-02-03T04:05:06Z",
	}
	id, err := site.store.CreatePost(post)
	if err != nil {
		t.Fatal(err)
	}
	post.ID = id
	post.BlogAlias = blog.Username
	canonical := "/" + blog.Username + "/2026/02/03/" + strconv.FormatInt(id, 10)
	if got := post.Path(); got != canonical {
		t.Fatalf("post path = %q, want %q", got, canonical)
	}

	resp, body := site.get(t, canonical)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("canonical status = %d: %s", resp.StatusCode, body)
	}
	for _, want := range []string{
		`<link rel="canonical" href="http://example.test` + canonical + `">`,
		`"url":"http://example.test` + canonical + `"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("canonical page missing %q", want)
		}
	}

	// The WriteFreely-style slug URL and slug history keep redirecting to the
	// canonical date + id path, preserving query strings.
	legacy, _ := site.get(t, "/"+blog.Username+"/hello-world?reply=2")
	if legacy.StatusCode != http.StatusMovedPermanently || legacy.Header.Get("Location") != canonical+"?reply=2" {
		t.Fatalf("legacy slug redirect = %d %q", legacy.StatusCode, legacy.Header.Get("Location"))
	}

	// A stale or differently spelled date for the same post redirects to the
	// single canonical spelling.
	wrongDate, _ := site.get(t, "/"+blog.Username+"/2025/12/31/"+strconv.FormatInt(id, 10)+"?reply=2")
	if wrongDate.StatusCode != http.StatusMovedPermanently || wrongDate.Header.Get("Location") != canonical+"?reply=2" {
		t.Fatalf("wrong date redirect = %d %q", wrongDate.StatusCode, wrongDate.Header.Get("Location"))
	}

	for _, path := range []string{
		"/" + blog.Username + "/2026/13/03/" + strconv.FormatInt(id, 10),
		"/" + blog.Username + "/2026/02/03/999999",
		"/missing-blog/2026/02/03/" + strconv.FormatInt(id, 10),
		"/" + blog.Username + "/2026/02/03/not-an-id",
	} {
		resp, _ := site.get(t, path)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, resp.StatusCode)
		}
	}

	// Drafts still use their creation date internally and stay hidden from
	// anonymous visitors.
	draft := &model.Post{
		BlogID: blog.ID, AuthorID: user.ID, Slug: "secret-draft", Title: "Secret",
		ContentHTML: "<p>draft</p>", ContentText: "draft", Status: "draft",
		CreatedAt: "2026-03-04T05:06:07Z",
	}
	draftID, err := site.store.CreatePost(draft)
	if err != nil {
		t.Fatal(err)
	}
	draft.ID = draftID
	draft.BlogAlias = blog.Username
	if resp, _ := site.get(t, draft.Path()); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("anonymous draft status = %d, want 404", resp.StatusCode)
	}
}

func TestCanonicalPostURLsAcrossPublicOutputs(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	blog := site.createBlog(t, user.ID, "canon", "Canonical Blog", "")
	blog.APEnabled = true
	if err := site.store.UpdateUserSettings(blog); err != nil {
		t.Fatal(err)
	}
	post := &model.Post{
		BlogID: blog.ID, AuthorID: user.ID, Slug: "hello-feed", Title: "Hello Feed",
		ContentHTML: "<p>hello body</p>", ContentText: "hello body",
		Status: "published", PublishedAt: "2026-02-03T04:05:06Z",
	}
	postID, err := site.store.CreatePost(post)
	if err != nil {
		t.Fatal(err)
	}
	post.ID = postID
	post.BlogAlias = blog.Username
	path := post.Path()
	absURL := "http://example.test" + path

	// RSS feeds (site and blog) and the sitemap all advertise the canonical
	// permalink instead of the slug path.
	for _, feed := range []string{"/feed.xml", "/" + blog.Username + "/feed/"} {
		resp, body := site.get(t, feed)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d", feed, resp.StatusCode)
		}
		if !strings.Contains(body, "<link>"+absURL+"</link>") {
			t.Errorf("%s missing canonical item link %q", feed, absURL)
		}
		if !strings.Contains(body, `<guid isPermaLink="true">`+absURL+"</guid>") {
			t.Errorf("%s missing canonical guid %q", feed, absURL)
		}
		if strings.Contains(body, "/"+blog.Username+"/hello-feed") {
			t.Errorf("%s still contains legacy slug URL", feed)
		}
	}
	_, sitemap := site.get(t, "/sitemap.xml")
	if !strings.Contains(sitemap, "<loc>"+absURL+"</loc>") {
		t.Errorf("sitemap missing canonical post URL %q", absURL)
	}

	// ActivityPub keeps its stable object id but exposes the canonical page.
	resp, body := site.get(t, "/ap/"+blog.Username+"/posts/"+strconv.FormatInt(postID, 10))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("AP post status = %d: %s", resp.StatusCode, body)
	}
	var obj struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(body), &obj); err != nil {
		t.Fatal(err)
	}
	if obj.ID != "http://example.test/ap/"+blog.Username+"/posts/"+strconv.FormatInt(postID, 10) {
		t.Fatalf("AP object id = %q", obj.ID)
	}
	if obj.URL != absURL {
		t.Fatalf("AP object url = %q, want %q", obj.URL, absURL)
	}

	// Home, blog listing, archive and search result links all use the
	// canonical path.
	for _, page := range []string{"/", "/" + blog.Username + "/", "/archive", "/search?q=hello"} {
		resp, body := site.get(t, page)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d", page, resp.StatusCode)
		}
		if !strings.Contains(body, `href="`+path+`"`) {
			t.Errorf("GET %s missing canonical post link %q", page, path)
		}
	}
}

func TestLegacyCommentEndpointStillAcceptsSlug(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	blogs, err := site.store.BlogsByOwner(user.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatal(err)
	}
	blog := blogs[0]
	post := &model.Post{
		BlogID: blog.ID, AuthorID: user.ID, Slug: "cached-form", Title: "Cached Form",
		ContentHTML: "<p>body</p>", ContentText: "body", Status: "published",
		PublishedAt: "2026-01-01T00:00:00Z",
	}
	id, err := site.store.CreatePost(post)
	if err != nil {
		t.Fatal(err)
	}
	post.ID = id
	post.BlogAlias = blog.Username
	site.login(t)
	csrf := site.csrfFrom(t, post.Path())
	resp, body := site.postForm(t, "/comment/"+blog.Username+"/cached-form", url.Values{
		"csrf":    {csrf},
		"content": {"from an old page"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("legacy comment status = %d: %s", resp.StatusCode, body)
	}
	if loc := resp.Header.Get("Location"); !strings.HasPrefix(loc, post.Path()+"?") {
		t.Fatalf("legacy comment redirect = %q, want prefix %q", loc, post.Path())
	}
}

func TestGuestCommentFormPath(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"/demo/2026/02/03/42", true},
		{"/demo/old-slug", true},
		{"/demo/", false},
		{"/search/2026/02/03/42", false},
		{"/demo/2026/02/03/not-an-id", false},
		{"/demo/2026/13/03/42", false},
		{"/demo/2026/02/03/42/extra", false},
	}
	for _, tc := range cases {
		if got := guestCommentFormPath(tc.path); got != tc.want {
			t.Errorf("guestCommentFormPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}
