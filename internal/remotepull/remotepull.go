// Package remotepull pulls a complete copy of a remote blogfreely site
// (SQLite snapshot plus media) over its admin export API and applies it to
// the local data directory. Transfers are incremental — the media inventory
// is diffed so only missing or changed files travel, identical snapshots
// are skipped entirely — and resumable — interrupted downloads continue at
// their byte offset via HTTP range requests.
package remotepull

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"blogfreely/internal/db"
	"blogfreely/internal/replica"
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
	MediaFiles  int  // downloaded this run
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
	if err := validateRemoteURL(o.BaseURL); err != nil {
		return err
	}
	return nil
}

// Pull fetches the snapshot and media from the remote site, verifies them,
// and atomically applies them to the local data directory.
func Pull(ctx context.Context, o Options, log *slog.Logger) (Result, error) {
	var result Result
	if err := o.validate(); err != nil {
		return result, err
	}
	sha, size, media, err := Fetch(ctx, o, log)
	if err != nil {
		return result, err
	}
	result.SnapshotSHA, result.Bytes, result.MediaFiles = sha, size, media
	changed, err := ApplyStaged(o, sha, log)
	if err != nil {
		return result, err
	}
	result.Changed = changed
	return result, nil
}

// Fetch downloads the remote snapshot and media into staging locations and
// verifies them, but leaves the live database untouched. The snapshot is
// staged next to the target database (pull-snapshot.part); apply it with
// ApplyStaged or swap it in place.
func Fetch(ctx context.Context, o Options, log *slog.Logger) (sha string, size int64, mediaFiles int, err error) {
	if err := o.validate(); err != nil {
		return "", 0, 0, err
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	base := strings.TrimRight(o.BaseURL, "/")

	for _, dir := range []string{filepath.Dir(o.DBPath), o.MediaDir, o.DataDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return "", 0, 0, err
		}
	}

	// ---- snapshot (incremental: skip when unchanged, resumable otherwise) ----
	// Download next to the target database so the final rename is atomic
	// within one filesystem.
	snapPath := filepath.Join(filepath.Dir(o.DBPath), "pull-snapshot.part")
	snapUnchanged := false
	if applied := AppliedSHA(o.DataDir); applied != "" {
		if remoteSHA, n, ok := headSnapshot(ctx, client, base+"/api/v1/export/snapshot", o.Token); ok && remoteSHA == applied {
			sha, size, snapUnchanged = remoteSHA, n, true
		}
	}
	if !snapUnchanged {
		sha, size, err = downloadResumable(ctx, client,
			base+"/api/v1/export/snapshot", o.Token, snapPath, log)
		if err != nil {
			return "", 0, 0, fmt.Errorf("download snapshot: %w", err)
		}
		if err := db.Verify(snapPath); err != nil {
			return "", 0, 0, fmt.Errorf("verify snapshot: %w", err)
		}
	}

	// ---- media (incremental) ----
	mediaFiles, err = pullMediaIncremental(ctx, client, base, o.Token, o.MediaDir, log)
	if err != nil {
		return "", 0, 0, fmt.Errorf("download media: %w", err)
	}
	return sha, size, mediaFiles, nil
}

// ApplyStaged replaces the local database with the staged snapshot from a
// previous Fetch (identified by its SHA-256) and records the applied state.
// It takes the data lock, so it must not run while serve or standby holds
// it; the in-server pull job swaps the database in process instead.
func ApplyStaged(o Options, sha string, log *slog.Logger) (changed bool, err error) {
	snapPath := filepath.Join(filepath.Dir(o.DBPath), "pull-snapshot.part")
	lock, err := db.LockFile(o.DBPath + ".lock")
	if err != nil {
		return false, err
	}
	defer lock.Unlock()

	state, err := readState(o.DataDir)
	if err != nil {
		log.Warn("ignoring unreadable pull state", "err", err)
	}
	if state.AppliedSHA == sha {
		// already applied; drop the staged copy
		_ = os.Remove(snapPath)
		_ = os.Remove(snapPath + "-wal")
		_ = os.Remove(snapPath + "-shm")
		log.Info("already up to date", "sha256", sha)
		return false, nil
	}

	previous := o.DBPath + ".pre-replica"
	if err := os.Remove(previous); err != nil && !os.IsNotExist(err) {
		return false, err
	}
	if err := replica.InstallDatabase(o.DBPath, snapPath); err != nil {
		return false, err
	}
	_ = os.Remove(snapPath + "-wal")
	_ = os.Remove(snapPath + "-shm")
	if err := WriteAppliedState(o.DataDir, sha); err != nil {
		return true, err
	}
	log.Info("applied remote snapshot", "sha256", sha)
	return true, nil
}

