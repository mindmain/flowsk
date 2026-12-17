//go:build windows

// Package volume provides Windows advisory byte-range file locking primitives
// (`LockFileEx` / `UnlockFileEx`) so SharedVolumeAdapter builds and runs
// natively with `CGO_ENABLED=0` on Windows hosts.
package volume

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// tryLockFile attempts a non-blocking exclusive Windows lock on the first byte of f.
// Returns (false, nil) when another handle already holds the lock.
func tryLockFile(f *os.File) (bool, error) {
	err := windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0,
		1,
		0,
		&windows.Overlapped{},
	)
	if err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_IO_PENDING) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// unlockFile releases the exclusive Windows byte-range lock held on f.
func unlockFile(f *os.File) error {
	return windows.UnlockFileEx(
		windows.Handle(f.Fd()),
		0,
		1,
		0,
		&windows.Overlapped{},
	)
}
