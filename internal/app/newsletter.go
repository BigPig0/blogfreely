package app

import (
	"encoding/csv"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"blogfreely/internal/model"
	"blogfreely/internal/security"
)

func (a *App) subscribePage(w http.ResponseWriter, r *http.Request) {
	a.render(w, r, 200, "subscribe", &Page{
		Title: a.i18n.T(currentLang(r), "newsletter.title") + " — " + a.siteName(),
	})
}

func (a *App) subscribePost(w http.ResponseWriter, r *http.Request) {
	lang := currentLang(r)
	ip := a.clientIP(r)
	if !a.limits.Allow("subscribe:"+ip, 5, time.Hour) {
		a.renderError(w, r, http.StatusTooManyRequests, "error.rate_limited")
		return
	}
	if r.FormValue("website") != "" { // honeypot
		http.Redirect(w, r, "/subscribe?ok=newsletter.check_email", http.StatusSeeOther)
		return
	}
	if !a.mail.Enabled() {
		a.render(w, r, 200, "subscribe", &Page{
			Title:  a.i18n.T(lang, "newsletter.title"),
			Errors: []string{a.i18n.T(lang, "error.mail_disabled")},
			Form:   map[string]string{"email": r.FormValue("email"), "name": r.FormValue("name")},
		})
		return
	}
	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	name := strings.TrimSpace(r.FormValue("name"))
	if !validEmail(email) {
		a.render(w, r, 400, "subscribe", &Page{
			Title:  a.i18n.T(lang, "newsletter.title"),
			Errors: []string{a.i18n.T(lang, "error.required")},
			Form:   map[string]string{"email": email, "name": name},
		})
		return
	}
	token, err := security.RandomToken(32)
	if err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	_, status, _, err := a.store.UpsertSubscriber(email, name, security.TokenHash(token))
	if err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	if status == "confirmed" {
		http.Redirect(w, r, "/subscribe?ok=newsletter.confirmed", http.StatusSeeOther)
		return
	}
	confirm := a.abs("/subscribe/confirm?token=" + url.QueryEscape(token))
	unsub := a.abs("/unsubscribe?token=" + url.QueryEscape(token))
	subject := fmt.Sprintf("%s — %s", a.siteName(), a.i18n.T(lang, "newsletter.subscribe"))
	body := fmt.Sprintf(`<p>%s</p><p><a href=%q>%s</a></p><p style="font-size:12px;color:#777">%s <a href=%q>%s</a></p>`,
		a.i18n.T(lang, "newsletter.subscribe_hint"), confirm, a.i18n.T(lang, "newsletter.subscribe"),
		a.i18n.T(lang, "newsletter.footer"), unsub, a.i18n.T(lang, "newsletter.unsubscribe"))
	text := a.i18n.T(lang, "newsletter.subscribe_hint") + "\n" + confirm
	headers := map[string]string{"List-Unsubscribe": "<" + unsub + ">"}
	if err := a.mail.Send(email, subject, body, text, headers); err != nil {
		a.log.Warn("send confirmation", "err", err)
		a.render(w, r, 502, "subscribe", &Page{
			Title:  a.i18n.T(lang, "newsletter.title"),
			Errors: []string{a.i18n.T(lang, "error.mail_disabled")},
			Form:   map[string]string{"email": email, "name": name},
		})
		return
	}
	http.Redirect(w, r, "/subscribe?ok=newsletter.check_email", http.StatusSeeOther)
}

func (a *App) subscribeConfirm(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	if token == "" {
		a.renderError(w, r, 400, "newsletter.invalid_token")
		return
	}
	if _, err := a.store.ConfirmSubscriber(security.TokenHash(token)); err != nil {
		a.renderError(w, r, 400, "newsletter.invalid_token")
		return
	}
	http.Redirect(w, r, "/subscribe?ok=newsletter.confirmed", http.StatusSeeOther)
}

