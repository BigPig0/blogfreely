//go:build windows

package replica

import "os"

// replaceFile replaces dst with src. Windows does not allow renaming over an
// existing file, so the destination is removed first.
func replaceFile(src, dst string) error {
	if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.Rename(src, dst)
}

func syncDir(string) {}
