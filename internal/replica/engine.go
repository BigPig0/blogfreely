package replica

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"blogfreely/internal/config"
	"blogfreely/internal/db"
)

const manifestKey = "manifest.json"

// ErrNoBackup means the object store does not contain a manifest yet.
var ErrNoBackup = errors.New("no backup found")

// Snapshot describes one uploaded database snapshot.
type Snapshot struct {
	Key       string    `json:"key"`
	SHA256    string    `json:"sha256"`
	Size      int64     `json:"size"`
	CreatedAt time.Time `json:"created_at"`
}

// Manifest is written after a snapshot and all media have been uploaded. A
// standby only restores snapshots referenced by a complete manifest.
type Manifest struct {
	Version   int       `json:"version"`
	Latest    Snapshot  `json:"latest"`
	UpdatedAt time.Time `json:"updated_at"`
}

// MediaStats reports how many files were copied.
type MediaStats struct {
	Uploaded   int
	Downloaded int
	Skipped    int
	Bytes      int64
}

type localState struct {
	AppliedKey    string    `json:"applied_key"`
	AppliedSHA    string    `json:"applied_sha256"`
	AppliedAt     time.Time `json:"applied_at"`
	LastUploadKey string    `json:"last_upload_key,omitempty"`
	LastUploadAt  time.Time `json:"last_upload_at,omitempty"`
	LastError     string    `json:"last_error,omitempty"`
	LastErrorAt   time.Time `json:"last_error_at,omitempty"`
}

// Engine uploads or restores snapshots and media.
type Engine struct {
	cfg config.Config
	s3  *S3
	log *slog.Logger
}

// NewEngine builds an engine from the process configuration.
func NewEngine(cfg config.Config, log *slog.Logger) (*Engine, error) {
	if log == nil {
		log = slog.Default()
	}
	client, err := NewS3(cfg.Backup.S3)
	if err != nil {
		return nil, err
	}
	return &Engine{cfg: cfg, s3: client, log: log}, nil
}

// Manifest fetches the current manifest.
func (e *Engine) Manifest(ctx context.Context) (Manifest, error) {
	data, err := e.s3.Get(ctx, manifestKey)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return Manifest{}, ErrNoBackup
		}
		return Manifest{}, err
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, fmt.Errorf("parse manifest: %w", err)
	}
	if m.Latest.Key == "" {
		return Manifest{}, ErrNoBackup
	}
	return m, nil
}

// Upload creates a consistent SQLite snapshot, uploads new media, and finally
// publishes a new manifest. The manifest is written last so standbys never see
// a snapshot whose media are incomplete.
func (e *Engine) Upload(ctx context.Context, database *sql.DB) (Manifest, error) {
	if err := os.MkdirAll(e.cfg.DataDir, 0o750); err != nil {
		return Manifest{}, err
	}
	tmpDir, err := os.MkdirTemp(e.cfg.DataDir, ".replica-tmp-")
	if err != nil {
		return Manifest{}, err
	}
	defer os.RemoveAll(tmpDir)

	snapshotPath := filepath.Join(tmpDir, "snapshot.db")
	if err := SnapshotDB(ctx, database, snapshotPath); err != nil {
		return Manifest{}, err
	}
	size, sum, err := fileSHA256(snapshotPath)
	if err != nil {
		return Manifest{}, err
	}
	now := time.Now().UTC()
	key := "db/" + now.Format("20060102T150405Z") + "-" + sum[:12] + ".db"
	gotSize, gotSum, err := e.s3.PutFile(ctx, key, snapshotPath, "application/vnd.sqlite3")
	if err != nil {
		return Manifest{}, fmt.Errorf("upload snapshot: %w", err)
	}
	if gotSize != size || gotSum != sum {
		return Manifest{}, errors.New("snapshot changed while uploading")
	}
	if _, err := e.SyncMediaUp(ctx); err != nil {
		return Manifest{}, err
	}
	m := Manifest{
		Version:   1,
		Latest:    Snapshot{Key: key, SHA256: sum, Size: size, CreatedAt: now},
		UpdatedAt: time.Now().UTC(),
	}
	body, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return Manifest{}, err
	}
	if err := e.s3.Put(ctx, manifestKey, body, "application/json"); err != nil {
		return Manifest{}, fmt.Errorf("upload manifest: %w", err)
	}
	e.prune(ctx, key)
	state := e.readState()
	state.LastUploadKey = key
	state.LastUploadAt = now
	state.LastError = ""
	state.LastErrorAt = time.Time{}
	if err := e.writeState(state); err != nil {
		e.log.Warn("could not record upload state", "err", err)
	}
	return m, nil
}

