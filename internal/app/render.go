package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"blogfreely/internal/model"
	"blogfreely/internal/store"
	"blogfreely/internal/webassets"
)

// Page is the data passed to every template. Optional fields are populated
// only by the handlers that need them.
type Page struct {
	Title           string
	Description     string
	SiteName        string
	SiteDescription string
	SiteLogo        string
	BaseURL         string
	Path            string
	Canonical       string
	Lang            string
	User            *model.User
	Blog            *model.Blog
	Base            string
	IsAdminArea     bool
	CSRF            string
	ThemeCSS        string
	CustomCSS       template.CSS
	Nonce           string
	OGType          string
	OGImage         string
	StructuredData  template.JS
	Flash           string
	FlashKind       string
	Year            int
	EditorAssets    bool

	Posts          []*model.Post
	Post           *model.Post
	Blogs          []*model.Blog
	Comments       []*model.Comment
	CommentTree    []*model.Comment
	Comment        *model.Comment
	Tags           []map[string]any
	Results        []store.SearchResult
	Query          string
	Pagination     *Pagination
	Stats          map[string]int
	Subscribers    []*model.Subscriber
	Newsletter     *model.Newsletter
	Newsletters    []*model.Newsletter
	Media          []*model.Media
	Users          []*model.User
	Revisions      []*model.PostRevision
	Backup         *BackupView
	Settings       map[string]string
	Form           map[string]string
	Errors         []string
	Next           *model.Post
	Prev           *model.Post
	Related        []*model.Post
	HotPosts       []*model.Post
	RandomPosts    []*model.Post
	FollowedPosts  []*model.Post
	PopularBlogs   []*model.Blog
	FollowedBlogs  []*model.Blog
	Following      map[int64]bool
	IsFollowing    bool
	YearCounts     []map[string]any
	Followers      int
	Handle         string
	IsAdmin        bool
	IsOwner        bool
	CanCreateBlog  bool
	ParentID       int64
	APIToken       string
	APITokens      []map[string]string
	CurrentSession string
	Sessions       []*model.Session
	Message        string
	PostCount      int
	CommentCount   int
	CurrentPath    string
	CommentsOn     bool
	GuestComments  bool
}

// Pagination describes a page of results.
type Pagination struct {
	Page    int
	PerPage int
	Total   int
	Pages   int
	PrevURL string
	NextURL string
}

func (p *Pagination) HasPrev() bool { return p != nil && p.Page > 1 }
func (p *Pagination) HasNext() bool { return p != nil && p.Page < p.Pages }

func (a *App) parseTemplates() error {
	a.tmpl = make(map[string]*template.Template, 2)
	for _, lang := range []string{"zh-CN", "en"} {
		lang := lang
		fm := template.FuncMap{
			"t": func(key string) string { return a.i18n.T(lang, key) },
			"date": func(ts string) string {
				t := parseTS(ts)
				if t.IsZero() {
					return ""
				}
				return t.Format("2006-01-02")
			},
			"datetime": func(ts string) string {
				t := parseTS(ts)
				if t.IsZero() {
					return ""
				}
				return t.Format("2006-01-02 15:04")
			},
			"rfc3339": func(ts string) string {
				t := parseTS(ts)
				if t.IsZero() {
					return ""
				}
				return t.Format(time.RFC3339)
			},
			"year": func(ts string) string {
				t := parseTS(ts)
				if t.IsZero() {
					return ""
				}
				return t.Format("2006")
			},
			"safeHTML": func(s string) template.HTML { return template.HTML(s) },
			"tagSlug":  store.TagSlug,
			"excerpt":  func(s string, n int) string { return excerptRunes(s, n) },
			"add":      func(a, b int) int { return a + b },
			"sub":      func(a, b int) int { return a - b },
			"seq": func(n int) []int {
				out := make([]int, 0, n)
				for i := 1; i <= n; i++ {
					out = append(out, i)
				}
				return out
			},
			"initial": func(name string) string {
				name = strings.TrimSpace(name)
				if name == "" {
					return "?"
				}
				r, _ := utf8.DecodeRuneInString(name)
				return strings.ToUpper(string(r))
			},
			"avatarClass": func(name string) string {
				var h uint32
				for _, r := range name {
					h = h*31 + uint32(r)
				}
				return fmt.Sprintf("av-%d", h%8)
			},
			"readingTime": func(s string) int {
				n := utf8.RuneCountInString(s)
				m := n / 500
				if m < 1 {
					m = 1
				}
				return m
			},
			"formatTime": func(t time.Time) string {
				if t.IsZero() {
					return "—"
				}
				return t.UTC().Format("2006-01-02 15:04:05 UTC")
			},
			"urlquery":  url.QueryEscape,
			"hasPrefix": strings.HasPrefix,
			"join":      strings.Join,
			"asset":     webassets.URL,
			"formatBytes": func(n int64) string {
				if n < 1024 {
					return fmt.Sprintf("%d B", n)
				}
				if n < 1024*1024 {
					return fmt.Sprintf("%.1f KB", float64(n)/1024)
				}
				return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
			},
			"statusKey": func(s string) string {
				switch s {
				case "draft":
					return "common.draft"
				case "published":
					return "common.published"
				case "pending":
					return "common.pending"
				case "approved":
					return "common.approved"
				case "spam":
					return "common.spam"
				case "confirmed":
					return "common.confirmed"
				case "unsubscribed":
					return "common.unsubscribed"
				}
				return s
			},
			"deref": func(p *int64) int64 {
				if p == nil {
					return 0
				}
				return *p
			},
		}
		tmpl, err := template.New("root").Funcs(fm).ParseFS(webassets.FS, "templates/*.html")
		if err != nil {
			return fmt.Errorf("parse templates (%s): %w", lang, err)
		}
		a.tmpl[lang] = tmpl
	}
	return nil
}

