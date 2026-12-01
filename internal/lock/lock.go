// Package lock serializes castra runs on one workspace with an advisory
// file lock (flock), so two `castra up` on the same folder never race. Linux
// and macOS both have flock; castra runs nowhere else.
package lock

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// Lock is a held exclusive lock on a file.
type Lock struct {
	f *os.File
}

// ErrBusy means another holds the lock, from TryAcquire.
var ErrBusy = errors.New("held by another castra run")

// Acquire opens path (creating it if needed) and waits for an exclusive lock
// on it. The lock is released by Release, or by the process ending.
func Acquire(path string) (*Lock, error) {
	return acquire(path, syscall.LOCK_EX)
}

// TryAcquire is Acquire without the wait: when another holds the lock it
// returns ErrBusy at once.
func TryAcquire(path string) (*Lock, error) {
	return acquire(path, syscall.LOCK_EX|syscall.LOCK_NB)
}

func acquire(path string, how int) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return &Lock{f: f}, nil
}

// Release gives the lock up. Closing the descriptor releases it.
func (l *Lock) Release() error {
	return l.f.Close()
}
