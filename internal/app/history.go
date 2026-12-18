package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Sync history is the backup/restore activity of this site, kept in a small
// JSON file in the data directory. It is deliberately NOT stored in the
// database: snapshots replace the database on every sync, and this history
// must survive that (the data itself is not part of backups).

// HistoryEntry is one line of the backup/restore history.
type HistoryEntry struct {
	Time    time.Time `json:"time"`
	Kind    string    `json:"kind"` // 备份 | 拉取 | 还原推送 | 接收还原
	Message string    `json:"message"`
}

const (
	historyLimit  = 200
	historyFile   = "sync-history.json"
	historyMemory = 60 // entries shown on the page
)

var historyMu sync.Mutex

func (a *App) historyPath() string { return filepath.Join(a.cfg.DataDir, historyFile) }

// loadHistoryLocked reads the history file; the caller holds historyMu.
func (a *App) loadHistoryLocked() []HistoryEntry {
	data, err := os.ReadFile(a.historyPath())
	if err != nil {
		return nil
	}
	var entries []HistoryEntry
	if json.Unmarshal(data, &entries) != nil {
		return nil
	}
	return entries
}

func (a *App) readHistory() []HistoryEntry {
	historyMu.Lock()
	defer historyMu.Unlock()
	return a.loadHistoryLocked()
}

// updateHistory applies fn to the history under one lock so concurrent
// writers (HTTP handlers and background sync jobs) cannot lose entries, then
// publishes the trimmed result atomically.
func (a *App) updateHistory(fn func([]HistoryEntry) []HistoryEntry) {
	historyMu.Lock()
	defer historyMu.Unlock()
	entries := fn(a.loadHistoryLocked())
	if len(entries) > historyLimit {
		entries = entries[len(entries)-historyLimit:]
	}
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return
	}
	_ = writeFileAtomic(a.historyPath(), data, 0o600)
}

// recordSync appends one history entry.
func (a *App) recordSync(kind, message string) {
	entry := HistoryEntry{Time: time.Now().UTC(), Kind: kind, Message: message}
	a.updateHistory(func(entries []HistoryEntry) []HistoryEntry {
		return append(entries, entry)
	})
}

// mergeHistory appends entries that are not present yet (the remote site's
// history arrives on every pull; exact duplicates are skipped).
func (a *App) mergeHistory(incoming []HistoryEntry) {
	if len(incoming) == 0 {
		return
	}
	a.updateHistory(func(entries []HistoryEntry) []HistoryEntry {
		seen := make(map[string]bool, len(entries))
		for _, e := range entries {
			seen[e.Time.Format(time.RFC3339Nano)+"|"+e.Kind+"|"+e.Message] = true
		}
		for _, e := range incoming {
			key := e.Time.Format(time.RFC3339Nano) + "|" + e.Kind + "|" + e.Message
			if seen[key] {
				continue
			}
			seen[key] = true
			entries = append(entries, e)
		}
		return entries
	})
}

// recentHistory returns the newest entries first for the admin page.
func (a *App) recentHistory() []HistoryEntry {
	entries := a.readHistory()
	out := make([]HistoryEntry, 0, historyMemory)
	for i := len(entries) - 1; i >= 0 && len(out) < historyMemory; i-- {
		out = append(out, entries[i])
	}
	return out
}
