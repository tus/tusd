package filelocker

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/tus/lockfile"
)

// The PID in a lock file does not reliably tell whether its holder is still alive.
// In containers, tusd usually has the same PID after every start, so our own PID
// might belong to a killed predecessor. And the PID of a live tusd process in another
// container that shares the directory might not exist in ours.
//
// Therefore, the holder keeps an flock on the lock file, which the kernel releases
// when the process dies, and a marker line in the file says so. For a lock file
// without this marker (e.g. from an older tusd version), only the PID is considered.
// Older versions only read the first line.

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
func ownerMarker(fsType string) string {
	if !localFilesystems[fsType] {
		return ""
	}
	return "flock " + fsType + "\n"
}

// filesystemType returns the type of the mount that contains the directory, or an empty
// string if it is unknown. The type from statfs(2) is not sufficient, because a shared file
// system can report the type of the file system on its server.
// See proc_pid_fdinfo(5) and proc_pid_mountinfo(5) for the formats.
func filesystemType(path string) (string, error) {
	// Unlike for a normal open, we do not need the permission to read the directory.
	dir, err := os.OpenFile(path, oPath, 0)
	if err != nil {
		return "", err
	}
	defer dir.Close()

	fdinfo, err := readProc(fmt.Sprintf("/proc/self/fdinfo/%d", dir.Fd()))
	if err != nil {
		return "", err
	}
	_, rest, _ := strings.Cut(string(fdinfo), "mnt_id:")
	mountID, _, _ := strings.Cut(strings.TrimSpace(rest), "\n")
	if mountID == "" {
		return "", nil
	}

	mountinfo, err := readProc("/proc/self/mountinfo")
	if err != nil {
		return "", err
	}
	_, mount, _ := strings.Cut("\n"+string(mountinfo), "\n"+mountID+" ")
	mount, _, _ = strings.Cut(mount, "\n")
	_, source, _ := strings.Cut(mount, " - ")
	fsType, _, _ := strings.Cut(source, " ")
	return fsType, nil
}

// oPath is O_PATH from open(2), which the syscall package does not define.
const oPath = 0x200000

// readProc returns nothing if the file is not available at all. Other errors can be
// temporary, e.g. too many open files, and must not weaken a lock.
func readProc(path string) ([]byte, error) {
	content, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
		return nil, nil
	}
	return content, err
}

// tryLock tries to acquire the lock file at path. It returns lockfile.ErrBusy if it is
// held and lockfile.ErrNotExist if another attempt might succeed right away. The
// returned file has to be closed once the lock file is removed. It is nil if flocks are
// not reliable here, in which case only the PID protects the lock.
func tryLock(path string) (*os.File, error) {
	fsType, err := filesystemType(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	if fsType != "" && !localFilesystems[fsType] {
		return nil, tryLockByPID(path)
	}

	marker := ownerMarker(fsType)
	for {
		file, err := createLock(path, marker)
		if !errors.Is(err, fs.ErrExist) {
			return file, err
		}
		if err := removeStaleLock(path, marker); err != nil {
			return nil, err
		}
	}
}

// tryLockByPID leaves marked locks alone, because their holder accesses the directory
// through another file system, so its PID might only exist in its container.
//
// TryLock can still remove a lock that somebody else acquires at the same moment, whether it
// is marked or not. This has always been the case here and cannot be solved without a
// reliable flock.
func tryLockByPID(path string) error {
	content, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if _, marker, _ := strings.Cut(string(content), "\n"); marker != "" {
		return lockfile.ErrBusy
	}
	return lockfile.Lockfile(path).TryLock()
}

// createLock creates the lock file at path, unless it exists already. The file has its
// content and, if possible, its flock from the moment it is visible to others.
func createLock(path string, marker string) (*os.File, error) {
	file, err := os.CreateTemp(filepath.Dir(path), ".tusd-lock-")
	if err != nil {
		return nil, err
	}
	defer os.Remove(file.Name())

	if marker != "" {
		err = flock(file)
		if errors.Is(err, errors.ErrUnsupported) {
			marker, err = "", nil
		}
	}
	if err == nil {
		_, err = fmt.Fprintf(file, "%d\n%s", os.Getpid(), marker)
	}
	if err == nil {
		err = os.Link(file.Name(), path)
	}
	if err != nil || marker == "" {
		file.Close()
		return nil, err
	}
	return file, nil
}

// removeStaleLock removes the lock file at path if its holder is dead. Otherwise, it
// returns the same errors as tryLock.
//
// Only the owner of the flock may remove the file, even if the PID decides whether the
// holder is dead. Without this rule, somebody who saw a stale file could remove the lock
// that somebody else has acquired in the meantime. This can only still happen if flocks
// do not work at all.
func removeStaleLock(path string, ownMarker string) error {
	// If the file system is unknown, it might be NFS, where an exclusive flock needs a file
	// that is open for writing.
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, fs.ErrPermission) {
		file, err = os.Open(path)
	}
	if err != nil {
		return retryIfNotExist(err)
	}
	defer file.Close()

	flockErr := flock(file)
	if errors.Is(flockErr, syscall.EWOULDBLOCK) {
		return lockfile.ErrBusy
	}
	if flockErr != nil && !errors.Is(flockErr, errors.ErrUnsupported) {
		return flockErr
	}

	content, err := io.ReadAll(file)
	if err != nil {
		return err
	}
	_, marker, _ := strings.Cut(string(content), "\n")
	if marker == "" {
		// The holder has no flock, so we have to rely on the PID.
		_, err := lockfile.Lockfile(path).GetOwner()
		if err == nil {
			return lockfile.ErrBusy
		}
		if err != lockfile.ErrDeadOwner && err != lockfile.ErrInvalidPid {
			return retryIfNotExist(err)
		}
	} else if flockErr != nil || marker != ownMarker {
		// We might not see the holder's flock, and its PID might only exist in its
		// container.
		return lockfile.ErrBusy
	}

	// Holders remove the lock file before releasing the flock, so if it is still there, it
	// has not been released or replaced in the meantime. Holders without an flock can release
	// it at any time, so this has to be the last check.
	opened, err := file.Stat()
	if err != nil {
		return err
	}
	current, err := os.Lstat(path)
	if err != nil {
		return retryIfNotExist(err)
	}
	if !os.SameFile(opened, current) {
		return lockfile.ErrNotExist
	}

	return retryIfNotExist(os.Remove(path))
}

func retryIfNotExist(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return lockfile.ErrNotExist
	}
	return err
}

func flock(file *os.File) error {
	return syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}
