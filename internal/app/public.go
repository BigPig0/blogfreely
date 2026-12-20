package app

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"unicode/utf8"

	"blogfreely/internal/i18n"
	"blogfreely/internal/store"
)

const (
	postsPerPage  = 10
	searchPerPage = 20
)

func (a *App) home(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	u := currentUser(r)
	latest, err := a.store.ListPosts(0, "published", 0, 0, 8)
	if err != nil {
		a.log.Error("home posts", "err", err)
		a.renderError(w, r, 500, "error.server")
		return
	}
	hot, _ := a.store.HotPosts(3)
	random, _ := a.store.RandomPosts(6)
	popular, _ := a.store.ListPopularBlogs(6)
	tags, _ := a.store.ListTags(16)

	stats := map[string]int{}
	stats["posts"], _ = a.store.CountPosts(0, "published", 0)
	stats["blogs"], _ = a.store.CountBlogs()
	stats["users"], _ = a.store.CountUsers()
	stats["comments"], _ = a.store.CountComments("approved")

	p := &Page{
		Title:        a.siteName(),
		Description:  a.siteDescription(),
		Posts:        latest,
		HotPosts:     hot,
		RandomPosts:  random,
		PopularBlogs: popular,
		Tags:         tags,
		Stats:        stats,
	}

	if u != nil {
		p.FollowedPosts, _ = a.store.ListFollowedPosts(u.ID, 0, 4)
		p.FollowedBlogs, _ = a.store.ListFollowedBlogs(u.ID)
		ids, _ := a.store.FollowedBlogIDs(u.ID)
		p.Following = make(map[int64]bool, len(ids))
		for _, id := range ids {
			p.Following[id] = true
		}
		// Signed-in readers see the site with the theme configured for their
		// own blog, so the home page matches their writing space.
		if blogs, err := a.store.BlogsByOwner(u.ID); err == nil && len(blogs) > 0 {
			p.Theme = blogs[0].Theme
		}
	}
	a.render(w, r, 200, "home", p)
}

func (a *App) blogDispatch(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(r.PathValue("rest"), "/")
	switch {
	case rest == "":
		a.blogHome(w, r)
	case rest == "archive":
		a.blogArchive(w, r)
	case rest == "search":
		a.blogSearch(w, r)
	case rest == "feed" || rest == "feed.xml":
		a.blogFeed(w, r)
	case strings.HasPrefix(rest, "tag/"):
		tag := strings.TrimPrefix(rest, "tag/")
		if tag == "" || strings.Contains(tag, "/") {
			a.renderError(w, r, 404, "error.not_found")
			return
		}
		r.SetPathValue("tag", tag)
		a.blogTag(w, r)
	case rest == "" || strings.Contains(rest, "/"):
		a.renderError(w, r, 404, "error.not_found")
	default:
		r.SetPathValue("slug", rest)
		a.postPage(w, r)
	}
}

func (a *App) blogHome(w http.ResponseWriter, r *http.Request) {
	alias := r.PathValue("blog")
	blog, err := a.store.BlogByAlias(alias)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			a.renderError(w, r, 404, "error.not_found")
			return
		}
		a.renderError(w, r, 500, "error.server")
		return
	}
	page := pageParam(r)
	posts, err := a.store.ListPosts(blog.ID, "published", 0, (page-1)*postsPerPage, postsPerPage)
	if err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	total, _ := a.store.CountPosts(blog.ID, "published", 0)
	followers, _ := a.store.CountFollowers(blog.ID)
	u := currentUser(r)
	isFollowing := false
	if u != nil && u.ID != blog.OwnerID {
		isFollowing, _ = a.store.IsFollowing(u.ID, blog.ID)
	}
	title := blog.Title
	if !strings.EqualFold(title, a.siteName()) {
		title += " — " + a.siteName()
	}
	lang := ""
	if blog.Language != "" {
		lang = i18n.Normalize(blog.Language)
	}
	a.render(w, r, 200, "blog", &Page{
		Title:       title,
		Description: blog.Description,
		Blog:        blog,
		Lang:        lang,
		Posts:       posts,
		Pagination:  paginate(r, total, postsPerPage, page),
		Followers:   followers,
		Handle:      "@" + blog.Alias + "@" + a.host,
		IsOwner:     u != nil && (u.IsAdmin() || u.ID == blog.OwnerID),
		IsFollowing: isFollowing,
	})
}

