package sqlitex

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// logSidecars lists the WAL and SHM suffixes for a database file.
var logSidecars = []string{"-wal", "-shm"}

// deletedMark is the suffix Linux appends to /proc/fd link targets for unlinked files.
const deletedMark = " (deleted)"

// Identity identifies a file by device/inode on Unix or volume serial/file index on Windows.
type Identity struct {
	Dev, Ino uint64
}

// MarshalJSON encodes Identity as [dev, ino] for capture manifests.
func (i Identity) MarshalJSON() ([]byte, error) {
	return json.Marshal([2]uint64{i.Dev, i.Ino})
}

// IdentityAt returns the file identity for path (following symlinks), or false if missing, unreadable, or zero-valued.
func IdentityAt(path string) (Identity, bool) {
	id, ok := sidecarIdentity(path)
	if !ok || id.Dev == 0 || id.Ino == 0 {
		return Identity{}, false
	}
	return id, true
}

// SidecarIdentities returns the identities of existing WAL (-wal) and SHM (-shm) sidecars beside path.
func SidecarIdentities(path string) map[string]Identity {
	out := map[string]Identity{}
	for _, suffix := range logSidecars {
		if id, ok := IdentityAt(path + suffix); ok {
			out[suffix] = id
		}
	}
	return out
}

// SidecarHolder represents a process keeping an unlinked or replaced WAL/SHM sidecar open.
type SidecarHolder struct {
	PID    int
	Target string
}

// DeletedSidecarHolders lists processes (including this one) keeping an unlinked or replaced WAL/SHM file open for path.
// It matches by file identity rather than solely by filename or link count, and returns any holders found along with scan errors (such as timeouts).
func DeletedSidecarHolders(path string) ([]SidecarHolder, error) {
	return sidecarScan(path, false)
}

// OwnDeletedSidecars scans only this process's open descriptors for unlinked or replaced WAL/SHM files for path.
func OwnDeletedSidecars(path string) ([]SidecarHolder, error) {
	return sidecarScan(path, true)
}

// HeldGeneration indicates that processes still have an earlier WAL generation open after its path was unlinked or replaced.
type HeldGeneration struct {
	Path    string
	Holders []SidecarHolder
}

func (e *HeldGeneration) Error() string {
	pids := make([]string, 0, len(e.Holders))
	for _, holder := range e.Holders {
		if pid := strconv.Itoa(holder.PID); !slices.Contains(pids, pid) {
			pids = append(pids, pid)
		}
	}
	return fmt.Sprintf("PIDs %s still have an earlier write-ahead log of %s open, though the path no longer refers to that log. "+
		"Opening a new connection would start a second log and split history, so the database was not opened. Quit those processes, then try again.",
		strings.Join(pids, ", "), e.Path)
}

// refuseDeletedGeneration returns *HeldGeneration if DeletedSidecarHolders finds any holder for path, ignoring scan errors when empty.
func refuseDeletedGeneration(path string) error {
	holders, _ := DeletedSidecarHolders(path)
	if len(holders) == 0 {
		return nil
	}
	return &HeldGeneration{Path: path, Holders: holders}
}

// CountHolders returns a lower-bound count of processes (including this one) that have path open, or false if unsupported or failed.
func CountHolders(path string) (int, bool) {
	return sidecarCount(path)
}

// ConcreteHolders returns distinct positive PIDs from holders with a canonical Target matching path or its WAL/SHM sidecars.
func ConcreteHolders(path string, holders []SidecarHolder) []int {
	database := sidecarCanonical(path)
	watched := []string{database, database + "-wal", database + "-shm"}
	var out []int
	for _, holder := range holders {
		if holder.PID > 0 && slices.Contains(watched, sidecarCanonical(holder.Target)) && !slices.Contains(out, holder.PID) {
			out = append(out, holder.PID)
		}
	}
	return out
}

// IdleOrphan reports whether a holder process is an orphaned idle server eligible for termination.
func IdleOrphan(parent int, age, least time.Duration, server bool, states []string) bool {
	return (parent == 0 || parent == 1) && age >= least && server && !slices.Contains(states, "ESTABLISHED")
}

// sidecarCanonical strips any " (deleted)" suffix and returns the cleaned absolute path.
func sidecarCanonical(path string) string {
	path = strings.TrimSuffix(path, deletedMark)
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return filepath.Clean(path)
}

// sidecarWatched maps candidate WAL/SHM path spellings (raw, directory-resolved, and fully resolved) to their watched path.
func sidecarWatched(path string) map[string]string {
	given := sidecarCanonical(path)
	watched := map[string]string{}
	for _, base := range []string{given, filepath.Join(fsx.Resolved(filepath.Dir(given)), filepath.Base(given)), fsx.Resolved(given)} {
		for _, suffix := range logSidecars {
			if _, seen := watched[base+suffix]; !seen {
				watched[base+suffix] = base + suffix
			}
		}
	}
	return watched
}

// sidecarGone reports whether watched is missing or refers to a different file identity than id.
func sidecarGone(id Identity, watched string) bool {
	now, ok := sidecarIdentity(watched)
	return !ok || now != id
}

// sidecarResolved returns the symlink-resolved absolute path for path.
func sidecarResolved(path string) string {
	return fsx.Resolved(sidecarCanonical(path))
}
