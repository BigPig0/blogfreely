// Package app wires the HTTP application together.
package app

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"blogfreely/internal/config"
	"blogfreely/internal/federation"
	"blogfreely/internal/i18n"
	"blogfreely/internal/mailer"
	"blogfreely/internal/markdown"
	"blogfreely/internal/model"
	"blogfreely/internal/remotepush"
	"blogfreely/internal/security"
	"blogfreely/internal/store"
	"blogfreely/internal/webassets"
)

const (
	sessionCookie      = "bf_session"
	adminSessionCookie = "bf_admin_session"
	csrfCookie         = "bf_csrf"
	langCookie         = "bf_lang"
)

// App is the HTTP application. It is safe for concurrent use.
type App struct {
	cfg     config.Config
	store   *store.Store
	md      *markdown.Renderer
	i18n    *i18n.Bundle
	mail    *mailer.Mailer
	log     *slog.Logger
	base    *url.URL
	host    string
	secret  []byte
	limits  *security.RateLimiter
	tmpl    map[string]*template.Template
	pages   *pageCache
	ctx     context.Context
	cancel  context.CancelFunc
	sendMu  sync.Mutex
	fetcher *federation.Fetcher
	client  *http.Client

	// backup/restore coordination. swapMu guards the database file swap;
	// jobMu only guards the job bookkeeping, so status polling never
	// contends with a swap.
	swapMu               sync.Mutex
	jobMu                sync.Mutex
	syncJob              SyncJob
	restoreMu            sync.Mutex
	restoreReceiver      *remotepush.Receiver
	restoreReceiverToken string
}

// SyncJob tracks the background pull/push started from the admin UI.
type SyncJob struct {
	Running  bool      `json:"running"`
	Kind     string    `json:"kind"` // pull | push
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
	Done     bool      `json:"done"`
	OK       bool      `json:"ok"`
	Summary  string    `json:"summary"`
	Error    string    `json:"error,omitempty"`
}

// New builds an App and starts its background workers.
func New(cfg config.Config, st *store.Store, logger *slog.Logger) (*App, error) {
	base, err := url.Parse(cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("base_url: %w", err)
	}
	a := &App{
		cfg:     cfg,
		store:   st,
		md:      markdown.New(),
		i18n:    i18n.New(cfg.DefaultLanguage),
		mail:    mailer.New(cfg.SMTP),
		log:     logger,
		base:    base,
		host:    base.Host,
		limits:  security.NewRateLimiter(),
		pages:   newPageCache(),
		fetcher: federation.NewFetcher("blogfreely/1.0 (+" + cfg.BaseURL + ")"),
		client:  federation.NewSafeClient(),
	}
	a.ctx, a.cancel = context.WithCancel(context.Background())
	if err := a.loadSecret(); err != nil {
		return nil, err
	}
	if err := a.seedSettings(); err != nil {
		return nil, err
	}
	a.ensureIndexNowKey()
	a.migrateLegacySyncConfig()
	if err := a.parseTemplates(); err != nil {
		return nil, err
	}
	go a.deliveryLoop()
	go a.cleanupLoop()
	go a.scheduleLoop()
	go a.syncLoop()
	return a, nil
}

// Close stops background workers.
func (a *App) Close() {
	if a.cancel != nil {
		a.cancel()
	}
}

// Handler returns the middleware-wrapped router.
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	a.routes(mux)
	var h http.Handler = mux
	h = a.csrfMiddleware(h)
	// The page cache sits outside the CSRF middleware: a cached response must
	// not carry (or need) a per-visitor token.
	h = a.pageCacheMiddleware(h)
	h = a.adminGate(h)
	h = a.langMiddleware(h)
	h = a.sessionMiddleware(h)
	h = a.adminSessionMiddleware(h)
	h = a.securityHeaders(h)
	h = a.recoverer(h)
	return h
}

