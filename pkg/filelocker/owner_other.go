//go:build !linux

package filelocker

import (
	"os"

	"github.com/tus/lockfile"
)

// tryLock only relies on the PID in the lock file, so a lock with our own PID is always
// considered held. On Linux, where containers cause processes to have the same PID after
// every start, an flock is used in addition. See owner_linux.go for details.
func tryLock(path string) (*os.File, error) {
	return nil, lockfile.Lockfile(path).TryLock()
}