// WriteAppliedState records the SHA-256 of the snapshot applied last.
func WriteAppliedState(dataDir, sha string) error {
	return writeState(dataDir, pullState{AppliedSHA: sha, AppliedAt: time.Now().UTC()})
}

// AppliedSHA returns the SHA-256 of the last snapshot applied locally, or
// an empty string when nothing has been applied yet.
func AppliedSHA(dataDir string) string {
	state, err := readState(dataDir)
	if err != nil {
		return ""
	}
	return state.AppliedSHA
}

// downloadResumable fetches url, continuing an earlier partial download in
// path via an HTTP range request, and verifies the assembled file against
// the X-Snapshot-SHA256 header. On success the partial file holds the
// complete content.
func downloadOnce(ctx context.Context, client *http.Client, url, token, path string) (sha string, size int64, err error) {
	var offset int64
	if info, err := os.Stat(path); err == nil {
		offset = info.Size()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusPartialContent && offset > 0:
		// resume at offset
	case resp.StatusCode == http.StatusOK:
		offset = 0 // remote cannot serve ranges or has new content
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return "", 0, err
		}
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		// The partial file is larger than (or otherwise incompatible with)
		// the remote snapshot, which usually means the remote changed. Drop
		// it and retry from zero instead of failing forever.
		_ = os.Remove(path)
		return "", 0, errors.New("range reset: partial snapshot did not match remote object")
	default:
		return "", 0, fmt.Errorf("status %s", resp.Status)
	}

	want := resp.Header.Get("X-Snapshot-SHA256")
	if want == "" {
		return "", 0, errors.New("remote did not send X-Snapshot-SHA256")
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return "", 0, err
	}
	hash := sha256.New()
	var written int64
	if offset > 0 {
		// The hash must cover the whole file; replay the existing bytes
		// through the hash without re-downloading them.
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			f.Close()
			return "", 0, err
		}
		r, err := os.Open(path)
		if err != nil {
			f.Close()
			return "", 0, err
		}
		_, err = io.CopyN(hash, r, offset)
		r.Close()
		if err != nil {
			f.Close()
			return "", 0, err
		}
	}
	written, err = io.Copy(io.MultiWriter(f, hash), resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", 0, err // partial file stays for the next resume
	}
	size = offset + written
	got := hex.EncodeToString(hash.Sum(nil))
	if got != want {
		return "", 0, fmt.Errorf("sha256 mismatch: got %s want %s", got, want)
	}
	return got, size, nil
}

