package app

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"strings"

	"blogfreely/internal/i18n"
	"blogfreely/internal/model"
	"blogfreely/internal/security"
)

type ctxKey int

const (
	ctxUser ctxKey = iota
	ctxSession
	ctxLang
	ctxCSRF
	ctxNonce
	ctxCacheInvalidation
	ctxAdmin
	ctxAdminSession
)

func currentUser(r *http.Request) *model.User {
	u, _ := r.Context().Value(ctxUser).(*model.User)
	return u
}

func currentSession(r *http.Request) *model.Session {
	s, _ := r.Context().Value(ctxSession).(*model.Session)
	return s
}

func currentAdmin(r *http.Request) *model.Admin {
	a, _ := r.Context().Value(ctxAdmin).(*model.Admin)
	return a
}

func currentAdminSession(r *http.Request) *model.AdminSession {
	s, _ := r.Context().Value(ctxAdminSession).(*model.AdminSession)
	return s
}

func currentLang(r *http.Request) string {
	if s, ok := r.Context().Value(ctxLang).(string); ok && s != "" {
		return s
	}
	return "zh-CN"
}

func csrfFrom(r *http.Request) string {
	s, _ := r.Context().Value(ctxCSRF).(string)
	return s
}

func nonceFrom(r *http.Request) string {
	s, _ := r.Context().Value(ctxNonce).(string)
	return s
}

func (a *App) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				a.log.Error("panic", "err", rec, "path", r.URL.Path, "stack", string(debug.Stack()))
				http.Error(w, "internal server error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (a *App) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch {
			// Hard ceiling before CSRF parsing; individual handlers apply
			// tighter limits (for example uploads).
			r.Body = http.MaxBytesReader(w, r.Body, 34<<20)
		}
		nonce := ""
		// Public pages and static assets are shared between visitors, so a
		// per-response nonce would be useless there (their only inline script
		// is authorised by hash instead) and would make the response
		// uncacheable.
		if needsNonce(r) {
			if n, err := security.RandomToken(16); err == nil {
				nonce = n
				r = r.WithContext(context.WithValue(r.Context(), ctxNonce, nonce))
			}
		}
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "SAMEORIGIN")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		h.Set("Content-Security-Policy", cspHeader(nonce))
		if a.cfg.IsHTTPS() {
			h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		next.ServeHTTP(w, r)
	})
}

// cspHeader builds the Content-Security-Policy. script-src accepts either a
// nonce (per-response pages) or content hashes (shared pages).
func cspHeader(nonce string, hashes ...string) string {
	scriptSrc := "script-src 'self'"
	if nonce != "" {
		scriptSrc += " 'nonce-" + nonce + "'"
	}
	for _, h := range hashes {
		if h != "" {
			scriptSrc += " " + h
		}
	}
	return "default-src 'self'; " + scriptSrc + "; style-src 'self' 'unsafe-inline'; " +
		"img-src 'self' data: https:; font-src 'self' data:; connect-src 'self'; " +
		"media-src 'self'; form-action 'self'; object-src 'none'; base-uri 'self'; " +
		"frame-ancestors 'self'"
}

// needsNonce reports whether this response may contain an inline script that
// is authorised by nonce. Only signed-in areas do.
func needsNonce(r *http.Request) bool {
	return !isAssetPath(r.URL.Path) && !isPublicPagePath(r.URL.Path)
}

func (a *App) sessionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(sessionCookie)
		if err != nil || c.Value == "" {
			next.ServeHTTP(w, r)
			return
		}
		sess, user, err := a.store.SessionWithUser(security.TokenHash(c.Value))
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				a.log.Warn("session lookup", "err", err)
			}
			a.clearCookie(w, sessionCookie)
			next.ServeHTTP(w, r)
			return
		}
		if user.Status != "active" {
			_ = a.store.DeleteSession(sess.TokenHash)
			a.clearCookie(w, sessionCookie)
			next.ServeHTTP(w, r)
			return
		}
		ctx := context.WithValue(r.Context(), ctxUser, user)
		ctx = context.WithValue(ctx, ctxSession, sess)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// adminSessionMiddleware loads the separate back-office session cookie. It
