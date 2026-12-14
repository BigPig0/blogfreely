// Package config loads Blogfreely's runtime configuration.
package config

import (
	"bytes"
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

// S3 configures the object store used for database snapshots and media.
// Credentials may be left empty when AWS_ACCESS_KEY_ID and
// AWS_SECRET_ACCESS_KEY are set in the environment.
type S3 struct {
	Endpoint  string `json:"endpoint"`
	Region    string `json:"region"`
	Bucket    string `json:"bucket"`
	Prefix    string `json:"prefix"`
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
	// ServerSideEncryption requests e.g. AES256 or aws:kms on uploads.
	// Empty relies on the bucket's default encryption.
	ServerSideEncryption string `json:"server_side_encryption"`
	// AllowInsecure permits an http:// endpoint on a trusted private
	// network. Public endpoints must use https.
	AllowInsecure bool `json:"allow_insecure"`
	// VirtualHost uses bucket.host instead of host/bucket. Most S3
	// compatible services use path style, which is the default.
	VirtualHost bool `json:"virtual_host"`
}

// Backup configures built-in snapshot replication to S3. A primary uploads
// consistent snapshots and new media. A standby only downloads them and does
// not run the HTTP application.
type Backup struct {
	Enabled bool `json:"enabled"`
	// Role is "primary" or "standby".
	Role string `json:"role"`
	// IntervalMinutes controls how often a primary uploads.
	IntervalMinutes int `json:"interval_minutes"`
	// PollSeconds controls how often a standby checks for a new manifest.
	PollSeconds int `json:"poll_seconds"`
	// Retention is the number of database snapshots to keep.
	Retention int `json:"retention"`
	S3        S3  `json:"s3"`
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
	Backup           Backup     `json:"backup"`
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
		BehindProxy:      false,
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
	set("BF_BACKUP_ROLE", &c.Backup.Role)
	set("BF_S3_ENDPOINT", &c.Backup.S3.Endpoint)
	set("BF_S3_REGION", &c.Backup.S3.Region)
	set("BF_S3_BUCKET", &c.Backup.S3.Bucket)
	set("BF_S3_PREFIX", &c.Backup.S3.Prefix)
	set("BF_S3_ACCESS_KEY", &c.Backup.S3.AccessKey)
	set("BF_S3_SECRET_KEY", &c.Backup.S3.SecretKey)
	set("BF_S3_SERVER_SIDE_ENCRYPTION", &c.Backup.S3.ServerSideEncryption)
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
	boolEnv("BF_BACKUP_ENABLED", &c.Backup.Enabled)
	boolEnv("BF_S3_VIRTUAL_HOST", &c.Backup.S3.VirtualHost)
	boolEnv("BF_S3_ALLOW_INSECURE", &c.Backup.S3.AllowInsecure)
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
	if v, ok := os.LookupEnv("BF_BACKUP_INTERVAL_MINUTES"); ok {
		if n, err := strconv.Atoi(v); err == nil {
			c.Backup.IntervalMinutes = n
		}
	}
	if v, ok := os.LookupEnv("BF_BACKUP_POLL_SECONDS"); ok {
		if n, err := strconv.Atoi(v); err == nil {
			c.Backup.PollSeconds = n
		}
	}
	if v, ok := os.LookupEnv("BF_BACKUP_RETENTION"); ok {
		if n, err := strconv.Atoi(v); err == nil {
			c.Backup.Retention = n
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
	c.SMTP.TLSMode = strings.ToLower(strings.TrimSpace(c.SMTP.TLSMode))
	if c.SMTP.TLSMode == "" {
		c.SMTP.TLSMode = "starttls"
	}
	switch c.SMTP.TLSMode {
	case "auto", "starttls", "tls", "none":
	default:
		return fmt.Errorf("smtp.tls_mode must be auto, starttls, tls or none, got %q", c.SMTP.TLSMode)
	}
	if c.SMTP.Enabled && c.SMTP.Host == "" {
		return errors.New("smtp.enabled is true but smtp.host is empty")
	}
	return c.Backup.normalize()
}

func (b *Backup) normalize() error {
	b.Role = strings.ToLower(strings.TrimSpace(b.Role))
	if b.Role == "" {
		b.Role = "primary"
	}
	if b.Role != "primary" && b.Role != "standby" {
		return fmt.Errorf("backup.role must be primary or standby, got %q", b.Role)
	}
	if b.IntervalMinutes <= 0 {
		b.IntervalMinutes = 5
	}
	if b.PollSeconds <= 0 {
		b.PollSeconds = 30
	}
	if b.PollSeconds < 5 {
		b.PollSeconds = 5
	}
	if b.Retention <= 0 {
		b.Retention = 24
	}
	b.S3.Prefix = strings.Trim(strings.TrimSpace(b.S3.Prefix), "/")
	if b.S3.Prefix == "" {
		b.S3.Prefix = "blogfreely"
	}
	if strings.TrimSpace(b.S3.Region) == "" {
		b.S3.Region = "us-east-1"
	}
	b.S3.Endpoint = strings.TrimRight(strings.TrimSpace(b.S3.Endpoint), "/")
	b.S3.ServerSideEncryption = strings.TrimSpace(b.S3.ServerSideEncryption)
	if strings.EqualFold(b.S3.ServerSideEncryption, "none") {
		b.S3.ServerSideEncryption = ""
	} else if strings.EqualFold(b.S3.ServerSideEncryption, "aes256") {
		b.S3.ServerSideEncryption = "AES256"
	}
	if b.Enabled && strings.TrimSpace(b.S3.Bucket) == "" {
		return errors.New("backup.enabled is true but backup.s3.bucket is empty")
	}
	return nil
}

// MediaDir is where uploaded files are stored.
func (c Config) MediaDir() string { return filepath.Join(c.DataDir, "media") }

// IsHTTPS reports whether cookies should carry the Secure flag.
func (c Config) IsHTTPS() bool { return strings.HasPrefix(c.BaseURL, "https://") }

// SetBackupRole updates backup.role and backup.enabled in the JSON config
// file while preserving every other field, including keys this version does
// not know about. Environment overrides are not written to disk, except for
// the bucket name, which is needed so the resulting file still validates.
// The file is created if it does not exist and is always left with mode 0600.
func SetBackupRole(path, role string, enabled bool, bucket string) error {
	if path == "" {
		return errors.New("config path is empty")
	}
	root := map[string]json.RawMessage{}
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if len(bytes.TrimSpace(data)) > 0 {
			if err := json.Unmarshal(data, &root); err != nil {
				return fmt.Errorf("parse config %s: %w", path, err)
			}
		}
	case errors.Is(err, os.ErrNotExist):
	default:
		return err
	}
	if root == nil {
		root = map[string]json.RawMessage{}
	}

	backup := map[string]json.RawMessage{}
	if raw, ok := root["backup"]; ok && len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &backup); err != nil {
			return fmt.Errorf("parse backup config %s: %w", path, err)
		}
	}
	if backup == nil {
		backup = map[string]json.RawMessage{}
	}
	roleJSON, _ := json.Marshal(role)
	enabledJSON, _ := json.Marshal(enabled)
	backup["role"] = roleJSON
	backup["enabled"] = enabledJSON
	if strings.TrimSpace(bucket) != "" {
		s3 := map[string]json.RawMessage{}
		if raw, ok := backup["s3"]; ok && len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, &s3); err != nil {
				return fmt.Errorf("parse backup.s3 config %s: %w", path, err)
			}
		}
		if s3 == nil {
			s3 = map[string]json.RawMessage{}
		}
		bucketJSON, _ := json.Marshal(bucket)
		s3["bucket"] = bucketJSON
		rawS3, err := json.Marshal(s3)
		if err != nil {
			return err
		}
		backup["s3"] = rawS3
	}
	rawBackup, err := json.Marshal(backup)
	if err != nil {
		return err
	}
	root["backup"] = rawBackup

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".blogfreely-config-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(out); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		// Windows does not rename over an existing file. This fallback is
		// only reached there; on Unix the rename above is atomic.
		if removeErr := os.Remove(path); removeErr != nil {
			return err
		}
		if err := os.Rename(tmpName, path); err != nil {
			return err
		}
	}
	_ = os.Chmod(path, 0o600)
	return nil
}
