package app

import (
	"bytes"
	"container/list"
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Anonymous visitors share one rendered copy of each public page.
//
// Rendering a page costs a handful of SQLite queries and a template pass, so
// the text of every public page is kept in memory for publicPageTTL. Keeping
// the body also gives us an ETag: a returning browser revalidates and gets a
// 304 straight from memory, without touching the database or the templates.
const (
	// Keep entries longer than the browser max-age so a revalidation after
	// 60 seconds still hits the in-process copy and returns 304.
	publicPageTTL           = 2 * time.Minute
	publicPageMaxEntries    = 512
	publicPageMaxBody       = 1 << 20  // 1 MiB per rendered page
	publicPageMaxTotalBytes = 32 << 20 // hard memory budget for all cached pages
	publicPageCacheControl  = "public, max-age=60, s-maxage=300"
)

// cachedPage is one rendered anonymous page.
type cachedPage struct {
	header  http.Header
	body    []byte
	etag    string
	expires time.Time
}

// pageCheckpoint records the invalidations a rendered page depends on.
// Global listings (home, archive, tags, search, feeds, sitemap) depend on all
// content; pages under a blog alias only depend on that blog's content.
type pageCheckpoint struct {
	all           uint64
	content       uint64
	globalListing bool
	blogAlias     string
	blogGen       uint64
}

type pageCacheItem struct {
	key  string
	page *cachedPage
	cp   pageCheckpoint
	size int
	elem *list.Element
}

// pageCache is a small in-memory store for rendered public pages.
type pageCache struct {
	mu         sync.Mutex
	entries    map[string]*pageCacheItem
	order      *list.List // most recently used at the front
	totalBytes int
	maxEntries int
	maxBytes   int
	flights    map[string]*pageFlight
	allGen     uint64
	contentGen uint64
	blogGens   map[string]uint64
}

type pageFlight struct {
	done chan struct{}
}

func newPageCache() *pageCache {
	return &pageCache{
		entries:    make(map[string]*pageCacheItem),
		order:      list.New(),
		maxEntries: publicPageMaxEntries,
		maxBytes:   publicPageMaxTotalBytes,
		flights:    make(map[string]*pageFlight),
		blogGens:   make(map[string]uint64),
	}
}

func cachedPageSize(e *cachedPage) int {
	n := len(e.body) + len(e.etag) + 128
	for k, vv := range e.header {
		n += len(k)
		for _, v := range vv {
			n += len(v)
		}
	}
	return n
}

func (c *pageCache) checkpointLocked(path string) pageCheckpoint {
	cp := pageCheckpoint{all: c.allGen}
	if isGlobalListingPath(path) {
		cp.globalListing = true
		cp.content = c.contentGen
		return cp
	}
	if alias := blogAliasForPath(path); alias != "" {
		cp.blogAlias = alias
		cp.blogGen = c.blogGens[alias]
	}
	return cp
}

func (c *pageCache) checkpointFor(path string) pageCheckpoint {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.checkpointLocked(path)
}

func (c *pageCache) validLocked(cp pageCheckpoint) bool {
	if cp.all != c.allGen {
		return false
	}
	if cp.globalListing && cp.content != c.contentGen {
		return false
	}
	if cp.blogAlias != "" && cp.blogGen != c.blogGens[cp.blogAlias] {
		return false
	}
	return true
}

func (c *pageCache) removeLocked(it *pageCacheItem) {
	if it == nil {
		return
	}
	if cur, ok := c.entries[it.key]; ok && cur == it {
		delete(c.entries, it.key)
		c.totalBytes -= it.size
		if c.totalBytes < 0 {
			c.totalBytes = 0
		}
	}
	if it.elem != nil {
		c.order.Remove(it.elem)
		it.elem = nil
	}
}

func (c *pageCache) get(key string) (*cachedPage, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	it, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	if time.Now().After(it.page.expires) || !c.validLocked(it.cp) {
		c.removeLocked(it)
		return nil, false
	}
	if it.elem != nil {
		c.order.MoveToFront(it.elem)
	}
	return it.page, true
}

func (c *pageCache) put(key string, e *cachedPage, cp pageCheckpoint) {
	if e == nil {
		return
	}
	size := cachedPageSize(e)
	maxEntries, maxBytes := c.maxEntries, c.maxBytes
	if maxEntries <= 0 {
		maxEntries = publicPageMaxEntries
	}
	if maxBytes <= 0 {
		maxBytes = publicPageMaxTotalBytes
	}
	if size > maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.validLocked(cp) {
		return // a write invalidated this page while it was rendering
	}
	if old, ok := c.entries[key]; ok {
		c.removeLocked(old)
	}
	it := &pageCacheItem{key: key, page: e, cp: cp, size: size}
	it.elem = c.order.PushFront(it)
	c.entries[key] = it
	c.totalBytes += size
	for len(c.entries) > maxEntries || c.totalBytes > maxBytes {
		back := c.order.Back()
		if back == nil {
			break
		}
		c.removeLocked(back.Value.(*pageCacheItem))
	}
}

// flush drops every rendered page. Called for site-wide writes and after a
// background job (replica restore) changes content.
func (c *pageCache) flush() {
	c.mu.Lock()
	c.allGen++
	c.contentGen++
	c.entries = make(map[string]*pageCacheItem)
	c.order.Init()
	c.totalBytes = 0
	c.blogGens = make(map[string]uint64)
	c.mu.Unlock()
}

// invalidateBlog drops global listing pages and pages belonging to one blog.
// Other blogs keep their cached pages.
func (c *pageCache) invalidateBlog(alias string) {
	alias = strings.ToLower(strings.TrimSpace(alias))
	c.mu.Lock()
	defer c.mu.Unlock()
	c.contentGen++
	if alias != "" {
		c.blogGens[alias]++
	}
	for _, it := range c.entries {
		if it.cp.globalListing || (alias != "" && it.cp.blogAlias == alias) {
			c.removeLocked(it)
		}
	}
}

// invalidateContent drops only pages that aggregate all blogs, such as the
// home page, archive, tag listings, search and feeds.
func (c *pageCache) invalidateContent() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.contentGen++
	for _, it := range c.entries {
		if it.cp.globalListing {
			c.removeLocked(it)
		}
	}
}

