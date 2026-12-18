package remotepush

import (
	"archive/tar"
	"context"
	"database/sql"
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

	"blogfreely/internal/replica"
)

// PushOptions describes one restore push. BaseURL is the public site root,
// Token an administrator API token (or the receiver bootstrap token) of
// that site, and the paths point at the local backup data.
type PushOptions struct {
	BaseURL   string
	Token     string
	DBPath    string
	DB        *sql.DB // when set, Push uploads a consistent snapshot from this handle
	MediaDir  string
	ChunkSize int64 // optional override, defaults to 2 MiB
}

// PushResult reports what was transferred.
type PushResult struct {
	SnapshotPushed  bool // false when the remote already had this snapshot
	SnapshotSkipped bool
	MediaFiles      int // files included in the media transfer
	MediaSkipped    bool
}

func (o PushOptions) validate() error {
	if o.BaseURL == "" || o.Token == "" {
		return errors.New("remote sync is not configured")
	}
	if err := validateRemoteURL(o.BaseURL); err != nil {
		return err
	}
	if _, err := os.Stat(o.DBPath); err != nil {
		return fmt.Errorf("local database: %w", err)
	}
	return nil
}

// Push restores a remote (re)deployed site from the local backup: it
// connects out to the primary, uploads the snapshot and the media the
// primary is missing, resuming prior partial uploads where possible.
func Push(ctx context.Context, o PushOptions, log *slog.Logger) (PushResult, error) {
	var result PushResult
	if err := o.validate(); err != nil {
		return result, err
	}
	chunk := o.ChunkSize
	if chunk <= 0 {
		chunk = 2 << 20
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	base := strings.TrimRight(o.BaseURL, "/")

	// Upload a consistent snapshot rather than the live file: committed
	// transactions may still be in the -wal sidecar, and the main file can
	// be read mid-write.
	dbPath := o.DBPath
	if o.DB != nil {
		tmpDir, err := os.MkdirTemp("", "blogfreely-push-db-*")
		if err != nil {
			return result, err
		}
		defer os.RemoveAll(tmpDir)
		dbPath = filepath.Join(tmpDir, "snapshot.db")
		if err := replica.SnapshotDB(ctx, o.DB, dbPath); err != nil {
			return result, fmt.Errorf("snapshot local database: %w", err)
		}
	}

	// ---- what does the receiver already have? ----
	var status struct {
		DbSHA256 string `json:"db_sha256"`
		Staged   struct {
			Snapshot int64 `json:"snapshot"`
			Media    int64 `json:"media"`
		} `json:"staged"`
		Media []InventoryFile `json:"media"`
	}
	if err := getJSON(ctx, client, base+"/api/v1/import/status", o.Token, &status); err != nil {
		return result, fmt.Errorf("read receiver status: %w", err)
	}

	// ---- snapshot (skip if identical, resume if partial) ----
	localSha := fileSHA256(dbPath)
	if localSha == "" {
		return result, errors.New("cannot hash local database")
	}
	if status.DbSHA256 == localSha {
		result.SnapshotSkipped = true
		log.Info("remote database already matches", "sha256", localSha)
	} else {
		src, err := os.Open(dbPath)
		if err != nil {
			return result, err
		}
		info, err := src.Stat()
		if err != nil {
			src.Close()
			return result, err
		}
		if err := stageFile(ctx, client, base, o.Token, kindSnapshot,
			src, info.Size(), status.Staged.Snapshot, chunk); err != nil {
			src.Close()
			return result, fmt.Errorf("stage snapshot: %w", err)
		}
		src.Close()
		if err := commit(ctx, client, base, o.Token, kindSnapshot, localSha, info.Size()); err != nil {
			return result, fmt.Errorf("commit snapshot: %w", err)
		}
		result.SnapshotPushed = true
		log.Info("remote database restored", "sha256", localSha, "bytes", info.Size())
	}

	// ---- media (incremental: only files the receiver lacks) ----
	localInv, err := mediaInventory(o.MediaDir)
	if err != nil {
		return result, err
	}
	remote := map[string]string{}
	for _, f := range status.Media {
		remote[f.Path] = f.SHA256
	}
	var missing []InventoryFile
	for _, f := range localInv {
		if remote[f.Path] != f.SHA256 {
			missing = append(missing, f)
		}
	}
	if len(missing) == 0 {
		result.MediaSkipped = true
		log.Info("remote media already matches", "files", len(localInv))
		return result, nil
	}
	tarDir, err := os.MkdirTemp("", "blogfreely-push-media-*")
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(tarDir)
	tarPath := filepath.Join(tarDir, "media.tar")
	tarSize, err := buildMediaTar(tarPath, o.MediaDir, missing)
	if err != nil {
		return result, err
	}

	src, err := os.Open(tarPath)
	if err != nil {
		return result, err
	}
	if err := stageFile(ctx, client, base, o.Token, kindMedia,
		src, tarSize, status.Staged.Media, chunk); err != nil {
		src.Close()
		return result, fmt.Errorf("stage media: %w", err)
	}
	src.Close()
	tarSha := fileSHA256(tarPath)
	if err := commit(ctx, client, base, o.Token, kindMedia, tarSha, tarSize); err != nil {
		return result, fmt.Errorf("commit media: %w", err)
	}
	result.MediaFiles = len(missing)
	log.Info("remote media restored", "files", len(missing), "bytes", tarSize)
	return result, nil
}

// stageFile uploads f to the receiver starting at offset, chunk by chunk.
// The receiver's reported size is authoritative: a 409 with a different
// size (e.g. after an aborted older run) seeks the source accordingly, so
// an interrupted transfer resumes instead of restarting.
func stageFile(ctx context.Context, client *http.Client, base, token, kind string,
	f *os.File, total, offset, chunk int64) error {
	for offset < total {
		end := offset + chunk
		if end > total {
			end = total
		}
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return err
		}
		url := fmt.Sprintf("%s/api/v1/import/stage?kind=%s&offset=%d", base, kind, offset)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url,
			io.LimitReader(f, end-offset))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/octet-stream")
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		var out struct {
			Size  int64  `json:"size"`
			Error string `json:"error"`
		}
		decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out)
		resp.Body.Close()
		if decodeErr != nil {
			return fmt.Errorf("status %s", resp.Status)
		}
		switch resp.StatusCode {
		case http.StatusOK, http.StatusConflict:
			if out.Size <= offset {
				return fmt.Errorf("receiver did not progress (staged %d)", out.Size)
			}
			offset = out.Size
		default:
			return fmt.Errorf("status %s: %s", resp.Status, out.Error)
		}
	}
	return nil
}