func (e *Engine) prune(ctx context.Context, keep string) {
	retention := e.cfg.Backup.Retention
	if retention < 1 {
		retention = 1
	}
	objects, err := e.s3.List(ctx, "db/")
	if err != nil {
		e.log.Warn("prune: list snapshots", "err", err)
		return
	}
	sort.Slice(objects, func(i, j int) bool { return objects[i].Key < objects[j].Key })
	if len(objects) <= retention {
		return
	}
	for _, object := range objects[:len(objects)-retention] {
		if object.Key == keep {
			continue
		}
		if err := e.s3.Delete(ctx, object.Key); err != nil {
			e.log.Warn("prune: delete snapshot", "key", object.Key, "err", err)
		}
	}
}

// SyncMediaUp uploads files that are missing or have a different size.
func (e *Engine) SyncMediaUp(ctx context.Context) (MediaStats, error) {
	var stats MediaStats
	root := e.cfg.MediaDir()
	if err := os.MkdirAll(root, 0o750); err != nil {
		return stats, err
	}
	remote, err := e.s3.List(ctx, "media/")
	if err != nil {
		return stats, fmt.Errorf("list media: %w", err)
	}
	sizes := make(map[string]int64, len(remote))
	for _, object := range remote {
		sizes[object.Key] = object.Size
	}
	err = filepath.WalkDir(root, func(p string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, ".") {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		key := "media/" + rel
		if size, ok := sizes[key]; ok && size == info.Size() {
			stats.Skipped++
			return nil
		}
		if _, _, err := e.s3.PutFile(ctx, key, p, ""); err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return fmt.Errorf("upload media %s: %w", rel, err)
		}
		stats.Uploaded++
		stats.Bytes += info.Size()
		return nil
	})
	return stats, err
}

// SyncMediaDown downloads media referenced by the bucket that are missing or
// have a different size locally.
func (e *Engine) SyncMediaDown(ctx context.Context) (MediaStats, error) {
	var stats MediaStats
	root := e.cfg.MediaDir()
	if err := os.MkdirAll(root, 0o750); err != nil {
		return stats, err
	}
	remote, err := e.s3.List(ctx, "media/")
	if err != nil {
		return stats, fmt.Errorf("list media: %w", err)
	}
	for _, object := range remote {
		if !strings.HasPrefix(object.Key, "media/") {
			continue
		}
		rel := strings.TrimPrefix(object.Key, "media/")
		clean := strings.TrimPrefix(path.Clean("/"+rel), "/")
		if clean == "" || clean == "." {
			continue
		}
		local := filepath.Join(root, filepath.FromSlash(clean))
		if info, err := os.Stat(local); err == nil && info.Size() == object.Size {
			stats.Skipped++
			continue
		}
		size, _, err := e.s3.GetToFile(ctx, object.Key, local)
		if err != nil {
			return stats, fmt.Errorf("download media %s: %w", rel, err)
		}
		stats.Downloaded++
		stats.Bytes += size
	}
	return stats, nil
}