func (c *pageCache) snapshotGeneration() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.allGen
}

// begin returns the in-flight render for key, or registers this caller as the
// leader. Followers wait for the leader and then use the cached result if it
// was cacheable.
func (c *pageCache) begin(key string) (*pageFlight, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if f, ok := c.flights[key]; ok {
		return f, false
	}
	f := &pageFlight{done: make(chan struct{})}
	c.flights[key] = f
	return f, true
}

func (c *pageCache) finish(key string, f *pageFlight) {
	c.mu.Lock()
	if c.flights[key] == f {
		delete(c.flights, key)
	}
	c.mu.Unlock()
	close(f.done)
}

func (a *App) flushPages() {
	if a.pages != nil {
		a.pages.flush()
	}
}

// cacheInvalidation is collected during a write request so the middleware
// can apply a narrow invalidation instead of flushing every public page.
type cacheInvalidation struct {
	all     bool
	content bool
	blogs   map[string]struct{}
}

func cacheInvalidationFrom(r *http.Request) *cacheInvalidation {
	if r == nil {
		return nil
	}
	inv, _ := r.Context().Value(ctxCacheInvalidation).(*cacheInvalidation)
	return inv
}

// invalidateBlogPages records that pages of one blog changed. Outside an HTTP
// request (background jobs) it invalidates immediately.
func (a *App) invalidateBlogPages(r *http.Request, alias string) {
	alias = strings.ToLower(strings.TrimSpace(alias))
	if inv := cacheInvalidationFrom(r); inv != nil {
		if alias == "" {
			inv.content = true
			return
		}
		if inv.blogs == nil {
			inv.blogs = make(map[string]struct{})
		}
		inv.blogs[alias] = struct{}{}
		return
	}
	if a.pages == nil {
		return
	}
	if alias == "" {
		a.pages.invalidateContent()
	} else {
		a.pages.invalidateBlog(alias)
	}
}

func (a *App) invalidateContentPages(r *http.Request) {
	if inv := cacheInvalidationFrom(r); inv != nil {
		inv.content = true
		return
	}
	if a.pages != nil {
		a.pages.invalidateContent()
	}
}

func (a *App) invalidateAllPages(r *http.Request) {
	if inv := cacheInvalidationFrom(r); inv != nil {
		inv.all = true
		return
	}
	a.flushPages()
}

// cacheRecorder buffers a response so the page cache can decide whether it is
// worth keeping before anything reaches the client.
type cacheRecorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(p)
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *cacheRecorder) Header() http.Header { return r.header }

func (r *cacheRecorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
}

func (r *cacheRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.body.Write(p)
}