func (a *App) render(w http.ResponseWriter, r *http.Request, status int, name string, p *Page) {
	if p == nil {
		p = &Page{}
	}
	lang := currentLang(r)
	if p.Lang == "" {
		p.Lang = lang
	}
	p.SiteName = a.siteName()
	p.SiteDescription = a.siteDescription()
	p.SiteLogo = a.siteLogo()
	p.BaseURL = a.cfg.BaseURL
	if p.Path == "" {
		p.Path = r.URL.Path
	}
	if p.CurrentPath == "" {
		p.CurrentPath = r.URL.RequestURI()
	}
	p.User = currentUser(r)
	p.IsAdmin = p.User != nil && p.User.IsAdmin()
	p.CSRF = csrfFrom(r)
	p.Year = time.Now().Year()
	p.Base = areaBase(r)
	p.IsAdminArea = isAdminArea(r)
	// The writing area shows a compact, site-wide strip of the member's own
	// counts at the top of every page, so each member page needs them even
	// when its handler did not load statistics itself.
	if p.User != nil && strings.HasPrefix(r.URL.Path, "/me") {
		if p.Stats == nil {
			p.Stats = map[string]int{}
		}
		p.Stats["posts"], _ = a.store.CountPosts(0, "", p.User.ID)
		p.Stats["published"], _ = a.store.CountPosts(0, "published", p.User.ID)
		p.Stats["comments"], _ = a.store.CountCommentsByAuthor(p.User.ID, "")
		p.Stats["pending"], _ = a.store.CountCommentsByAuthor(p.User.ID, "pending")
		blogs, _ := a.store.BlogsByOwner(p.User.ID)
		p.Stats["blogs"] = len(blogs)
	}
	if p.Title == "" {
		if p.Post != nil {
			p.Title = p.Post.Title
		} else if p.Blog != nil {
			p.Title = p.Blog.Title
		} else {
			p.Title = p.SiteName
		}
	}
	if p.Canonical == "" {
		p.Canonical = a.cfg.BaseURL + r.URL.EscapedPath()
	}
	p.Nonce = nonceFrom(r)
	if p.OGType == "" && p.Post != nil {
		p.OGType = "article"
	}
	if p.Post != nil && p.Blog != nil {
		p.StructuredData = a.postStructuredData(p.Blog, p.Post)
		if p.OGImage == "" {
			p.OGImage = firstImageURL(p.Post.ContentHTML, a.cfg.BaseURL)
		}
	}
	// Theme is per blog, never per viewer: pages of a blog always use that
	// blog's own theme and custom CSS; all other pages use the site default.
	theme := a.defaultTheme()
	if p.Blog != nil && validThemeName(p.Blog.Theme) {
		theme = p.Blog.Theme
	}
	if !validThemeName(theme) {
		theme = "default"
	}
	p.ThemeCSS = webassets.URL("/themes/" + theme + ".css")
	if p.Blog != nil {
		if css, ok := sanitizeCustomCSS(p.Blog.CustomCSS); ok {
			p.CustomCSS = template.CSS(css)
		}
	}
	if ok := r.URL.Query().Get("ok"); ok != "" {
		p.Flash = a.i18n.T(lang, ok)
		p.FlashKind = "ok"
	}
	if e := r.URL.Query().Get("err"); e != "" {
		p.Flash = a.i18n.T(lang, e)
		p.FlashKind = "err"
	}
	if p.Comments != nil && p.CommentTree == nil {
		p.CommentTree = buildCommentTree(p.Comments)
	}

	tmpl := a.tmpl[lang]
	if tmpl == nil {
		tmpl = a.tmpl["zh-CN"]
	}
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, name, p); err != nil {
		a.log.Error("template execute", "name", name, "err", err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	body := buf.Bytes()
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	// The JSON-LD block is inline, so it is authorised by a hash of its own
	// content instead of a per-request nonce. That keeps public pages
	// byte-identical for every anonymous visitor.
	if p.StructuredData != "" {
		h.Set("Content-Security-Policy", cspHeader(p.Nonce, scriptHash(p.StructuredData)))
	}
	if a.cacheablePage(r, name, p, status, body) && h.Get("Set-Cookie") == "" {
		h.Set("Cache-Control", publicPageCacheControl)
		h.Set("Vary", "Cookie")
		h.Set("ETag", contentETag(body))
	} else if h.Get("Cache-Control") == "" {
		// Signed-in views, forms, errors and admin pages must never be reused.
		h.Set("Cache-Control", "no-store")
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// cacheablePage reports whether a rendered page may be shared between all
// anonymous visitors. The checks are deliberately conservative: anything that
// could differ per visitor opts out.
func (a *App) cacheablePage(r *http.Request, name string, p *Page, status int, body []byte) bool {
	if status != http.StatusOK {
		return false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if p.User != nil || p.IsAdmin {
		return false
	}
	if isAdminPath(r.URL.Path) || strings.HasPrefix(r.URL.Path, "/me") {
		return false
	}
	// Flash messages come from query parameters; they are cheap to render.
	if p.Flash != "" {
		return false
	}
	if !cacheableTemplate[name] {
		return false
	}
	// Search result pages have unbounded query variants; keep them out of
	// shared and browser/CDN caches.
	if (name == "search" || name == "blog_search") && p.Query != "" {
		return false
	}
	// A guest comment form embeds the visitor's token, which must not be
	// handed to anybody else.
	if p.CSRF != "" && bytes.Contains(body, []byte(p.CSRF)) {
		return false
	}
	return true
}

// cacheableTemplate lists the templates whose output depends only on public
// content, the language and the URL.
var cacheableTemplate = map[string]bool{
	"home":        true,
	"blog":        true,
	"post":        true,
	"tag":         true,
	"archive":     true,
	"search":      true,
	"blog_search": true,
}

// scriptHash returns a CSP source expression authorising the given inline
// script body.
func scriptHash(script template.JS) string {
	sum := sha256.Sum256([]byte(script))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

// contentETag derives a strong validator from the rendered bytes.
func contentETag(body []byte) string {
	sum := sha256.Sum256(body)
	return `"` + hex.EncodeToString(sum[:10]) + `"`
}

func (a *App) renderError(w http.ResponseWriter, r *http.Request, status int, key string) {
	p := &Page{Title: a.i18n.T(currentLang(r), key), Message: a.i18n.T(currentLang(r), key)}
	a.render(w, r, status, "error", p)
}

func parseTS(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func excerptRunes(s string, n int) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) <= n {
		return string(r)
	}
	return strings.TrimSpace(string(r[:n])) + "…"
}

func paginate(r *http.Request, total, perPage, page int) *Pagination {
	if perPage <= 0 {
		perPage = 20
	}
	pages := (total + perPage - 1) / perPage
	if pages < 1 {
		pages = 1
	}
	if page < 1 {
		page = 1
	}
	if page > pages {
		page = pages
	}
	p := &Pagination{Page: page, PerPage: perPage, Total: total, Pages: pages}
	makeURL := func(n int) string {
		u := *r.URL
		q := u.Query()
		q.Set("page", strconv.Itoa(n))
		u.RawQuery = q.Encode()
		return u.String()
	}
	if page > 1 {
		p.PrevURL = makeURL(page - 1)
	}
	if page < pages {
		p.NextURL = makeURL(page + 1)
	}
	return p
}

func buildCommentTree(comments []*model.Comment) []*model.Comment {
	byID := make(map[int64]*model.Comment, len(comments))
	for _, c := range comments {
		c.Children = nil
		c.Depth = 0
		byID[c.ID] = c
	}
	var roots []*model.Comment
	for _, c := range comments {
		if c.ParentID != 0 {
			if parent, ok := byID[c.ParentID]; ok {
				parent.Children = append(parent.Children, c)
				continue
			}
		}
		roots = append(roots, c)
	}
	var setDepth func(list []*model.Comment, d int)
	setDepth = func(list []*model.Comment, d int) {
		for _, c := range list {
			c.Depth = d
			setDepth(c.Children, d+1)
		}
	}
	setDepth(roots, 0)
	return roots
}

func webFile(path string) ([]byte, error) {
	return fs.ReadFile(webassets.FS, path)
}

func staticHandler() http.Handler {
	sub, err := fs.Sub(webassets.FS, "static")
	if err != nil {
		panic(err)
	}
	fileServer := http.FileServer(http.FS(sub))
	stripped := http.StripPrefix("/static/", fileServer)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := "static/" + strings.TrimPrefix(r.URL.Path, "/static/")
		hash := webassets.Hash(name)
		if hash == "" {
			// Do not attach long-lived cache headers to 404 responses.
			w.Header().Set("Cache-Control", "no-store")
			stripped.ServeHTTP(w, r)
			return
		}
		w.Header().Set("ETag", `"`+hash+`"`)
		// A URL carrying the current hash can be cached forever; the bare
		// path stays short-lived so a stale link still refreshes.
		if r.URL.Query().Get("v") == hash {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "public, max-age=3600")
		}
		stripped.ServeHTTP(w, r)
	})
}

func isAlnum(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

// postStructuredData builds schema.org BlogPosting JSON-LD for a published
// post. encoding/json escapes HTML characters, so it is safe to place in a
// script element guarded by a per-request CSP nonce.
func (a *App) postStructuredData(b *model.Blog, p *model.Post) template.JS {
	pageURL := a.abs(p.Path())
	author := b.Title
	if author == "" {
		author = p.AuthorName
	}
	obj := map[string]any{
		"@context":         "https://schema.org",
		"@type":            "BlogPosting",
		"headline":         p.Title,
		"description":      p.Summary,
		"datePublished":    p.PublishedAt,
		"dateModified":     p.UpdatedAt,
		"mainEntityOfPage": pageURL,
		"url":              pageURL,
		"author":           map[string]any{"@type": "Person", "name": author},
		"publisher":        map[string]any{"@type": "Organization", "name": a.siteName()},
	}
	data, err := json.Marshal(obj)
	if err != nil {
		return ""
	}
	return template.JS(data)
}

var imgSrcPattern = regexp.MustCompile(`(?i)<img[^>]+src="([^"]+)"`)

// firstImageURL finds the first embeddable image in rendered post HTML and
// turns it into an absolute URL for social sharing. Data URLs and relative
// paths outside this site are ignored.
func firstImageURL(htmlBody, baseURL string) string {
	m := imgSrcPattern.FindStringSubmatch(htmlBody)
	if len(m) < 2 {
		return ""
	}
	src := html.UnescapeString(strings.TrimSpace(m[1]))
	switch {
	case src == "", strings.HasPrefix(src, "data:"), strings.HasPrefix(src, "//"):
		return ""
	case strings.HasPrefix(src, "/"):
		return strings.TrimRight(baseURL, "/") + src
	case strings.HasPrefix(src, "https://"), strings.HasPrefix(src, "http://"):
		return src
	}
	return ""
}