func (a *App) routes(mux *http.ServeMux) {
	// Assets and well-known endpoints.
	mux.Handle("GET /static/", staticHandler())
	mux.HandleFunc("GET /themes/{name}", a.themeCSS)
	mux.HandleFunc("GET /favicon.ico", a.favicon)
	mux.HandleFunc("GET /healthz", a.health)
	mux.HandleFunc("GET /.well-known/webfinger", a.webfinger)
	mux.HandleFunc("GET /.well-known/nodeinfo", a.nodeInfoDiscovery)
	mux.HandleFunc("GET /nodeinfo/2.1", a.nodeInfo)
	mux.HandleFunc("GET /robots.txt", a.robots)
	mux.HandleFunc("GET /sitemap.xml", a.sitemap)
	mux.HandleFunc("GET /llms.txt", a.llmsTxt)
	if key := a.store.Setting("indexnow_key", ""); validIndexNowKey(key) {
		mux.HandleFunc("GET /"+key+".txt", a.indexNowKeyFile)
	}
	mux.HandleFunc("GET /feed.xml", a.siteFeed)
	mux.HandleFunc("GET /rss.xml", a.siteFeed)

	// Public pages.
	mux.HandleFunc("GET /", a.home)
	mux.HandleFunc("POST /follow/{id}", a.followBlog)
	mux.HandleFunc("POST /unfollow/{id}", a.unfollowBlog)
	mux.HandleFunc("GET /archive", a.archive)
	mux.HandleFunc("GET /tags/{slug}", a.tagPage)
	mux.HandleFunc("GET /search", a.searchPage)
	mux.HandleFunc("GET /search/", a.searchPage)

	// Authentication.
	mux.HandleFunc("GET /login", a.loginPage)
	mux.HandleFunc("POST /login", a.loginPost)
	mux.HandleFunc("GET /register", a.registerPage)
	mux.HandleFunc("POST /register", a.registerPost)
	mux.HandleFunc("POST /logout", a.logout)
	mux.HandleFunc("GET /forgot", a.forgotPage)
	mux.HandleFunc("POST /forgot", a.forgotPost)
	mux.HandleFunc("GET /reset", a.resetPage)
	mux.HandleFunc("POST /reset", a.resetPost)
	mux.HandleFunc("GET /verify", a.verifyEmail)
	mux.HandleFunc("GET /setup", a.setupPage)
	mux.HandleFunc("POST /setup", a.setupPost)

	// Newsletter.
	mux.HandleFunc("GET /subscribe", a.subscribePage)
	mux.HandleFunc("POST /subscribe", a.subscribePost)
	mux.HandleFunc("GET /subscribe/confirm", a.subscribeConfirm)
	mux.HandleFunc("GET /unsubscribe", a.unsubscribe)

	// Admin (separate account system, separate session and pages).
	mux.HandleFunc("GET /admin/login", a.adminLoginPage)
	mux.HandleFunc("POST /admin/login", a.adminLoginPost)
	mux.HandleFunc("POST /admin/logout", a.adminLogout)
	mux.HandleFunc("GET /admin/admins", a.adminAdmins)
	mux.HandleFunc("POST /admin/admins", a.adminAdminsCreate)
	mux.HandleFunc("POST /admin/admins/{id}", a.adminAdminsUpdate)
	mux.HandleFunc("POST /admin/admins/{id}/delete", a.adminAdminsDelete)
	mux.HandleFunc("POST /admin/admins/tokens", a.adminAdminTokenCreate)
	mux.HandleFunc("POST /admin/admins/tokens/delete", a.adminAdminTokenDelete)
	mux.HandleFunc("GET /admin", a.adminDashboard)
	mux.HandleFunc("GET /admin/posts", a.adminPosts)
	mux.HandleFunc("GET /admin/posts/{id}/edit", a.adminPostEdit)
	mux.HandleFunc("GET /admin/posts/{id}/revisions", a.adminPostRevisions)
	mux.HandleFunc("POST /admin/posts/{id}/revisions/{revision}/restore", a.adminPostRevisionRestore)
	mux.HandleFunc("POST /admin/posts/{id}", a.adminPostUpdate)
	mux.HandleFunc("POST /admin/posts/{id}/delete", a.adminPostDelete)
	mux.HandleFunc("GET /admin/comments", a.adminComments)
	mux.HandleFunc("POST /admin/comments/{id}/status", a.adminCommentStatus)
	mux.HandleFunc("POST /admin/comments/{id}/delete", a.adminCommentDelete)
	mux.HandleFunc("POST /admin/comments/{id}/reply", a.adminCommentReply)
	mux.HandleFunc("GET /admin/users", a.adminUsers)
	mux.HandleFunc("POST /admin/users", a.adminUserCreate)
	mux.HandleFunc("POST /admin/users/{id}", a.adminUserUpdate)
	mux.HandleFunc("GET /admin/media", a.adminMedia)
	mux.HandleFunc("POST /admin/upload", a.adminUpload)
	mux.HandleFunc("POST /admin/media/{id}/delete", a.adminMediaDelete)
	mux.HandleFunc("GET /admin/subscribers", a.adminSubscribers)
	mux.HandleFunc("GET /admin/subscribers.csv", a.adminSubscribersCSV)
	mux.HandleFunc("POST /admin/subscribers/{id}/confirm", a.adminSubscriberConfirm)
	mux.HandleFunc("POST /admin/subscribers/{id}/delete", a.adminSubscriberDelete)
	mux.HandleFunc("GET /admin/newsletters", a.adminNewsletters)
	mux.HandleFunc("GET /admin/newsletters/new", a.adminNewsletterNew)
	mux.HandleFunc("POST /admin/newsletters", a.adminNewsletterCreate)
	mux.HandleFunc("GET /admin/newsletters/{id}", a.adminNewsletterEdit)
	mux.HandleFunc("POST /admin/newsletters/{id}", a.adminNewsletterUpdate)
	mux.HandleFunc("POST /admin/newsletters/{id}/send", a.adminNewsletterSend)
	mux.HandleFunc("POST /admin/newsletters/{id}/delete", a.adminNewsletterDelete)
	mux.HandleFunc("GET /admin/backup", a.adminBackup)
	mux.HandleFunc("POST /admin/backup/pull", a.adminSyncPull)
	mux.HandleFunc("POST /admin/backup/push", a.adminSyncPush)
	mux.HandleFunc("POST /admin/backup/restore-mode", a.adminRestoreMode)
	mux.HandleFunc("POST /admin/backup/interval", a.adminSyncInterval)
	mux.HandleFunc("POST /admin/backup/backup-mode", a.adminBackupMode)
	mux.HandleFunc("GET /admin/backup/sync-status.json", a.adminSyncStatus)
	mux.HandleFunc("GET /admin/settings", a.adminSettings)
	mux.HandleFunc("POST /admin/settings", a.adminSettingsSave)

	// Member writing. These routes only ever touch the signed-in user's own
	// posts, blogs, comments and media; site-wide management stays under /admin.
	mux.HandleFunc("GET /me", a.meHome)
	mux.HandleFunc("GET /me/posts", a.adminPosts)
	mux.HandleFunc("GET /me/posts/new", a.adminPostNew)
	mux.HandleFunc("POST /me/posts", a.adminPostCreate)
	mux.HandleFunc("GET /me/posts/{id}/edit", a.adminPostEdit)
	mux.HandleFunc("GET /me/posts/{id}/revisions", a.adminPostRevisions)
	mux.HandleFunc("POST /me/posts/{id}/revisions/{revision}/restore", a.adminPostRevisionRestore)
	mux.HandleFunc("POST /me/posts/{id}", a.adminPostUpdate)
	mux.HandleFunc("POST /me/posts/{id}/delete", a.adminPostDelete)
	mux.HandleFunc("GET /me/comments", a.adminComments)
	mux.HandleFunc("POST /me/comments/{id}/status", a.adminCommentStatus)
	mux.HandleFunc("POST /me/comments/{id}/delete", a.adminCommentDelete)
	mux.HandleFunc("POST /me/comments/{id}/reply", a.adminCommentReply)
	mux.HandleFunc("GET /me/blogs", a.legacyBlogsRedirect)
	mux.HandleFunc("GET /me/media", a.adminMedia)
	mux.HandleFunc("POST /me/upload", a.adminUpload)
	mux.HandleFunc("POST /me/media/{id}/delete", a.adminMediaDelete)
	mux.HandleFunc("GET /me/profile", a.adminProfile)
	mux.HandleFunc("POST /me/profile", a.adminProfileSave)
	mux.HandleFunc("POST /me/profile/password", a.adminPasswordChange)
	mux.HandleFunc("POST /me/profile/verify", a.adminResendVerification)
	mux.HandleFunc("POST /me/profile/tokens", a.adminTokenCreate)
	mux.HandleFunc("POST /me/profile/tokens/delete", a.adminTokenDelete)
	mux.HandleFunc("POST /me/profile/sessions/delete", a.adminSessionRevoke)
	mux.HandleFunc("POST /me/profile/sessions/revoke-others", a.adminSessionRevokeOthers)

	// JSON API.
	mux.HandleFunc("GET /api/v1/me", a.apiMe)
	mux.HandleFunc("GET /api/v1/posts", a.apiPosts)
	mux.HandleFunc("POST /api/v1/posts", a.apiPostCreate)
	mux.HandleFunc("GET /api/v1/posts/{id}", a.apiPost)
	mux.HandleFunc("PATCH /api/v1/posts/{id}", a.apiPostUpdate)
	mux.HandleFunc("DELETE /api/v1/posts/{id}", a.apiPostDelete)
	mux.HandleFunc("GET /api/collections/{alias}", a.apiCollection)
	mux.HandleFunc("GET /api/collections/{alias}/posts", a.apiCollectionPosts)
	mux.HandleFunc("POST /api/collections/{alias}/posts", a.apiCollectionPostCreate)

	// MCP (Model Context Protocol) service for AI agents, authenticated with
	// a user's API token (Authorization: Bearer).
	mux.HandleFunc("POST /mcp", a.mcpPost)
	mux.HandleFunc("GET /mcp", a.mcpMethodNotAllowed)
	mux.HandleFunc("DELETE /mcp", a.mcpMethodNotAllowed)

	// Replica export. Authorized with the backup key while backup mode is
	// on; a replica pulls its daily copy from here instead of requiring
	// object storage access. Range requests are supported so interrupted
	// transfers resume.
	mux.HandleFunc("GET /api/v1/export/snapshot", a.exportSnapshot)
	mux.HandleFunc("GET /api/v1/export/media", a.exportMedia)
	mux.HandleFunc("GET /api/v1/export/media-inventory", a.exportMediaInventory)
	mux.HandleFunc("GET /api/v1/export/media/file", a.exportMediaFile)

	// Scheduled pull trigger (administrator API token).
	mux.HandleFunc("POST /api/v1/sync/pull", a.apiSyncPull)
	mux.HandleFunc("GET /api/v1/sync/status", a.apiSyncStatus)

	// Replica import. Only reachable while restore mode is on (admin
	// setting); the backup site pushes a restore through it.
	mux.HandleFunc("GET /api/v1/import/status", a.importGate)
	mux.HandleFunc("POST /api/v1/import/stage", a.importGate)
	mux.HandleFunc("POST /api/v1/import/commit", a.importGate)
	mux.HandleFunc("POST /api/v1/import/abort", a.importGate)

	// Media.
	mux.HandleFunc("GET /media/{path...}", a.media)

	// ActivityPub. The canonical actor path matches WriteFreely
	// (/api/collections/{alias}) so existing followers and WebFinger links
	// stay valid; /ap/{blog} remains a short alias.
	mux.HandleFunc("GET /ap/{blog}", a.actor)
	mux.HandleFunc("GET /ap/{blog}/outbox", a.outbox)
	mux.HandleFunc("GET /ap/{blog}/followers", a.followersCollection)
	mux.HandleFunc("GET /ap/{blog}/following", a.followingCollection)
	mux.HandleFunc("POST /ap/{blog}/inbox", a.inbox)
	mux.HandleFunc("GET /ap/{blog}/posts/{id}", a.apPost)
	mux.HandleFunc("GET /ap/{blog}/activities/{id}", a.apActivity)

	legacy := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("blog", r.PathValue("alias"))
			h(w, r)
		}
	}
	mux.HandleFunc("GET /api/collections/{alias}/outbox", legacy(a.outbox))
	mux.HandleFunc("GET /api/collections/{alias}/followers", legacy(a.followersCollection))
	mux.HandleFunc("GET /api/collections/{alias}/following", legacy(a.followingCollection))
	mux.HandleFunc("POST /api/collections/{alias}/inbox", legacy(a.inbox))
	legacyPost := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("blog", r.PathValue("alias"))
			r.SetPathValue("id", r.PathValue("post"))
			h(w, r)
		}
	}
	mux.HandleFunc("GET /api/collections/{alias}/posts/{post}", legacyPost(a.apPost))

	// Blogs. A single subtree handler keeps the wildcard routes from
	// conflicting with literal prefixes such as /static/ and /admin/. It is
	// registered last because it is the least specific pattern.
	mux.HandleFunc("GET /{blog}/{rest...}", a.blogDispatch)

	// Comment submissions use a literal prefix so the wildcard routes do not
	// conflict with admin routes such as POST /admin/posts/{id}. The last
	// segment is the post id, with a slug fallback for old forms.
	mux.HandleFunc("POST /comment/{blog}/{id}", a.commentPost)
}

