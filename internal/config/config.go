// Package config loads Blogfreely's runtime configuration.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// SMTP configures outbound mail. When Enabled is false, mail-dependent
// features (verification, password reset, newsletters) degrade gracefully.
type SMTP struct {
	Enabled  bool   `json:"enabled"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
	From     string `json:"from"`
	FromName string `json:"from_name"`
	// TLSMode is one of: auto, starttls, tls, none.
	TLSMode string `json:"tls_mode"`
}

// Federation controls ActivityPub support.
type Federation struct {
	Enabled bool `json:"enabled"`
	// Software is advertised through NodeInfo.
	Software string `json:"software"`
}

// Config is the process-level configuration. Instance settings that admins
// can change at runtime live in the database instead.
type Config struct {
	Listen           string     `json:"listen"`
	BaseURL          string     `json:"base_url"`
	DataDir          string     `json:"data_dir"`
	DBPath           string     `json:"db_path"`
	SiteName         string     `json:"site_name"`
	SiteDescription  string     `json:"site_description"`
	DefaultLanguage  string     `json:"default_language"`
	SessionDays      int        `json:"session_days"`
	RegistrationOpen bool       `json:"registration_open"`
	MaxUploadMB      int        `json:"max_upload_mb"`
	BehindProxy      bool       `json:"behind_proxy"`
	SMTP             SMTP       `json:"smtp"`
	Federation       Federation `json:"federation"`
}

// Default returns a configuration suitable for a local trial run.
func Default() Config {
	return Config{
		Listen:           "127.0.0.1:8080",
		BaseURL:          "http://127.0.0.1:8080",
		DataDir:          "./data",
		SiteName:         "Blogfreely",
		SiteDescription:  "A single-binary blog, comments and search platform.",
		DefaultLanguage:  "zh-CN",
		SessionDays:      30,
		RegistrationOpen: false,
		MaxUploadMB:      10,
		BehindProxy:      true,
		SMTP:             SMTP{Port: 587, TLSMode: "starttls"},
		Federation:       Federation{Enabled: true, Software: "blogfreely"},
	}
}

// Load reads a JSON config file (optional) and applies BF_* environment
// overrides. A missing file is not an error.
func Load(path string) (Config, error) {
	cfg := Default()
	if path != "" {
		b, err := os.ReadFile(path)
		switch {
		case err == nil:
			if err := json.Unmarshal(b, &cfg); err != nil {
				return cfg, fmt.Errorf("parse config %s: %w", path, err)
			}
		case errors.Is(err, os.ErrNotExist):
			// Missing default config is fine; running with defaults is useful.
		default:
			return cfg, err
		}
	}
	applyEnv(&cfg)
	if err := cfg.normalize(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func applyEnv(c *Config) {
	set := func(key string, dst *string) {
		if v, ok := os.LookupEnv(key); ok {
			*dst = v
		}
	}
	set("BF_LISTEN", &c.Listen)
	set("BF_BASE_URL", &c.BaseURL)
	set("BF_DATA_DIR", &c.DataDir)
	set("BF_DB_PATH", &c.DBPath)
	set("BF_SITE_NAME", &c.SiteName)
	set("BF_SITE_DESCRIPTION", &c.SiteDescription)
	set("BF_DEFAULT_LANGUAGE", &c.DefaultLanguage)
	set("BF_SMTP_HOST", &c.SMTP.Host)
	set("BF_SMTP_USERNAME", &c.SMTP.Username)
	set("BF_SMTP_PASSWORD", &c.SMTP.Password)
	set("BF_SMTP_FROM", &c.SMTP.From)
	set("BF_SMTP_FROM_NAME", &c.SMTP.FromName)
	set("BF_SMTP_TLS_MODE", &c.SMTP.TLSMode)
	if v, ok := os.LookupEnv("BF_SMTP_PORT"); ok {
		if n, err := strconv.Atoi(v); err == nil {
			c.SMTP.Port = n
		}
	}
	boolEnv := func(key string, dst *bool) {
		if v, ok := os.LookupEnv(key); ok {
			*dst = v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
		}
	}
	boolEnv("BF_SMTP_ENABLED", &c.SMTP.Enabled)
	boolEnv("BF_FEDERATION_ENABLED", &c.Federation.Enabled)
	boolEnv("BF_REGISTRATION_OPEN", &c.RegistrationOpen)
	boolEnv("BF_BEHIND_PROXY", &c.BehindProxy)
	if v, ok := os.LookupEnv("BF_SESSION_DAYS"); ok {
		if n, err := strconv.Atoi(v); err == nil {
			c.SessionDays = n
		}
	}
	if v, ok := os.LookupEnv("BF_MAX_UPLOAD_MB"); ok {
		if n, err := strconv.Atoi(v); err == nil {
			c.MaxUploadMB = n
		}
	}
}

func (c *Config) normalize() error {
	c.BaseURL = strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if c.BaseURL == "" {
		return errors.New("base_url must not be empty")
	}
	if !strings.HasPrefix(c.BaseURL, "http://") && !strings.HasPrefix(c.BaseURL, "https://") {
		return errors.New("base_url must start with http:// or https://")
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8080"
	}
	if c.DataDir == "" {
		c.DataDir = "./data"
	}
	if c.DBPath == "" {
		c.DBPath = filepath.Join(c.DataDir, "blogfreely.db")
	}
	if c.SessionDays <= 0 {
		c.SessionDays = 30
	}
	if c.MaxUploadMB <= 0 {
		c.MaxUploadMB = 10
	}
	if c.DefaultLanguage == "" {
		c.DefaultLanguage = "zh-CN"
	}
	if c.Federation.Software == "" {
		c.Federation.Software = "blogfreely"
	}
	if c.SMTP.Port == 0 {
		c.SMTP.Port = 587
	}
	if c.SMTP.TLSMode == "" {
		c.SMTP.TLSMode = "starttls"
	}
	if c.SMTP.Enabled && c.SMTP.Host == "" {
		return errors.New("smtp.enabled is true but smtp.host is empty")
	}
	return nil
}

// MediaDir is where uploaded files are stored.
func (c Config) MediaDir() string { return filepath.Join(c.DataDir, "media") }

// IsHTTPS reports whether cookies should carry the Secure flag.
func (c Config) IsHTTPS() bool { return strings.HasPrefix(c.BaseURL, "https://") }

// Save writes the config as indented JSON, creating parent directories.
func (c Config) Save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return os.WriteFile(path, b, 0o600)
}
