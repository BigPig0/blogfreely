package replica

import (
	"context"
	"crypto/md5"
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

const (
	manifestKey     = "manifest.json"
	manifestVersion = 1
)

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
	Deleted    int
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
	if m.Version < 0 || m.Version > manifestVersion {
		return Manifest{}, fmt.Errorf("unsupported manifest version %d", m.Version)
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
	if err := e.s3.Put(ctx, key+".sha256", []byte(sum), "text/plain"); err != nil {
		return Manifest{}, fmt.Errorf("upload snapshot checksum: %w", err)
	}
	if _, err := e.SyncMediaUp(ctx); err != nil {
		return Manifest{}, err
	}
	m := Manifest{
		Version:   manifestVersion,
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
	all, err := e.s3.List(ctx, "db/")
	if err != nil {
		e.log.Warn("prune: list snapshots", "err", err)
		return
	}
	objects := make([]Object, 0, len(all))
	for _, object := range all {
		if strings.HasSuffix(object.Key, ".db") {
			objects = append(objects, object)
		}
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
		if err := e.s3.Delete(ctx, object.Key+".sha256"); err != nil {
			e.log.Warn("prune: delete snapshot checksum", "key", object.Key, "err", err)
		}
	}
}

// SyncMediaUp mirrors local media into the bucket: new or changed files are
// uploaded and files deleted locally are deleted remotely. Change detection
// uses the object size and ETag (the MD5 of a single-part upload) when the
// store provides one.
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
	objects := make(map[string]Object, len(remote))
	for _, object := range remote {
		objects[object.Key] = object
	}
	seen := make(map[string]bool, len(remote))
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
		if strings.HasPrefix(rel, ".") || strings.Contains("/"+rel, "/.") {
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
		seen[key] = true
		if object, ok := objects[key]; ok && object.Size == info.Size() {
			if object.ETag == "" {
				stats.Skipped++
				return nil
			}
			if sum, err := fileMD5(p); err == nil && sum == object.ETag {
				stats.Skipped++
				return nil
			}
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
	if err != nil {
		return stats, err
	}
	for key := range objects {
		if seen[key] {
			continue
		}
		if err := e.s3.Delete(ctx, key); err != nil {
			return stats, fmt.Errorf("delete remote media %s: %w", key, err)
		}
		stats.Deleted++
	}
	return stats, nil
}

// SyncMediaDown mirrors the bucket's media locally: missing or changed files
// are downloaded and local files absent from the bucket are removed.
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
	expected := make(map[string]bool, len(remote))
	for _, object := range remote {
		if !strings.HasPrefix(object.Key, "media/") {
			continue
		}
		rel := strings.TrimPrefix(object.Key, "media/")
		clean := strings.TrimPrefix(path.Clean("/"+rel), "/")
		if clean == "" || clean == "." || strings.HasPrefix(clean, "..") {
			continue
		}
		rel = filepath.ToSlash(clean)
		expected["media/"+rel] = true
		local := filepath.Join(root, filepath.FromSlash(clean))
		if info, err := os.Stat(local); err == nil && info.Size() == object.Size {
			if object.ETag == "" {
				stats.Skipped++
				continue
			}
			if sum, err := fileMD5(local); err == nil && sum == object.ETag {
				stats.Skipped++
				continue
			}
		}
		size, _, err := e.s3.GetToFile(ctx, object.Key, local)
		if err != nil {
			return stats, fmt.Errorf("download media %s: %w", rel, err)
		}
		stats.Downloaded++
		stats.Bytes += size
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
		if strings.HasPrefix(rel, ".") || strings.Contains("/"+rel, "/.") || strings.HasSuffix(rel, ".part") {
			return nil
		}
		if expected["media/"+rel] {
			return nil
		}
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
		stats.Deleted++
		return nil
	})
	return stats, err
}

func fileMD5(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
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
	key = strings.TrimSpace(key)
	if key == "" {
		return errors.New("snapshot key is empty")
	}
	if err := os.MkdirAll(filepath.Dir(e.cfg.DBPath), 0o750); err != nil {
		return err
	}
	expectedSHA, expectedSize, err := e.expectedSnapshot(ctx, key)
	if err != nil {
		return err
	}
	tmp := e.cfg.DBPath + ".download"
	removeDatabaseFiles(tmp)
	size, sum, err := e.s3.GetToFile(ctx, key, tmp)
	if err != nil {
		return fmt.Errorf("download snapshot: %w", err)
	}
	_ = os.Chmod(tmp, 0o600)
	if expectedSHA != "" {
		if sum != expectedSHA || (expectedSize > 0 && size != expectedSize) {
			_ = os.Remove(tmp)
			return fmt.Errorf("snapshot checksum mismatch: got %d/%s", size, sum)
		}
	} else if legacy, ok := legacySnapshotPrefix(key); ok {
		if !strings.HasPrefix(sum, legacy) {
			_ = os.Remove(tmp)
			return fmt.Errorf("snapshot checksum mismatch: got %s", sum)
		}
	} else {
		_ = os.Remove(tmp)
		return fmt.Errorf("no checksum recorded for snapshot %s", key)
	}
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

// expectedSnapshot returns the full checksum recorded for key: from the
// current manifest, or from the sidecar written next to every uploaded
// snapshot. A missing sidecar yields an empty checksum so the caller can fall
// back to the short hash embedded in legacy snapshot keys.
func (e *Engine) expectedSnapshot(ctx context.Context, key string) (sha string, size int64, err error) {
	if m, merr := e.Manifest(ctx); merr == nil && m.Latest.Key == key && m.Latest.SHA256 != "" {
		return m.Latest.SHA256, m.Latest.Size, nil
	} else if merr != nil && !errors.Is(merr, ErrNoBackup) {
		return "", 0, merr
	}
	data, err := e.s3.Get(ctx, key+".sha256")
	if err == nil {
		sha = strings.TrimSpace(string(data))
		if len(sha) != 64 {
			return "", 0, errors.New("stored snapshot checksum is invalid")
		}
		return sha, 0, nil
	}
	if errors.Is(err, ErrNotFound) {
		return "", 0, nil
	}
	return "", 0, err
}

// legacySnapshotPrefix extracts the short SHA-256 prefix embedded in keys
// created before checksum sidecars existed (db/<time>-<sha12>.db).
func legacySnapshotPrefix(key string) (string, bool) {
	base := path.Base(key)
	base = strings.TrimSuffix(base, ".db")
	i := strings.LastIndexByte(base, '-')
	if i < 0 {
		return "", false
	}
	prefix := base[i+1:]
	if len(prefix) < 8 || len(prefix) > 64 {
		return "", false
	}
	for _, c := range prefix {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return "", false
		}
	}
	return prefix, true
}

func removeDatabaseFiles(path string) {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		_ = os.Remove(path + suffix)
	}
}

func (e *Engine) installDB(tmp string) error {
	return InstallDatabase(e.cfg.DBPath, tmp)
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
	path := e.statePath()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".replica-state.tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(name)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	syncDir(dir)
	return nil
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