// ---------- settings and secret ----------

func (a *App) loadSecret() error {
	enc := a.store.Setting("secret_key", "")
	if enc != "" {
		b, err := base64.RawStdEncoding.DecodeString(enc)
		if err == nil && len(b) >= 32 {
			a.secret = b
			return nil
		}
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	a.secret = b
	return a.store.SetSetting("secret_key", base64.RawStdEncoding.EncodeToString(b))
}

func (a *App) seedSettings() error {
	defaults := map[string]string{
		"site_name":                a.cfg.SiteName,
		"site_description":         a.cfg.SiteDescription,
		"site_logo":                "",
		"default_language":         a.cfg.DefaultLanguage,
		"default_theme":            "default",
		"registration_open":        boolString(a.cfg.RegistrationOpen),
		"registration_daily_limit": "30",
		"daily_post_limit":         "100",
		"newsletter_auto":          "0",
		"newsletter_from_name":     a.cfg.SiteName,
	}
	for k, v := range defaults {
		if a.store.Setting(k, "") == "" {
			if err := a.store.SetSetting(k, v); err != nil {
				return err
			}
		}
	}
	_ = a.store.ResetNewsletterSending()
	return nil
}

// settingInt reads a non-negative integer setting, falling back to def when
// the stored value is missing or malformed.
func (a *App) settingInt(key string, def int) int {
	v := strings.TrimSpace(a.store.Setting(key, ""))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return def
	}
	return n
}

