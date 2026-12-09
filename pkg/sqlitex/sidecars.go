package sqlitex

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// The files beside a database that hold one generation of its write-ahead log: the log itself and the shared memory index over it
var logSidecars = []string{"-wal", "-shm"}

// deletedMark is the text Linux adds after the path of an open file whose name was removed
const deletedMark = " (deleted)"

// Identity names one file on its volume: the device and inode numbers on unix, the volume serial number and file index on Windows. A file
// made at a path after the old file left it has another identity, so an identity tells one generation of a file from the next
type Identity struct {
	Dev, Ino uint64
}

// MarshalJSON writes the identity as the pair [dev, ino], the form a capture manifest records
func (i Identity) MarshalJSON() ([]byte, error) {
	return json.Marshal([2]uint64{i.Dev, i.Ino})
}

// IdentityAt returns the identity of the file at path, following links the way SQLite does when it opens the path. It returns false when
// nothing is there, when the system can't say, and when the system reports a zero device or inode number, which some network file
// systems report for every file: two such files would look like one
func IdentityAt(path string) (Identity, bool) {
	id, ok := sidecarIdentity(path)
	if !ok || id.Dev == 0 || id.Ino == 0 {
		return Identity{}, false
	}
	return id, true
}

// SidecarIdentities returns the identity of each write-ahead log file beside the database at path that exists, keyed by the suffix
// SQLite adds to the database path: "-wal" for the log and "-shm" for its shared memory. A handle records them once its log exists, and a
// later difference means the generation it writes into is gone from the path
func SidecarIdentities(path string) map[string]Identity {
	out := map[string]Identity{}
	for _, suffix := range logSidecars {
		if id, ok := IdentityAt(path + suffix); ok {
			out[suffix] = id
		}
	}
	return out
}

// SidecarHolder is a process that keeps a write-ahead log file of a database open after the path stopped naming that file: the process
// id, and the path the system gives for the open file
type SidecarHolder struct {
	PID    int
	Target string
}

// DeletedSidecarHolders lists the processes, this one included, that keep open a write-ahead log or shared memory file of the database at
// path which the path no longer names. The frames committed in such a log live only in that open file. A second process that opens the
// database would start a new log beside it, and the two would split the database's history between them.
//
// The verdict is the file's identity and never its name or link count alone. An open file counts when its path is one of the database's
// log files and its identity differs from the file at that path now, or when nothing is at the path. On Linux the system marks a removed
// name with " (deleted)", which picks the candidates, yet OpenZFS marks live files that way too, so the identity still decides. A file
// that keeps another hard link after its name was removed still counts. A descriptor that closes, or a process that ends, during the
// scan is not a holder. Linux reads /proc. macOS asks the kernel for the open files of every process, and gives up after
// sidecarBudget, because one stuck file system can block that question in the kernel. Windows refuses to remove a file that SQLite holds
// open, so no generation outlives its name there and the list is always empty. Other systems give no way to name another process's open
// files, and the list is empty there too.
//
// The holders found so far come back with an error that explains a scan cut short, which is meant for the log. A caller deciding
// whether to open the database treats a cut short scan with no holders as clear
func DeletedSidecarHolders(path string) ([]SidecarHolder, error) {
	return sidecarScan(path, false)
}

// OwnDeletedSidecars is DeletedSidecarHolders for this process only, which reads this process's open files alone and is cheap enough for
// the write path of a handle that has not recorded its log identities yet
func OwnDeletedSidecars(path string) ([]SidecarHolder, error) {
	return sidecarScan(path, true)
}

// HeldGeneration is the error RefuseDeletedGeneration returns: processes keep a generation of the database's write-ahead log that the
// path no longer names, so a new connection would split the log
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
	return fmt.Sprintf("The processes %s keep an earlier write-ahead log of the database %s open, and the path no longer names that log. "+
		"A new connection would start a second log beside it, so the database was not opened. Quit those processes, then open it again.",
		strings.Join(pids, ", "), e.Path)
}

// RefuseDeletedGeneration returns a *HeldGeneration when DeletedSidecarHolders finds any holder for the database at path, and nil
// otherwise, also when the scan was cut short. Call it before opening the database, so a second opener never mints a new log beside a
// live one
func RefuseDeletedGeneration(path string) error {
	holders, _ := DeletedSidecarHolders(path)
	if len(holders) == 0 {
		return nil
	}
	return &HeldGeneration{Path: path, Holders: holders}
}

// CountHolders returns how many processes, this one included, have the database at path open. Linux matches the path each open file has
// in /proc against the database path with its links followed, and macOS matches the identity of each open file against the database
// file. Processes the system does not let this user inspect are left out, so the count is a lower bound. It returns false where the
// system names no open files of other processes and when the scan fails
func CountHolders(path string) (int, bool) {
	return sidecarCount(path)
}

// ConcreteHolders returns the process ids, each once and in the order given, of the holders that hold the database at path or one of its
// write-ahead log files. A holder with a pid of zero or below stands for a scan that could not inspect something and is never one, and
// neither is a holder whose target names another file. Targets compare the way a scan of /proc reports them: the " (deleted)" mark
// dropped and the path cleaned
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

// IdleOrphan reports whether a holder process may be ended to free the database: its parent is gone, which leaves pid 0 or 1 as parent,
// it ran for at least least, the caller identified it as a server of its own that no terminal drives, and none of its network
// connections is ESTABLISHED, so no client uses it. Each fact comes from the caller, and a fact the caller could not prove keeps the
// process
func IdleOrphan(parent int, age, least time.Duration, server bool, states []string) bool {
	return (parent == 0 || parent == 1) && age >= least && server && !slices.Contains(states, "ESTABLISHED")
}

// sidecarCanonical returns a path the way the sidecar scans compare it: the " (deleted)" mark that Linux adds dropped, made absolute and
// cleaned
func sidecarCanonical(path string) string {
	path = strings.TrimSuffix(path, deletedMark)
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return filepath.Clean(path)
}

// sidecarWatched maps each spelling the system may give for a log file of the database at path to a path that names that log file, so a
// spelling found among the open files can be checked against the file at the path by identity rather than trusted as text. The
// spellings are the path as given, made absolute; the path with the links of its folder followed and its own name kept, which is where
// SQLite puts the log of a database opened through a link to the folder; and the path with every link followed, which is where SQLite
// puts the log of a database file that is itself a link. The system reports the open file's path with every link resolved, so a
// folder reached through a link would hide every removed log without the last two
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

// sidecarGone reports whether an open file with the identity holds a generation that the watched path no longer names: nothing is at the
// path, or the file there has another identity. Link counts decide nothing: a removed generation can keep another hard link
func sidecarGone(id Identity, watched string) bool {
	now, ok := sidecarIdentity(watched)
	return !ok || now != id
}

// sidecarResolved returns the database path with every link followed and its log files beside it, which is how the system names them when
// it reports open files, with the path made absolute first
func sidecarResolved(path string) string {
	return fsx.Resolved(sidecarCanonical(path))
}