func (a *App) unsubscribe(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	uid := r.URL.Query().Get("uid")
	sig := r.URL.Query().Get("sig")
	if token != "" {
		if _, err := a.store.Unsubscribe(security.TokenHash(token)); err != nil {
			a.renderError(w, r, 400, "newsletter.invalid_token")
			return
		}
		http.Redirect(w, r, "/?ok=newsletter.unsubscribed", http.StatusSeeOther)
		return
	}
	id, err := strconv.ParseInt(uid, 10, 64)
	if err != nil || id <= 0 || sig == "" {
		a.renderError(w, r, 400, "newsletter.invalid_token")
		return
	}
	want := a.hmacToken(fmt.Sprintf("unsub:%d", id))
	if !hmacEqual(sig, want) {
		a.renderError(w, r, 400, "newsletter.invalid_token")
		return
	}
	// The signed link identifies the subscriber without a stored token.
	if err := a.store.UnsubscribeByID(id); err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	http.Redirect(w, r, "/?ok=newsletter.unsubscribed", http.StatusSeeOther)
}

func (a *App) unsubscribeLink(sub *model.Subscriber) string {
	sig := a.hmacToken(fmt.Sprintf("unsub:%d", sub.ID))
	return a.abs(fmt.Sprintf("/unsubscribe?uid=%d&sig=%s", sub.ID, url.QueryEscape(sig)))
}

func hmacEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var v byte
	for i := 0; i < len(a); i++ {
		v |= a[i] ^ b[i]
	}
	return v == 0
}

// ---------- admin ----------

func (a *App) adminSubscribers(w http.ResponseWriter, r *http.Request) {
	u := a.requireAdmin(w, r)
	if u == nil {
		return
	}
	status := r.URL.Query().Get("status")
	if status != "pending" && status != "confirmed" && status != "unsubscribed" {
		status = ""
	}
	page := pageParam(r)
	const per = 50
	subs, err := a.store.ListSubscribers(status, (page-1)*per, per)
	if err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	total, _ := a.store.CountSubscribers(status)
	confirmed, _ := a.store.CountSubscribers("confirmed")
	a.render(w, r, 200, "admin_subscribers", &Page{
		Title:       a.i18n.T(currentLang(r), "admin.subscribers"),
		User:        u,
		Subscribers: subs,
		Pagination:  paginate(r, total, per, page),
		Query:       status,
		Stats:       map[string]int{"confirmed": confirmed},
	})
}

