//go:build !windows

// Package volume provides Unix POSIX advisory file locking (`flock`) primitives
// used by SharedVolumeAdapter on Linux, macOS, and other Unix-like platforms.
package volume

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// tryLockFile attempts a non-blocking exclusive POSIX advisory lock on f.
// Returns (false, nil) when another process currently holds the lock.
func tryLockFile(f *os.File) (bool, error) {
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// unlockFile releases the POSIX advisory lock held on f.
func unlockFile(f *os.File) error {
	return unix.Flock(int(f.Fd()), unix.LOCK_UN)
}