// never accepts a site user session and vice versa.
func (a *App) adminSessionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(adminSessionCookie)
		if err != nil || c.Value == "" {
			next.ServeHTTP(w, r)
			return
		}
		sess, admin, err := a.store.AdminSessionWithAdmin(security.TokenHash(c.Value))
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				a.log.Warn("admin session lookup", "err", err)
			}
			a.clearCookie(w, adminSessionCookie)
			next.ServeHTTP(w, r)
			return
		}
		ctx := context.WithValue(r.Context(), ctxAdmin, admin)
		ctx = context.WithValue(ctx, ctxAdminSession, sess)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (a *App) langMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lang := ""
		// Explicit switch: ?lang=en on a GET redirects to the clean URL.
		if r.Method == http.MethodGet {
			if q := r.URL.Query().Get("lang"); q != "" {
				lang = i18n.Normalize(q)
				a.setCookie(w, langCookie, lang, 365*24*60*60)
				q := r.URL.Query()
				q.Del("lang")
				target := r.URL.Path
				if safe := sanitizeNext(target); safe != "" {
					target = safe
				} else {
					target = "/"
				}
				if enc := q.Encode(); enc != "" {
					target += "?" + enc
				}
				http.Redirect(w, r, target, http.StatusSeeOther)
				return
			}
		}
		if lang == "" {
			if c, err := r.Cookie(langCookie); err == nil {
				lang = i18n.Normalize(c.Value)
			}
		}
		if lang == "" && !isAdminPath(r.URL.Path) {
			if u := currentUser(r); u != nil && u.Language != "" {
				lang = i18n.Normalize(u.Language)
			}
		}
		if lang == "" {
			lang = a.defaultLang()
		}
		ctx := context.WithValue(r.Context(), ctxLang, lang)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (a *App) csrfMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := ""
		if isAdminPath(r.URL.Path) {
			// Back-office CSRF is bound only to an admin session (or, on the
			// admin login page, to the signed csrf cookie); a site session is
			// never consulted here.
			if currentAdminSession(r) != nil {
				token = currentAdminSession(r).CSRFToken
			} else if c, err := r.Cookie(csrfCookie); err == nil {
				if v, ok := a.verifyCSRF(c.Value); ok {
					token = v
				}
			}
		} else if sess := currentSession(r); sess != nil {
			token = sess.CSRFToken
		} else if c, err := r.Cookie(csrfCookie); err == nil {
			if v, ok := a.verifyCSRF(c.Value); ok {
				token = v
			}
		}
		haveToken := token != ""
		if !haveToken && a.issuesCSRFCookie(r) {
			v, err := security.RandomToken(32)
			if err != nil {
				http.Error(w, "cannot create token", http.StatusInternalServerError)
				return
			}
			token = v
			a.setCookie(w, csrfCookie, a.signCSRF(v), 24*60*60)
		}
		ctx := context.WithValue(r.Context(), ctxCSRF, token)

		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		// ActivityPub uses HTTP Signatures, and token-authenticated API calls
		// do not rely on cookies.
		if federationRequestPath(r.URL.Path) || r.URL.Path == "/mcp" ||
			(strings.HasPrefix(r.URL.Path, "/api/") && r.Header.Get("Authorization") != "") {
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		if !haveToken {
			// Do not parse a possibly huge multipart body for a request that
			// cannot present a token in the first place.
			a.renderError(w, r, http.StatusForbidden, "error.csrf")
			return
		}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
			if err := r.ParseMultipartForm(4 << 20); err != nil {
				a.renderError(w, r, http.StatusBadRequest, "error.bad_request")
				return
			}
		} else if err := r.ParseForm(); err != nil {
			a.renderError(w, r, http.StatusBadRequest, "error.bad_request")
			return
		}
		sent := r.FormValue("csrf")
		if sent == "" {
			sent = r.Header.Get("X-CSRF-Token")
		}
		if sent == "" || subtle.ConstantTimeCompare([]byte(sent), []byte(token)) != 1 {
			a.renderError(w, r, http.StatusForbidden, "error.csrf")
			return
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// issuesCSRFCookie reports whether this request needs a fresh CSRF cookie.
//
// Public pages are rendered once and shared by every anonymous visitor, so a
// per-visitor token there would both break caching and hand one visitor's
// token to another. Static assets never submit a form at all. The only
// anonymous form on a public page is the guest comment form, which keeps the
// old behaviour so that it still works.
func (a *App) issuesCSRFCookie(r *http.Request) bool {
	if isAssetPath(r.URL.Path) {
		return false
	}
	if !isPublicPagePath(r.URL.Path) {
		return true
	}
	// Guest comments only need a token on an article page whose blog actually
	// accepts them. Issuing it for every public page would add Set-Cookie to
	// cacheable pages.
	return a.guestCommentsEnabled(r.URL.Path)
}

// guestCommentsEnabled reports whether path is an article page of a blog
// that currently allows guest comments.
func (a *App) guestCommentsEnabled(path string) bool {
	if !guestCommentFormPath(path) {
		return false
	}
	alias := strings.SplitN(strings.Trim(path, "/"), "/", 2)[0]
	b, err := a.store.BlogByAlias(alias)
	return err == nil && b.CommentsEnabled && b.CommentsGuest
}

// guestCommentFormPath reports whether path is a public article page, the
// only anonymous page with a comment form.
func guestCommentFormPath(p string) bool {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	if len(parts) == 5 {
		if reservedAliases[strings.ToLower(parts[0])] {
			return false
		}
		_, ok := parsePostPathParts(parts[1:])
		return ok
	}
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return false
	}
	return !reservedAliases[strings.ToLower(parts[0])]
}

