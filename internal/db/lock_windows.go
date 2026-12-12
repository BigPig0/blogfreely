//go:build windows

package db

import (
	"fmt"
	"os"
	"strconv"
)

// LockFile creates an exclusive lock file. On Windows the file itself is the
// lock, so it is removed on release.
func LockFile(path string) (*FileLock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return nil, fmt.Errorf("%w (%s)", ErrLocked, path)
		}
		return nil, err
	}
	_, _ = f.WriteString(strconv.Itoa(os.Getpid()) + "\n")
	return &FileLock{f: f, path: path}, nil
}

// Unlock closes and removes the lock file.
func (l *FileLock) Unlock() error {
	if l == nil || l.f == nil {
		return nil
	}
	name := l.path
	err := l.f.Close()
	l.f = nil
	if rmErr := os.Remove(name); err == nil {
		err = rmErr
	}
	return err
}
