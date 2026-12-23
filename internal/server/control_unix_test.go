//go:build unix

package server

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// shortRoot returns a new private folder with a short path, which the test points XDG_RUNTIME_DIR at so the fallback folders of its
// control channels are made there, and which is gone when the test ends.
func shortRoot(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("", "ibs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Errorf("the test folder %s could not be removed: %v", root, err)
		}
	})
	t.Setenv("XDG_RUNTIME_DIR", root)
	return root
}

// longFolder returns a new settings folder whose own path is too long for a socket, so its control channel binds a fallback socket.
func longFolder(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), strings.Repeat("a", 60), strings.Repeat("b", 60))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if len(controlPath(dir)) <= socketPathMost {
		t.Fatalf("the settings folder %s fits a socket path, want one that does not", dir)
	}
	return dir
}

// silent serves a control connection by answering nothing.
func silent(io.ReadWriter, func(time.Time), func() Peer) bool { return false }

// left returns the names root holds.
func left(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// TestAStoppedControlChannelLeavesNothing verifies that a control channel whose socket lives in a fallback folder makes the folder, the
// pointer in the settings folder and the folder's owner lock, that a sweep leaves the folder of a channel that is open, and that
// stopping the channel removes the socket, the pointer, the lock files and the folder, so the temporary folder holds nothing of it.
func TestAStoppedControlChannelLeavesNothing(t *testing.T) {
	root := shortRoot(t)
	dir := longFolder(t)
	stop, err := listenControl(t.Context(), dir, silent)
	if err != nil {
		t.Fatalf("listenControl failed: %v", err)
	}
	folder := filepath.Join(root, FallbackPrefix+controlName(dir))
	socket := filepath.Join(folder, FallbackSocket)
	if named, err := os.ReadFile(controlPointer(dir)); err != nil || strings.TrimSpace(string(named)) != socket {
		t.Errorf("the pointer names %q (%v), want %s", named, err, socket)
	}
	if record, err := os.ReadFile(filepath.Join(folder, fallbackSettings)); err != nil || string(record) != dir {
		t.Errorf("the fallback folder names the settings folder %q (%v), want %s", record, err, dir)
	}
	if release, held, err := fsx.TryLock(filepath.Join(folder, fallbackOwner)); err != nil || held {
		if held {
			release()
		}
		t.Errorf("the owner lock of an open channel could be taken (%v), want it held", err)
	}
	sweepFallbacks(root)
	if !answers(socket) {
		t.Fatal("a sweep removed the fallback folder of an open control channel")
	}
	stop()
	if names := left(t, root); len(names) > 0 {
		t.Errorf("the stopped control channel left %v in %s", names, root)
	}
	if _, err := os.Lstat(controlPointer(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the stopped control channel left its pointer: %v", err)
	}
}

// TestAFailedStartLeavesNothing verifies that a control channel that cannot open removes what it made: one whose pointer cannot be
// written leaves no fallback folder, and one that finds another channel open on the same settings folder leaves that channel's folder
// serving, which goes once that channel stops.
func TestAFailedStartLeavesNothing(t *testing.T) {
	root := shortRoot(t)
	dir := longFolder(t)
	first, err := listenControl(t.Context(), dir, silent)
	if err != nil {
		t.Fatalf("listenControl failed: %v", err)
	}
	if _, err := listenControl(t.Context(), dir, silent); !errors.Is(err, ErrControlConflict) {
		t.Errorf("a second control channel on the same settings folder = %v, want ErrControlConflict", err)
	}
	if !answers(filepath.Join(root, FallbackPrefix+controlName(dir), FallbackSocket)) {
		t.Error("a start that found the channel open removed that channel's socket")
	}
	first()
	if names := left(t, root); len(names) > 0 {
		t.Errorf("the channels left %v in %s", names, root)
	}

	if os.Geteuid() == 0 {
		// The system lets root write into a folder whose mode forbids it, so the pointer cannot be made to fail.
		return
	}
	locked := longFolder(t)
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) })
	if stop, err := listenControl(t.Context(), locked, silent); err == nil {
		stop()
		t.Fatal("listenControl opened a channel whose pointer it could not write")
	}
	if names := left(t, root); len(names) > 0 {
		t.Errorf("a start that could not write its pointer left %v in %s", names, root)
	}
}

// TestTheNextStartSweepsWhatNoLivingProcessServes verifies that the first control channel a process opens removes the fallback folders
// no living process serves: one whose process ended and left its stale socket, record and the pointer in its settings folder, one that
// an icebath from before owner locks left holding only its bind lock, and one inside a folder MkdirTemp made, which goes too. It leaves
// a folder whose owner lock a living process holds, one where an older icebath answers on the socket, one that holds a file no fallback
// folder holds, and folders that only start with the same prefix.
func TestTheNextStartSweepsWhatNoLivingProcessServes(t *testing.T) {
	root := shortRoot(t)
	made := func(name string, files ...string) string {
		t.Helper()
		folder := filepath.Join(root, name)
		if err := os.MkdirAll(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			if err := os.WriteFile(filepath.Join(folder, file), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return folder
	}
	stale := func(path string) {
		t.Helper()
		listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		listener.SetUnlinkOnClose(false)
		listener.Close()
	}

	settings := t.TempDir()
	dead := made(FallbackPrefix+"00000000000000d1", fallbackBinding, fallbackOwner)
	deadSocket := filepath.Join(dead, FallbackSocket)
	stale(deadSocket)
	if err := os.WriteFile(filepath.Join(dead, fallbackSettings), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(controlPointer(settings), []byte(deadSocket), 0o600); err != nil {
		t.Fatal(err)
	}
	older := made(FallbackPrefix+"00000000000000d2", fallbackBinding)
	container := made(FallbackPrefix + "123456")
	inside := made(filepath.Join(filepath.Base(container), FallbackPrefix+"00000000000000d3"), fallbackBinding, fallbackOwner)

	living := made(FallbackPrefix+"00000000000000a1", fallbackBinding)
	release, err := fsx.Lock(t.Context(), filepath.Join(living, fallbackOwner), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	answering := made(FallbackPrefix+"00000000000000a2", fallbackBinding)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(answering, FallbackSocket), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	foreign := made(FallbackPrefix+"00000000000000a3", fallbackBinding, "notes")
	unrelated := made(FallbackPrefix+"test-1", fallbackBinding)

	// The next start of a control channel in this process sweeps, as the first one of a process does.
	sweeping = sync.Once{}
	stop, err := listenControl(t.Context(), longFolder(t), silent)
	if err != nil {
		t.Fatalf("listenControl failed: %v", err)
	}
	stop()

	for _, gone := range []string{dead, older, inside, container} {
		if _, err := os.Lstat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the sweep left %s (%v), which no living process serves", gone, err)
		}
	}
	if _, err := os.Lstat(controlPointer(settings)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the sweep left the pointer to a socket nobody serves: %v", err)
	}
	for _, kept := range []string{living, answering, foreign, unrelated} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("the sweep removed %s: %v", kept, err)
		}
	}
	if names := left(t, root); !slices.Equal(names, []string{filepath.Base(living), filepath.Base(answering), filepath.Base(foreign),
		filepath.Base(unrelated)}) {
		t.Errorf("after the sweep %s holds %v, want only the folders a living process serves and those that are not fallback folders",
			root, names)
	}
}