// blogSearch searches only the posts of the blog whose home page opened the
// search box.
func (a *App) blogSearch(w http.ResponseWriter, r *http.Request) {
	alias := r.PathValue("blog")
	blog, err := a.store.BlogByAlias(alias)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			a.renderError(w, r, 404, "error.not_found")
			return
		}
		a.renderError(w, r, 500, "error.server")
		return
	}
	q := store.NormalizeSearchQuery(r.URL.Query().Get("q"))
	lang := currentLang(r)
	p := &Page{
		Title:       a.i18n.T(lang, "search.title") + " — " + blog.Title,
		Description: blog.Description,
		Blog:        blog,
		Query:       q,
	}
	if q != "" {
		switch {
		case utf8.RuneCountInString(q) < 2:
			p.Errors = []string{a.i18n.T(lang, "search.min_chars")}
		case utf8.RuneCountInString(r.URL.Query().Get("q")) > store.SearchMaxQueryRunes:
			p.Errors = []string{a.i18n.T(lang, "search.query_too_long")}
		default:
			results, pag, err := a.searchResults(r, q, blog.ID)
			if err != nil {
				a.log.Error("blog search", "err", err)
				a.renderError(w, r, 500, "error.server")
				return
			}
			for i := range results {
				results[i].Snippet = safeSnippet(results[i].Snippet)
			}
			p.Results = results
			p.Pagination = pag
		}
	}
	a.render(w, r, 200, "blog_search", p)
}

// searchResults fetches one page of search matches. A page number past the
// end falls back to the last page instead of showing an empty list.
func (a *App) searchResults(r *http.Request, q string, blogID int64) ([]store.SearchResult, *Pagination, error) {
	page := pageParam(r)
	results, total, err := a.store.SearchPage(q, blogID, searchPerPage, (page-1)*searchPerPage)
	if err != nil {
		return nil, nil, err
	}
	if total > 0 && len(results) == 0 && page > 1 {
		last := (total + searchPerPage - 1) / searchPerPage
		if last < 1 {
			last = 1
		}
		results, _, err = a.store.SearchPage(q, blogID, searchPerPage, (last-1)*searchPerPage)
		if err != nil {
			return nil, nil, err
		}
		page = last
	}
	return results, paginate(r, total, searchPerPage, page), nil
}

func (a *App) postPage(w http.ResponseWriter, r *http.Request) {
	alias := r.PathValue("blog")
	slug := r.PathValue("slug")
	post, err := a.store.PostBySlug(alias, slug)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// A renamed post keeps its old URL alive with a permanent
			// redirect. Only published posts are exposed this way.
			if old, oldErr := a.store.PostByOldSlug(alias, slug); oldErr == nil && old.Status == "published" {
				target := "/" + old.BlogAlias + "/" + url.PathEscape(old.Slug)
				if r.URL.RawQuery != "" {
					target += "?" + r.URL.RawQuery
				}
				w.Header().Set("Cache-Control", "public, max-age=3600")
				http.Redirect(w, r, target, http.StatusMovedPermanently)
				return
			}
			a.renderError(w, r, 404, "error.not_found")
			return
		}
		a.renderError(w, r, 500, "error.server")
		return
	}
	blog, err := a.store.BlogByAlias(alias)
	if err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	u := currentUser(r)
	isOwner := u != nil && (u.IsAdmin() || u.ID == post.AuthorID)
	if post.Status != "published" && !isOwner {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	isFollowing := false
	if u != nil && u.ID != blog.OwnerID {
		isFollowing, _ = a.store.IsFollowing(u.ID, blog.ID)
	}
	tags, _ := a.store.TagsForPost(post.ID)
	post.Tags = tags
	comments, err := a.store.ApprovedCommentsForPost(post.ID)
	if err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	commentsOn := a.store.BoolSetting("comments_enabled", true)
	var parentID int64
	if v := r.URL.Query().Get("reply"); v != "" {
		_, _ = fmtSscan(v, &parentID)
	}
	a.render(w, r, 200, "post", &Page{
		Title:         post.Title + " — " + blog.Title,
		Description:   post.Summary,
		Canonical:     a.abs("/" + blog.Alias + "/" + post.Slug),
		Blog:          blog,
		Post:          post,
		Comments:      comments,
		CommentsOn:    commentsOn,
		GuestComments: a.store.BoolSetting("comments_guest", false),
		ParentID:      parentID,
		IsOwner:       isOwner,
		IsFollowing:   isFollowing,
	})
}

func fmtSscan(s string, dst *int64) (int, error) {
	var n int64
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, errors.New("not a number")
		}
		n = n*10 + int64(r-'0')
		if n > 1<<40 {
			return 0, errors.New("too large")
		}
	}
	*dst = n
	return 1, nil
}