// DownloadLatest restores the newest snapshot and optionally media. It returns
// changed=false when the local database is already at the manifest's SHA.
func (e *Engine) DownloadLatest(ctx context.Context, syncMedia, force bool) (Manifest, bool, error) {
	m, err := e.Manifest(ctx)
	if err != nil {
		return Manifest{}, false, err
	}
	state := e.readState()
	_, dbErr := os.Stat(e.cfg.DBPath)
	upToDate := dbErr == nil && state.AppliedSHA == m.Latest.SHA256
	if upToDate && !force {
		if syncMedia {
			if _, err := e.SyncMediaDown(ctx); err != nil {
				return m, false, err
			}
		}
		return m, false, nil
	}
	if err := os.MkdirAll(filepath.Dir(e.cfg.DBPath), 0o750); err != nil {
		return m, false, err
	}
	tmp := e.cfg.DBPath + ".download"
	removeDatabaseFiles(tmp)
	size, sum, err := e.s3.GetToFile(ctx, m.Latest.Key, tmp)
	if err != nil {
		return m, false, fmt.Errorf("download snapshot: %w", err)
	}
	_ = os.Chmod(tmp, 0o600)
	if size != m.Latest.Size || sum != m.Latest.SHA256 {
		_ = os.Remove(tmp)
		return m, false, fmt.Errorf("snapshot checksum mismatch: got %d/%s want %d/%s",
			size, sum, m.Latest.Size, m.Latest.SHA256)
	}
	if err := db.Verify(tmp); err != nil {
		_ = os.Remove(tmp)
		return m, false, fmt.Errorf("verify snapshot: %w", err)
	}
	if err := e.installDB(tmp); err != nil {
		_ = os.Remove(tmp)
		return m, false, err
	}
	state = e.readState()
	state.AppliedKey = m.Latest.Key
	state.AppliedSHA = m.Latest.SHA256
	state.AppliedAt = time.Now().UTC()
	state.LastError = ""
	state.LastErrorAt = time.Time{}
	if err := e.writeState(state); err != nil {
		e.log.Warn("could not record replica state", "err", err)
	}
	if syncMedia {
		if _, err := e.SyncMediaDown(ctx); err != nil {
			return m, true, err
		}
	}
	return m, true, nil
}

// RestoreSnapshot restores a specific snapshot key without consulting the
// manifest. It is intended for recovering an older retained snapshot.
func (e *Engine) RestoreSnapshot(ctx context.Context, key string, syncMedia bool) error {
	if strings.TrimSpace(key) == "" {
		return errors.New("snapshot key is empty")
	}
	if err := os.MkdirAll(filepath.Dir(e.cfg.DBPath), 0o750); err != nil {
		return err
	}
	tmp := e.cfg.DBPath + ".download"
	removeDatabaseFiles(tmp)
	_, sum, err := e.s3.GetToFile(ctx, key, tmp)
	if err != nil {
		return fmt.Errorf("download snapshot: %w", err)
	}
	_ = os.Chmod(tmp, 0o600)
	if err := db.Verify(tmp); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("verify snapshot: %w", err)
	}
	if err := e.installDB(tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	state := e.readState()
	state.AppliedKey = key
	state.AppliedSHA = sum
	state.AppliedAt = time.Now().UTC()
	state.LastError = ""
	state.LastErrorAt = time.Time{}
	if err := e.writeState(state); err != nil {
		e.log.Warn("could not record replica state", "err", err)
	}
	if syncMedia {
		if _, err := e.SyncMediaDown(ctx); err != nil {
			return err
		}
	}
	return nil
}

func removeDatabaseFiles(path string) {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		_ = os.Remove(path + suffix)
	}
}

