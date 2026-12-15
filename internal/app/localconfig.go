package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// Operational backup/restore configuration is local state of THIS server:
// backup mode and key, restore mode and key, the remote pull target and the
// automatic backup interval. It lives in sync-config.json in the data
// directory, never in the database — so it is neither included in snapshot
// backups nor overwritten when a snapshot is applied, and it has nothing to
// do with blog content.
type localSyncConfig struct {
	BackupMode      bool   `json:"backup_mode"`
	BackupToken     string `json:"backup_token,omitempty"`
	RestoreMode     bool   `json:"restore_mode"`
	RestoreToken    string `json:"restore_token,omitempty"`
	RemoteURL       string `json:"remote_url,omitempty"`
	RemoteToken     string `json:"remote_token,omitempty"`
	IntervalMinutes int    `json:"interval_minutes"`
}

const (
	syncConfigFile      = "sync-config.json"
	defaultSyncInterval = 1440 // minutes: once a day
)

// legacySyncKeys were stored in the settings table before this file
// existed. They are migrated into the file once and removed from the
// database so snapshots never carry operational state again.
var legacySyncKeys = []string{
	"backup_mode", "sync_backup_token", "restore_mode", "sync_restore_token",
	"sync_remote_url", "sync_remote_token",
}

var syncConfigMu sync.Mutex

func (a *App) syncConfigPath() string { return filepath.Join(a.cfg.DataDir, syncConfigFile) }

func defaultLocalSyncConfig() localSyncConfig {
	return localSyncConfig{IntervalMinutes: defaultSyncInterval}
}

// loadSyncConfigLocked reads the file; the caller holds syncConfigMu.
func (a *App) loadSyncConfigLocked() localSyncConfig {
	cfg := defaultLocalSyncConfig()
	data, err := os.ReadFile(a.syncConfigPath())
	if err == nil {
		var onDisk localSyncConfig
		if json.Unmarshal(data, &onDisk) == nil {
			cfg = onDisk
		}
	}
	if cfg.IntervalMinutes <= 0 {
		cfg.IntervalMinutes = defaultSyncInterval
	}
	return cfg
}

// readSyncConfig returns the local operational configuration.
func (a *App) readSyncConfig() localSyncConfig {
	syncConfigMu.Lock()
	defer syncConfigMu.Unlock()
	return a.loadSyncConfigLocked()
}

func (a *App) writeSyncConfigLocked(cfg localSyncConfig) error {
	if cfg.IntervalMinutes <= 0 {
		cfg.IntervalMinutes = defaultSyncInterval
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(a.cfg.DataDir, 0o750); err != nil {
		return err
	}
	return os.WriteFile(a.syncConfigPath(), data, 0o600)
}

// writeSyncConfig replaces the stored configuration.
func (a *App) writeSyncConfig(cfg localSyncConfig) error {
	syncConfigMu.Lock()
	defer syncConfigMu.Unlock()
	return a.writeSyncConfigLocked(cfg)
}

// updateSyncConfig applies fn to the stored configuration under the lock.
func (a *App) updateSyncConfig(fn func(*localSyncConfig)) error {
	syncConfigMu.Lock()
	defer syncConfigMu.Unlock()
	cfg := a.loadSyncConfigLocked()
	fn(&cfg)
	return a.writeSyncConfigLocked(cfg)
}

// migrateLegacySyncConfig moves operational settings out of the database
// into the local file (only when the file does not exist yet) and removes
// them from the settings table, so applied snapshots cannot bring stale
// operational state back.
func (a *App) migrateLegacySyncConfig() {
	if _, err := os.Stat(a.syncConfigPath()); os.IsNotExist(err) {
		cfg := a.readSyncConfig()
		cfg.BackupMode = a.store.Setting("backup_mode", "0") == "1"
		cfg.BackupToken = a.store.Setting("sync_backup_token", "")
		cfg.RestoreMode = a.store.Setting("restore_mode", "0") == "1"
		cfg.RestoreToken = a.store.Setting("sync_restore_token", "")
		cfg.RemoteURL = a.store.Setting("sync_remote_url", "")
		cfg.RemoteToken = a.store.Setting("sync_remote_token", "")
		_ = a.writeSyncConfig(cfg)
	}
	a.cleanOpsSettings()
}

// cleanOpsSettings deletes operational keys that a legacy database or an
// applied snapshot may still carry.
func (a *App) cleanOpsSettings() {
	if a.store == nil || a.store.DB == nil {
		return
	}
	for _, key := range legacySyncKeys {
		_, _ = a.store.DB.Exec(`DELETE FROM settings WHERE key = ?`, key)
	}
}