// pageCacheMiddleware serves public pages to anonymous visitors from memory.
// It sits outside the CSRF middleware on purpose: a cached response must not
// depend on a per-visitor token or cookie.
func (a *App) pageCacheMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inv := &cacheInvalidation{}
		r = r.WithContext(context.WithValue(r.Context(), ctxCacheInvalidation, inv))
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			// Writes invalidate the shared cache only after they succeed;
			// failed logins or rejected CSRF requests must not be able to
			// flush it from outside.
			sw := &statusRecorder{ResponseWriter: w}
			next.ServeHTTP(sw, r)
			if sw.status == 0 {
				sw.status = http.StatusOK
			}
			if sw.status < http.StatusBadRequest {
				switch {
				case inv.all:
					a.flushPages()
				case len(inv.blogs) > 0:
					for alias := range inv.blogs {
						a.pages.invalidateBlog(alias)
					}
					if inv.content {
						a.pages.invalidateContent()
					}
				case inv.content:
					a.pages.invalidateContent()
				default:
					// Unknown write paths keep the conservative fallback.
					a.flushPages()
				}
			}
			return
		}
		key, ok := a.pageCacheKey(r)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		r = normalizeCacheRequest(r)
		// Outer middleware may already have attached a per-visitor cookie
		// (for example clearing a stale session). Such a response must never
		// be served as the shared copy or stored in the cache.
		if w.Header().Get("Set-Cookie") != "" {
			next.ServeHTTP(w, r)
			return
		}
		if e, hit := a.pages.get(key); hit && !requestBypassesCache(r) {
			w.Header().Set("X-Page-Cache", "HIT")
			writeCachedPage(w, r, e)
			return
		}

		flight, leader := a.pages.begin(key)
		if leader {
			defer a.pages.finish(key, flight)
		} else {
			select {
			case <-flight.done:
			case <-r.Context().Done():
				return
			}
			if e, hit := a.pages.get(key); hit && !requestBypassesCache(r) {
				w.Header().Set("X-Page-Cache", "HIT")
				writeCachedPage(w, r, e)
				return
			}
		}

		checkpoint := a.pages.checkpointFor(r.URL.Path)
		rec := &cacheRecorder{header: make(http.Header, 16)}
		next.ServeHTTP(rec, r)
		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		body := rec.body.Bytes()
		if leader && cacheableResponse(rec) {
			a.pages.put(key, &cachedPage{
				header:  rec.header.Clone(),
				body:    append([]byte(nil), body...),
				etag:    rec.header.Get("ETag"),
				expires: time.Now().Add(publicPageTTL),
			}, checkpoint)
		}
		for k, vv := range rec.header {
			w.Header()[k] = append([]string(nil), vv...)
		}
		if w.Header().Get("Set-Cookie") != "" {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Del("ETag")
		}
		w.Header().Set("X-Page-Cache", "MISS")
		w.WriteHeader(rec.status)
		_, _ = w.Write(body)
	})
}

// pageCacheKey reports whether the request is an anonymous public page whose
// rendering is worth sharing, and the key it is stored under. The language is
// part of the key because it comes from a cookie, not from the URL.
func (a *App) pageCacheKey(r *http.Request) (string, bool) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return "", false
	}
	if !isPublicPagePath(r.URL.Path) {
		return "", false
	}
	if currentUser(r) != nil {
		return "", false
	}
	uri, _, ok := canonicalCacheKey(r)
	if !ok {
		return "", false
	}
	return currentLang(r) + "\x00" + uri, true
}

// canonicalCacheKey normalises the cache key so tracking parameters do not
// create duplicate entries. Flash messages and search-result pages are not
// cached because their query strings can be arbitrary.
func canonicalCacheKey(r *http.Request) (uri, rawQuery string, ok bool) {
	path := r.URL.Path
	q := r.URL.Query()
	if q.Get("ok") != "" || q.Get("err") != "" {
		return "", "", false
	}
	if isSearchPagePath(path) && strings.TrimSpace(q.Get("q")) != "" {
		return "", "", false
	}
	vals := url.Values{}
	if raw := q.Get("page"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			if n < 1 {
				n = 1
			}
			if n > 100000 {
				n = 100000
			}
			if n > 1 {
				vals.Set("page", strconv.Itoa(n))
			}
		}
	}
	if raw := q.Get("reply"); raw != "" && isDigits(raw) {
		vals.Set("reply", raw)
	}
	rawQuery = vals.Encode()
	uri = path
	if rawQuery != "" {
		uri += "?" + rawQuery
	}
	return uri, rawQuery, true
}