func dayStartUTC() string {
	now := time.Now().UTC()
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
}

// registrationQuotaReached applies only to public sign-ups. Accounts created
// by an administrator are excluded from the count.
func (a *App) registrationQuotaReached() bool {
	limit := a.settingInt("registration_daily_limit", 30)
	if limit == 0 {
		return false
	}
	n, err := a.store.CountSelfRegisteredUsersSince(dayStartUTC())
	return err == nil && n >= limit
}

// postQuotaReached limits how many posts one account can create per UTC day.
func (a *App) postQuotaReached(u *model.User) bool {
	limit := a.settingInt("daily_post_limit", 100)
	if limit == 0 || u == nil {
		return false
	}
	n, err := a.store.CountPostsByAuthorSince(u.ID, dayStartUTC())
	return err == nil && n >= limit
}

func (a *App) siteName() string {
	return a.store.Setting("site_name", a.cfg.SiteName)
}
func (a *App) siteDescription() string {
	return a.store.Setting("site_description", a.cfg.SiteDescription)
}
func (a *App) siteLogo() string {
	if v, ok := sanitizeSiteLogo(a.store.Setting("site_logo", "")); ok {
		return v
	}
	return ""
}
func (a *App) defaultLang() string {
	return i18n.Normalize(a.store.Setting("default_language", a.cfg.DefaultLanguage))
}
func (a *App) defaultTheme() string {
	return a.store.Setting("default_theme", "default")
}
func (a *App) abs(path string) string {
	return a.cfg.BaseURL + path
}