// federationRequestPath reports whether path is authenticated by an HTTP
// Signature instead of a CSRF token. Keep this list narrow: matching any path
// ending in /inbox would also exempt comment posts to an article whose slug
// happens to be "inbox".
func federationRequestPath(path string) bool {
	if strings.HasPrefix(path, "/ap/") {
		return true
	}
	return strings.HasPrefix(path, "/api/collections/") && strings.HasSuffix(path, "/inbox")
}

func (a *App) setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   a.cfg.IsHTTPS(),
		SameSite: http.SameSiteLaxMode,
	})
}

func (a *App) clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   a.cfg.IsHTTPS(),
		SameSite: http.SameSiteLaxMode,
	})
}

// requireUser redirects anonymous visitors to the login page.
func (a *App) requireUser(w http.ResponseWriter, r *http.Request) *model.User {
	u := currentUser(r)
	if u == nil {
		next := r.URL.RequestURI()
		http.Redirect(w, r, "/login?next="+urlQuery(next), http.StatusSeeOther)
		return nil
	}
	return u
}

func (a *App) requireAdmin(w http.ResponseWriter, r *http.Request) *model.Admin {
	admin := currentAdmin(r)
	if admin == nil {
		http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
		return nil
	}
	return admin
}

// adminGate keeps the back-office area (/admin) separated from site
// sessions: only an administrator session may enter, except the admin login
// page itself. There is no link to /admin anywhere on the public site.
func (a *App) adminGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isAdminPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		// Admin pages and their polling endpoints must never be served from
		// the browser cache: stale forms caused wrong POST targets before.
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Path == "/admin/login" {
			next.ServeHTTP(w, r)
			return
		}
		if currentAdmin(r) == nil {
			http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isAdminPath(path string) bool {
	return path == "/admin" || strings.HasPrefix(path, "/admin/")
}

func isAdminArea(r *http.Request) bool {
	return isAdminPath(r.URL.Path)
}

func areaBase(r *http.Request) string {
	if isAdminArea(r) {
		return "/admin"
	}
	return "/me"
}

// areaUser requires a site member. The /admin area uses currentAdmin and
// never shares site user authentication.
func (a *App) areaUser(w http.ResponseWriter, r *http.Request) *model.User {
	return a.requireUser(w, r)
}

func areaRedirect(w http.ResponseWriter, r *http.Request, path string) {
	http.Redirect(w, r, areaBase(r)+path, http.StatusSeeOther)
}

func homeFor(u *model.User) string {
	return "/me/posts"
}

// apiUser authenticates via session or a personal API token.
func (a *App) apiUser(r *http.Request) *model.User {
	if u := currentUser(r); u != nil {
		return u
	}
	h := r.Header.Get("Authorization")
	if h == "" {
		return nil
	}
	var token string
	if after, ok := strings.CutPrefix(h, "Token "); ok {
		token = strings.TrimSpace(after)
	} else if after, ok := strings.CutPrefix(h, "Bearer "); ok {
		token = strings.TrimSpace(after)
	}
	if token == "" {
		return nil
	}
	u, err := a.store.UserByAPIToken(security.TokenHash(token))
	if err != nil || u.Status != "active" {
		return nil
	}
	return u
}

func (a *App) ownedBlog(user *model.User, alias string) (*model.Blog, bool) {
	b, err := a.store.BlogByAlias(alias)
	if err != nil || b.ID != user.ID {
		return nil, false
	}
	return b, true
}

func urlQuery(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "&", "%26"), "?", "%3F")
}

func (a *App) apiError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"error":%q}`, msg)
}
