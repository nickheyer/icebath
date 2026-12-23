package report

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

const (
	// Machine-wide folder under the install cache holding one sender lock per report address
	lockFolder = "status-report"
	// Sidecar lock that serializes removing a lock file, the same sidecar pkg/fsx takes when it breaks a dead holder's lock
	breakEnding = ".break"
)

// lock is the machine-wide lock that decides which process reports to an address. Processes that share an address share the lock, and
// one that dies is replaced on a later poll. A holder that is stopped (suspended by a signal or a debugger) counts as gone: its lock file
// is taken over, and when it resumes its next confirmation finds a file that is no longer its own, so it stands by instead of reporting
// beside the new sender.
type lock struct {
	path    string
	release func()
	held    os.FileInfo
}

// lockFor returns the sender lock for target, keyed by its address without the credential.
func lockFor(target Target) *lock {
	sum := sha256.Sum256([]byte(target.url))
	return &lock{path: filepath.Join(install.Cache(), lockFolder, hex.EncodeToString(sum[:8])+".lock")}
}

// confirm takes the lock, or confirms this process still holds the file at its path. An error means the lock folder is not usable.
func (l *lock) confirm() (bool, error) {
	if l.release != nil {
		if info, err := os.Stat(l.path); err == nil && os.SameFile(info, l.held) {
			return true, nil
		}
		l.give()
	}
	held, holder, err := l.take()
	if err != nil || held || holder == nil || !stopped(holder) || !l.seize(holder) {
		return held, err
	}
	held, _, err = l.take()
	return held, err
}

// take tries the lock file once and returns the recorded holder when another process has it.
func (l *lock) take() (bool, *fsx.Record, error) {
	release, held, holder, err := fsx.LockRecorded(context.Background(), l.path, 0)
	if err != nil || !held {
		return false, holder, err
	}
	info, err := os.Stat(l.path)
	if err != nil {
		release()
		return false, nil, err
	}
	l.release, l.held = release, info
	return true, nil, nil
}

// seize removes the lock file of a stopped holder so the next take creates a fresh one. The removal runs under the sidecar lock and only
// while the file still records that same stopped process, so two processes can never both take the lock.
func (l *lock) seize(holder *fsx.Record) bool {
	release, ok, err := fsx.TryLock(l.path + breakEnding)
	if err != nil || !ok {
		return false
	}
	defer release()
	took, free, now, err := fsx.LockRecorded(context.Background(), l.path, 0)
	switch {
	case err != nil:
		return false
	case free:
		// The holder let go meanwhile: the caller's next take decides who gets it.
		took()
		return true
	case now == nil || now.PID != holder.PID || !stopped(now):
		return false
	}
	return os.Remove(l.path) == nil
}

// give releases the lock when this process holds it.
func (l *lock) give() {
	if l.release != nil {
		l.release()
		l.release, l.held = nil, nil
	}
}
