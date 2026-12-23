package app

import (
	"errors"
	"strings"

	"blogfreely/internal/model"
	"blogfreely/internal/security"
)

// Bootstrap creates the first administrator and blog. It is used by the
// `init` subcommand and by the web setup flow.
func (a *App) Bootstrap(siteName, username, email, password string) error {
	n, err := a.store.CountUsers()
	if err != nil {
		return err
	}
	if n > 0 {
		return errors.New("database already contains users")
	}
	username = strings.TrimSpace(username)
	email = strings.ToLower(strings.TrimSpace(email))
	if siteName == "" || !aliasAvailable(username) || !validEmail(email) || len(password) < 8 {
		return errors.New("site name, valid username, valid email and a password of at least 8 characters are required")
	}
	hash, err := security.HashPassword(password)
	if err != nil {
		return err
	}
	u := &model.User{
		Username: username, Email: email, PasswordHash: hash, DisplayName: siteName,
		Role: "admin", Status: "active", Language: a.defaultLang(), EmailVerified: true,
		CreatedByAdmin: true,
	}
	if err := a.initNewUserProfile(u); err != nil {
		return err
	}
	id, err := a.store.CreateUser(u)
	if err != nil {
		return err
	}
	u.ID = id
	return a.store.SetSetting("site_name", siteName)
}
