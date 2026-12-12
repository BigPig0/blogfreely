package config

import "testing"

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
