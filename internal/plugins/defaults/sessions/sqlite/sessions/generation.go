package sessions

import (
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Error messages for refusing an open when a process still has an unlinked WAL open, or failing to capture a lost WAL on close.
const (
	heldLogText = "%s an unlinked write-ahead log for %s, so icebath refused to open the database to protect its data. " +
		"Nothing is lost. Quit every icebath process using it, preserve the -wal file, and start icebath again."
	uncapturedText = "The session database at %s lost its active write-ahead log and the backup copy failed: %s " +
		"icebath leaves the log open until the copy succeeds, so free disk space next to the database and quit icebath."
)

// walGeneration tracks the WAL sidecar identities for an open handle and its lost-WAL recovery state.
type walGeneration struct {
	// base is the symlink-resolved database path used as the sidecar prefix.
	base string
	// sidecars maps each WAL sidecar suffix (-wal, -shm) to its file identity at open or first write.
	sidecars map[string]sqlitex.Identity
	// lost records that the handle's WAL generation disappeared from base; it persists even after LetGo clears write halts.
	lost bool
	// captured is the backup directory containing the retired WAL generation, or empty until captured.
	captured string
	// kept records that the writer connection is retained in keptWriters to prevent checkpoint-on-close.
	kept bool
}

// keptWriters retains writer connections with a lost WAL generation so SQLite cannot checkpoint old frames over a newer database file on close.
var keptWriters = struct {
	sync.Mutex
	dbs []*sql.DB
}{}

// refuseHeldLog returns an error if any process (including this one) has an unlinked WAL or SHM sidecar open for path.
func refuseHeldLog(path string) error {
	holders, problem := sqlitex.DeletedSidecarHolders(path)
	if problem != nil {
		log.Warn().Str("path", path).Err(problem).Msg("Scan for processes holding an unlinked WAL sidecar stopped early; " +
			"continuing with detected holders")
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
	who := "Process " + listed[0] + " still uses"
	if len(listed) > 1 {
		who = "Processes " + strings.Join(listed, ", ") + " still use"
	}
	log.Error().Str("path", path).Ints("pids", pids).Msg("Refusing to open session database while processes still have an unlinked WAL sidecar open")
	return &fault.StoreError{Kind: fault.ErrDeletedWAL, Text: fmt.Sprintf(heldLogText, who, path),
		Err: &sqlitex.HeldGeneration{Path: path, Holders: holders}}
}

// recordLog captures the sidecar file identities for a newly opened handle. Caller must hold mu.
func (s *store) recordLog(path string) {
	base := fsx.Resolved(path)
	s.wal = walGeneration{base: base, sidecars: sqlitex.SidecarIdentities(base)}
}

// walLost reports whether the handle's WAL generation has been unlinked or replaced at base. Caller must hold mu.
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
		log.Debug().Str("path", s.path).Err(err).Msg("Could not list open process descriptors to verify session database WAL")
		return false
	}
	if current := sqlitex.SidecarIdentities(s.wal.base); len(current) > 0 {
		s.wal.sidecars = current
	}
	return false
}

// haltIfChanged halts writes if the database file was replaced or its WAL sidecars were unlinked or replaced. Caller must hold mu.
func (s *store) haltIfChanged() error {
	if s.swapped() {
		s.halted = replaced()
		log.Error().Str("path", s.path).Msg("Session database file was replaced while open; halting writes")
		return s.halted
	}
	if !s.wal.lost && !s.walLost() {
		return nil
	}
	s.wal.lost = true
	s.halted = lostLog(s.path)
	if _, err := s.capture("halt"); err != nil {
		log.Error().Str("path", s.path).Err(err).Msg("Failed to capture lost WAL generation on write halt; " +
			"close will retry and retain the writer connection")
	}
	log.Error().Str("path", s.path).Msg("Halting writes because the active WAL file disappeared while another copy may be active; " +
		"quit all icebath processes, preserve the -wal file, and restart")
	return s.halted
}

// capture copies the lost WAL generation into a sibling backup directory once per handle and returns its path. Caller must hold mu.
func (s *store) capture(trigger string) (string, error) {
	if s.wal.captured != "" {
		return s.wal.captured, nil
	}
	folder, err := sqlitex.CaptureRetired(&probes, s.path, s.wal.sidecars, trigger)
	if err != nil {
		return "", err
	}
	s.wal.captured = folder
	log.Warn().Str("path", s.path).Str("trigger", trigger).Str("capture", folder).Msg("Captured unlinked WAL generation; " +
		"inspect manifest.json before replaying frames onto the active database")
	return folder, nil
}

// settleLost captures any lost WAL generation before closing and retains the writer connection if capture fails or completes. Caller must hold mu.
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
		log.Error().Str("path", s.path).Err(err).Msg("Failed to capture lost WAL on close; keeping handle open and writer retained so close can retry")
		return true, &fault.StoreError{Kind: fault.ErrDeletedWAL, Text: fmt.Sprintf(uncapturedText, s.path, strs.Sentence(err.Error())),
			Err: err}
	}
	log.Warn().Str("path", s.path).Str("capture", folder).Msg("Closed session database without checkpointing and retained writer connection " +
		"because its WAL disappeared; stop other icebath processes and inspect the capture directory")
	return true, nil
}

// keepWriter adds s.db to keptWriters once per handle so SQLite does not checkpoint on close. Caller must hold mu.
func (s *store) keepWriter() {
	if s.wal.kept || s.db == nil {
		return
	}
	s.wal.kept = true
	keptWriters.Lock()
	defer keptWriters.Unlock()
	keptWriters.dbs = append(keptWriters.dbs, s.db)
}
