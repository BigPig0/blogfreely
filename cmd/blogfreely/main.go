// Command blogfreely is a single-binary blog, comment and search platform.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"blogfreely/internal/app"
	"blogfreely/internal/config"
	"blogfreely/internal/db"
	"blogfreely/internal/remotepull"
	"blogfreely/internal/remotepush"
	"blogfreely/internal/replica"
	"blogfreely/internal/store"
)

var version = "0.1.0"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		args = []string{"serve"}
	}
	switch args[0] {
	case "serve":
		return cmdServe(args[1:])
	case "init":
		return cmdInit(args[1:])
	case "migrate":
		return cmdMigrate(args[1:])
	case "backup":
		return cmdBackup(args[1:])
	case "restore":
		return cmdRestore(args[1:])
	case "standby":
		return cmdStandby(args[1:])
	case "pull":
		return cmdPull(args[1:])
	case "sync-push":
		return cmdSyncPush(args[1:])
	case "sync-receive":
		return cmdSyncReceive(args[1:])
	case "promote":
		return cmdPromote(args[1:])
	case "status":
		return cmdStatus(args[1:])
	case "version", "-v", "--version":
		fmt.Printf("blogfreely %s\n", version)
		return nil
	case "help", "-h", "--help":
		usage()
		return nil
	default:
		usage()
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func usage() {
	fmt.Print(`blogfreely — single-binary blog, comments and search

Usage:
  blogfreely serve   [-config blogfreely.json]
  blogfreely init    [-config blogfreely.json] -site NAME -username USER -email EMAIL -password PASS
  blogfreely migrate -from writefreely|artalk -db PATH [-config blogfreely.json]
  blogfreely backup  [-config blogfreely.json]
  blogfreely restore [-config blogfreely.json] [-snapshot KEY] [-force] [-media=true]
  blogfreely standby [-config blogfreely.json]
  blogfreely pull    [-config blogfreely.json]
  blogfreely sync-push   [-config blogfreely.json] [-url URL] [-token TOKEN]
  blogfreely sync-receive [-config blogfreely.json] [-listen ADDR] [-bootstrap-token TOKEN]
  blogfreely promote [-config blogfreely.json] [-force] [-no-restore] [-media=true]
  blogfreely status  [-config blogfreely.json] [-remote]
  blogfreely version

Configuration is read from the JSON file given by -config (default:
$BF_CONFIG or blogfreely.json) and from BF_* environment variables.

Replication is configured under "backup" in the JSON file. A primary runs
"serve"; a standby runs "standby" with backup.role set to "standby". After a
failure, stop the standby and run "promote" before starting "serve".

Alternatively a replica can pull directly from a primary site with "pull":
configure the remote site URL and API token in the admin settings of the
replica (sync_remote_url / sync_remote_token); the remote must run a version
with the export API.

A redeployed primary can be restored from the backup site with "sync-push":
the backup site dials out to the public address and pushes its snapshot and
media through the import API, so the backup needs no public address of its
own. The receiving side runs "sync-receive" while the web service is
stopped; transfers are incremental and resume after interruptions.
`)
}

func configPath(fs *flag.FlagSet) *string {
	def := os.Getenv("BF_CONFIG")
	if def == "" {
		def = "blogfreely.json"
	}
	return fs.String("config", def, "path to JSON config")
}

func logger() *slog.Logger {
	level := slog.LevelInfo
	if os.Getenv("BF_DEBUG") == "1" {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
}

// lockDataDir prevents two processes from writing the same data directory.
// Backup is deliberately exempt: reading a WAL database for a snapshot is
// safe while serve is running.
func lockDataDir(cfg config.Config) (*db.FileLock, error) {
	// Lock the database itself, not just the data directory: db_path may
	// point somewhere else, and two processes must never write one database.
	dir := filepath.Dir(cfg.DBPath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	return db.LockFile(cfg.DBPath + ".lock")
}

func openApp(cfg config.Config, log *slog.Logger) (*app.App, *store.Store, error) {
	database, err := db.Open(cfg.DBPath)
	if err != nil {
		return nil, nil, err
	}
	st := store.New(database)
	a, err := app.New(cfg, st, log)
	if err != nil {
		st.Close()
		return nil, nil, err
	}
	return a, st, nil
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfgPath := configPath(fs)
	_ = fs.Parse(args)
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if cfg.Backup.Role == "standby" {
		return errors.New("backup.role is standby: run 'blogfreely standby' instead of serve")
	}
	log := logger()
	lock, err := lockDataDir(cfg)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	if err := os.MkdirAll(cfg.MediaDir(), 0o750); err != nil {
		return fmt.Errorf("media dir: %w", err)
	}
	a, st, err := openApp(cfg, log)
	if err != nil {
		return err
	}
	defer st.Close()
	defer a.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var wg sync.WaitGroup
	if cfg.Backup.Enabled {
		engine, err := replica.NewEngine(cfg, log)
		if err != nil {
			return err
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			engine.RunBackup(ctx, st.DB())
		}()
	}

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           a.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	errCh := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.Listen, "base_url", cfg.BaseURL, "db", cfg.DBPath)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		stop()
		wg.Wait()
		return err
	case <-ctx.Done():
		log.Info("shutting down")
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err = srv.Shutdown(shutdownCtx)
	wg.Wait()
	return err
}

func cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	cfgPath := configPath(fs)
	site := fs.String("site", "", "site name")
	username := fs.String("username", "", "admin username")
	email := fs.String("email", "", "admin email")
	password := fs.String("password", "", "admin password (min 8 characters)")
	_ = fs.Parse(args)
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	log := logger()
	lock, err := lockDataDir(cfg)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	a, st, err := openApp(cfg, log)
	if err != nil {
		return err
	}
	defer st.Close()
	defer a.Close()
	if strings.TrimSpace(*site) == "" {
		*site = cfg.SiteName
	}
	if err := a.Bootstrap(*site, *username, *email, *password); err != nil {
		return err
	}
	fmt.Printf("created site %q with admin %q\n", *site, *username)
	fmt.Printf("database: %s\n", cfg.DBPath)
	return nil
}

func cmdMigrate(args []string) error {
	fs := flag.NewFlagSet("migrate", flag.ExitOnError)
	cfgPath := configPath(fs)
	from := fs.String("from", "", "source: writefreely or artalk")
	src := fs.String("db", "", "path to the source SQLite database")
	keys := fs.String("keys", "", "WriteFreely keys directory (default: <db dir>/keys)")
	dry := fs.Bool("dry-run", false, "report what would be imported without writing")
	_ = fs.Parse(args)
	if *from == "" || *src == "" {
		return errors.New("migrate requires -from and -db")
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	log := logger()
	lock, err := lockDataDir(cfg)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	a, st, err := openApp(cfg, log)
	if err != nil {
		return err
	}
	defer st.Close()
	defer a.Close()
	switch *from {
	case "writefreely":
		return a.MigrateWriteFreely(*src, *keys, *dry)
	case "artalk":
		return a.MigrateArtalk(*src, *dry)
	default:
		return fmt.Errorf("unknown migration source %q", *from)
	}
}

func cmdBackup(args []string) error {
	fs := flag.NewFlagSet("backup", flag.ExitOnError)
	cfgPath := configPath(fs)
	_ = fs.Parse(args)
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if cfg.Backup.Role != "primary" {
		return errors.New("backup.role must be primary to upload a snapshot")
	}
	if _, err := os.Stat(cfg.DBPath); err != nil {
		return fmt.Errorf("database %s: %w", cfg.DBPath, err)
	}
	log := logger()
	engine, err := replica.NewEngine(cfg, log)
	if err != nil {
		return err
	}
	database, err := db.OpenReadOnly(cfg.DBPath)
	if err != nil {
		return err
	}
	defer database.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	m, err := engine.Upload(ctx, database)
	if err != nil {
		return err
	}
	fmt.Printf("snapshot uploaded: %s (%d bytes)\n", m.Latest.Key, m.Latest.Size)
	return nil
}

func cmdRestore(args []string) error {
	fs := flag.NewFlagSet("restore", flag.ExitOnError)
	cfgPath := configPath(fs)
	force := fs.Bool("force", false, "restore even if the local snapshot is current")
	media := fs.Bool("media", true, "download media files")
	snapshot := fs.String("snapshot", "", "restore a specific snapshot key instead of the latest")
	_ = fs.Parse(args)
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	log := logger()
	lock, err := lockDataDir(cfg)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	engine, err := replica.NewEngine(cfg, log)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Minute)
	defer cancel()
	if *snapshot != "" {
		if err := engine.RestoreSnapshot(ctx, *snapshot, *media); err != nil {
			return err
		}
		fmt.Printf("restored snapshot: %s, media=%v\n", *snapshot, *media)
		return nil
	}
	m, changed, err := engine.DownloadLatest(ctx, *media, *force)
	if err != nil {
		return err
	}
	if changed {
		fmt.Printf("restored snapshot: %s (%d bytes), media=%v\n", m.Latest.Key, m.Latest.Size, *media)
	} else {
		fmt.Printf("already up to date: %s\n", m.Latest.Key)
	}
	return nil
}

func cmdStandby(args []string) error {
	fs := flag.NewFlagSet("standby", flag.ExitOnError)
	cfgPath := configPath(fs)
	_ = fs.Parse(args)
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if cfg.Backup.Role != "standby" {
		return errors.New("backup.role must be standby to run the standby command")
	}
	log := logger()
	lock, err := lockDataDir(cfg)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	engine, err := replica.NewEngine(cfg, log)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	log.Info("standby started", "poll_seconds", cfg.Backup.PollSeconds)
	engine.RunStandby(ctx)
	return nil
}

type remoteSyncConfigFile struct {
	RemoteURL   string `json:"remote_url"`
	RemoteToken string `json:"remote_token"`
}

// readRemoteSyncConfig reads the remote target stored by the admin UI in
// sync-config.json. Legacy installations may still keep it in settings.
func readRemoteSyncConfig(dataDir string) (url, token string, err error) {
	b, err := os.ReadFile(filepath.Join(dataDir, "sync-config.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return "", "", nil
		}
		return "", "", err
	}
	var c remoteSyncConfigFile
	if err := json.Unmarshal(b, &c); err != nil {
		return "", "", err
	}
	return c.RemoteURL, c.RemoteToken, nil
}

// cmdPull copies a full site (snapshot plus media) from a remote primary
// over its export API. The remote site URL and API token live in the local
// sync configuration (or legacy admin settings), so the schedule can be
// wired to cron or a timer while the page-configured values govern what is
// fetched.
func cmdPull(args []string) error {
	fs := flag.NewFlagSet("pull", flag.ExitOnError)
	cfgPath := configPath(fs)
	_ = fs.Parse(args)
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	log := logger()
	url, token, cfgErr := readRemoteSyncConfig(cfg.DataDir)
	if cfgErr != nil {
		log.Warn("could not read sync-config.json, falling back to settings", "err", cfgErr)
	}
	if url == "" || token == "" {
		database, err := db.Open(cfg.DBPath)
		if err != nil {
			return err
		}
		st := store.New(database)
		if url == "" {
			url = st.Setting("sync_remote_url", "")
		}
		if token == "" {
			token = st.Setting("sync_remote_token", "")
		}
		database.Close()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Minute)
	defer cancel()
	res, err := remotepull.Pull(ctx, remotepull.Options{
		BaseURL:  url,
		Token:    token,
		DataDir:  cfg.DataDir,
		DBPath:   cfg.DBPath,
		MediaDir: cfg.MediaDir(),
	}, log)
	if err != nil {
		return err
	}
	fmt.Printf("pull complete: sha256=%s bytes=%d media=%d changed=%v\n",
		res.SnapshotSHA, res.Bytes, res.MediaFiles, res.Changed)
	return nil
}

// cmdSyncPush restores a remote (re)deployed site from the local backup.
// It runs on the backup site, which dials out to the public address because
// the backup itself has no public IP. The remote URL and token default to
// the settings used by pull, so one configuration serves both directions.
func cmdSyncPush(args []string) error {
	fs := flag.NewFlagSet("sync-push", flag.ExitOnError)
	cfgPath := configPath(fs)
	url := fs.String("url", "", "remote site URL (default: sync_remote_url setting)")
	token := fs.String("token", "", "remote admin API token (default: sync_remote_token setting)")
	_ = fs.Parse(args)
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	log := logger()
	database, err := db.Open(cfg.DBPath)
	if err != nil {
		return err
	}
	defer database.Close()
	fileURL, fileToken, cfgErr := readRemoteSyncConfig(cfg.DataDir)
	if cfgErr != nil {
		log.Warn("could not read sync-config.json, falling back to settings", "err", cfgErr)
	}
	st := store.New(database)
	if *url == "" {
		*url = fileURL
	}
	if *token == "" {
		*token = fileToken
	}
	if *url == "" {
		*url = st.Setting("sync_remote_url", "")
	}
	if *token == "" {
		*token = st.Setting("sync_remote_token", "")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	res, err := remotepush.Push(ctx, remotepush.PushOptions{
		BaseURL:  *url,
		Token:    *token,
		DBPath:   cfg.DBPath,
		DB:       database,
		MediaDir: cfg.MediaDir(),
	}, log)
	if err != nil {
		return err
	}
	fmt.Printf("push complete: snapshot_pushed=%v snapshot_skipped=%v media_files=%d media_skipped=%v\n",
		res.SnapshotPushed, res.SnapshotSkipped, res.MediaFiles, res.MediaSkipped)
	return nil
}

// cmdSyncReceive runs the restore receiver on a (re)deployed primary while
// its web service is stopped. The backup site pushes into it; when the
// transfer is done, stop this command and start serve as usual.
func cmdSyncReceive(args []string) error {
	fs := flag.NewFlagSet("sync-receive", flag.ExitOnError)
	cfgPath := configPath(fs)
	listen := fs.String("listen", "127.0.0.1:8080", "listen address of the restore receiver")
	bootstrap := fs.String("bootstrap-token", "", "extra token accepted while the site database is still empty")
	_ = fs.Parse(args)
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	receiver, err := remotepush.NewReceiver(remotepush.ReceiverConfig{
		Token:    *bootstrap,
		DataDir:  cfg.DataDir,
		DBPath:   cfg.DBPath,
		MediaDir: cfg.MediaDir(),
	})
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              *listen,
		Handler:           receiver,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       5 * time.Minute,
		IdleTimeout:       120 * time.Second,
	}
	log := logger()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	errCh := make(chan error, 1)
	go func() {
		log.Info("restore receiver listening", "addr", *listen)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		log.Info("shutting down")
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

func checkPromoteRole(role string, force bool) error {
	if role != "standby" && !force {
		return errors.New("backup.role is not standby: refusing to overwrite a primary node (use -force only if you are sure)")
	}
	return nil
}

func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	cfgPath := configPath(fs)
	remote := fs.Bool("remote", false, "also read the latest manifest from S3")
	_ = fs.Parse(args)
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	fmt.Printf("config:   %s\n", *cfgPath)
	fmt.Printf("role:     %s (backup enabled=%v)\n", cfg.Backup.Role, cfg.Backup.Enabled)
	fmt.Printf("database: %s", cfg.DBPath)
	if info, err := os.Stat(cfg.DBPath); err != nil {
		fmt.Printf(" (missing)")
	} else {
		fmt.Printf(" (%d bytes, modified %s)", info.Size(), info.ModTime().UTC().Format(time.RFC3339))
	}
	fmt.Println()
	statePath := filepath.Join(cfg.DataDir, "replica-state.json")
	if data, err := os.ReadFile(statePath); err != nil {
		fmt.Printf("state:    none (%s)\n", statePath)
	} else {
		fmt.Printf("state:    %s\n%s", statePath, data)
	}
	if !*remote {
		return nil
	}
	if strings.TrimSpace(cfg.Backup.S3.Bucket) == "" {
		return errors.New("backup.s3.bucket is empty")
	}
	engine, err := replica.NewEngine(cfg, logger())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	m, err := engine.Manifest(ctx)
	if errors.Is(err, replica.ErrNoBackup) {
		fmt.Println("remote:   no snapshot uploaded yet")
		return nil
	}
	if err != nil {
		return fmt.Errorf("read remote manifest: %w", err)
	}
	fmt.Printf("remote:   %s (%d bytes, created %s, updated %s)\n",
		m.Latest.Key, m.Latest.Size, m.Latest.CreatedAt.Format(time.RFC3339),
		m.UpdatedAt.Format(time.RFC3339))
	return nil
}

func cmdPromote(args []string) error {
	fs := flag.NewFlagSet("promote", flag.ExitOnError)
	cfgPath := configPath(fs)
	noRestore := fs.Bool("no-restore", false, "skip downloading the latest snapshot")
	media := fs.Bool("media", true, "download media files")
	force := fs.Bool("force", false, "promote even if backup.role is not standby")
	_ = fs.Parse(args)
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if err := checkPromoteRole(cfg.Backup.Role, *force); err != nil {
		return err
	}
	if strings.TrimSpace(cfg.Backup.S3.Bucket) == "" {
		return errors.New("backup.s3.bucket is empty")
	}
	log := logger()
	lock, err := lockDataDir(cfg)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	if !*noRestore {
		engine, err := replica.NewEngine(cfg, log)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Minute)
		m, _, err := engine.DownloadLatest(ctx, *media, false)
		cancel()
		if err != nil {
			return err
		}
		log.Info("latest snapshot ready", "snapshot", m.Latest.Key)
	}
	if err := db.Verify(cfg.DBPath); err != nil {
		return fmt.Errorf("database is not ready to promote: %w", err)
	}
	if err := config.SetBackupRole(*cfgPath, "primary", true, cfg.Backup.S3.Bucket); err != nil {
		return fmt.Errorf("database is ready, but could not update %s: %w", *cfgPath, err)
	}
	fmt.Printf("promoted to primary; start with: blogfreely serve -config %s\n", *cfgPath)
	return nil
}
