package app

import (
	"bytes"
	"net/http"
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
	publicPageTTL          = 2 * time.Minute
	publicPageMaxEntries   = 512
	publicPageMaxBody      = 1 << 20 // 1 MiB per rendered page
	publicPageCacheControl = "public, max-age=60, s-maxage=300"
)

// cachedPage is one rendered anonymous page.
type cachedPage struct {
	header  http.Header
	body    []byte
	etag    string
	expires time.Time
}

// pageCache is a small in-memory store for rendered public pages.
type pageCache struct {
	mu         sync.Mutex
	entries    map[string]*cachedPage
	flights    map[string]*pageFlight
	generation uint64
}

type pageFlight struct {
	done chan struct{}
}

func newPageCache() *pageCache {
	return &pageCache{
		entries: make(map[string]*cachedPage),
		flights: make(map[string]*pageFlight),
	}
}

func (c *pageCache) get(key string) (*cachedPage, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	if time.Now().After(e.expires) {
		delete(c.entries, key)
		return nil, false
	}
	return e, true
}

func (c *pageCache) put(key string, e *cachedPage, generation uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if generation != c.generation {
		return // a write flushed the cache while this page was rendering
	}
	if len(c.entries) >= publicPageMaxEntries {
		now := time.Now()
		for k, v := range c.entries {
			if now.After(v.expires) {
				delete(c.entries, k)
			}
		}
		// Still full: drop whichever entry would have expired first.
		if len(c.entries) >= publicPageMaxEntries {
			var oldestKey string
			var oldest time.Time
			for k, v := range c.entries {
				if oldestKey == "" || v.expires.Before(oldest) {
					oldestKey, oldest = k, v.expires
				}
			}
			delete(c.entries, oldestKey)
		}
	}
	c.entries[key] = e
}

func (c *pageCache) snapshotGeneration() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.generation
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

// flush drops every rendered page. Called after any write, and after a
// background job (scheduled publish, replica restore) changes content.
func (c *pageCache) flush() {
	c.mu.Lock()
	c.generation++
	c.entries = make(map[string]*cachedPage)
	c.mu.Unlock()
}

func (a *App) flushPages() {
	if a.pages != nil {
		a.pages.flush()
	}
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
				a.flushPages()
			}
			return
		}
		key, ok := a.pageCacheKey(r)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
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

		generation := a.pages.snapshotGeneration()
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
			}, generation)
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
	return currentLang(r) + "\x00" + r.URL.RequestURI(), true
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
	case "/", "/archive", "/search":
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
	case "/favicon.ico", "/healthz", "/robots.txt", "/sitemap.xml", "/feed.xml", "/rss.xml":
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
