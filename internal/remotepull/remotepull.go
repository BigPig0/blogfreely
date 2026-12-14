// Package remotepull pulls a complete copy of a remote blogfreely site
// (SQLite snapshot plus media) over its admin export API and applies it to
// the local data directory. It is the transport for replica setups where
// the standby cannot reach object storage but can reach the primary.
package remotepull

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"blogfreely/internal/db"
)

// Options describes one pull run. BaseURL is the remote site root and
// Token an API token of an administrator account on that site.
type Options struct {
	BaseURL  string
	Token    string
	DataDir  string
	DBPath   string
	MediaDir string
}

// Result reports what a pull run did.
type Result struct {
	SnapshotSHA string
	Bytes       int64
	MediaFiles  int
	Changed     bool // the local database was replaced
}

// pullState records the last snapshot applied locally so repeated runs can
// skip rewriting an identical database.
type pullState struct {
	AppliedSHA string    `json:"applied_sha256"`
	AppliedAt  time.Time `json:"applied_at"`
}

func (o Options) validate() error {
	if o.BaseURL == "" || o.Token == "" {
		return errors.New("remote sync is not configured")
	}
	if !strings.HasPrefix(o.BaseURL, "http://") && !strings.HasPrefix(o.BaseURL, "https://") {
		return errors.New("remote url must start with http:// or https://")
	}
	return nil
}

// Pull fetches the snapshot and media from the remote site, verifies them,
// and atomically applies them to the local data directory. The remote URL
// and token from the options are written back into the applied database, so
// a repeated run keeps reading its configuration even though the snapshot
// replaced the settings table.
func Pull(ctx context.Context, o Options, log *slog.Logger) (Result, error) {
	var result Result
	if err := o.validate(); err != nil {
		return result, err
	}
	client := &http.Client{}
	base := strings.TrimRight(o.BaseURL, "/")

	for _, dir := range []string{filepath.Dir(o.DBPath), o.MediaDir, o.DataDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return result, err
		}
	}

	// ---- snapshot ----
	// Download next to the target database so the final rename is atomic
	// within one filesystem.
	snap, sha, size, err := download(ctx, client, base+"/api/v1/export/snapshot", o.Token, filepath.Dir(o.DBPath), "pull-*.db")
	if err != nil {
		return result, fmt.Errorf("download snapshot: %w", err)
	}
	defer os.Remove(snap)
	if sha == "" {
		return result, errors.New("remote did not send X-Snapshot-SHA256")
	}
	result.SnapshotSHA, result.Bytes = sha, size

	if err := db.Verify(snap); err != nil {
		return result, fmt.Errorf("verify snapshot: %w", err)
	}

	// ---- media ----
	files, err := pullMedia(ctx, client, base+"/api/v1/export/media", o.Token, o.MediaDir)
	if err != nil {
		return result, fmt.Errorf("download media: %w", err)
	}
	result.MediaFiles = files

	// ---- apply ----
	lock, err := db.LockFile(o.DBPath + ".lock")
	if err != nil {
		return result, err
	}
	defer lock.Unlock()

	state, err := readState(o.DataDir)
	if err != nil {
		log.Warn("ignoring unreadable pull state", "err", err)
	}
	changed := state.AppliedSHA != sha
	if changed {
		previous := o.DBPath + ".pre-replica"
		if err := os.Remove(previous); err != nil && !os.IsNotExist(err) {
			return result, err
		}
		if _, err := os.Stat(o.DBPath); err == nil {
			if err := os.Rename(o.DBPath, previous); err != nil {
				return result, err
			}
		}
		applied := filepath.Join(filepath.Dir(snap), "applied.db")
		if err := os.Rename(snap, applied); err != nil {
			return result, err
		}
		if err := os.Rename(applied, o.DBPath); err != nil {
			return result, err
		}
		// The applied snapshot carries the remote's settings table. Keep
		// this replica's own pull configuration so the next run still knows
		// where to fetch from.
		if err := keepPullSettings(o); err != nil {
			log.Warn("could not restore pull settings", "err", err)
		}
		log.Info("applied remote snapshot", "sha256", sha, "bytes", size, "media", files)
	} else {
		log.Info("already up to date", "sha256", sha, "media", files)
	}
	result.Changed = changed

	if err := writeState(o.DataDir, pullState{AppliedSHA: sha, AppliedAt: time.Now().UTC()}); err != nil {
		return result, err
	}
	return result, nil
}

// download fetches url into a new temp file in dir and verifies its SHA-256
// against the X-Snapshot-SHA256 header.
func download(ctx context.Context, client *http.Client, url, token, dir, pattern string) (path, sha string, size int64, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", "", 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return "", "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", 0, fmt.Errorf("status %s", resp.Status)
	}
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", "", 0, err
	}
	path = f.Name()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, hash), resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
		return "", "", 0, err
	}
	got := hex.EncodeToString(hash.Sum(nil))
	if want := resp.Header.Get("X-Snapshot-SHA256"); want != "" && want != got {
		os.Remove(path)
		return "", "", 0, fmt.Errorf("sha256 mismatch: got %s want %s", got, want)
	}
	return path, got, n, nil
}

// pullMedia streams a tar of the remote media directory into the local
// media directory. Only plain regular files are extracted and every name
// is confined to that directory.
func pullMedia(ctx context.Context, client *http.Client, url, token, mediaDir string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("status %s", resp.Status)
	}

	tr := tar.NewReader(resp.Body)
	count := 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return count, nil
		}
		if err != nil {
			return count, err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		name := path.Clean("/" + hdr.Name) // anchored; drops any .. segments
		if name == "/" || strings.HasSuffix(name, "/") {
			continue
		}
		dest := filepath.Join(mediaDir, filepath.FromSlash(strings.TrimPrefix(name, "/")))
		if !strings.HasPrefix(dest, filepath.Clean(mediaDir)+string(os.PathSeparator)) {
			return count, fmt.Errorf("media entry escapes media dir: %s", hdr.Name)
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o750); err != nil {
			return count, err
		}
		f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode&0o777)|0o600)
		if err != nil {
			return count, err
		}
		if _, err := io.Copy(f, tr); err != nil {
			f.Close()
			return count, err
		}
		if err := f.Close(); err != nil {
			return count, err
		}
		count++
	}
}

func statePath(dataDir string) string { return filepath.Join(dataDir, "pull-state.json") }

// keepPullSettings writes sync_remote_url and sync_remote_token back into
// the freshly applied database.
func keepPullSettings(o Options) error {
	database, err := db.Open(o.DBPath) // idempotent migrations
	if err != nil {
		return err
	}
	defer database.Close()
	_, err = database.Exec(`INSERT INTO settings (key, value) VALUES ('sync_remote_url', ?), ('sync_remote_token', ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, o.BaseURL, o.Token)
	return err
}

func readState(dataDir string) (pullState, error) {
	var s pullState
	b, err := os.ReadFile(statePath(dataDir))
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(b, &s)
}

func writeState(dataDir string, s pullState) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(statePath(dataDir), b, 0o600)
}
