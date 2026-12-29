package filelocker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tus/tusd/v2/pkg/handler"
)

const processTestDirEnv = "TUSD_FILELOCKER_TEST_DIR"
const processTestUploads = 100

// deadPID returns the PID of a process that does not exist anymore.
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	require.NoError(t, cmd.Run())
	return cmd.Process.Pid
}

// TestFileLocker_ProcessHelper is not a test, but the body of the processes started
// by TestFileLocker_RecoverOnlyOnceAcrossProcesses. It tries to acquire every lock,
// prints the acquired ones and holds them until it is killed.
func TestFileLocker_ProcessHelper(t *testing.T) {
	dir := os.Getenv(processTestDirEnv)
	if dir == "" {
		t.Skip("only used as a subprocess")
	}

	fmt.Println("ready")
	var start int64
	_, err := fmt.Scanln(&start)
	require.NoError(t, err)

	locker := New(dir)
	locker.AcquirerPollInterval = 100 * time.Millisecond
	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, start).Add(time.Second))
	defer cancel()

	var wg sync.WaitGroup
	for i := range processTestUploads {
		// All processes try to acquire the same lock at the same time.
		time.Sleep(time.Until(time.Unix(0, start).Add(time.Duration(i) * 3 * time.Millisecond)))
		wg.Add(1)
		go func() {
			defer wg.Done()
			lock, err := locker.NewLock(strconv.Itoa(i))
			if err == nil {
				err = lock.Lock(ctx, func() {})
			}
			if err == nil {
				fmt.Println("acquired", i)
			} else if !errors.Is(err, handler.ErrLockTimeout) {
				fmt.Println("error", err)
			}
		}()
	}
	wg.Wait()
	fmt.Println("done")
	_, _ = io.Copy(io.Discard, os.Stdin)
}

// TestFileLocker_RecoverOnlyOnceAcrossProcesses lets several processes compete for
// locks that were left behind by a process with another PID.
func TestFileLocker_RecoverOnlyOnceAcrossProcesses(t *testing.T) {
	for _, name := range []string{"Marked", "OldVersion"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			skipWithoutLocalFilesystem(t, dir)

			content := fmt.Sprintf("%d\n", deadPID(t))
			if name == "Marked" {
				fsType, err := filesystemType(dir)
				require.NoError(t, err)
				content += ownerMarker(fsType)
			}
			for i := range processTestUploads {
				path := filepath.Join(dir, strconv.Itoa(i)+".lock")
				require.NoError(t, os.WriteFile(path, []byte(content), 0600))
			}

			const processes = 8
			var stdins []io.WriteCloser
			var outputs []*bufio.Scanner
			for range processes {
				cmd := exec.Command(os.Args[0], "-test.run=^TestFileLocker_ProcessHelper$")
				cmd.Env = append(os.Environ(), processTestDirEnv+"="+dir)
				stdin, err := cmd.StdinPipe()
				require.NoError(t, err)
				stdout, err := cmd.StdoutPipe()
				require.NoError(t, err)
				require.NoError(t, cmd.Start())
				t.Cleanup(func() {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				})

				output := bufio.NewScanner(stdout)
				require.True(t, output.Scan())
				require.Equal(t, "ready", output.Text())
				stdins = append(stdins, stdin)
				outputs = append(outputs, output)
			}
			start := time.Now().Add(20 * time.Millisecond).UnixNano()
			for _, stdin := range stdins {
				_, err := fmt.Fprintln(stdin, start)
				require.NoError(t, err)
			}

			// All processes keep their locks until the end of the test.
			holders := make([]int, processTestUploads)
			for _, output := range outputs {
				for output.Scan() && output.Text() != "done" {
					var i int
					_, err := fmt.Sscanf(output.Text(), "acquired %d", &i)
					require.NoError(t, err, output.Text())
					holders[i]++
				}
				require.Equal(t, "done", output.Text())
			}

			counts := map[int]int{}
			for _, n := range holders {
				counts[n]++
			}
			require.Equal(t, map[int]int{1: processTestUploads}, counts, "number of uploads by number of holders")
		})
	}
}

// TestFileLocker_KeepLiveLockWithForeignPID ensures that a lock is not taken over
// if its holder is alive, but has a PID that does not exist here, because it runs
// in another container that shares the directory.
func TestFileLocker_KeepLiveLockWithForeignPID(t *testing.T) {
	locker := New(t.TempDir())
	skipWithoutLocalFilesystem(t, locker.Path)

	lock, err := lockWithTimeout(t, locker, "one")
	require.NoError(t, err)

	// Only change the PID in the file of the held lock.
	path := filepath.Join(locker.Path, "one.lock")
	fsType, err := filesystemType(locker.Path)
	require.NoError(t, err)
	content := fmt.Sprintf("%d\n%s", deadPID(t), ownerMarker(fsType))
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))

	_, err = lockWithTimeout(t, locker, "one")
	require.Equal(t, handler.ErrLockTimeout, err)

	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, content, string(after))

	require.NoError(t, os.WriteFile(path, fmt.Appendf(nil, "%d\n%s", os.Getpid(), ownerMarker(fsType)), 0600))
	require.NoError(t, lock.Unlock())
}

// TestFileLocker_RecoverWithReusedPID ensures that a lock that was left behind is
// recovered, even if its PID now belongs to an unrelated process.
func TestFileLocker_RecoverWithReusedPID(t *testing.T) {
	locker := New(t.TempDir())
	skipWithoutLocalFilesystem(t, locker.Path)

	_, marker, _ := strings.Cut(string(heldLockContent(t, locker)), "\n")
	content := fmt.Sprintf("%d\n%s", os.Getppid(), marker)
	require.NoError(t, os.WriteFile(filepath.Join(locker.Path, "one.lock"), []byte(content), 0600))

	lock, err := lockWithTimeout(t, locker, "one")
	require.NoError(t, err)
	require.NoError(t, lock.Unlock())
}