func slugify(s string) string { return markdown.Slugify(s) }

var postSlugPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

// validPostSlug accepts the URL-safe slugs generated by slugify and by the
// post editor. Existing posts with legacy slugs remain editable; validation
// is applied when a slug is created or changed.
func validPostSlug(s string) bool {
	return len(s) > 0 && len(s) <= 200 && postSlugPattern.MatchString(s)
}

func boolString(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func (a *App) hmacToken(value string) string {
	mac := hmac.New(sha256.New, a.secret)
	mac.Write([]byte(value))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (a *App) signCSRF(value string) string {
	return value + "." + a.hmacToken(value)
}

func (a *App) verifyCSRF(signed string) (string, bool) {
	value, sig, ok := strings.Cut(signed, ".")
	if !ok || value == "" || sig == "" {
		return "", false
	}
	if !hmac.Equal([]byte(sig), []byte(a.hmacToken(value))) {
		return "", false
	}
	return value, true
}

// ---------- background workers ----------

// scheduleLoop publishes drafts whose scheduled time has arrived. The
// database update is conditional, so a second worker cannot publish the same
// post twice.
func (a *App) scheduleLoop() {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	a.publishDuePosts()
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-t.C:
			a.publishDuePosts()
		}
	}
}

func (a *App) publishDuePosts() {
	now := time.Now().UTC()
	stamp := now.Format(time.RFC3339)
	posts, err := a.store.DueScheduledPosts(stamp, 50)
	if err != nil {
		a.log.Error("list scheduled posts", "err", err)
		return
	}
	for _, p := range posts {
		ok, err := a.store.PublishScheduledPost(p.ID, stamp)
		if err != nil {
			a.log.Error("publish scheduled post", "post", p.ID, "err", err)
			continue
		}
		if !ok {
			continue
		}
		p.Status = "published"
		p.PublishedAt = stamp
		p.ScheduledAt = ""
		blog, err := a.store.BlogByID(p.BlogID)
		if err != nil {
			a.log.Warn("load blog for scheduled post", "post", p.ID, "err", err)
			continue
		}
		a.onPostPublished(nil, p, blog, true)
	}
}

