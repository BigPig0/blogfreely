package app

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"blogfreely/internal/db"
	"blogfreely/internal/model"
	"blogfreely/internal/security"
)

// createAdminSession signs an administrator into the separate back-office
// session (its own cookie and table, never shared with site users).
func (a *App) createAdminSession(w http.ResponseWriter, r *http.Request, admin *model.Admin) error {
	token, err := security.RandomToken(32)
	if err != nil {
		return err
	}
	csrf, err := security.RandomToken(32)
	if err != nil {
		return err
	}
	sess := &model.AdminSession{
		TokenHash: security.TokenHash(token),
		AdminID:   admin.ID,
		CSRFToken: csrf,
		IP:        a.clientIP(r),
		UserAgent: trim(r.UserAgent(), 300),
		ExpiresAt: time.Now().UTC().Add(time.Duration(a.cfg.SessionDays) * 24 * time.Hour).Format(time.RFC3339),
	}
	if err := a.store.CreateAdminSession(sess); err != nil {
		return err
	}
	a.setCookie(w, adminSessionCookie, token, a.cfg.SessionDays*24*60*60)
	a.store.TouchAdminLogin(admin.ID)
	return nil
}

func (a *App) adminLoginPage(w http.ResponseWriter, r *http.Request) {
	if currentAdmin(r) != nil {
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
		return
	}
	a.render(w, r, 200, "admin_login", &Page{Title: a.i18n.T(currentLang(r), "admin.login_title")})
}

func (a *App) adminLoginPost(w http.ResponseWriter, r *http.Request) {
	ip := a.clientIP(r)
	if !a.limits.Allow("admin-login:"+ip, 10, 15*time.Minute) {
		a.renderError(w, r, http.StatusTooManyRequests, "error.rate_limited")
		return
	}
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	form := map[string]string{"username": username}
	if username == "" || password == "" {
		a.render(w, r, 400, "admin_login", &Page{Title: a.i18n.T(currentLang(r), "admin.login_title"),
			Form: form, Errors: []string{a.i18n.T(currentLang(r), "error.required")}})
		return
	}
	admin, err := a.store.AdminByUsername(username)
	if err != nil || !security.VerifyPassword(admin.PasswordHash, password) {
		a.render(w, r, 401, "admin_login", &Page{Title: a.i18n.T(currentLang(r), "admin.login_title"),
			Form: form, Errors: []string{a.i18n.T(currentLang(r), "auth.invalid_credentials")}})
		return
	}
	if err := a.createAdminSession(w, r, admin); err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	a.limits.Reset("admin-login:" + ip)
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (a *App) adminLogout(w http.ResponseWriter, r *http.Request) {
	if sess := currentAdminSession(r); sess != nil {
		_ = a.store.DeleteAdminSession(sess.TokenHash)
	}
	a.clearCookie(w, adminSessionCookie)
	http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
}

func (a *App) adminAdmins(w http.ResponseWriter, r *http.Request) {
	admin := a.requireAdmin(w, r)
	if admin == nil {
		return
	}
	admins, err := a.store.ListAdmins()
	if err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	tokens, _ := a.store.ListAdminTokens(admin.ID)
	for i := range tokens {
		if tok := tokens[i]["token"]; len(tok) > 8 {
			tokens[i]["mask"] = tok[:4] + "…" + tok[len(tok)-4:]
		} else {
			tokens[i]["mask"] = "…"
		}
	}
	a.render(w, r, 200, "admin_admins", &Page{
		Title:       a.i18n.T(currentLang(r), "admin.admins"),
		Admin:       admin,
		Admins:      admins,
		AdminTokens: tokens,
	})
}

func (a *App) adminAdminsCreate(w http.ResponseWriter, r *http.Request) {
	if a.requireAdmin(w, r) == nil {
		return
	}
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	if !validUsername(username) || len(password) < 8 {
		http.Redirect(w, r, "/admin/admins?err=error.bad_request", http.StatusSeeOther)
		return
	}
	if _, err := a.store.AdminByUsername(username); err == nil {
		http.Redirect(w, r, "/admin/admins?err=auth.username_taken", http.StatusSeeOther)
		return
	}
	hash, err := security.HashPassword(password)
	if err != nil {
		http.Redirect(w, r, "/admin/admins?err=error.server", http.StatusSeeOther)
		return
	}
	if _, err := a.store.CreateAdmin(&model.Admin{Username: username, PasswordHash: hash}); err != nil {
		if db.IsUnique(err) {
			http.Redirect(w, r, "/admin/admins?err=auth.username_taken", http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/admin/admins?err=error.server", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin/admins?ok=admin.saved", http.StatusSeeOther)
}

func (a *App) adminAdminsUpdate(w http.ResponseWriter, r *http.Request) {
	me := a.requireAdmin(w, r)
	if me == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	target, err := a.store.AdminByID(id)
	if err != nil {
		http.Redirect(w, r, "/admin/admins?err=error.not_found", http.StatusSeeOther)
		return
	}
	if pw := r.FormValue("password"); pw != "" {
		if len(pw) < 8 {
			http.Redirect(w, r, "/admin/admins?err=auth.password_short", http.StatusSeeOther)
			return
		}
		hash, err := security.HashPassword(pw)
		if err != nil {
			http.Redirect(w, r, "/admin/admins?err=error.server", http.StatusSeeOther)
			return
		}
		if err := a.store.SetAdminPassword(target.ID, hash); err != nil {
			http.Redirect(w, r, "/admin/admins?err=error.server", http.StatusSeeOther)
			return
		}
		if target.ID == me.ID {
			// Rotate the current operator's session after a password reset.
			a.clearCookie(w, adminSessionCookie)
		}
	}
	http.Redirect(w, r, "/admin/admins?ok=admin.saved", http.StatusSeeOther)
}

func (a *App) adminAdminsDelete(w http.ResponseWriter, r *http.Request) {
	me := a.requireAdmin(w, r)
	if me == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if id == me.ID {
		http.Redirect(w, r, "/admin/admins?err=error.bad_request", http.StatusSeeOther)
		return
	}
	if err := a.store.DeleteAdmin(id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Redirect(w, r, "/admin/admins?err=error.bad_request", http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/admin/admins?err=error.server", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin/admins?ok=admin.deleted", http.StatusSeeOther)
}

func (a *App) adminAdminTokenCreate(w http.ResponseWriter, r *http.Request) {
	admin := a.requireAdmin(w, r)
	if admin == nil {
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		http.Redirect(w, r, "/admin/admins?err=error.required", http.StatusSeeOther)
		return
	}
	token, err := security.RandomToken(32)
	if err != nil {
		http.Redirect(w, r, "/admin/admins?err=error.server", http.StatusSeeOther)
		return
	}
	if err := a.store.CreateAdminToken(admin.ID, name, security.TokenHash(token), token); err != nil {
		http.Redirect(w, r, "/admin/admins?err=error.server", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin/admins?ok=admin.saved", http.StatusSeeOther)
}

func (a *App) adminAdminTokenDelete(w http.ResponseWriter, r *http.Request) {
	admin := a.requireAdmin(w, r)
	if admin == nil {
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	_ = a.store.DeleteAdminToken(admin.ID, name)
	http.Redirect(w, r, "/admin/admins?ok=admin.deleted", http.StatusSeeOther)
}