func (e *Engine) installDB(tmp string) error {
	dbPath := e.cfg.DBPath
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		return err
	}
	if _, err := os.Stat(dbPath); err == nil {
		// Flush the old WAL first so the preserved copy is complete.
		checkpointed := true
		if err := db.Checkpoint(dbPath); err != nil {
			checkpointed = false
			e.log.Warn("could not checkpoint old database", "err", err)
		}
		backup := dbPath + ".pre-replica"
		if err := preserveDatabase(dbPath, backup); err != nil {
			return fmt.Errorf("preserve old database: %w", err)
		}
		if !checkpointed {
			// The checkpoint failed, so the main file alone is incomplete.
			// Keep the sidecars next to the rollback copy as well.
			for _, suffix := range []string{"-wal", "-shm"} {
				src := dbPath + suffix
				if _, err := os.Stat(src); err != nil {
					continue
				}
				_ = os.Remove(backup + suffix)
				if err := copyFile(src, backup+suffix); err != nil {
					return fmt.Errorf("preserve old database: %w", err)
				}
			}
		}
	}
	// These files belong to the old database. Leaving them next to the new
	// file would let SQLite replay an unrelated WAL into it.
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		_ = os.Remove(dbPath + suffix)
	}
	if err := replaceFile(tmp, dbPath); err != nil {
		return fmt.Errorf("install snapshot: %w", err)
	}
	syncDir(filepath.Dir(dbPath))
	_ = os.Chmod(dbPath, 0o600)
	return nil
}

// preserveDatabase keeps a rollback copy of the old database. A hard link is
// instant and does not create a window where the live database is missing.
func preserveDatabase(src, dst string) error {
	_ = os.Remove(dst)
	if err := os.Link(src, dst); err == nil {
		return nil
	}
	return copyFile(src, dst)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dst)
		return err
	}
	return nil
}

func (e *Engine) statePath() string {
	return filepath.Join(e.cfg.DataDir, "replica-state.json")
}

func (e *Engine) readState() localState {
	var state localState
	data, err := os.ReadFile(e.statePath())
	if err != nil {
		return state
	}
	_ = json.Unmarshal(data, &state)
	return state
}

// recordError keeps the last failure for status output. Messages are capped
// and never contain credentials.
func (e *Engine) recordError(cause error) {
	message := cause.Error()
	if len(message) > 500 {
		message = message[:500]
	}
	state := e.readState()
	state.LastError = message
	state.LastErrorAt = time.Now().UTC()
	if err := e.writeState(state); err != nil {
		e.log.Warn("could not record replica error", "err", err)
	}
}

func (e *Engine) writeState(state localState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := e.statePath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, e.statePath())
}

// RunBackup uploads a snapshot immediately after a short delay, then on every
// configured interval, until ctx is cancelled.
func (e *Engine) RunBackup(ctx context.Context, database *sql.DB) {
	interval := time.Duration(e.cfg.Backup.IntervalMinutes) * time.Minute
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		start := time.Now()
		manifest, err := e.Upload(ctx, database)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			e.log.Error("backup upload failed", "err", err)
			e.recordError(err)
		} else {
			e.log.Info("backup uploaded", "snapshot", manifest.Latest.Key,
				"size", manifest.Latest.Size, "took", time.Since(start).String())
		}
		timer.Reset(interval)
	}
}

// RunStandby polls for a new manifest until ctx is cancelled.
func (e *Engine) RunStandby(ctx context.Context) {
	interval := time.Duration(e.cfg.Backup.PollSeconds) * time.Second
	if interval < 5*time.Second {
		interval = 30 * time.Second
	}
	for {
		manifest, changed, err := e.DownloadLatest(ctx, true, false)
		switch {
		case errors.Is(err, ErrNoBackup):
			e.log.Info("standby waiting for first backup")
		case err != nil:
			if ctx.Err() == nil {
				e.log.Error("standby restore failed", "err", err)
				e.recordError(err)
			}
		case changed:
			e.log.Info("standby restored snapshot", "snapshot", manifest.Latest.Key,
				"updated_at", manifest.UpdatedAt.Format(time.RFC3339))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

func fileSHA256(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return 0, "", err
	}
	return size, hex.EncodeToString(h.Sum(nil)), nil
}
