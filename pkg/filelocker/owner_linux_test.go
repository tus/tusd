package filelocker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/tus/tusd/v2/pkg/handler"
)

// heldLockContent returns what a lock file contains while its lock is held.
// Writing it to another file gives the state that a killed process leaves on
// disk if the current process was started with the same PID, as in a container.
func heldLockContent(t *testing.T, locker FileLocker) []byte {
	t.Helper()
	a := assert.New(t)

	lock, err := locker.NewLock("template")
	a.NoError(err)
	a.NoError(lock.Lock(context.Background(), func() {}))

	content, err := os.ReadFile(filepath.Join(locker.Path, "template.lock"))
	a.NoError(err)
	a.NoError(lock.Unlock())

	return content
}

func tryLock(t *testing.T, locker FileLocker, id string) (handler.Lock, error) {
	t.Helper()

	lock, err := locker.NewLock(id)
	assert.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	return lock, lock.Lock(ctx, func() {})
}

func skipWithoutLocalFilesystem(t *testing.T, dir string) {
	t.Helper()

	file, err := os.Open(dir)
	assert.NoError(t, err)
	defer file.Close()
	if ownerMarker(file) == "" {
		t.Skip("temporary directory is not on a known local file system")
	}
}

func TestFilesystemType(t *testing.T) {
	for path, expected := range map[string]string{
		"/proc/self/mountinfo": "proc",
		"/sys/kernel":          "sysfs",
	} {
		file, err := os.Open(path)
		if err != nil {
			t.Skip(err)
		}
		assert.Equal(t, expected, filesystemType(file))
		assert.Empty(t, ownerMarker(file))
		assert.NoError(t, file.Close())
	}
}

func TestFileLocker_RecoverAfterRestartWithSamePID(t *testing.T) {
	a := assert.New(t)
	locker := New(t.TempDir())
	skipWithoutLocalFilesystem(t, locker.Path)

	path := filepath.Join(locker.Path, "one.lock")
	a.NoError(os.WriteFile(path, heldLockContent(t, locker), 0600))

	lock, err := tryLock(t, locker, "one")
	if !a.NoError(err) {
		return
	}

	// The recovered lock must be exclusive as well.
	_, err = tryLock(t, locker, "one")
	a.Equal(handler.ErrLockTimeout, err)

	a.NoError(lock.Unlock())
	_, err = os.Stat(path)
	a.ErrorIs(err, os.ErrNotExist)
}

// TestFileLocker_KeepUnprovenLock ensures that a lock with our PID is only
// taken over if it is certain that its holder is gone.
func TestFileLocker_KeepUnprovenLock(t *testing.T) {
	pid := os.Getpid()

	for name, content := range map[string]string{
		// Might be held by an older tusd version in another container.
		"OldVersion": fmt.Sprintf("%d\n", pid),
		// The holder was interrupted while writing.
		"IncompleteMarker": fmt.Sprintf("%d\nflock", pid),
		// The holder sees the directory through a different file system.
		"OtherFilesystem": fmt.Sprintf("%d\nflock 6969\n", pid),
	} {
		t.Run(name, func(t *testing.T) {
			a := assert.New(t)
			locker := New(t.TempDir())
			path := filepath.Join(locker.Path, "one.lock")
			a.NoError(os.WriteFile(path, []byte(content), 0600))

			_, err := tryLock(t, locker, "one")
			a.Equal(handler.ErrLockTimeout, err)

			after, err := os.ReadFile(path)
			a.NoError(err)
			a.Equal(content, string(after))
		})
	}
}

// TestFileLocker_LockTwice ensures that a failed attempt to lock an already held
// lock again does not give up the ownership.
func TestFileLocker_LockTwice(t *testing.T) {
	a := assert.New(t)
	locker := New(t.TempDir())
	skipWithoutLocalFilesystem(t, locker.Path)

	lock, err := tryLock(t, locker, "one")
	a.NoError(err)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	a.Equal(handler.ErrLockTimeout, lock.Lock(ctx, func() {}))

	a.NotNil(lock.(*fileUploadLock).owner)
	a.NoError(lock.Unlock())
}

// TestFileLocker_RecoverOnlyOnce lets many lockers, which share nothing but the
// directory, compete for a lock that was left behind.
func TestFileLocker_RecoverOnlyOnce(t *testing.T) {
	locker := New(t.TempDir())
	skipWithoutLocalFilesystem(t, locker.Path)

	content := heldLockContent(t, locker)
	for i := range 50 {
		id := fmt.Sprintf("upload-%d", i)
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			a := assert.New(t)
			a.NoError(os.WriteFile(filepath.Join(locker.Path, id+".lock"), content, 0600))

			const lockers = 8
			results := make(chan error, lockers)
			for range lockers {
				go func() {
					lock, err := tryLock(t, locker, id)
					if err == nil {
						// Hold the lock until all lockers are done.
						t.Cleanup(func() { a.NoError(lock.Unlock()) })
					}
					results <- err
				}()
			}

			acquired := 0
			for range lockers {
				if err := <-results; err == nil {
					acquired++
				} else {
					a.Equal(handler.ErrLockTimeout, err)
				}
			}
			a.Equal(1, acquired)
		})
	}
}
