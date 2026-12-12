package replica

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SnapshotDB writes a consistent copy of database to dst using SQLite's
// VACUUM INTO. The source may be a live WAL database; readers do not block
// writers and the resulting file is a complete, checkpointed database.
func SnapshotDB(ctx context.Context, database *sql.DB, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
		return err
	}
	escaped := strings.ReplaceAll(dst, "'", "''")
	if _, err := database.ExecContext(ctx, "VACUUM INTO '"+escaped+"'"); err != nil {
		return fmt.Errorf("snapshot database: %w", err)
	}
	return nil
}
