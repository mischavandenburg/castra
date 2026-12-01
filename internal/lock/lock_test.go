package lock

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// TestSecondHolderWaits takes the lock twice on separate descriptors, as two
// castra processes would: the second Acquire must block until the first
// Release, and then succeed.
func TestSecondHolderWaits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "demo.lock")
	first, err := Acquire(path)
	if err != nil {
		t.Fatal(err)
	}

	got := make(chan error, 1)
	go func() {
		second, err := Acquire(path)
		if err == nil {
			_ = second.Release()
		}
		got <- err
	}()

	select {
	case err := <-got:
		t.Fatalf("second holder got the lock while the first held it (err %v)", err)
	case <-time.After(200 * time.Millisecond):
	}

	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("second holder failed after the release: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second holder still waiting after the first released")
	}
}

// TestTryAcquireDoesNotWait: while one holder has the lock, TryAcquire
// returns ErrBusy at once instead of waiting, and gets the lock after the
// release.
func TestTryAcquireDoesNotWait(t *testing.T) {
	path := filepath.Join(t.TempDir(), "demo.lock")
	first, err := Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() {
		_, err := TryAcquire(path)
		got <- err
	}()
	select {
	case err := <-got:
		if !errors.Is(err, ErrBusy) {
			t.Fatalf("TryAcquire on a held lock = %v, want ErrBusy", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("TryAcquire waited for a held lock")
	}
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	second, err := TryAcquire(path)
	if err != nil {
		t.Fatalf("TryAcquire after the release: %v", err)
	}
	_ = second.Release()
}

func TestAcquireCreatesTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new.lock")
	l, err := Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	if _, err := Acquire(filepath.Join(t.TempDir(), "missing-dir", "x.lock")); err == nil {
		t.Fatal("a lock in a missing directory should fail")
	}
}
