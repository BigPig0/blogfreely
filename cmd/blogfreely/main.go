// Command blogfreely is a single-binary blog, comment and search platform.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"blogfreely/internal/app"
	"blogfreely/internal/config"
	"blogfreely/internal/db"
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
  blogfreely version

Configuration is read from the JSON file given by -config (default:
$BF_CONFIG or blogfreely.json) and from BF_* environment variables.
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
	log := logger()
	if err := os.MkdirAll(cfg.MediaDir(), 0o750); err != nil {
		return fmt.Errorf("media dir: %w", err)
	}
	a, st, err := openApp(cfg, log)
	if err != nil {
		return err
	}
	defer st.Close()
	defer a.Close()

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

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-errCh:
		return err
	case s := <-sig:
		log.Info("shutting down", "signal", s.String())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return srv.Shutdown(ctx)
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
