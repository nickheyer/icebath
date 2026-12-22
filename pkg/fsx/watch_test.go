package fsx

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ownProofs lists the self-test folders in the temporary folder that this process made.
func ownProofs(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var own []string
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), proofPrefix) {
			continue
		}
		dir := filepath.Join(os.TempDir(), entry.Name())
		if owner, ok := proofOwnerOf(dir); ok && owner.PID == os.Getpid() {
			own = append(own, dir)
		}
	}
	return own
}

// proofFolder makes a self-test folder in the temporary folder, with owner written as its owner Record unless owner is nil.
func proofFolder(t *testing.T, owner *Record) string {
	t.Helper()
	dir, err := os.MkdirTemp("", proofPrefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if owner != nil {
		data, err := json.Marshal(owner)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, proofOwner), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestClosingTheLastWatchEndsItsSelfTest verifies the self-test goes on while a watch is open, and that closing the last one ends it
// and leaves no folder of this process behind.
func TestClosingTheLastWatchEndsItsSelfTest(t *testing.T) {
	first, second := NewWatch(t.TempDir()), NewNameWatch(t.TempDir())
	first.Trusted()
	first.Close()
	watchProof.mu.Lock()
	going, open := watchProof.proving || watchProof.settled, watchProof.open
	watchProof.mu.Unlock()
	if !going || open != 1 {
		t.Fatalf("with one watch open the self-test runs or ran: %v, open watches %d, want 1", going, open)
	}
	second.Close()
	second.Close()
	watchProof.mu.Lock()
	proving, open := watchProof.proving, watchProof.open
	watchProof.mu.Unlock()
	if proving || open != 0 {
		t.Fatalf("after the last watch closed the self-test runs: %v, open watches %d, want 0", proving, open)
	}
	if left := ownProofs(t); len(left) != 0 {
		t.Fatalf("closing every watch left the self-test folders %v", left)
	}
	closed := NewWatch(t.TempDir())
	closed.Close()
	if closed.Trusted() {
		t.Fatal("a closed watch is trusted")
	}
	watchProof.mu.Lock()
	proving = watchProof.proving
	watchProof.mu.Unlock()
	if proving {
		t.Fatal("Trusted on a closed watch started a self-test no open watch would end")
	}
}

// TestASweepRemovesWhatAnEndedProcessLeft verifies a self-test folder whose owner ended goes at once, one with no owner goes once it
// is stale, and one whose owner runs, or with no owner and fresh, stays.
func TestASweepRemovesWhatAnEndedProcessLeft(t *testing.T) {
	own := ownRecord()
	if own.Ticks == nil {
		t.Fatal("this system gives no start time for this process, so no owner of a self-test folder can be judged")
	}
	// The same PID with another start time is a process that ended and whose PID was given to this one.
	other := *own.Ticks + 1
	ended := proofFolder(t, &Record{PID: own.PID, Namespace: own.Namespace, Ticks: &other})
	running := proofFolder(t, &own)
	fresh := proofFolder(t, nil)
	stale := proofFolder(t, nil)
	long := time.Now().Add(-2 * proofStale)
	if err := os.Chtimes(stale, long, long); err != nil {
		t.Fatal(err)
	}
	sweepProofs()
	for dir, kept := range map[string]bool{ended: false, running: true, fresh: true, stale: false} {
		if _, err := os.Stat(dir); (err == nil) != kept {
			t.Errorf("after a sweep %s exists: %v, want %v", filepath.Base(dir), err == nil, kept)
		}
	}
}
