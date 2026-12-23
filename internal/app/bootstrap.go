package app

import (
	"errors"
	"strings"

	"blogfreely/internal/model"
	"blogfreely/internal/security"
)

// Bootstrap creates the first administrator in the separate back-office
// account system and sets the site name. Administrators have no email and no
// site profile; site accounts are created separately through registration or
// the admin panel.
func (a *App) Bootstrap(siteName, username, password string) error {
	n, err := a.store.CountAdmins()
	if err != nil {
		return err
	}
	if n > 0 {
		return errors.New("database already contains administrators")
	}
	username = strings.TrimSpace(username)
	if siteName == "" || !validUsername(username) || len(password) < 8 {
		return errors.New("site name, valid admin username and a password of at least 8 characters are required")
	}
	hash, err := security.HashPassword(password)
	if err != nil {
		return err
	}
	if _, err := a.store.CreateAdmin(&model.Admin{Username: username, PasswordHash: hash}); err != nil {
		return err
	}
	return a.store.SetSetting("site_name", siteName)
}
