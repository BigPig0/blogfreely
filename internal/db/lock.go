package db

import (
	"errors"
	"os"
)

// ErrLocked is returned when another Blogfreely process already owns the
// data directory.
var ErrLocked = errors.New("data directory is already in use by another process")

// FileLock holds an exclusive advisory lock on the data directory. It is
// released automatically when the process exits.
type FileLock struct {
	f    *os.File
	path string
}
