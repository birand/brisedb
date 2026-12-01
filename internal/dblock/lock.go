// Package dblock provides non-blocking process locks for database directories.
package dblock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

var ErrLocked = errors.New("database directory is already in use")

// Lock holds a kernel lock until the descriptor is closed or the process exits.
type Lock struct {
	file *os.File
	once sync.Once
	err  error
}

// Acquire locks a directory without waiting. The lock file is kept on disk so every
// process opens the same inode even when ownership changes.
func Acquire(dir string) (*Lock, error) {
	path := filepath.Join(dir, "database.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := tryLock(f); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return &Lock{file: f}, nil
}

// Close releases this lock. It is safe to call Close more than once.
func (l *Lock) Close() error {
	l.once.Do(func() { l.err = l.file.Close() })
	return l.err
}
