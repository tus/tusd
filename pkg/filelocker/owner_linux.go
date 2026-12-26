package filelocker

import (
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
)

// The PID in a lock file does not tell whether its holder is still alive if the
// PID is our own. In containers, tusd usually has the same PID after every start,
// so the lock might have been left behind by a killed predecessor. But it might
// also be held by a tusd process in another container that shares the directory.
//
// To tell these cases apart, the holder keeps an flock on the lock file, which
// the kernel releases when the process dies, and then adds a marker line saying
// so. A lock file without this marker (e.g. from an older tusd version) proves
// nothing and is considered held. Older versions only read the first line.

// localFilesystems contains the types of file systems that are only used by one
// kernel at a time, so that an flock is seen by everybody who can access the file.
// Network and shared file systems (e.g. NFS, SMB, FUSE, 9P, virtiofs) must not be
// added, because their flocks may be invisible to other hosts or mounts.
var localFilesystems = map[string]bool{
	"ext2":    true,
	"ext3":    true,
	"ext4":    true,
	"xfs":     true,
	"btrfs":   true,
	"f2fs":    true,
	"zfs":     true,
	"tmpfs":   true,
	"overlay": true,
}

// ownerMarker returns the line that marks a lock file as protected by an flock,
// or an empty string if an flock is not reliable on its file system. It includes
// the file system, so that a holder and an acquirer who access the directory
// through different ones do not trust each other's flock.
func ownerMarker(file *os.File) string {
	fsType := filesystemType(file)
	if !localFilesystems[fsType] {
		return ""
	}
	return "flock " + fsType + "\n"
}

// filesystemType returns the type of the mount that the file was opened through, or
// an empty string if it is unknown. The type from statfs(2) is not sufficient, because
// a shared file system can report the type of the file system on its server.
// See proc_pid_fdinfo(5) and proc_pid_mountinfo(5) for the formats.
func filesystemType(file *os.File) string {
	fdinfo, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", file.Fd()))
	if err != nil {
		return ""
	}
	_, rest, _ := strings.Cut(string(fdinfo), "mnt_id:")
	mountID, _, _ := strings.Cut(strings.TrimSpace(rest), "\n")
	if mountID == "" {
		return ""
	}

	mountinfo, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(mountinfo), "\n") {
		if strings.HasPrefix(line, mountID+" ") {
			_, source, _ := strings.Cut(line, " - ")
			fsType, _, _ := strings.Cut(source, " ")
			return fsType
		}
	}
	return ""
}

// markOwner must be called after acquiring the lock. The returned file has to be
// closed once the lock file is removed. It is nil if the lock cannot be marked, in
// which case the lock is still valid, but cannot be recovered by recoverLock.
func markOwner(path string) *os.File {
	return openOwned(path, func(file *os.File) bool {
		marker := ownerMarker(file)
		if marker == "" || !hasContent(file, pidLine()) || !flock(file, path) {
			return false
		}
		// Keep the flock even if this fails, because the marker might have been
		// written nonetheless. If it is incomplete, nobody recovers the lock.
		_, _ = file.WriteString(marker)
		return true
	})
}

// recoverLock takes over a lock with our own PID if its holder is certainly dead.
// It returns nil if the lock is or might be held. Otherwise, the lock is acquired
// and the returned file must be treated like the one from markOwner.
func recoverLock(path string) *os.File {
	return openOwned(path, func(file *os.File) bool {
		marker := ownerMarker(file)
		// The marker is checked before trying the flock, so we never get in the way
		// of a holder that is about to call markOwner.
		return marker != "" && hasContent(file, pidLine()+marker) && flock(file, path)
	})
}

func openOwned(path string, claim func(file *os.File) bool) *os.File {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0)
	if err != nil {
		return nil
	}
	if !claim(file) {
		file.Close()
		return nil
	}
	return file
}

// flock tries to lock the file and ensures that it is still the one at path. Holders
// remove the lock file before releasing the flock, so if it is still there, it has
// not been released in the meantime.
func flock(file *os.File, path string) bool {
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return false
	}

	opened, err := file.Stat()
	if err != nil {
		return false
	}
	current, err := os.Lstat(path)
	return err == nil && os.SameFile(opened, current)
}

func hasContent(file *os.File, expected string) bool {
	content, err := io.ReadAll(io.NewSectionReader(file, 0, int64(len(expected))+1))
	return err == nil && string(content) == expected
}

func pidLine() string {
	return fmt.Sprintf("%d\n", os.Getpid())
}
