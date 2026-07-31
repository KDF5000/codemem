package discovery

import (
	"errors"
	"os"
	"path/filepath"
)

var ErrLocked = errors.New("another discovery process is running (lock held)")

type Lock interface {
	Lock() error
	Unlock() error
}

func NewLock(dir string) (Lock, error) {
	lockDir := filepath.Join(dir, ".codemem", "locks")
	if err := os.MkdirAll(lockDir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(lockDir, "discovery.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	return &fileLock{f: f}, nil
}
