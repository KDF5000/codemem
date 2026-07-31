//go:build !windows

package discovery

import (
	"os"
	"syscall"
)

type fileLock struct{ f *os.File }

func (l *fileLock) Lock() error {
	if l.f == nil {
		return os.ErrClosed
	}
	err := syscall.Flock(int(l.f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		l.closeOnce()
		if err == syscall.EWOULDBLOCK {
			return ErrLocked
		}
		return err
	}
	return nil
}

func (l *fileLock) Unlock() error {
	if l.f == nil {
		return nil
	}
	err := syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	cerr := l.closeOnce()
	if err != nil {
		return err
	}
	return cerr
}

func (l *fileLock) closeOnce() error {
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}
