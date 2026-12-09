//go:build linux

package sqlitex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// heldBy reports whether the holders name this process with a removed log or shared memory file, the way /proc reports one
func heldBy(holders []SidecarHolder) bool {
	for _, holder := range holders {
		name := strings.TrimSuffix(holder.Target, deletedMark)
		if holder.PID == os.Getpid() && strings.HasSuffix(holder.Target, deletedMark) &&
			(strings.HasSuffix(name, "-wal") || strings.HasSuffix(name, "-shm")) {
			return true
		}
	}
	return false
}

func TestDeletedSidecarHoldersFindsThisProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	conn, release := walDatabase(t, path)
	defer release()
	walExec(t, conn, "INSERT INTO rows VALUES (2)")
	before, _ := IdentityAt(path + "-wal")
	loseLogs(t, path)
	holders, err := DeletedSidecarHolders(path)
	if err != nil || !heldBy(holders) {
		t.Fatalf("DeletedSidecarHolders returned %v and %v after the log was removed, and this process was expected", holders, err)
	}
	own, err := OwnDeletedSidecars(path)
	if err != nil || !heldBy(own) || len(own) > len(holders) {
		t.Errorf("OwnDeletedSidecars returned %v and %v, and this process alone was expected", own, err)
	}
	var held *HeldGeneration
	if err := RefuseDeletedGeneration(path); !errors.As(err, &held) || held.Path != path || !heldBy(held.Holders) ||
		!strings.Contains(err.Error(), strconv.Itoa(os.Getpid())) {
		t.Errorf("RefuseDeletedGeneration returned %v, and a *HeldGeneration naming this process was expected", err)
	}
	if now, ok := IdentityAt(path + "-wal"); ok && now == before {
		t.Errorf("The removed log %v is back at its path", before)
	}
}

func TestDeletedSidecarHoldersThroughALinkedFolder(t *testing.T) {
	folder := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(folder, alias); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(alias, "state.db")
	conn, release := walDatabase(t, path)
	defer release()
	walExec(t, conn, "INSERT INTO rows VALUES (2)")
	loseLogs(t, path)
	holders, err := DeletedSidecarHolders(path)
	if err != nil || !heldBy(holders) {
		t.Fatalf("DeletedSidecarHolders returned %v and %v through the linked folder %s, and this process was expected", holders, err, alias)
	}
	if err := RefuseDeletedGeneration(path); !errors.As(err, new(*HeldGeneration)) {
		t.Errorf("RefuseDeletedGeneration returned %v through the linked folder, and a *HeldGeneration was expected", err)
	}
}

func TestDeletedSidecarHoldersWhenTheDatabaseIsALink(t *testing.T) {
	target := filepath.Join(t.TempDir(), "x.db")
	path := filepath.Join(t.TempDir(), "state.db")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	conn, release := walConnect(t, path, "_pragma=busy_timeout(0)")
	defer release()
	var mode string
	if err := conn.QueryRowContext(context.Background(), "PRAGMA journal_mode=WAL").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("Switching %s to a write-ahead log gave mode %q and error %v", path, mode, err)
	}
	walExec(t, conn, "CREATE TABLE rows (n INTEGER)")
	walExec(t, conn, "INSERT INTO rows VALUES (1)")
	// SQLite names the log after the database path it opened, and the scan watches the spelling with every link followed as well as the
	// one given, so either place works
	log := target + "-wal"
	if !walExists(log) {
		log = path + "-wal"
	}
	if err := os.Remove(log); err != nil {
		t.Fatalf("Removing %s failed: %v", log, err)
	}
	if holders, err := DeletedSidecarHolders(path); err != nil || !heldBy(holders) {
		t.Errorf("DeletedSidecarHolders returned %v and %v after %s was removed, and this process was expected", holders, err, log)
	}
}

func TestDeletedSidecarHoldersCountsAKeptHardLink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	conn, release := walDatabase(t, path)
	defer release()
	walExec(t, conn, "INSERT INTO rows VALUES (2)")
	backup := filepath.Join(dir, "backup-wal")
	if err := os.Link(path+"-wal", backup); err != nil {
		t.Fatal(err)
	}
	loseLogs(t, path)
	// A newer file at the path gives the watched name another identity, while the old log keeps a link and so a link count above zero
	makeFile(t, path+"-wal", "a newer generation", 0o600)
	holders, err := DeletedSidecarHolders(path)
	found := false
	for _, holder := range holders {
		found = found || holder.PID == os.Getpid() && strings.HasSuffix(strings.TrimSuffix(holder.Target, deletedMark), "-wal")
	}
	if err != nil || !found {
		t.Errorf("DeletedSidecarHolders returned %v and %v while a hard link keeps the old log, and the old log was expected", holders, err)
	}
}

func TestSidecarLinkGoneJudgesByIdentity(t *testing.T) {
	dir := t.TempDir()
	watched := filepath.Join(dir, "state.db-wal")
	makeFile(t, watched, "current generation", 0o600)
	live, err := os.Open(watched)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	link := "/proc/self/fd/" + strconv.Itoa(int(live.Fd()))
	// OpenZFS can mark an open file " (deleted)" while the path still names it: the identity matches, so it holds no removed generation
	if sidecarLinkGone(link, watched) {
		t.Errorf("sidecarLinkGone counted %s, which is the file at %s, as a removed generation", link, watched)
	}
	// A descriptor that closed after the scan read the folder keeps nothing alive
	if sidecarLinkGone("/proc/self/fd/"+strconv.Itoa(1<<30), watched) {
		t.Error("sidecarLinkGone counted a closed descriptor as a holder")
	}
	other := filepath.Join(dir, "other")
	makeFile(t, other, "another file", 0o600)
	held, err := os.Open(other)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if !sidecarLinkGone("/proc/self/fd/"+strconv.Itoa(int(held.Fd())), watched) {
		t.Errorf("sidecarLinkGone did not count a file with another identity than %s", watched)
	}
	if !sidecarLinkGone(link, filepath.Join(dir, "missing-wal")) {
		t.Error("sidecarLinkGone did not count a file whose watched path holds nothing")
	}
}

func TestCountHoldersOnLinuxCountsDistinctProcesses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	_, release := walDatabase(t, path)
	defer release()
	first, ok := CountHolders(path)
	if !ok || first < 1 {
		t.Fatalf("CountHolders returned %d, %v with the database open, and at least 1 was expected", first, ok)
	}
	again, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if second, ok := CountHolders(path); !ok || second != first {
		t.Errorf("CountHolders returned %d, %v after a second descriptor in this process, and %d was expected", second, ok, first)
	}
	if n, ok := CountHolders(filepath.Join(t.TempDir(), "absent.db")); !ok || n != 0 {
		t.Errorf("CountHolders returned %d, %v for a missing file, and 0, true was expected", n, ok)
	}
}