// normalizeCacheRequest drops tracking and other irrelevant query parameters
// before rendering so the cached body (including pagination and login links)
// is identical for every visitor that shares this cache key.
func normalizeCacheRequest(r *http.Request) *http.Request {
	_, rawQuery, ok := canonicalCacheKey(r)
	if !ok || r.URL.RawQuery == rawQuery {
		return r
	}
	clone := r.Clone(r.Context())
	u := *r.URL
	u.RawQuery = rawQuery
	clone.URL = &u
	return clone
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isSearchPagePath(p string) bool {
	if p == "/search" || strings.HasPrefix(p, "/search/") {
		return true
	}
	seg := strings.Trim(p, "/")
	parts := strings.Split(seg, "/")
	if len(parts) != 2 || parts[1] != "search" {
		return false
	}
	return !reservedAliases[strings.ToLower(parts[0])]
}

func isGlobalListingPath(p string) bool {
	switch p {
	case "/", "/archive", "/search", "/feed.xml", "/rss.xml", "/sitemap.xml", "/llms.txt":
		return true
	}
	return strings.HasPrefix(p, "/search/") || strings.HasPrefix(p, "/tags/")
}

func blogAliasForPath(p string) string {
	seg := strings.TrimPrefix(p, "/")
	if i := strings.IndexByte(seg, '/'); i >= 0 {
		seg = seg[:i]
	}
	if seg == "" || reservedAliases[strings.ToLower(seg)] {
		return ""
	}
	return strings.ToLower(seg)
}

// cacheableResponse accepts a buffered response only when the renderer marked
// it shareable: an explicit shared TTL, an ETag and no cookie.
func cacheableResponse(rec *cacheRecorder) bool {
	if rec.status != http.StatusOK || len(rec.body.Bytes()) == 0 || rec.body.Len() > publicPageMaxBody {
		return false
	}
	if rec.header.Get("Set-Cookie") != "" || rec.header.Get("ETag") == "" {
		return false
	}
	return strings.Contains(rec.header.Get("Cache-Control"), "s-maxage")
}

func writeCachedPage(w http.ResponseWriter, r *http.Request, e *cachedPage) {
	h := w.Header()
	for k, vv := range e.header {
		h[k] = append([]string(nil), vv...)
	}
	if h.Get("Set-Cookie") != "" {
		h.Set("Cache-Control", "no-store")
		h.Del("ETag")
	}
	if etagMatches(r.Header.Get("If-None-Match"), e.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Length", strconv.Itoa(len(e.body)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(e.body)
}

// requestBypassesCache honours an explicit reload from the visitor.
func requestBypassesCache(r *http.Request) bool {
	cc := r.Header.Get("Cache-Control")
	return strings.Contains(cc, "no-cache") || strings.Contains(cc, "no-store")
}

// etagMatches implements the If-None-Match comparison for a single strong
// validator. Weak validators and lists are accepted.
func etagMatches(header, etag string) bool {
	etag = strings.TrimSpace(etag)
	if header == "" || etag == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "*" {
			return true
		}
		if strings.TrimPrefix(part, "W/") == etag {
			return true
		}
	}
	return false
}

// isPublicPagePath reports whether path is a page an anonymous visitor may
// see and that is identical for every visitor. Everything else (accounts,
// admin, APIs, federation, assets) is never shared.
func isPublicPagePath(p string) bool {
	switch p {
	case "/", "/archive", "/search", "/feed.xml", "/rss.xml", "/sitemap.xml", "/llms.txt":
		return true
	}
	if strings.HasPrefix(p, "/search/") || strings.HasPrefix(p, "/tags/") {
		return true
	}
	// Blog home, post, archive, tag, search and feed pages live under
	// /{alias}/...
	seg := strings.TrimPrefix(p, "/")
	if i := strings.IndexByte(seg, '/'); i >= 0 {
		seg = seg[:i]
	}
	if seg == "" {
		return false
	}
	return !reservedAliases[strings.ToLower(seg)]
}

// isAssetPath reports whether path serves bytes that never need a CSRF token
// or a CSP nonce: static files, feeds, health checks, and pure JSON/federation
// endpoints.
func isAssetPath(p string) bool {
	switch p {
	case "/favicon.ico", "/healthz", "/robots.txt", "/sitemap.xml", "/llms.txt", "/feed.xml", "/rss.xml":
		return true
	}
	for _, prefix := range []string{
		"/static/", "/themes/", "/media/", "/.well-known/", "/nodeinfo/",
		"/ap/", "/api/",
	} {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}