// mediaEntry mirrors the remote media inventory JSON.
type mediaEntry struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// pullMediaIncremental diffs the remote media inventory against the local
// media directory and downloads only missing or changed files (each with
// range-resume support).
func pullMediaIncremental(ctx context.Context, client *http.Client, base, token, mediaDir string, log *slog.Logger) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/export/media-inventory", nil)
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
	var payload struct {
		Files []mediaEntry `json:"files"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return 0, err
	}

	local := map[string]string{} // path -> sha256
	err = filepath.WalkDir(mediaDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(mediaDir, p)
		if err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		h := sha256.New()
		_, err = io.Copy(h, f)
		f.Close()
		if err != nil {
			return err
		}
		local[filepath.ToSlash(rel)] = hex.EncodeToString(h.Sum(nil))
		return nil
	})
	if err != nil {
		return 0, err
	}

	expected := make(map[string]bool, len(payload.Files))
	for _, entry := range payload.Files {
		// Validate every remote path before touching anything, so a bad
		// inventory entry cannot lead to partial updates or deletion.
		if _, err := mediaDestination(mediaDir, entry.Path); err != nil {
			return 0, err
		}
		expected[entry.Path] = true
	}
	downloaded := 0
	for _, entry := range payload.Files {
		if local[entry.Path] == entry.SHA256 {
			continue // unchanged
		}
		if err := downloadMediaFile(ctx, client, base, token, mediaDir, entry, log); err != nil {
			return downloaded, err
		}
		downloaded++
	}
	// Mirror deletions: files that no longer exist in the remote inventory
	// must disappear locally as well, otherwise a promoted replica keeps
	// serving media that was deleted on the primary. Ignore hidden files and
	// in-progress partial downloads.
	removed := 0
	for rel := range local {
		if expected[rel] {
			continue
		}
		if strings.HasPrefix(rel, ".") || strings.Contains("/"+rel, "/.") || strings.HasSuffix(rel, ".part") {
			continue
		}
		dest, err := mediaDestination(mediaDir, rel)
		if err != nil {
			continue
		}
		if err := os.Remove(dest); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return downloaded, err
		}
		removed++
	}
	if removed > 0 {
		removeEmptyDirs(mediaDir)
	}
	if downloaded > 0 || removed > 0 {
		log.Info("media updated", "files", downloaded, "removed", removed)
	}
	return downloaded, nil
}

// removeEmptyDirs deletes empty subdirectories below root, deepest first.
// Errors are ignored; leftover empty directories are harmless.
func removeEmptyDirs(root string) {
	var dirs []string
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && p != root {
			dirs = append(dirs, p)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Remove(dirs[i])
	}
}

// downloadMediaFile fetches a single media file with range resume, writing
// to a partial sibling file and renaming on completion.
func downloadMediaFileOnce(ctx context.Context, client *http.Client, base, token, mediaDir string, entry mediaEntry) error {
	dest, err := mediaDestination(mediaDir, entry.Path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o750); err != nil {
		return err
	}
	part := dest + ".part"

	var offset int64
	if info, err := os.Stat(part); err == nil {
		offset = info.Size()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		base+"/api/v1/export/media/file?path="+pathEscape(entry.Path), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		offset = 0
		if err := os.Remove(part); err != nil && !os.IsNotExist(err) {
			return err
		}
	} else if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		_ = os.Remove(part)
		return errors.New("range reset: partial file was larger than remote object")
	} else if resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("status %s", resp.Status)
	}

	hash := sha256.New()
	f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			f.Close()
			return err
		}
		r, err := os.Open(part)
		if err != nil {
			f.Close()
			return err
		}
		_, err = io.CopyN(hash, r, offset)
		r.Close()
		if err != nil {
			f.Close()
			return err
		}
	}
	if _, err := io.Copy(io.MultiWriter(f, hash), resp.Body); err != nil {
		f.Close()
		return err // partial kept; next run resumes
	}
	if err := f.Close(); err != nil {
		return err
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != entry.SHA256 {
		return fmt.Errorf("sha256 mismatch for %s", entry.Path)
	}
	if err := os.Remove(dest); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.Rename(part, dest)
}

// pathEscape encodes a slash-separated media path for a query parameter.
func pathEscape(p string) string {
	return url.QueryEscape(p)
}

// mediaDestination joins a remote inventory path below mediaDir, rejecting
// absolute paths, traversal components and anything that resolves outside
// the media directory.
func mediaDestination(mediaDir, rel string) (string, error) {
	if rel == "" || strings.ContainsAny(rel, "\\\x00") || strings.HasPrefix(rel, "/") {
		return "", fmt.Errorf("invalid media path %q", rel)
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("invalid media path %q", rel)
		}
	}
	root, err := filepath.Abs(mediaDir)
	if err != nil {
		return "", err
	}
	dest, err := filepath.Abs(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(dest, root+string(os.PathSeparator)) {
		return "", fmt.Errorf("media path escapes directory: %q", rel)
	}
	return dest, nil
}

// headSnapshot asks the remote for the current snapshot SHA-256 without
// downloading it; on any error it reports false so the caller falls back to
// a normal download.
func headSnapshot(ctx context.Context, client *http.Client, url, token string) (string, int64, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return "", 0, false
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, false
	}
	sha := resp.Header.Get("X-Snapshot-SHA256")
	if sha == "" {
		return "", 0, false
	}
	var size int64
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		fmt.Sscanf(cl, "%d", &size)
	}
	return sha, size, true
}

// retryableDownloadErr reports whether a download error is worth retrying.
// HTTP client errors (4xx except 408/429), missing headers and verification
// mismatches handled elsewhere are not retried.
func retryableDownloadErr(err error) bool {
	msg := err.Error()
	if strings.HasPrefix(msg, "range reset") {
		return true
	}
	if strings.HasPrefix(msg, "status 4") && !strings.Contains(msg, "408") && !strings.Contains(msg, "429") {
		return false
	}
	if strings.HasPrefix(msg, "remote did not send") {
		return false
	}
	return true
}

const downloadAttempts = 8

func backoff(ctx context.Context, attempt int) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Duration(attempt) * 2 * time.Second):
		return nil
	}
}

// downloadResumable downloads the snapshot, retrying interrupted transfers:
// every attempt resumes at the current partial size, so a slow or flaky
// link makes progress instead of starting over.
func downloadResumable(ctx context.Context, client *http.Client, url, token, path string, log *slog.Logger) (string, int64, error) {
	var lastErr error
	for attempt := 1; attempt <= downloadAttempts; attempt++ {
		sha, size, err := downloadOnce(ctx, client, url, token, path)
		if err == nil {
			return sha, size, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return "", 0, ctx.Err()
		}
		if strings.HasPrefix(err.Error(), "sha256 mismatch") {
			_ = os.Remove(path) // stale/foreign partial content
		} else if !retryableDownloadErr(err) {
			return "", 0, err
		}
		if attempt < downloadAttempts {
			var offset int64
			if info, serr := os.Stat(path); serr == nil {
				offset = info.Size()
			}
			log.Warn("snapshot download interrupted, resuming",
				"err", err, "attempt", attempt, "offset", offset)
			if err := backoff(ctx, attempt); err != nil {
				return "", 0, err
			}
		}
	}
	return "", 0, fmt.Errorf("after %d attempts: %w", downloadAttempts, lastErr)
}

// downloadMediaFile retries a single media download the same way.
func downloadMediaFile(ctx context.Context, client *http.Client, base, token, mediaDir string, entry mediaEntry, log *slog.Logger) error {
	var lastErr error
	for attempt := 1; attempt <= downloadAttempts; attempt++ {
		err := downloadMediaFileOnce(ctx, client, base, token, mediaDir, entry)
		if err == nil {
			return nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if strings.HasPrefix(err.Error(), "sha256 mismatch") {
			if dest, derr := mediaDestination(mediaDir, entry.Path); derr == nil {
				_ = os.Remove(dest + ".part")
			}
		} else if !retryableDownloadErr(err) {
			return err
		}
		if attempt < downloadAttempts {
			log.Warn("media download interrupted, resuming",
				"file", entry.Path, "err", err, "attempt", attempt)
			if err := backoff(ctx, attempt); err != nil {
				return err
			}
		}
	}
	return fmt.Errorf("after %d attempts: %w", downloadAttempts, lastErr)
}

func statePath(dataDir string) string { return filepath.Join(dataDir, "pull-state.json") }

func readState(dataDir string) (pullState, error) {
	b, err := os.ReadFile(statePath(dataDir))
	if err != nil {
		return pullState{}, err
	}
	var s pullState
	if err := json.Unmarshal(b, &s); err != nil {
		return pullState{}, err
	}
	return s, nil
}

func writeState(dataDir string, s pullState) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dataDir, ".pull-state.tmp-*")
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
	if _, err := tmp.Write(b); err != nil {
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
	if err := os.Rename(name, statePath(dataDir)); err != nil {
		_ = os.Remove(name)
		return err
	}
	if d, err := os.Open(dataDir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// validateRemoteURL requires HTTPS except for loopback development targets:
// pulls receive the full database and administrator token.
func validateRemoteURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errors.New("remote url is invalid")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
		return errors.New("remote url must use https (plain http is only allowed for loopback)")
	default:
		return errors.New("remote url must use https")
	}
}
