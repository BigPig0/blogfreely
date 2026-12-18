package replica

import (
	"fmt"
	"os"
	"path/filepath"

	"blogfreely/internal/db"
)

// InstallDatabase replaces the live database at dbPath with a verified SQLite
// snapshot from staged (normally on the same filesystem). It checkpoints and
// preserves the old database as dbPath+".pre-replica", removes stale WAL/SHM
// sidecars, and renames the new file into place atomically.
//
// A checkpoint failure aborts the install rather than risking the loss of
// committed transactions still held in the old WAL.
func InstallDatabase(dbPath, staged string) error {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		return err
	}
	if _, err := os.Stat(dbPath); err == nil {
		if err := db.Checkpoint(dbPath); err != nil {
			return fmt.Errorf("checkpoint live database: %w", err)
		}
		if err := preserveDatabase(dbPath, dbPath+".pre-replica"); err != nil {
			return fmt.Errorf("preserve old database: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	// Sidecars next to either path belong to an older database. Leaving them
	// in place would let SQLite replay an unrelated WAL into the new file.
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		_ = os.Remove(dbPath + suffix)
		_ = os.Remove(staged + suffix)
	}
	if err := replaceFile(staged, dbPath); err != nil {
		return fmt.Errorf("install snapshot: %w", err)
	}
	syncDir(filepath.Dir(dbPath))
	_ = os.Chmod(dbPath, 0o600)
	return nil
}
