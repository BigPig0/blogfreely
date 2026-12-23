package app

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"blogfreely/internal/db"
	"blogfreely/internal/federation"
	"blogfreely/internal/i18n"
	"blogfreely/internal/model"
	"blogfreely/internal/security"
)

func (a *App) createSession(w http.ResponseWriter, r *http.Request, user *model.User) error {
	token, err := security.RandomToken(32)
	if err != nil {
		return err
	}
	csrf, err := security.RandomToken(32)
	if err != nil {
		return err
	}
	sess := &model.Session{
		TokenHash: security.TokenHash(token),
		UserID:    user.ID,
		CSRFToken: csrf,
		IP:        a.clientIP(r),
		UserAgent: trim(r.UserAgent(), 300),
		ExpiresAt: time.Now().UTC().Add(time.Duration(a.cfg.SessionDays) * 24 * time.Hour).Format(time.RFC3339),
	}
	if err := a.store.CreateSession(sess); err != nil {
		return err
	}
	a.setCookie(w, sessionCookie, token, a.cfg.SessionDays*24*60*60)
	a.store.TouchLogin(user.ID)
	return nil
}

func (a *App) setupPage(w http.ResponseWriter, r *http.Request) {
	n, err := a.store.CountUsers()
	if err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	if n > 0 {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	a.render(w, r, 200, "setup", &Page{Title: a.i18n.T(currentLang(r), "setup.title")})
}

func (a *App) setupPost(w http.ResponseWriter, r *http.Request) {
	n, err := a.store.CountUsers()
	if err != nil || n > 0 {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	siteName := strings.TrimSpace(r.FormValue("site_name"))
	username := strings.TrimSpace(r.FormValue("username"))
	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	password := r.FormValue("password")
	form := map[string]string{"site_name": siteName, "username": username, "email": email}
	fail := func(key string) {
		a.render(w, r, 400, "setup", &Page{Title: a.i18n.T(currentLang(r), "setup.title"), Form: form,
			Errors: []string{a.i18n.T(currentLang(r), key)}})
	}
	switch {
	case siteName == "" || username == "" || email == "" || password == "":
		fail("error.required")
		return
	case !aliasAvailable(username):
		fail("error.bad_request")
		return
	case !validEmail(email):
		fail("error.bad_request")
		return
	case len(password) < 8:
		fail("auth.password_short")
		return
	}
	hash, err := security.HashPassword(password)
	if err != nil {
		fail("error.server")
		return
	}
	user := &model.User{Username: username, Email: email, PasswordHash: hash, DisplayName: siteName,
		Role: "admin", Status: "active", Language: a.defaultLang(), EmailVerified: true}
	id, err := a.store.CreateUser(user)
	if err != nil {
		a.log.Error("setup create user", "err", err)
		fail("error.server")
		return
	}
	user.ID = id
	_ = a.store.SetSetting("site_name", siteName)
	if err := a.createSession(w, r, user); err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	http.Redirect(w, r, "/admin?ok=setup.done", http.StatusSeeOther)
}

func (a *App) loginPage(w http.ResponseWriter, r *http.Request) {
	if u := currentUser(r); u != nil {
		http.Redirect(w, r, a.loginTarget(r, r.URL.Query().Get("next")), http.StatusSeeOther)
		return
	}
	a.render(w, r, 200, "login", &Page{Title: a.i18n.T(currentLang(r), "auth.login"),
		Form: map[string]string{"next": r.URL.Query().Get("next")}})
}

func (a *App) loginPost(w http.ResponseWriter, r *http.Request) {
	ip := a.clientIP(r)
	if !a.limits.Allow("login:"+ip, 10, 15*time.Minute) {
		a.renderError(w, r, http.StatusTooManyRequests, "error.rate_limited")
		return
	}
	login := strings.TrimSpace(r.FormValue("login"))
	password := r.FormValue("password")
	next := sanitizeNext(r.FormValue("next"))
	if login == "" || password == "" {
		a.renderError(w, r, 400, "error.required")
		return
	}
	user, err := a.store.UserByLogin(login)
	if err != nil || !security.VerifyPassword(user.PasswordHash, password) {
		a.render(w, r, 401, "login", &Page{Title: a.i18n.T(currentLang(r), "auth.login"),
			Form:   map[string]string{"login": login, "next": next},
			Errors: []string{a.i18n.T(currentLang(r), "auth.invalid_credentials")}})
		return
	}
	if user.Status != "active" {
		a.render(w, r, 403, "login", &Page{Title: a.i18n.T(currentLang(r), "auth.login"),
			Form:   map[string]string{"login": login, "next": next},
			Errors: []string{a.i18n.T(currentLang(r), "auth.account_disabled")}})
		return
	}
	if err := a.createSession(w, r, user); err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	a.limits.Reset("login:" + ip)
	http.Redirect(w, r, a.loginTarget(r, next), http.StatusSeeOther)
}

// loginTarget returns where to send a user after signing in. It honours a
// validated next path, then falls back to the page the login form was opened
// from, and finally to the site home page. It never forces a dashboard jump.
// stripBasePath removes the public base path (from base_url) from an
// app-internal path value. Behind a reverse proxy with a URL prefix such as
// /blog, form fields and Referer values may already carry that prefix;
// emitting it again would double it after the proxy adds one.
func (a *App) stripBasePath(p string) string {
	base := strings.TrimSuffix(a.base.Path, "/")
	if base == "" || base == "/" || p == "" {
		return p
	}
	if p == base {
		return "/"
	}
	if strings.HasPrefix(p, base+"/") {
		return strings.TrimPrefix(p, base)
	}
	return p
}

func (a *App) loginTarget(r *http.Request, next string) string {
	next = a.stripBasePath(sanitizeNext(next))
	if next != "" && next != "/login" && !strings.HasPrefix(next, "/login?") {
		return next
	}
	if ref := r.Header.Get("Referer"); ref != "" {
		if u, err := url.Parse(ref); err == nil && u.Host == r.Host &&
			(u.Scheme == "http" || u.Scheme == "https") {
			p := a.stripBasePath(u.EscapedPath())
			if p == "" {
				p = "/"
			}
			if u.RawQuery != "" {
				p += "?" + u.RawQuery
			}
			if p == "/login" || strings.HasPrefix(p, "/login?") {
				return "/"
			}
			if safe := sanitizeNext(p); safe != "" {
				return safe
			}
		}
	}
	return "/"
}

func (a *App) registerPage(w http.ResponseWriter, r *http.Request) {
	if u := currentUser(r); u != nil {
		http.Redirect(w, r, homeFor(u), http.StatusSeeOther)
		return
	}
	if !a.store.BoolSetting("registration_open", a.cfg.RegistrationOpen) {
		a.renderError(w, r, 403, "auth.registration_closed")
		return
	}
	a.render(w, r, 200, "register", &Page{Title: a.i18n.T(currentLang(r), "auth.register")})
}

func (a *App) registerPost(w http.ResponseWriter, r *http.Request) {
	if !a.store.BoolSetting("registration_open", a.cfg.RegistrationOpen) {
		a.renderError(w, r, 403, "auth.registration_closed")
		return
	}
	ip := a.clientIP(r)
	if !a.limits.Allow("register:"+ip, 5, time.Hour) {
		a.renderError(w, r, http.StatusTooManyRequests, "error.rate_limited")
		return
	}
	if a.registrationQuotaReached() {
		a.renderError(w, r, http.StatusTooManyRequests, "auth.registration_daily_limit")
		return
	}
	username := strings.TrimSpace(r.FormValue("username"))
	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	display := strings.TrimSpace(r.FormValue("display_name"))
	password := r.FormValue("password")
	confirm := r.FormValue("password_confirm")
	lang := currentLang(r)
	form := map[string]string{"username": username, "email": email, "display_name": display}
	fail := func(status int, key string) {
		a.render(w, r, status, "register", &Page{Title: a.i18n.T(lang, "auth.register"), Form: form,
			Errors: []string{a.i18n.T(lang, key)}})
	}
	switch {
	case username == "" || email == "" || password == "":
		fail(400, "error.required")
		return
	case !aliasAvailable(username):
		fail(400, "error.bad_request")
		return
	case !validEmail(email):
		fail(400, "error.bad_request")
		return
	case len(password) < 8:
		fail(400, "auth.password_short")
		return
	case password != confirm:
		fail(400, "auth.password_mismatch")
		return
	}
	hash, err := security.HashPassword(password)
	if err != nil {
		fail(500, "error.server")
		return
	}
	if display == "" {
		display = username
	}
	user := &model.User{Username: username, Email: email, PasswordHash: hash, DisplayName: display,
		Role: "author", Status: "active", Language: lang}
	if err := a.initNewUserProfile(user); err != nil {
		a.log.Error("register profile", "err", err)
		fail(500, "error.server")
		return
	}
	id, err := a.store.CreateUser(user)
	if err != nil {
		if db.IsUnique(err) {
			if _, e := a.store.UserByEmail(email); e == nil {
				fail(409, "auth.email_taken")
			} else {
				fail(409, "auth.username_taken")
			}
			return
		}
		a.log.Error("register", "err", err)
		fail(500, "error.server")
		return
	}
	user.ID = id
	if err := a.createSession(w, r, user); err != nil {
		fail(500, "error.server")
		return
	}
	if a.mail.Enabled() {
		if err := a.sendVerification(user, lang); err != nil {
			a.log.Warn("send verification", "username", username, "err", err)
			http.Redirect(w, r, "/me?err=auth.verify_failed", http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/me?ok=auth.registration_verify_sent", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/me?ok=auth.registration_success", http.StatusSeeOther)
}

func (a *App) logout(w http.ResponseWriter, r *http.Request) {
	if sess := currentSession(r); sess != nil {
		_ = a.store.DeleteSession(sess.TokenHash)
	}
	a.clearCookie(w, sessionCookie)
	http.Redirect(w, r, "/?ok=auth.logged_out", http.StatusSeeOther)
}

func (a *App) forgotPage(w http.ResponseWriter, r *http.Request) {
	a.render(w, r, 200, "forgot", &Page{Title: a.i18n.T(currentLang(r), "auth.forgot_title")})
}

func (a *App) forgotPost(w http.ResponseWriter, r *http.Request) {
	ip := a.clientIP(r)
	if !a.limits.Allow("forgot:"+ip, 5, time.Hour) {
		a.renderError(w, r, http.StatusTooManyRequests, "error.rate_limited")
		return
	}
	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	lang := currentLang(r)
	if user, err := a.store.UserByEmail(email); err == nil && a.mail.Enabled() {
		token, err := security.RandomToken(32)
		if err == nil {
			if err := a.store.CreateToken(user.ID, "reset_password", security.TokenHash(token), time.Hour); err == nil {
				link := a.abs("/reset?token=" + url.QueryEscape(token))
				subject := a.siteName() + " — " + a.i18n.T(lang, "auth.reset_subject")
				body := fmt.Sprintf("<p>%s</p><p><a href=%q>%s</a></p>",
					a.i18n.T(lang, "auth.reset_body"), link, link)
				text := a.i18n.T(lang, "auth.reset_body") + "\n" + link
				if err := a.mail.Send(user.Email, subject, body, text, nil); err != nil {
					a.log.Warn("send password reset", "user", user.ID, "err", err)
				}
			}
		}
	}
	http.Redirect(w, r, "/forgot?ok=auth.reset_sent", http.StatusSeeOther)
}

func (a *App) resetPage(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	lang := currentLang(r)
	if token == "" {
		a.renderError(w, r, 400, "auth.reset_invalid")
		return
	}
	if _, err := a.store.PeekToken(security.TokenHash(token), "reset_password"); err != nil {
		a.renderError(w, r, 400, "auth.reset_invalid")
		return
	}
	a.render(w, r, 200, "reset", &Page{Title: a.i18n.T(lang, "auth.reset_title"),
		Form: map[string]string{"token": token}})
}

func (a *App) resetPost(w http.ResponseWriter, r *http.Request) {
	token := r.FormValue("token")
	password := r.FormValue("password")
	confirm := r.FormValue("password_confirm")
	lang := currentLang(r)
	fail := func(key string) {
		a.render(w, r, 400, "reset", &Page{Title: a.i18n.T(lang, "auth.reset_title"),
			Form: map[string]string{"token": token}, Errors: []string{a.i18n.T(lang, key)}})
	}
	if password != confirm {
		fail("auth.password_mismatch")
		return
	}
	if len(password) < 8 {
		fail("auth.password_short")
		return
	}
	uid, err := a.store.ConsumeToken(security.TokenHash(token), "reset_password")
	if err != nil {
		a.renderError(w, r, 400, "auth.reset_invalid")
		return
	}
	hash, err := security.HashPassword(password)
	if err != nil {
		fail("error.server")
		return
	}
	if err := a.store.SetPassword(uid, hash); err != nil {
		fail("error.server")
		return
	}
	_ = a.store.DeleteUserSessions(uid)
	http.Redirect(w, r, "/login?ok=auth.reset_success", http.StatusSeeOther)
}

func (a *App) verifyEmail(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	uid, err := a.store.ConsumeToken(security.TokenHash(token), "verify_email")
	if err != nil {
		a.renderError(w, r, 400, "auth.verify_invalid")
		return
	}
	_ = a.store.SetEmailVerified(uid)
	http.Redirect(w, r, "/?ok=auth.verify_success", http.StatusSeeOther)
}

func (a *App) sendVerification(user *model.User, lang string) error {
	token, err := security.RandomToken(32)
	if err != nil {
		return err
	}
	if err := a.store.CreateToken(user.ID, "verify_email", security.TokenHash(token), 48*time.Hour); err != nil {
		return err
	}
	link := a.abs("/verify?token=" + url.QueryEscape(token))
	subject := a.siteName() + " — " + a.i18n.T(lang, "auth.verify_subject")
	body := fmt.Sprintf("<p>%s</p><p>%s</p><p><a href=%q>%s</a></p>",
		templateEscape(a.siteName()), a.i18n.T(lang, "auth.verify_body"), link, link)
	text := a.i18n.T(lang, "auth.verify_body") + "\n" + link
	return a.mail.Send(user.Email, subject, body, text, nil)
}

// initUserProfile fills the merged profile defaults and ActivityPub keys for
// a new account. Every account is its own single profile/blog.
func (a *App) initUserProfile(user *model.User) error {
	if user.Theme == "" {
		user.Theme = "default"
	}
	user.CommentsEnabled = true
	user.CommentsModeration = true
	user.CommentsGuest = false
	if user.APEnabled {
		if user.APPrivateKey == "" || user.APPublicKey == "" {
			priv, pub, err := federation.GenerateKeyPair()
			if err != nil {
				return err
			}
			user.APPrivateKey, user.APPublicKey = priv, pub
		}
		return nil
	}
	return nil
}

// initNewUserProfile prepares defaults for an account created through the
// normal signup/admin flows, including federation keys when enabled.
func (a *App) initNewUserProfile(user *model.User) error {
	user.APEnabled = a.cfg.Federation.Enabled
	return a.initUserProfile(user)
}

// ---------- profile ----------

func (a *App) adminProfile(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	a.renderProfile(w, r, u, "")
}

func (a *App) renderProfile(w http.ResponseWriter, r *http.Request, u *model.User, apiToken string) {
	tokens, _ := a.store.ListAPITokens(u.ID)
	// The newly created token is shown in full once (inside its table row);
	// later visits show a partial form plus a copy button that still carries
	// the full value. Tokens from before values were stored cannot be shown.
	for i := range tokens {
		tok := tokens[i]["token"]
		fresh := apiToken != "" && tok == apiToken
		tokens[i]["fresh"] = ""
		tokens[i]["mask"] = ""
		if fresh {
			tokens[i]["fresh"] = "1"
		} else if len(tok) > 8 {
			tokens[i]["mask"] = tok[:4] + "…" + tok[len(tok)-4:]
		} else if tok != "" {
			tokens[i]["mask"] = "…"
		}
	}
	sessions, _ := a.store.ListSessions(u.ID)
	current := ""
	if sess := currentSession(r); sess != nil {
		current = sess.TokenHash
	}
	a.render(w, r, 200, "profile", &Page{
		Title:          a.i18n.T(currentLang(r), "admin.profile"),
		User:           u,
		APIToken:       apiToken,
		APITokens:      tokens,
		CurrentSession: current,
		Sessions:       sessions,
	})
}

func (a *App) adminProfileSave(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	display := strings.TrimSpace(r.FormValue("display_name"))
	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	lang := i18n.Normalize(r.FormValue("language"))
	if display == "" || !validEmail(email) {
		areaRedirect(w, r, "/profile?err=error.bad_request")
		return
	}
	emailChanged := !strings.EqualFold(u.Email, email)
	if err := a.store.UpdateUserProfile(u.ID, display, email, lang); err != nil {
		if db.IsUnique(err) {
			areaRedirect(w, r, "/profile?err=auth.email_taken")
			return
		}
		areaRedirect(w, r, "/profile?err=error.server")
		return
	}
	if r.FormValue("settings_form") == "1" {
		if th := r.FormValue("theme"); validThemeName(th) {
			u.Theme = th
		}
		css, ok := sanitizeCustomCSS(r.FormValue("custom_css"))
		if !ok {
			areaRedirect(w, r, "/profile?err=error.bad_request")
			return
		}
		u.CustomCSS = css
		u.Description = trim(r.FormValue("description"), 500)
		u.APEnabled = r.FormValue("ap_enabled") == "1"
		u.CommentsEnabled = r.FormValue("comments_enabled") == "1"
		u.CommentsGuest = r.FormValue("comments_guest") == "1"
		u.CommentsModeration = r.FormValue("comments_moderation") == "1"
		if u.APEnabled && (u.APPrivateKey == "" || u.APPublicKey == "") {
			if priv, pub, err := federation.GenerateKeyPair(); err == nil {
				u.APPrivateKey, u.APPublicKey = priv, pub
				_ = a.store.SetBlogKeys(u.ID, priv, pub)
			}
		}
		if err := a.store.UpdateUserSettings(u); err != nil {
			areaRedirect(w, r, "/profile?err=error.server")
			return
		}
	}
	a.invalidateAllPages(r)
	a.setCookie(w, langCookie, lang, 365*24*60*60)
	if emailChanged && a.mail.Enabled() {
		u.Email = email
		if err := a.sendVerification(u, lang); err != nil {
			a.log.Warn("send verification after email change", "user", u.ID, "err", err)
			areaRedirect(w, r, "/profile?err=auth.verify_failed")
			return
		}
		areaRedirect(w, r, "/profile?ok=auth.verify_sent")
		return
	}
	areaRedirect(w, r, "/profile?ok=auth.profile_saved")
}

func (a *App) adminResendVerification(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	if u.EmailVerified {
		areaRedirect(w, r, "/profile?ok=auth.verify_success")
		return
	}
	if !a.mail.Enabled() {
		areaRedirect(w, r, "/profile?err=error.mail_disabled")
		return
	}
	if !a.limits.Allow(fmt.Sprintf("verify:%d", u.ID), 3, time.Hour) {
		areaRedirect(w, r, "/profile?err=error.rate_limited")
		return
	}
	if err := a.sendVerification(u, currentLang(r)); err != nil {
		a.log.Warn("resend verification", "user", u.ID, "err", err)
		areaRedirect(w, r, "/profile?err=auth.verify_failed")
		return
	}
	areaRedirect(w, r, "/profile?ok=auth.verify_sent")
}

func (a *App) adminPasswordChange(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	current := r.FormValue("current_password")
	next := r.FormValue("new_password")
	confirm := r.FormValue("new_password_confirm")
	if !security.VerifyPassword(u.PasswordHash, current) {
		areaRedirect(w, r, "/profile?err=auth.invalid_credentials")
		return
	}
	if next != confirm || len(next) < 8 {
		areaRedirect(w, r, "/profile?err=auth.password_mismatch")
		return
	}
	hash, err := security.HashPassword(next)
	if err != nil {
		areaRedirect(w, r, "/profile?err=error.server")
		return
	}
	if err := a.store.SetPassword(u.ID, hash); err != nil {
		areaRedirect(w, r, "/profile?err=error.server")
		return
	}
	_ = a.store.DeleteUserSessions(u.ID)
	if err := a.createSession(w, r, u); err != nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	areaRedirect(w, r, "/profile?ok=auth.password_changed")
}

func (a *App) adminTokenCreate(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		areaRedirect(w, r, "/profile?err=error.required")
		return
	}
	token, err := security.RandomToken(32)
	if err != nil {
		areaRedirect(w, r, "/profile?err=error.server")
		return
	}
	if err := a.store.CreateAPIToken(u.ID, name, security.TokenHash(token), token); err != nil {
		areaRedirect(w, r, "/profile?err=error.server")
		return
	}
	a.renderProfile(w, r, u, token)
}

func (a *App) adminTokenDelete(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	_ = a.store.DeleteAPIToken(u.ID, name)
	areaRedirect(w, r, "/profile?ok=admin.deleted")
}

func (a *App) adminSessionRevoke(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	hash := strings.TrimSpace(r.FormValue("token"))
	if hash == "" || len(hash) > 128 {
		areaRedirect(w, r, "/profile?err=error.bad_request")
		return
	}
	if sess := currentSession(r); sess != nil && sess.TokenHash == hash {
		// Signing out the current device uses the regular logout flow.
		areaRedirect(w, r, "/profile?err=error.bad_request")
		return
	}
	if err := a.store.DeleteSessionForUser(u.ID, hash); err != nil {
		areaRedirect(w, r, "/profile?err=error.server")
		return
	}
	areaRedirect(w, r, "/profile?ok=auth.session_revoked")
}

func (a *App) adminSessionRevokeOthers(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	sess := currentSession(r)
	if sess == nil {
		areaRedirect(w, r, "/profile?err=error.bad_request")
		return
	}
	if _, err := a.store.DeleteOtherSessions(u.ID, sess.TokenHash); err != nil {
		areaRedirect(w, r, "/profile?err=error.server")
		return
	}
	areaRedirect(w, r, "/profile?ok=auth.sessions_revoked")
}
