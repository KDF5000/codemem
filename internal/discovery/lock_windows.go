//go:build windows

package discovery

import (
	"os"

	"golang.org/x/sys/windows"
)

type fileLock struct{ f *os.File }

func (l *fileLock) Lock() error {
	if l.f == nil {
		return os.ErrClosed
	}
	var ov windows.Overlapped
	const flags = windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY
	err := windows.LockFileEx(windows.Handle(l.f.Fd()), flags, 0, 0xFFFFFFFF, 0xFFFFFFFF, &ov)
	if err != nil {
		l.closeOnce()
		if err == windows.ERROR_LOCK_VIOLATION {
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
	var ov windows.Overlapped
	err := windows.UnlockFileEx(windows.Handle(l.f.Fd()), 0, 0xFFFFFFFF, 0xFFFFFFFF, &ov)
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