func (a *App) cleanupLoop() {
	t := time.NewTicker(6 * time.Hour)
	defer t.Stop()
	a.runDatabaseMaintenance()
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-t.C:
			a.runDatabaseMaintenance()
		}
	}
}

func (a *App) runDatabaseMaintenance() {
	_ = a.store.CleanupSessions()
	_ = a.store.CleanupAdminSessions()
	_ = a.store.CleanupTokens()
	if _, err := a.store.DB().Exec(`PRAGMA optimize`); err != nil {
		a.log.Warn("sqlite optimize", "err", err)
	}
}

func (a *App) health(w http.ResponseWriter, r *http.Request) {
	if err := a.store.DB().PingContext(r.Context()); err != nil {
		http.Error(w, "db unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintln(w, "ok")
}

func (a *App) favicon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	fmt.Fprint(w, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64"><rect width="64" height="64" rx="14" fill="#111827"/><path d="M18 46V18h13c7 0 11 3.6 11 9.2 0 3.7-1.9 6.4-5 7.6 4 1 6.4 4 6.4 8.1C43.4 49 38 52 30 52H18v-6zm7-16h6c2.8 0 4.4-1.3 4.4-3.6S33.8 23 31 23h-6v7zm0 15h7c3 0 4.8-1.5 4.8-4.1 0-2.5-1.8-4-4.8-4h-7v8z" fill="#fff"/></svg>`)
}

func (a *App) themeCSS(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSuffix(r.PathValue("name"), ".css")
	if !validThemeName(name) {
		http.NotFound(w, r)
		return
	}
	b, err := readTheme(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	hash := webassets.Hash("themes/" + name + ".css")
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	if hash != "" {
		w.Header().Set("ETag", `"`+hash+`"`)
	}
	if hash != "" && r.URL.Query().Get("v") == hash {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}
	if etagMatches(r.Header.Get("If-None-Match"), w.Header().Get("ETag")) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Write(b)
}

func validThemeName(s string) bool {
	if s == "" || len(s) > 40 {
		return false
	}
	for _, r := range s {
		if !(r == '-' || r == '_' || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
			return false
		}
	}
	return true
}

func readTheme(name string) ([]byte, error) {
	return webFile("themes/" + name + ".css")
}

// ---------- helpers shared by handlers ----------

func pageParam(r *http.Request) int {
	var n int
	_, _ = fmt.Sscanf(r.URL.Query().Get("page"), "%d", &n)
	if n < 1 {
		n = 1
	}
	// Keep (page-1)*per well inside int range and avoid pointless huge OFFSETs.
	if n > 100000 {
		n = 100000
	}
	return n
}

func sanitizeNext(next string) string {
	next = strings.TrimSpace(next)
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") {
		return ""
	}
	// Browsers treat /\evil.example as //evil.example.
	if strings.ContainsAny(next, "\\\r\n\x00") {
		return ""
	}
	u, err := url.Parse(next)
	if err != nil || u.IsAbs() || u.Scheme != "" || u.Host != "" {
		return ""
	}
	return next
}

func (a *App) clientIP(r *http.Request) string {
	if a.cfg.BehindProxy {
		if ip := r.Header.Get("X-Real-IP"); ip != "" {
			return strings.TrimSpace(ip)
		}
		if ip := strings.Split(r.Header.Get("X-Forwarded-For"), ",")[0]; strings.TrimSpace(ip) != "" {
			return strings.TrimSpace(ip)
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

func validEmail(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) < 3 || len(s) > 254 || !strings.Contains(s, "@") {
		return false
	}
	at := strings.LastIndex(s, "@")
	if at <= 0 || at == len(s)-1 || strings.Contains(s[at+1:], ".") == false {
		return false
	}
	return !strings.ContainsAny(s, " \t\r\n<>")
}

func validUsername(s string) bool {
	if len(s) < 2 || len(s) > 32 {
		return false
	}
	for _, r := range s {
		if !(r == '-' || r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return false
		}
	}
	return true
}

// reservedAliases are first path segments owned by the application. A blog
// alias may not use them, otherwise its pages would be shadowed by system
// routes.
var reservedAliases = map[string]bool{
	"about": true, "account": true, "admin": true, "api": true, "ap": true,
	"archive": true, "blogs": true, "comment": true, "contact": true,
	"feed.xml": true, "follow": true, "forgot": true, "healthz": true, "login": true,
	"logout": true, "mcp": true, "media": true, "me": true, "newsletter": true,
	"nodeinfo": true, "post": true, "posts": true, "privacy": true,
	"register": true, "reset": true, "robots.txt": true, "search": true,
	"settings": true, "setup": true, "sitemap.xml": true, "static": true,
	"subscribe": true, "tag": true, "tags": true, "themes": true, "unfollow": true,
	"unsubscribe": true,
	"users":       true, "verify": true, "welcome": true,
}

func aliasAvailable(s string) bool {
	return validUsername(s) && !reservedAliases[strings.ToLower(s)]
}

func trim(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > n {
		return string(r[:n])
	}
	return string(r)
}

func parseForm(w http.ResponseWriter, r *http.Request) bool {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		if errors.Is(err, http.ErrNotMultipart) {
			return true
		}
		http.Error(w, "bad form", http.StatusBadRequest)
		return false
	}
	return true
}

var errNotFound = errors.New("not found")
