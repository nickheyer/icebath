package sessions

import (
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Sentences for an open refused while a process holds an older write-ahead log of the file, and for a close that could not keep the log a
// handle lost
const (
	heldLogText = "%s still holding an old copy of the session database write-ahead log at %s, so icebath did not open the database, to " +
		"keep the file safe. Nothing is lost. Quit every icebath process using it, then start icebath again, and keep the -wal file."
	uncapturedText = "The session database at %s lost the write-ahead log it wrote into, and the copy that keeps that log could not be " +
		"made: %s icebath keeps the log open until the copy succeeds, so free some space beside the database, then quit icebath."
)

// walGeneration is what a store knows about the generation of the write-ahead log beside the file it has open: the identity of each log
// file, whether the store found that generation gone from the path, and what it did about it. Each open of the file starts a new one
type walGeneration struct {
	// base is the database path with every link followed, beside which SQLite keeps the log files
	base string
	// sidecars has the identity of each log file by the suffix SQLite adds to the database path, as the open found them or as the
	// first write that saw the log found them
	sidecars map[string]sqlitex.Identity
	// lost is set once the store found the generation it writes into gone from the path. It stays for the rest of the handle, also when
	// LetGo clears the refusal of writes, because a write through the handle would start a second log beside the one it holds
	lost bool
	// captured is the folder that keeps the lost generation, empty until a capture succeeded
	captured string
	// kept is set once the writer connection is kept open for the life of the process
	kept bool
}

// keptWriters holds open, for the life of the process, the writer connections of the handles whose log generation was lost. When the
// last connection on a file that runs a write-ahead log closes, SQLite checkpoints the log into the file and then removes the log files
// at the path. For a lost generation that writes frames of the old log over the file now in use, and removes the log of the newer
// generation that sits at the path. SQLite offers no way to turn that off from Go, so such a connection never closes, and the system
// drops the lost log when the process exits, after the capture kept a copy
var keptWriters = struct {
	sync.Mutex
	dbs []*sql.DB
}{}

// refuseHeldLog refuses the open of the database at path while any process, this one included, holds a write-ahead log or shared memory
// file of it that the path no longer names. The frames committed in that log live only in the open file, and a new connection would
// start a second log beside it, which splits the history of the database. A scan cut short is logged and the open goes on with the
// holders it found
func refuseHeldLog(path string) error {
	holders, problem := sqlitex.DeletedSidecarHolders(path)
	if problem != nil {
		log.Warn().Str("path", path).Err(problem).Msg("The search for processes that hold an old write-ahead log of the session database " +
			"stopped early, so the open goes on with the processes it found")
	}
	if len(holders) == 0 {
		return nil
	}
	var pids []int
	for _, holder := range holders {
		if !slices.Contains(pids, holder.PID) {
			pids = append(pids, holder.PID)
		}
	}
	listed := make([]string, len(pids))
	for i, pid := range pids {
		listed[i] = strconv.Itoa(pid)
	}
	who := "Process " + listed[0] + " is"
	if len(listed) > 1 {
		who = "Processes " + strings.Join(listed, ", ") + " are"
	}
	log.Error().Str("path", path).Ints("pids", pids).Msg("Processes still hold an old write-ahead log of the session database that the " +
		"path no longer names, so the store refused to open it. A new connection would start a second log beside theirs")
	return &fault.StoreError{Kind: fault.ErrDeletedWAL, Text: fmt.Sprintf(heldLogText, who, path),
		Err: &sqlitex.HeldGeneration{Path: path, Holders: holders}}
}

// recordLog records, for the handle the store just opened on the database at path, the identity of each log file beside it, and starts
// the generation of the handle afresh. The caller holds mu
func (s *store) recordLog(path string) {
	base := fsx.Resolved(path)
	s.wal = walGeneration{base: base, sidecars: sqlitex.SidecarIdentities(base)}
}

// walLost reports whether the generation of the write-ahead log the handle writes into is gone from the path. With identities recorded,
// a log file whose identity at the path differs from its record, or that is missing, is the loss. Without them, while the file runs a
// write-ahead log, a log file this process holds open whose name was removed is the loss, and otherwise the handle records the log files
// it finds now, so later checks compare identities alone. A scan of this process's files that fails tells nothing and records nothing.
// The caller holds mu
func (s *store) walLost() bool {
	if len(s.wal.sidecars) > 0 {
		for suffix, recorded := range s.wal.sidecars {
			if now, _ := sqlitex.IdentityAt(s.wal.base + suffix); now != recorded {
				return true
			}
		}
		return false
	}
	if s.mode != sqliteconfig.WAL {
		return false
	}
	held, err := sqlitex.OwnDeletedSidecars(s.path)
	if len(held) > 0 {
		return true
	}
	if err != nil {
		log.Debug().Str("path", s.path).Err(err).Msg("The open files of this process could not be listed to check the session database " +
			"write-ahead log")
		return false
	}
	if current := sqlitex.SidecarIdentities(s.wal.base); len(current) > 0 {
		s.wal.sidecars = current
	}
	return false
}

// haltIfChanged stops every later write through the handle once the database at the path is no longer the generation the handle opened:
// the file was replaced, or the write-ahead log the handle writes into is gone from the path. A replaced file is never written through
// the old handle. A lost log is kept in a capture folder beside the database first, once for the handle. A capture that fails is logged,
// and the close tries it again and keeps the writer connection open until it succeeds. The caller holds mu
func (s *store) haltIfChanged() error {
	if s.swapped() {
		s.halted = replaced()
		log.Error().Str("path", s.path).Msg("The session database was replaced while icebath had it open, so the store refuses every write to it")
		return s.halted
	}
	if !s.wal.lost && !s.walLost() {
		return nil
	}
	s.wal.lost = true
	s.halted = lostLog(s.path)
	if _, err := s.capture("halt"); err != nil {
		log.Error().Str("path", s.path).Err(err).Msg("The write-ahead log the session database lost could not be kept when writes stopped. " +
			"The close tries again and keeps the writer connection open until the log is kept")
	}
	log.Error().Str("path", s.path).Msg("The session database stopped saving, because the write-ahead log it writes into is gone from " +
		"the path while another copy may be in use. Quit every icebath process using the database, then start icebath again, and keep " +
		"the -wal file")
	return s.halted
}

// capture keeps the lost generation of the handle in a folder beside the database, found by the identities the handle recorded and
// never by the path, and returns the folder. It runs once for the handle: later calls return the folder the first one made. trigger names
// the moment for the manifest, halt or close. The error is a *sqlitex.CaptureError, and nothing was closed, moved or truncated then.
// The caller holds mu
func (s *store) capture(trigger string) (string, error) {
	if s.wal.captured != "" {
		return s.wal.captured, nil
	}
	folder, err := sqlitex.CaptureRetired(&probes, s.path, s.wal.sidecars, trigger)
	if err != nil {
		return "", err
	}
	s.wal.captured = folder
	log.Warn().Str("path", s.path).Str("trigger", trigger).Str("capture", folder).Msg("Kept the write-ahead log the session database " +
		"lost in a capture folder. Read its manifest.json before deciding whether those frames belong on top of the file now at the path")
	return folder, nil
}

// settleLost reports whether the generation of the write-ahead log of the handle is lost, for the close: lost earlier, or found lost now
// when the handle recorded its log files. A lost generation is kept in a capture folder before anything closes. When the capture fails,
// the writer connection is kept open for the life of the process at once, so an exit before the next close can't checkpoint the lost
// frames over the file, and the error refuses the close, which leaves the handle open for another try. The caller holds mu
func (s *store) settleLost() (bool, error) {
	if !s.wal.lost && (len(s.wal.sidecars) == 0 || !s.walLost()) {
		return false, nil
	}
	s.wal.lost = true
	if s.halted == nil {
		s.halted = lostLog(s.path)
	}
	folder, err := s.capture("close")
	if err != nil {
		s.keepWriter()
		log.Error().Str("path", s.path).Err(err).Msg("The write-ahead log the session database lost could not be kept at the close, so the " +
			"handle stays open and the next close tries again. Those frames are not kept yet")
		return true, &fault.StoreError{Kind: fault.ErrDeletedWAL, Text: fmt.Sprintf(uncapturedText, s.path, strs.Sentence(err.Error())),
			Err: err}
	}
	log.Warn().Str("path", s.path).Str("capture", folder).Msg("The session database closes without the checkpoint icebath runs at a " +
		"close, and keeps its writer connection open until icebath exits, because the write-ahead log it wrote into is gone from the " +
		"path. Stop the other icebath processes before starting again, and inspect the capture before deciding what becomes of it")
	return true, nil
}

// keepWriter keeps the writer connection of the handle open for the life of the process, once for the handle. The caller holds mu
func (s *store) keepWriter() {
	if s.wal.kept || s.db == nil {
		return
	}
	s.wal.kept = true
	keptWriters.Lock()
	defer keptWriters.Unlock()
	keptWriters.dbs = append(keptWriters.dbs, s.db)
}
