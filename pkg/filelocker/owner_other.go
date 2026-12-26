//go:build !linux

package filelocker

import "os"

// Locks with our own PID are only recovered on Linux, where containers cause
// processes to have the same PID after every start. Elsewhere, they are always
// considered held. See owner_linux.go for details.

func markOwner(path string) *os.File { return nil }

func recoverLock(path string) *os.File { return nil }
