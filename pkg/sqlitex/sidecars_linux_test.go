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

// heldBy reports whether holders includes the current process with a deleted WAL or SHM target.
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
		t.Fatalf("DeletedSidecarHolders = (%v, %v); expected current process", holders, err)
	}
	own, err := OwnDeletedSidecars(path)
	if err != nil || !heldBy(own) || len(own) > len(holders) {
		t.Errorf("OwnDeletedSidecars = (%v, %v); expected current process only", own, err)
	}
	var held *HeldGeneration
	if err := RefuseDeletedGeneration(path); !errors.As(err, &held) || held.Path != path || !heldBy(held.Holders) ||
		!strings.Contains(err.Error(), strconv.Itoa(os.Getpid())) {
		t.Errorf("RefuseDeletedGeneration = %v; expected *HeldGeneration naming current process", err)
	}
	if now, ok := IdentityAt(path + "-wal"); ok && now == before {
		t.Errorf("unlinked WAL %v reappeared at path", before)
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
		t.Fatalf("DeletedSidecarHolders via %s = (%v, %v); expected current process", alias, holders, err)
	}
	if err := RefuseDeletedGeneration(path); !errors.As(err, new(*HeldGeneration)) {
		t.Errorf("RefuseDeletedGeneration via symlinked dir = %v; expected *HeldGeneration", err)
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
		t.Fatalf("PRAGMA journal_mode=WAL on %s = %q (err=%v)", path, mode, err)
	}
	walExec(t, conn, "CREATE TABLE rows (n INTEGER)")
	walExec(t, conn, "INSERT INTO rows VALUES (1)")
	// Check both resolved and configured WAL paths since SQLite sidecar placement depends on symlink resolution.
	log := target + "-wal"
	if !walExists(log) {
		log = path + "-wal"
	}
	if err := os.Remove(log); err != nil {
		t.Fatalf("failed to remove %s: %v", log, err)
	}
	if holders, err := DeletedSidecarHolders(path); err != nil || !heldBy(holders) {
		t.Errorf("DeletedSidecarHolders after removing %s = (%v, %v); expected current process", log, holders, err)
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
	// Replacing path-wal changes the path's identity while the old unlinked inode retains a hard link.
	makeFile(t, path+"-wal", "a newer generation", 0o600)
	holders, err := DeletedSidecarHolders(path)
	found := false
	for _, holder := range holders {
		found = found || holder.PID == os.Getpid() && strings.HasSuffix(strings.TrimSuffix(holder.Target, deletedMark), "-wal")
	}
	if err != nil || !found {
		t.Errorf("DeletedSidecarHolders with remaining hard link = (%v, %v); expected old WAL", holders, err)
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
	// OpenZFS may mark live open files as " (deleted)"; matching identity must not be treated as a deleted generation.
	if sidecarLinkGone(link, watched) {
		t.Errorf("sidecarLinkGone(%s, %s) = true; expected false for matching identity", link, watched)
	}
	// A descriptor closed concurrently does not keep an unlinked generation alive.
	if sidecarLinkGone("/proc/self/fd/"+strconv.Itoa(1<<30), watched) {
		t.Error("sidecarLinkGone returned true for closed descriptor")
	}
	other := filepath.Join(dir, "other")
	makeFile(t, other, "another file", 0o600)
	held, err := os.Open(other)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if !sidecarLinkGone("/proc/self/fd/"+strconv.Itoa(int(held.Fd())), watched) {
		t.Errorf("sidecarLinkGone returned false for different identity than %s", watched)
	}
	if !sidecarLinkGone(link, filepath.Join(dir, "missing-wal")) {
		t.Error("sidecarLinkGone returned false when watched path is missing")
	}
}

func TestCountHoldersOnLinuxCountsDistinctProcesses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	_, release := walDatabase(t, path)
	defer release()
	first, ok := CountHolders(path)
	if !ok || first < 1 {
		t.Fatalf("CountHolders = (%d, %v); expected >= 1, true", first, ok)
	}
	again, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if second, ok := CountHolders(path); !ok || second != first {
		t.Errorf("CountHolders after second open in same process = (%d, %v); expected (%d, true)", second, ok, first)
	}
	if n, ok := CountHolders(filepath.Join(t.TempDir(), "absent.db")); !ok || n != 0 {
		t.Errorf("CountHolders(missing) = (%d, %v); expected (0, true)", n, ok)
	}
}