func (a *App) archive(w http.ResponseWriter, r *http.Request) {
	page := pageParam(r)
	const per = 50
	posts, err := a.store.ListPosts(0, "published", 0, (page-1)*per, per)
	if err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	total, _ := a.store.CountPosts(0, "published", 0)
	years, _ := a.store.PublishedYears()
	a.render(w, r, 200, "archive", &Page{
		Title:      a.i18n.T(currentLang(r), "nav.archive") + " — " + a.siteName(),
		Posts:      posts,
		Pagination: paginate(r, total, per, page),
		YearCounts: years,
	})
}

func (a *App) blogArchive(w http.ResponseWriter, r *http.Request) {
	alias := r.PathValue("blog")
	blog, err := a.store.BlogByAlias(alias)
	if err != nil {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	page := pageParam(r)
	const per = 50
	posts, _ := a.store.ListPosts(blog.ID, "published", 0, (page-1)*per, per)
	total, _ := a.store.CountPosts(blog.ID, "published", 0)
	years, _ := a.store.PublishedYearsForBlog(blog.ID)
	a.render(w, r, 200, "archive", &Page{
		Title:      a.i18n.T(currentLang(r), "nav.archive") + " — " + blog.Title,
		Blog:       blog,
		Posts:      posts,
		Pagination: paginate(r, total, per, page),
		YearCounts: years,
	})
}

func (a *App) tagPage(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	page := pageParam(r)
	posts, err := a.store.PostsByTag(0, slug, (page-1)*postsPerPage, postsPerPage)
	if err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	total, _ := a.store.CountPostsByTag(0, slug)
	if total == 0 {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	a.render(w, r, 200, "tag", &Page{
		Title:      "#" + slug + " — " + a.siteName(),
		Posts:      posts,
		Pagination: paginate(r, total, postsPerPage, page),
		Query:      slug,
	})
}

func (a *App) blogTag(w http.ResponseWriter, r *http.Request) {
	alias := r.PathValue("blog")
	blog, err := a.store.BlogByAlias(alias)
	if err != nil {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	slug := r.PathValue("tag")
	page := pageParam(r)
	posts, _ := a.store.PostsByTag(blog.ID, slug, (page-1)*postsPerPage, postsPerPage)
	total, _ := a.store.CountPostsByTag(blog.ID, slug)
	if total == 0 {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	a.render(w, r, 200, "tag", &Page{
		Title:      "#" + slug + " — " + blog.Title,
		Blog:       blog,
		Posts:      posts,
		Pagination: paginate(r, total, postsPerPage, page),
		Query:      slug,
	})
}

func (a *App) searchPage(w http.ResponseWriter, r *http.Request) {
	q := store.NormalizeSearchQuery(r.URL.Query().Get("q"))
	lang := currentLang(r)
	p := &Page{
		Title: a.i18n.T(lang, "search.title") + " — " + a.siteName(),
		Query: q,
	}
	if q == "" {
		a.render(w, r, 200, "search", p)
		return
	}
	if utf8.RuneCountInString(q) < 2 {
		p.Errors = []string{a.i18n.T(lang, "search.min_chars")}
		a.render(w, r, 200, "search", p)
		return
	}
	if utf8.RuneCountInString(r.URL.Query().Get("q")) > store.SearchMaxQueryRunes {
		p.Errors = []string{a.i18n.T(lang, "search.query_too_long")}
		a.render(w, r, 200, "search", p)
		return
	}
	results, pag, err := a.searchResults(r, q, 0)
	if err != nil {
		a.log.Error("search", "err", err)
		a.renderError(w, r, 500, "error.server")
		return
	}
	for i := range results {
		results[i].Snippet = safeSnippet(results[i].Snippet)
	}
	p.Results = results
	p.Pagination = pag
	a.render(w, r, 200, "search", p)
}

// safeSnippet escapes HTML then restores the FTS <mark> sentinels.
func safeSnippet(s string) string {
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, "\x01", "<mark>")
	s = strings.ReplaceAll(s, "\x02", "</mark>")
	return s
}

func (a *App) media(w http.ResponseWriter, r *http.Request) {
	rel := r.PathValue("path")
	full, err := confinedMediaPath(a.cfg.MediaDir(), rel)
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(full)
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		w.Header().Set("Cache-Control", "no-store")
		http.NotFound(w, r)
		return
	}
	// Only successful, existing media gets the long-lived immutable cache
	// header; missing files or rejected paths must never be cached for a
	// month by browsers or CDNs.
	w.Header().Set("Cache-Control", "public, max-age=2592000, immutable")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}
