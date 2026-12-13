//go:build !windows

package replica

import "os"

// replaceFile atomically replaces dst with src. Both paths are in the same
// directory, so rename is a same-filesystem operation.
func replaceFile(src, dst string) error {
	return os.Rename(src, dst)
}

func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