func commit(ctx context.Context, client *http.Client, base, token, kind, sha string, size int64) error {
	payload := fmt.Sprintf(`{"kind":%q,"sha256":%q,"size":%d}`, kind, sha, size)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/v1/import/commit",
		strings.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var out struct {
		Error string `json:"error"`
	}
	if resp.StatusCode != http.StatusOK {
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out)
		return fmt.Errorf("status %s: %s", resp.Status, out.Error)
	}
	return nil
}

func getJSON(ctx context.Context, client *http.Client, url, token string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %s", resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(dst)
}

// buildMediaTar writes a tar containing exactly the listed files.
// Rebuilding it for the same file set and mtimes yields identical bytes,
// which is what makes resuming a staged media transfer safe.
func buildMediaTar(path, mediaDir string, files []InventoryFile) (int64, error) {
	f, err := os.Create(path)
	if err != nil {
		return 0, err
	}
	tw := tar.NewWriter(f)
	for _, entry := range files {
		src, err := os.Open(filepath.Join(mediaDir, filepath.FromSlash(entry.Path)))
		if err != nil {
			f.Close()
			return 0, err
		}
		info, err := src.Stat()
		if err != nil {
			src.Close()
			f.Close()
			return 0, err
		}
		if err := tw.WriteHeader(&tar.Header{
			Name:    entry.Path,
			Mode:    int64(info.Mode().Perm()),
			Size:    info.Size(),
			ModTime: info.ModTime(),
		}); err != nil {
			src.Close()
			f.Close()
			return 0, err
		}
		if _, err := io.Copy(tw, src); err != nil {
			src.Close()
			f.Close()
			return 0, err
		}
		src.Close()
	}
	if err := tw.Close(); err != nil {
		f.Close()
		return 0, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// validateRemoteURL requires HTTPS except for loopback development targets:
// pushes carry the full database and administrator token.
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
