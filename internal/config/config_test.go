package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestBackupDefaults(t *testing.T) {
	cfg := Default()
	cfg.BaseURL = "https://example.com"
	if err := cfg.normalize(); err != nil {
		t.Fatal(err)
	}
	if cfg.Backup.Role != "primary" {
		t.Fatalf("role = %q", cfg.Backup.Role)
	}
	if cfg.Backup.IntervalMinutes != 5 {
		t.Fatalf("interval = %d", cfg.Backup.IntervalMinutes)
	}
	if cfg.Backup.PollSeconds != 30 {
		t.Fatalf("poll = %d", cfg.Backup.PollSeconds)
	}
	if cfg.Backup.Retention != 24 {
		t.Fatalf("retention = %d", cfg.Backup.Retention)
	}
	if cfg.Backup.S3.Prefix != "blogfreely" {
		t.Fatalf("prefix = %q", cfg.Backup.S3.Prefix)
	}
	if cfg.Backup.S3.Region != "us-east-1" {
		t.Fatalf("region = %q", cfg.Backup.S3.Region)
	}
}

func TestBackupValidation(t *testing.T) {
	cfg := Default()
	cfg.BaseURL = "https://example.com"
	cfg.Backup.Role = "leader"
	if err := cfg.normalize(); err == nil {
		t.Fatal("expected invalid role error")
	}

	cfg = Default()
	cfg.BaseURL = "https://example.com"
	cfg.Backup.Enabled = true
	if err := cfg.normalize(); err == nil {
		t.Fatal("expected missing bucket error")
	}

	cfg = Default()
	cfg.BaseURL = "https://example.com"
	cfg.Backup.Enabled = true
	cfg.Backup.S3.Bucket = "bucket"
	cfg.Backup.S3.Prefix = "///prefix///"
	cfg.Backup.S3.ServerSideEncryption = "aes256"
	if err := cfg.normalize(); err != nil {
		t.Fatal(err)
	}
	if cfg.Backup.S3.Prefix != "prefix" {
		t.Fatalf("prefix = %q", cfg.Backup.S3.Prefix)
	}
	if cfg.Backup.S3.ServerSideEncryption != "AES256" {
		t.Fatalf("sse = %q", cfg.Backup.S3.ServerSideEncryption)
	}
}

func TestSetBackupRolePreservesOtherFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "blogfreely.json")
	original := `{
  "listen": "127.0.0.1:8080",
  "unknown_future": {"a": 1},
  "backup": {
    "interval_minutes": 7,
    "future_flag": true,
    "s3": {"bucket": "bucket", "prefix": "blog"}
  }
}`
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SetBackupRole(path, "primary", true, "bucket"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	if string(root["listen"]) != `"127.0.0.1:8080"` {
		t.Fatalf("listen changed: %s", root["listen"])
	}
	if _, ok := root["unknown_future"]; !ok {
		t.Fatal("unknown top-level field was dropped")
	}
	var backup map[string]json.RawMessage
	if err := json.Unmarshal(root["backup"], &backup); err != nil {
		t.Fatal(err)
	}
	if string(backup["role"]) != `"primary"` || string(backup["enabled"]) != `true` {
		t.Fatalf("role/enabled = %s/%s", backup["role"], backup["enabled"])
	}
	if string(backup["interval_minutes"]) != `7` {
		t.Fatalf("interval = %s", backup["interval_minutes"])
	}
	if _, ok := backup["future_flag"]; !ok {
		t.Fatal("unknown backup field was dropped")
	}
	if _, ok := backup["s3"]; !ok {
		t.Fatal("s3 settings were dropped")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", info.Mode().Perm())
	}
}

func TestSetBackupRoleCreatesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "blogfreely.json")
	if err := SetBackupRole(path, "primary", true, "bucket"); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Backup.Role != "primary" || !cfg.Backup.Enabled {
		t.Fatalf("role/enabled = %q/%v", cfg.Backup.Role, cfg.Backup.Enabled)
	}
}

func TestSetBackupRoleRejectsInvalidJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blogfreely.json")
	original := []byte("{not json")
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetBackupRole(path, "primary", true, "bucket"); err == nil {
		t.Fatal("expected parse error")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(original) {
		t.Fatalf("file changed after error: %s", after)
	}
}

func TestBehindProxyDefaultsOff(t *testing.T) {
	cfg := Default()
	cfg.BaseURL = "https://example.com"
	if err := cfg.normalize(); err != nil {
		t.Fatal(err)
	}
	if cfg.BehindProxy {
		t.Fatal("behind_proxy should default to false so client headers are not trusted")
	}
}

func TestSMTPTLSModeValidation(t *testing.T) {
	cfg := Default()
	cfg.BaseURL = "https://example.com"
	cfg.SMTP.TLSMode = "SSL"
	if err := cfg.normalize(); err == nil {
		t.Fatal("expected an invalid tls_mode error")
	}
	cfg.SMTP.TLSMode = "STARTTLS"
	if err := cfg.normalize(); err != nil {
		t.Fatal(err)
	}
	if cfg.SMTP.TLSMode != "starttls" {
		t.Fatalf("tls_mode = %q", cfg.SMTP.TLSMode)
	}
	for _, mode := range []string{"auto", "tls", "none"} {
		cfg.SMTP.TLSMode = mode
		if err := cfg.normalize(); err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
	}
}