func (a *App) adminSubscribersCSV(w http.ResponseWriter, r *http.Request) {
	if a.requireAdmin(w, r) == nil {
		return
	}
	subs, err := a.store.ListSubscribers("", 0, 5000)
	if err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="subscribers.csv"`)
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"email", "name", "status", "created_at", "confirmed_at"})
	for _, s := range subs {
		_ = cw.Write([]string{csvSafe(s.Email), csvSafe(s.Name), s.Status, s.CreatedAt, s.ConfirmedAt})
	}
	cw.Flush()
}

func (a *App) adminSubscriberConfirm(w http.ResponseWriter, r *http.Request) {
	if a.requireAdmin(w, r) == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	_ = a.store.ConfirmSubscriberByID(id)
	http.Redirect(w, r, "/admin/subscribers?ok=admin.saved", http.StatusSeeOther)
}

func (a *App) adminSubscriberDelete(w http.ResponseWriter, r *http.Request) {
	if a.requireAdmin(w, r) == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	_ = a.store.DeleteSubscriber(id)
	http.Redirect(w, r, "/admin/subscribers?ok=admin.deleted", http.StatusSeeOther)
}

func (a *App) adminNewsletters(w http.ResponseWriter, r *http.Request) {
	u := a.requireAdmin(w, r)
	if u == nil {
		return
	}
	page := pageParam(r)
	const per = 30
	list, err := a.store.ListNewsletters((page-1)*per, per)
	if err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	total, _ := a.store.CountAll("newsletters")
	confirmed, _ := a.store.CountSubscribers("confirmed")
	a.render(w, r, 200, "admin_newsletters", &Page{
		Title:       a.i18n.T(currentLang(r), "admin.newsletters"),
		User:        u,
		Newsletters: list,
		Pagination:  paginate(r, total, per, page),
		Stats:       map[string]int{"confirmed": confirmed},
	})
}

func (a *App) adminNewsletterNew(w http.ResponseWriter, r *http.Request) {
	u := a.requireAdmin(w, r)
	if u == nil {
		return
	}
	a.render(w, r, 200, "admin_newsletter_edit", &Page{
		Title:      a.i18n.T(currentLang(r), "admin.new_newsletter"),
		User:       u,
		Newsletter: &model.Newsletter{Status: "draft"},
	})
}

func (a *App) adminNewsletterCreate(w http.ResponseWriter, r *http.Request) {
	if a.requireAdmin(w, r) == nil {
		return
	}
	subject := strings.TrimSpace(r.FormValue("subject"))
	md := r.FormValue("body_md")
	if subject == "" {
		http.Redirect(w, r, "/admin/newsletters/new?err=error.required", http.StatusSeeOther)
		return
	}
	html, _ := a.md.Render(md)
	id, err := a.store.CreateNewsletter(subject, md, html)
	if err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/admin/newsletters/%d?ok=admin.saved", id), http.StatusSeeOther)
}

func (a *App) adminNewsletterEdit(w http.ResponseWriter, r *http.Request) {
	u := a.requireAdmin(w, r)
	if u == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	n, err := a.store.NewsletterByID(id)
	if err != nil {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	a.render(w, r, 200, "admin_newsletter_edit", &Page{
		Title:      n.Subject,
		User:       u,
		Newsletter: n,
	})
}

func (a *App) adminNewsletterUpdate(w http.ResponseWriter, r *http.Request) {
	if a.requireAdmin(w, r) == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	n, err := a.store.NewsletterByID(id)
	if err != nil {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	if n.Status != "draft" {
		http.Redirect(w, r, fmt.Sprintf("/admin/newsletters/%d?err=error.bad_request", id), http.StatusSeeOther)
		return
	}
	subject := strings.TrimSpace(r.FormValue("subject"))
	md := r.FormValue("body_md")
	if subject == "" {
		http.Redirect(w, r, fmt.Sprintf("/admin/newsletters/%d?err=error.required", id), http.StatusSeeOther)
		return
	}
	html, _ := a.md.Render(md)
	if err := a.store.UpdateNewsletter(id, subject, md, html); err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/admin/newsletters/%d?ok=admin.saved", id), http.StatusSeeOther)
}

func (a *App) adminNewsletterSend(w http.ResponseWriter, r *http.Request) {
	u := a.requireAdmin(w, r)
	if u == nil {
		return
	}
	if !u.IsAdmin() {
		a.renderError(w, r, 403, "error.forbidden")
		return
	}
	if !a.mail.Enabled() {
		a.renderError(w, r, 400, "error.mail_disabled")
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	n, err := a.store.NewsletterByID(id)
	if err != nil {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	subs, err := a.store.ConfirmedSubscribers()
	if err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	if len(subs) == 0 {
		http.Redirect(w, r, fmt.Sprintf("/admin/newsletters/%d?err=error.required", id), http.StatusSeeOther)
		return
	}
	if !a.sendMu.TryLock() {
		http.Redirect(w, r, fmt.Sprintf("/admin/newsletters/%d?err=error.rate_limited", id), http.StatusSeeOther)
		return
	}
	ok, err := a.store.MarkNewsletterSending(id)
	if err != nil || !ok {
		a.sendMu.Unlock()
		http.Redirect(w, r, fmt.Sprintf("/admin/newsletters/%d?err=error.bad_request", id), http.StatusSeeOther)
		return
	}
	go func() {
		defer a.sendMu.Unlock()
		a.sendNewsletter(id, n.Subject, n.BodyHTML, subs)
	}()
	http.Redirect(w, r, fmt.Sprintf("/admin/newsletters/%d?ok=admin.saved", id), http.StatusSeeOther)
}

func (a *App) sendNewsletter(id int64, subject, htmlBody string, subs []*model.Subscriber) {
	defer func() {
		if rec := recover(); rec != nil {
			a.log.Error("newsletter panic", "err", rec)
			_ = a.store.MarkNewsletterSent(id, 0, len(subs))
		}
	}()
	okCount, failCount := 0, 0
	for _, sub := range subs {
		unsub := a.unsubscribeLink(sub)
		footer := fmt.Sprintf(`<hr style="border:none;border-top:1px solid #ddd;margin:24px 0"><p style="font-size:12px;color:#777">%s<br><a href=%q>%s</a></p>`,
			a.i18n.T(currentLangDefault(a), "newsletter.footer"), unsub, a.i18n.T(currentLangDefault(a), "newsletter.unsubscribe"))
		body := htmlBody + footer
		text := subject + "\n\n" + unsub
		headers := map[string]string{"List-Unsubscribe": "<" + unsub + ">"}
		if err := a.mail.Send(sub.Email, subject, body, text, headers); err != nil {
			failCount++
			a.log.Warn("newsletter send", "to", sub.Email, "err", err)
		} else {
			okCount++
		}
		select {
		case <-a.ctx.Done():
			_ = a.store.MarkNewsletterSent(id, okCount, failCount)
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
	_ = a.store.MarkNewsletterSent(id, okCount, failCount)
}

func currentLangDefault(a *App) string { return a.defaultLang() }

func (a *App) adminNewsletterDelete(w http.ResponseWriter, r *http.Request) {
	if a.requireAdmin(w, r) == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	_ = a.store.DeleteNewsletter(id)
	http.Redirect(w, r, "/admin/newsletters?ok=admin.deleted", http.StatusSeeOther)
}

// autoNewsletter sends a new post to confirmed subscribers when enabled.
func (a *App) autoNewsletter(post *model.Post) {
	if !a.store.BoolSetting("newsletter_auto", false) || !a.mail.Enabled() {
		return
	}
	subs, err := a.store.ConfirmedSubscribers()
	if err != nil || len(subs) == 0 {
		return
	}
	if !a.sendMu.TryLock() {
		return
	}
	go func() {
		defer a.sendMu.Unlock()
		link := a.abs("/" + post.BlogAlias + "/" + post.Slug)
		body := post.ContentHTML + fmt.Sprintf(`<p><a href=%q>%s</a></p>`, link, a.i18n.T(a.defaultLang(), "common.read_more"))
		id, err := a.store.CreateNewsletter(post.Title, "", body)
		if err != nil {
			return
		}
		_, _ = a.store.MarkNewsletterSending(id)
		okCount, failCount := 0, 0
		for _, sub := range subs {
			unsub := a.unsubscribeLink(sub)
			footer := fmt.Sprintf(`<hr><p style="font-size:12px;color:#777">%s <a href=%q>%s</a></p>`,
				a.i18n.T(a.defaultLang(), "newsletter.footer"), unsub, a.i18n.T(a.defaultLang(), "newsletter.unsubscribe"))
			if err := a.mail.Send(sub.Email, post.Title, body+footer, post.Title+"\n"+link, map[string]string{"List-Unsubscribe": "<" + unsub + ">"}); err != nil {
				failCount++
			} else {
				okCount++
			}
			time.Sleep(200 * time.Millisecond)
		}
		_ = a.store.MarkNewsletterSent(id, okCount, failCount)
	}()
}

// csvSafe prevents a spreadsheet from evaluating subscriber-provided fields
// as formulas.
func csvSafe(value string) string {
	if value == "" {
		return value
	}
	switch value[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + value
	}
	return value
}
