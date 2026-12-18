package sessions

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/launch"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// repairBudget caps failed automatic repair attempts per database fingerprint.
	repairBudget = 3
	// keptBackups is the number of newest forensic backup bundles retained beside a database.
	keptBackups = 3
	// repairWait bounds how long repair waits for another process's repair lock, sized for multi-GiB compaction.
	repairWait = 120 * time.Second
	// snapshotRate is the minimum assumed copy throughput in bytes/s so large databases get proportional time.
	snapshotRate = 10 << 20
	// backupFloor and backupShare define minimum required free space after a copy: max(256 MiB, 2% of disk).
	backupFloor = 256 << 20
	backupShare = 0.02
	// fingerprintSample is the number of bytes hashed from both the start and end of a file.
	fingerprintSample = 64 << 10
	// repairLease is the watchdog lease duration renewed during disk-bound repair work.
	repairLease = 15 * time.Minute
	// attemptsSuffix defines the sidecar ledger filename suffix tracking failed repair attempts per fingerprint.
	attemptsSuffix = ".repair-attempts.json"
	// backupInfix and stagingInfix distinguish finalized forensic backups from temporary staging copies
	// so interrupted copies are never counted, pruned in place of real backups, or returned.
	backupInfix  = ".malformed-backup-"
	stagingInfix = ".backup-staging-"
)

// searchTables lists the SQLite FTS5 full-text search tables and their implicit shadow tables.
var searchTables = []string{"messages_fts", "messages_fts_trigram", "messages_fts_cjk"}

// volatileHeader marks SQLite header byte ranges updated on every normal commit (change counter and valid-for version)
// so ordinary writes to a schema-damaged database do not reset the repair failure budget.
var volatileHeader = [][2]int{{24, 28}, {92, 96}}

// ftsObject matches exact search index table or shadow table names while excluding unrelated tables with similar prefixes.
var ftsObject = lazyRegexp(`^messages_fts(_trigram|_cjk)?(_data|_idx|_content|_docsize|_config|_segdir|_segments)?$`)

// integrityTree and integrityMissing extract corrupted B-tree root pages and missing index names from PRAGMA integrity_check output.
var (
	integrityTree    = lazyRegexp(`\bTree (\d+)\b`)
	integrityMissing = lazyRegexp(`missing from index (\S+)`)
)

// operationalCodes lists SQLite primary error codes caused by locks, permissions, I/O, or missing objects rather than file corruption.
var operationalCodes = []int{1, 3, 4, 5, 6, 8, 9, 10, 13, 14, 15, 16, 17}

// how returns a user-facing summary of what a repair strategy did.
func how(strategy string) string {
	switch strategy {
	case reconcileStrategy:
		return "Added missing tables and columns, and recreated indexes, triggers, and views for this version of icebath."
	case "rebuild_fts":
		return "Rebuilt the search index."
	case "reindex_btree":
		return "Rebuilt the database indexes."
	case "dedup_schema":
		return "Removed duplicate entries from sqlite_master."
	case "drop_fts_rebuild":
		return "Dropped and rebuilt the search index."
	case "repaired_by_other_process":
		return "Repaired by another icebath process."
	case "already_healthy":
		return "Already healthy."
	}
	return "Applied repair strategy " + strategy + "."
}

// repairClaims tracks resolved database paths already auto-repaired once on open in this process
// to prevent repair loops and concurrent open-time repair races. The map is made by the first claim.
var repairClaims struct {
	sync.Mutex
	paths map[string]bool
}

// claimRepair claims the single automatic open-time repair allowed for path in this process.
func claimRepair(path string) bool {
	key := fsx.Written(path)
	repairClaims.Lock()
	defer repairClaims.Unlock()
	if repairClaims.paths[key] {
		return false
	}
	if repairClaims.paths == nil {
		repairClaims.paths = map[string]bool{}
	}
	repairClaims.paths[key] = true
	return true
}

// repairOpen tracks active repair/probe connection counts by resolved database path.
// rawSafe refuses raw file reads while any connection is open because closing an FD drops POSIX fcntl locks.
// The map is made by the first tracked connection.
var repairOpen struct {
	sync.Mutex
	paths map[string]int
}

// trackRepair increments the active repair/probe connection count for path and returns an idempotent decrement function.
func trackRepair(path string) func() {
	key := fsx.Resolved(path)
	repairOpen.Lock()
	if repairOpen.paths == nil {
		repairOpen.paths = map[string]int{}
	}
	repairOpen.paths[key]++
	repairOpen.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			repairOpen.Lock()
			defer repairOpen.Unlock()
			if repairOpen.paths[key]--; repairOpen.paths[key] <= 0 {
				delete(repairOpen.paths, key)
			}
		})
	}
}

// exclusiveRepair acquires an exclusive SQLite lock on path and tracks it against rawSafe until released.
func exclusiveRepair(ctx context.Context, path string) (*sqlitex.Exclusion, func(), error) {
	untrack := trackRepair(path)
	guard, err := sqlitex.Exclusive(ctx, path)
	if err != nil {
		untrack()
		return nil, nil, err
	}
	return guard, func() {
		guard.Release()
		untrack()
	}, nil
}

// probe checks whether path opens and passes integrity and write checks.
func probe(ctx context.Context, path string) (bool, string) {
	verdict := opensCleanly(ctx, path)
	return verdict.Healthy(), verdict.Reason
}

// opensCleanly probes an existing database without creating it: checks journal_mode, PRAGMA integrity_check,
// sessions readability, FTS read queries, and a rolled-back session/message insert + FTS flush.
// Missing FTS modules or uninitialized schemas do not fail; locks, permission errors, full disks, or canceled contexts return Unavailable.
func opensCleanly(ctx context.Context, path string) sessions.Verdict {
	if err := registerFunctions(); err != nil {
		return sessions.Verdict{Reason: "failed to register database functions: " + cited(err), Unavailable: true}
	}
	conn, done, err := repairConn(ctx, path, "mode=rw&_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		return probeFailed(err, cited(err))
	}
	defer done()
	var mode string
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return probeFailed(err, cited(err))
	}
	rows, err := conn.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return probeFailed(err, cited(err))
	}
	lines, err := collect(rows)
	if err != nil {
		return probeFailed(err, cited(err))
	}
	var problems []string
	for _, line := range lines {
		if !strings.EqualFold(line, "ok") {
			problems = append(problems, line)
		}
	}
	if len(problems) > 0 {
		return sessions.Verdict{Reason: strings.Join(problems[:min(3, len(problems))], "; ")}
	}
	var count int64
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&count); err != nil {
		return probeFailed(err, cited(err))
	}
	for _, table := range searchTables {
		var one int
		err := conn.QueryRowContext(ctx, `SELECT 1 FROM `+table+` WHERE `+table+` MATCH '""' LIMIT 1`).Scan(&one)
		if err != nil && !errors.Is(err, sql.ErrNoRows) && !absent(err) {
			return probeFailed(err, fmt.Sprintf("reading the search index %s failed: %s", table, cited(err)))
		}
	}
	if err := writeProbe(ctx, conn); err != nil {
		if notBuilt(err) {
			return sessions.Verdict{}
		}
		return probeFailed(err, "writing to the search index failed: "+cited(err))
	}
	return sessions.Verdict{}
}

// writeProbe inserts and rolls back a temporary session and message, flushing each FTS table inside the transaction.
func writeProbe(ctx context.Context, conn *sql.Conn) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	id := fmt.Sprintf("_icebath_fts_health_probe_%d", time.Now().UnixNano())
	if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES (?, '', '', '_health_probe', ?)`, id,
		now()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES (?, 'user', '_fts_health_probe', ?, ?)`,
		id, now(), id); err != nil {
		return err
	}
	for _, table := range searchTables {
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+table+`(`+table+`) VALUES ('flush')`); err != nil && !absent(err) {
			return err
		}
	}
	return nil
}

// repairConn opens a single tracked connection to path with durable write barriers configured.
func repairConn(ctx context.Context, path, query string) (*sql.Conn, func(), error) {
	untrack := trackRepair(path)
	uri, err := sqlitex.URI(path, query)
	if err != nil {
		untrack()
		return nil, nil, err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		untrack()
		return nil, nil, err
	}
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		untrack()
		return nil, nil, err
	}
	durableWrites(ctx, conn)
	return conn, func() {
		conn.Close()
		db.Close()
		untrack()
	}, nil
}

// durableWrites enables full checkpoint/commit sync barriers on macOS where ordinary fsync does not guarantee write ordering.
// Schema-damaged databases may reject these pragmas, so strategies re-apply them after the schema is readable.
func durableWrites(ctx context.Context, conn *sql.Conn) {
	if runtime.GOOS != "darwin" {
		return
	}
	conn.ExecContext(ctx, "PRAGMA checkpoint_fullfsync=1")
	conn.ExecContext(ctx, "PRAGMA synchronous=FULL")
}

// probeFailed constructs a Verdict from err and reason, marking environmental/transient failures Unavailable.
func probeFailed(err error, reason string) sessions.Verdict {
	return sessions.Verdict{Reason: reason, Unavailable: unprobed(err)}
}

// unprobed reports whether err prevented probing without indicating database corruption (context cancellation, lock/permission/open errors, disk full).
func unprobed(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || diskFull(err) {
		return true
	}
	c, ok := code(err)
	if !ok {
		return true
	}
	switch c & 0xff {
	case codePerm, codeBusy, codeLocked, codeReadOnly, codeFull, codeCantOpen, codeAuth:
		return true
	}
	return false
}

// operational reports whether err is a non-corrupt SQLite operational or SQL error.
func operational(err error) bool {
	c, ok := code(err)
	return ok && slices.Contains(operationalCodes, c&0xff)
}

// notBuilt reports whether err indicates a missing table or column during initialization.
func notBuilt(err error) bool {
	return holds(message(err), []string{"no such table", "no such column"})
}

// ftsUnavailable reports whether err indicates a missing FTS module or tokenizer.
func ftsUnavailable(err error) bool {
	return holds(message(err), []string{"no such module", "no such tokenizer"})
}

// absent reports whether an FTS query failed because the FTS table or module is unavailable rather than corrupt.
func absent(err error) bool {
	c, ok := code(err)
	return ok && c&0xff == 1 && (notBuilt(err) || ftsUnavailable(err))
}

// consumesAttempt reports whether err proves persistent database corruption (SQLITE_CORRUPT or SQLITE_NOTADB)
// that should count against the repair attempt budget.
func consumesAttempt(err error) bool {
	c, ok := code(err)
	return ok && (c&0xff == codeCorrupt || c&0xff == codeNotADB)
}

// structuralDamage reports whether a read-only integrity check finds corruption outside FTS tables
// (non-FTS B-trees, non-FTS indexes, freelist, or integrity_check failure). Unopenable or contended files return false.
func structuralDamage(ctx context.Context, path string) bool {
	address, err := readOnly(path)
	if err != nil {
		return false
	}
	defer trackRepair(path)()
	db, err := sql.Open("sqlite", address)
	if err != nil {
		return false
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	rows, err := db.QueryContext(ctx, `SELECT rootpage, type, name FROM sqlite_master WHERE rootpage > 0`)
	if err != nil {
		return damageRaised(err)
	}
	roots := map[int64]string{}
	for rows.Next() {
		var root int64
		var kind, name sql.NullString
		if err := rows.Scan(&root, &kind, &name); err != nil {
			rows.Close()
			return damageRaised(err)
		}
		if root != 0 {
			roots[root] = name.String
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return damageRaised(err)
	}
	checked, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return damageRaised(err)
	}
	found, err := collect(checked)
	if err != nil {
		return damageRaised(err)
	}
	var lines []string
	for _, line := range found {
		lines = append(lines, strings.Split(strings.ReplaceAll(line, "\r\n", "\n"), "\n")...)
	}
	return damageStructural(lines, roots)
}

// damageRaised reports whether a read failed due to SQLite corruption rather than an operational error.
func damageRaised(err error) bool {
	_, ok := code(err)
	return ok && !operational(err)
}

// damageStructural reports whether PRAGMA integrity_check lines implicate non-FTS trees, non-FTS indexes, or the freelist.
func damageStructural(lines []string, roots map[int64]string) bool {
	for _, line := range lines {
		if strings.HasPrefix(line, "Freelist") {
			return true
		}
		if tree := integrityTree().FindStringSubmatch(line); tree != nil {
			root, err := strconv.ParseInt(tree[1], 10, 64)
			if name := roots[root]; err == nil && name != "" && !ftsObject().MatchString(name) {
				return true
			}
		}
		if missing := integrityMissing().FindStringSubmatch(line); missing != nil && !ftsObject().MatchString(missing[1]) {
			return true
		}
	}
	return false
}

// backupHeadroom returns the minimum free disk space required after a copy: max(256 MiB, 2% of total disk).
func backupHeadroom(total int64) int64 {
	return max(backupFloor, int64(float64(total)*backupShare))
}

// diskBudget measures the bundle footprint at path, disk free space, and required headroom for operation what.
// Returns a rejection reason if footprint or disk space cannot be read.
func diskBudget(path, what string) (need, free, room int64, why string) {
	need, err := sqlitex.Footprint(path)
	if err != nil {
		return 0, 0, 0, fmt.Sprintf("could not read size of %s (%s), refusing %s to avoid filling the disk", path,
			cited(err), what)
	}
	free, total, ok := fsx.Disk(filepath.Dir(path))
	if !ok {
		return 0, 0, 0, fmt.Sprintf("could not read free space on %s, refusing %s to avoid filling the disk",
			filepath.Dir(path), what)
	}
	return need, free, backupHeadroom(total), ""
}

// backupShort returns an error message if a forensic backup of need bytes cannot fit while keeping room free.
func backupShort(path string, need, free, room int64) string {
	if free-need >= room {
		return ""
	}
	return fmt.Sprintf("only %s free on %s because backing up the damaged database needs %s plus %s headroom", bytesOf(free),
		filepath.Dir(path), bytesOf(need), bytesOf(room))
}

// scratchShort returns an error message if a repair scratch copy and worst-case 2x compaction overhead
// do not leave room free on disk.
func scratchShort(path string, need, free, room int64) string {
	if free >= need+2*need+room {
		return ""
	}
	return fmt.Sprintf("only %s free on %s: the repair scratch copy needs up to %s, compacting may need another %s, and %s "+
		"must remain free. Free disk space and retry", bytesOf(free), filepath.Dir(path), bytesOf(need), bytesOf(2*need),
		bytesOf(room))
}

// recoverHint suggests freeing space or running Rescue in /storage after a backup-space refusal.
func recoverHint(path string) string {
	return "Free disk space and retry, or use Rescue in /storage on " + path + " to salvage readable data."
}

// backupRoom checks whether disk space permits creating a forensic backup without exhausting the filesystem.
func backupRoom(path string) string {
	need, free, room, why := diskBudget(path, "backup copy")
	if why == "" {
		why = backupShort(path, need, free, room)
	}
	if why == "" {
		return ""
	}
	return why + ". " + recoverHint(path)
}

// scratchRoom checks whether disk space permits creating and compacting the repair scratch database.
func scratchRoom(path string) string {
	need, free, room, why := diskBudget(path, "repair copy")
	if why != "" {
		return why
	}
	return scratchShort(path, need, free, room)
}

// snapshotDeadline computes the copy timeout scaled by total database bundle size (at snapshotRate), with a floor of repairWait.
func snapshotDeadline(path string) (time.Duration, error) {
	n, err := sqlitex.Footprint(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	return max(repairWait, time.Duration(float64(n)/snapshotRate*float64(time.Second))), nil
}

// timed executes run with a bounded sub-context timeout and reports timeout errors clearly.
func timed(ctx context.Context, deadline time.Duration, run func(context.Context) error) error {
	bounded, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	err := run(bounded)
	if err != nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("copy exceeded %s timeout", strs.About(deadline))
	}
	return err
}

// rawSafe reports whether no other store or active repair/probe connection in this process has path open,
// so opening and closing raw file descriptors will not drop POSIX advisory locks owned by another FD.
func (s *store) rawSafe(path string) bool {
	resolved := fsx.Resolved(path)
	repairOpen.Lock()
	tracked := repairOpen.paths[resolved] > 0
	repairOpen.Unlock()
	if tracked {
		return false
	}
	for other, at := range heldList() {
		if other == s || at != resolved {
			continue
		}
		other.mu.Lock()
		open := other.db != nil && fsx.Resolved(other.path) == resolved
		other.mu.Unlock()
		if open {
			return false
		}
	}
	return true
}

// fingerprint computes a stable identifier for path from file size plus SHA-256 of the first and last 64 KiB
// (masking volatile commit-counter header bytes), returning "" if rawSafe fails or the file cannot be read.
func (s *store) fingerprint(path string) string {
	if !s.rawSafe(path) {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	head := make([]byte, fingerprintSample)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return ""
	}
	head = head[:n]
	if len(head) >= 96 {
		for _, span := range volatileHeader {
			clear(head[span[0]:span[1]])
		}
	}
	hash := sha256.New()
	hash.Write(head)
	if info.Size() > fingerprintSample {
		tail := make([]byte, fingerprintSample)
		n, err := f.ReadAt(tail, info.Size()-fingerprintSample)
		if err != nil && !errors.Is(err, io.EOF) {
			return ""
		}
		hash.Write(tail[:n])
	}
	return fmt.Sprintf("%d:%s", info.Size(), hex.EncodeToString(hash.Sum(nil))[:32])
}

// repairLedger tracks consecutive failed repair attempts for a given database fingerprint.
type repairLedger struct {
	Fingerprint string `json:"fingerprint"`
	Failed      int    `json:"failed_attempts"`
	Last        string `json:"last_attempt"`
}

// readLedger reads the repair attempt ledger next to path, returning an empty ledger if absent or corrupt.
func readLedger(path string) repairLedger {
	var ledger repairLedger
	data, err := os.ReadFile(path + attemptsSuffix)
	if err != nil || json.Unmarshal(data, &ledger) != nil {
		return repairLedger{}
	}
	return ledger
}

// budgetSpent reports whether path has reached repairBudget failed attempts for its current fingerprint
// (falling back to size prefix comparison if fingerprint cannot be read).
func (s *store) budgetSpent(path string) bool {
	ledger := readLedger(path)
	print := s.fingerprint(path)
	same := print != "" && ledger.Fingerprint == print
	if print == "" {
		info, err := os.Stat(path)
		if err != nil {
			return false
		}
		same = strings.HasPrefix(ledger.Fingerprint, strconv.FormatInt(info.Size(), 10)+":")
	}
	return same && ledger.Failed >= repairBudget
}

// spentText explains why automatic repair stopped after repairBudget failures and how to proceed with Rescue in /storage.
func spentText(path string) string {
	return fmt.Sprintf("automatic repair already failed %d times on this exact file, so the corruption is beyond automatic repair (likely "+
		"in table B-tree pages). Restore a backup or run Rescue in /storage on %s: it inspects recoverable rows without modifying the source, "+
		"writes salvaged data to a new database, and works from a copy. Do not open the database with a sqlite3 shell, because shells with "+
		"the WAL-reset bug can split WAL state. To clear this limit and retry anyway, delete %s", repairBudget, path, filepath.Base(path+attemptsSuffix))
}

// recordRepair removes the ledger after a successful repair, or increments the failure counter for the current fingerprint.
// If fingerprint cannot be computed, the previous recorded fingerprint is retained so locked files cannot bypass the budget.
func (s *store) recordRepair(path string, repaired bool) {
	ledgerPath := path + attemptsSuffix
	if repaired {
		if err := os.Remove(ledgerPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Warn().Err(err).Str("ledger", ledgerPath).Msg("Failed to remove repair attempt ledger")
		}
		return
	}
	ledger := readLedger(path)
	print := s.fingerprint(path)
	if print == "" {
		if ledger.Fingerprint == "" {
			return
		}
		print = ledger.Fingerprint
	}
	failed := 1
	if ledger.Fingerprint == print {
		failed = ledger.Failed + 1
	}
	data, err := json.Marshal(repairLedger{Fingerprint: print, Failed: failed, Last: time.Now().Format("2006-01-02T15:04:05")})
	if err == nil {
		err = fsx.Write(ledgerPath, data, 0o600)
	}
	if err != nil {
		log.Warn().Err(err).Str("ledger", ledgerPath).Msg("Failed to update repair attempt ledger")
	}
}

// malformedBackups returns existing forensic backup paths for path ordered newest first, excluding journal sidecars.
func malformedBackups(path string) []string {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return nil
	}
	prefix := filepath.Base(path) + backupInfix
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		journal := slices.ContainsFunc(sqlitex.Journals(""), func(ending string) bool { return strings.HasSuffix(name, ending) })
		if strings.HasPrefix(name, prefix) && !journal {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	slices.Reverse(names)
	out := make([]string, len(names))
	for i, name := range names {
		out[i] = filepath.Join(filepath.Dir(path), name)
	}
	return out
}

// pruneMalformed deletes all but the keptBackups newest forensic backups and their sidecar journals.
func pruneMalformed(path string) {
	backups := malformedBackups(path)
	for _, stale := range backups[min(keptBackups, len(backups)):] {
		for _, victim := range append([]string{stale}, sqlitex.Journals(stale)...) {
			if err := os.Remove(victim); err != nil && !errors.Is(err, fs.ErrNotExist) {
				log.Warn().Err(err).Str("backup", victim).Msg("Failed to delete old malformed database backup")
			}
		}
	}
}

// forensicBackup creates a raw forensic copy of path and its journals via staging, deduplicating against the latest
// identical backup and enforcing keptBackups and disk headroom. Refuses if rawSafe fails.
func (s *store) forensicBackup(path string) (string, string) {
	if !s.rawSafe(path) {
		reason := fmt.Sprintf("another session store or repair connection in this process still has %s open, so reading raw bytes "+
			"would drop its locks. Close other stores first", path)
		log.Error().Str("path", path).Msg("Skipped forensic backup because another connection in this process has the database open")
		return "", reason
	}
	dir, base := filepath.Dir(path), filepath.Base(path)
	stamp := time.Now().Format("20060102_150405")
	backup := path + backupInfix + stamp
	for seq := 1; fsx.Lexists(backup); seq++ {
		backup = fmt.Sprintf("%s%s%s_%d", path, backupInfix, stamp, seq)
	}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, entry := range entries {
			name := entry.Name()
			staged := strings.HasPrefix(name, base+stagingInfix)
			incomplete := strings.HasPrefix(name, base+backupInfix) && strings.Contains(name[len(base+backupInfix):], ".incomplete")
			if staged || incomplete {
				os.Remove(filepath.Join(dir, name))
			}
		}
	}
	if newest := malformedBackups(path); len(newest) > 0 {
		if source, err := sqlitex.Digest(path); err == nil {
			if kept, err := sqlitex.Digest(newest[0]); err == nil && kept == source {
				log.Info().Str("backup", newest[0]).Msg("Reused identical forensic backup of damaged session database")
				return newest[0], ""
			}
		}
	}
	if why := backupRoom(path); why != "" {
		log.Error().Str("path", path).Str("reason", why).Msg("Skipped forensic backup of damaged session database due to space check")
		return "", why
	}
	if err := sqlitex.Publish(path, path+stagingInfix+stamp, backup); err != nil {
		log.Warn().Err(err).Str("path", path).Msg("Failed to create forensic backup of damaged session database")
		return "", "backup copy failed: " + cited(err)
	}
	pruneMalformed(path)
	return backup, ""
}

// unlinkTriple removes path and all its sidecar journals, retrying transient errors up to ten times, and returns any failures.
func unlinkTriple(path string) string {
	var failures []string
	for _, victim := range append([]string{path}, sqlitex.Journals(path)...) {
		for attempt := 0; ; attempt++ {
			err := os.Remove(victim)
			if err == nil || errors.Is(err, fs.ErrNotExist) {
				break
			}
			if retriedRemoval(err) && attempt < 9 {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			failures = append(failures, victim+": "+cited(err))
			break
		}
	}
	return strings.Join(failures, "; ")
}

// writerRefusal rejects repair if another process opens path (unless forced) or if exclusive SQLite lock acquisition is contended.
func writerRefusal(ctx context.Context, path string, force bool) error {
	if err := exclusive("Repairing", path, force); err != nil {
		return err
	}
	_, release, err := exclusiveRepair(ctx, path)
	if err == nil {
		release()
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if contended, ok := errors.AsType[*sqlitex.Contended](err); ok {
		return fault.Contention(contended.Error(), contended)
	}
	return nil
}

// modeBefore returns the pre-repair journal mode of path, or "" if unreadable.
// as a damaged one often can't
func modeBefore(ctx context.Context, path string) string {
	conn, done, err := repairConn(ctx, path, "mode=rw&_pragma=busy_timeout(5000)")
	if err != nil {
		return ""
	}
	defer done()
	if mode, ok := diskMode(ctx, conn); ok {
		return mode
	}
	return ""
}

// restoreMode applies the configured and filesystem-appropriate journal mode on conn after repair promotion
// while still holding the exclusive lock so no concurrent opener races with WAL initialization.
func (s *store) restoreMode(ctx context.Context, conn *sql.Conn, path, before string) {
	current, known := diskMode(ctx, conn)
	if !known {
		log.Warn().Str("path", path).Msg("Failed to read journal mode after repair, so next open will configure it")
		return
	}
	configured := s.config.GetString(sqliteconfig.JournalMode)
	kind := fsx.MountKind(filepath.Dir(fsx.Resolved(path)))
	after := current
	var err error
	switch {
	case current == sqliteconfig.WAL:
		companions(ctx, conn)
	case configured == sqliteconfig.Delete || slices.Contains(fsx.VMKinds, kind):
		after, err = setMode(ctx, conn, "DELETE")
		if err == nil && configured == sqliteconfig.Delete && after != sqliteconfig.Delete {
			err = fmt.Errorf("journal mode remained %q after switching to DELETE", after)
		}
	case slices.Contains(fsx.NetworkKinds, kind) && !s.config.Configured(sqliteconfig.JournalMode):
		// Preserve rollback mode on network filesystems unless WAL was explicitly configured.
	default:
		after, err = setMode(ctx, conn, "WAL")
		switch text := strings.ToLower(fmt.Sprint(err)); {
		case err != nil && (strings.Contains(text, "locking protocol") || strings.Contains(text, "not authorized") ||
			strings.Contains(text, "disk i/o error")):
			// Fall back to DELETE if shared-memory WAL is unsupported on this filesystem.
			after, err = setMode(ctx, conn, "DELETE")
		case err == nil && after == sqliteconfig.WAL:
			companions(ctx, conn)
		}
	}
	if err != nil {
		log.Warn().Err(err).Str("path", path).Msg("Failed to restore journal mode after repair, so next open will configure it")
		return
	}
	if before != "" && after != before {
		log.Warn().Str("path", path).Str("before", before).Str("after", after).Msg("Repair switched journal mode to match configuration and filesystem")
	}
}

// repairStrategy pairs a strategy name with its execution function on a scratch connection.
type repairStrategy struct {
	name string
	run  func(ctx context.Context, conn *sql.Conn) error
}

// repairStrategies lists repair strategies in ascending order of destructiveness.
var repairStrategies = []repairStrategy{
	{"rebuild_fts", rebuildSearch},
	{"reindex_btree", reindexTrees},
	{"dedup_schema", dedupSchema},
	{"drop_fts_rebuild", dropSearch},
}

// rebuildSearch rebuilds existing FTS indexes from base message rows, skipping missing tables or operational errors.
func rebuildSearch(ctx context.Context, conn *sql.Conn) error {
	for _, table := range searchTables {
		if _, err := conn.ExecContext(ctx, `INSERT INTO `+table+`(`+table+`) VALUES ('rebuild')`); err != nil && !operational(err) {
			return err
		}
	}
	return nil
}

// reindexTrees runs REINDEX to repair index B-trees out of sync with their tables.
func reindexTrees(ctx context.Context, conn *sql.Conn) error {
	durableWrites(ctx, conn)
	_, err := conn.ExecContext(ctx, "REINDEX")
	return err
}

// dedupSchema removes duplicate sqlite_master entries by (type, name), keeping the lowest rowid.
func dedupSchema(ctx context.Context, conn *sql.Conn) error {
	return editMaster(ctx, conn, func() (bool, error) {
		rows, err := conn.QueryContext(ctx, `SELECT type, name, MIN(rowid) FROM sqlite_master GROUP BY type, name HAVING COUNT(*) > 1`)
		if err != nil {
			return false, err
		}
		type doubled struct {
			kind, name sql.NullString
			keep       int64
		}
		var found []doubled
		for rows.Next() {
			var d doubled
			if err := rows.Scan(&d.kind, &d.name, &d.keep); err != nil {
				rows.Close()
				return false, err
			}
			found = append(found, d)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return false, err
		}
		for _, d := range found {
			if _, err := conn.ExecContext(ctx, `DELETE FROM sqlite_master WHERE type IS ? AND name IS ? AND rowid <> ?`, d.kind, d.name, d.keep); err != nil {
				return false, err
			}
		}
		return len(found) > 0, nil
	})
}

// dropSearch deletes all FTS objects from sqlite_master and compacts via VACUUM so FTS tables rebuild on next open.
// Because VACUUM drops unreachable schema objects on corrupt catalogs, this runs only on the scratch copy.
func dropSearch(ctx context.Context, conn *sql.Conn) error {
	err := editMaster(ctx, conn, func() (bool, error) {
		_, err := conn.ExecContext(ctx, `DELETE FROM sqlite_master WHERE name LIKE 'messages_fts%'`)
		return true, err
	})
	if err != nil {
		return err
	}
	durableWrites(ctx, conn)
	_, err = conn.ExecContext(ctx, "VACUUM")
	return err
}

// editMaster executes a writable_schema catalog edit and increments schema_version if changed
// so concurrent connections invalidate stale cached schemas.
func editMaster(ctx context.Context, conn *sql.Conn, edit func() (bool, error)) error {
	if _, err := conn.ExecContext(ctx, "PRAGMA writable_schema=ON"); err != nil {
		return err
	}
	changed, err := edit()
	if err == nil && changed {
		bumpCookie(ctx, conn)
	}
	if _, off := conn.ExecContext(ctx, "PRAGMA writable_schema=OFF"); err == nil {
		err = off
	}
	return err
}

// bumpCookie increments SQLite's 32-bit schema_version cookie after direct sqlite_master edits.
func bumpCookie(ctx context.Context, conn *sql.Conn) {
	var version int64
	err := conn.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&version)
	if err == nil {
		_, err = conn.ExecContext(ctx, fmt.Sprintf("PRAGMA schema_version=%d", (version+1)&0x7FFFFFFF))
	}
	if err != nil {
		log.Warn().Err(err).Msg("Failed to increment schema_version after catalog repair")
	}
}

// runStrategies applies repair strategies to scratch from least to most destructive, probing after each until healthy.
// Returns the winning strategy, or the final strategy's failure reason, or unavailable=true if probing could not complete.
func runStrategies(ctx context.Context, scratch string) (strategy, failure string, unavailable bool) {
	for i, step := range repairStrategies {
		final := i == len(repairStrategies)-1
		conn, done, err := repairConn(ctx, scratch, "mode=rw&_pragma=busy_timeout(5000)")
		if err == nil {
			err = step.run(ctx, conn)
			done()
		}
		verdict := sessions.Verdict{}
		if err == nil {
			verdict = opensCleanly(ctx, scratch)
		} else {
			verdict.Reason = cited(err)
			if !final {
				log.Warn().Err(err).Str("strategy", step.name).Msg("Repair strategy failed on scratch database copy")
			}
		}
		if ctx.Err() != nil {
			return "", cited(ctx.Err()), true
		}
		switch {
		case verdict.Unavailable:
			return "", verdict.Reason, true
		case verdict.Healthy():
			log.Warn().Str("strategy", step.name).Msg("Repair strategy fixed scratch database copy")
			return step.name, "", false
		}
		if final {
			failure = verdict.Reason
		}
	}
	return "", failure, false
}

// surgery repairs path on an isolated scratch copy under the repair lock, optionally creating a forensic backup first,
// then promotes the repaired pages back in-place while holding an exclusive lock so existing file handles remain valid.
// Pre-copy contention and budget checks avoid consuming repairBudget attempts and return contention/refusal errors directly
// and populates Repaired.Failure for repair failures.
func (s *store) surgery(ctx context.Context, path string, backup, force bool) (sessions.Repaired, error) {
	launch.StartupOf(ctx).Lease(repairLease, "sessions_repair")
	var out sessions.Repaired
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		out.Failure = "no session database exists at " + path
		return out, nil
	} else if err != nil {
		out.Failure = fmt.Sprintf("session database at %s is unreadable: %s", path, cited(err))
		return out, nil
	}
	if s.budgetSpent(path) {
		out.Failure = spentText(path)
		return out, nil
	}
	release, held, holder, err := fsx.LockRecorded(ctx, path+".repair.lock", repairWait)
	if !held {
		// Another process holding the lock may have finished repairing the file while we waited.
		if opensCleanly(ctx, path).Healthy() {
			return sessions.Repaired{Repaired: true, Strategy: "repaired_by_other_process"}, nil
		}
		if err != nil {
			log.Warn().Err(err).Str("path", path).Msg("Could not acquire session database repair lock, aborting to avoid racing")
			return out, fault.Contention(fmt.Sprintf("Could not acquire repair lock for %s (%s), stopped to avoid racing "+
				"another icebath process. Retry shortly.", path, cited(err)), err)
		}
		log.Warn().Str("path", path).Str("holder", holder.String()).Dur("waited", repairWait).Msg("Another process owns the session database repair lock, aborting")
		return out, fault.Contention(fmt.Sprintf("Another icebath process is repairing %s (%s), stopped to avoid racing it. "+
			"Retry once it finishes.", path, holder.String()), nil)
	}
	defer release()
	var attempted bool
	var refused error
	if s.budgetSpent(path) {
		out.Failure = spentText(path)
	} else if refused = writerRefusal(ctx, path, force); refused == nil {
		// Record initial journal mode before snapshot/promotion alters it.
		before := modeBefore(ctx, path)
		out, attempted, refused = s.surgeryLocked(ctx, path, backup, before)
		if out.Repaired {
			out.JournalBefore = before
		}
	}
	// Update attempt budget under the lock only when repair ran or hit confirmed file corruption.
	if attempted || out.Repaired {
		s.recordRepair(path, out.Repaired)
	}
	return out, refused
}

// surgeryLocked runs the repair workflow under path.repair.lock and reports whether the attempt counts against repairBudget.
func (s *store) surgeryLocked(ctx context.Context, path string, backup bool, before string) (out sessions.Repaired, attempted bool,
	refused error) {
	scratch := path + ".repair-scratch"
	if failed := unlinkTriple(scratch); failed != "" {
		out.Failure = "stale scratch file could not be removed before check: " + failed
		return out, false, nil
	}
	// Re-probe under the lock so we do not re-repair a file fixed by a preceding waiter.
	verdict := opensCleanly(ctx, path)
	switch {
	case verdict.Healthy():
		out.Repaired, out.Strategy = true, "already_healthy"
		return out, false, nil
	case verdict.Unavailable:
		out.Failure = "pre-repair health check could not complete: " + verdict.Reason
		return out, false, nil
	}
	if backup {
		// Create forensic backup before acquiring the exclusive SQLite lock so raw reads do not disturb its FDs.
		kept, why := s.forensicBackup(path)
		out.Backup = kept
		if kept == "" {
			out.Failure = "backup was refused, so repair aborted without modifying the database: " + why
			return out, false, nil
		}
	}
	guard, release, err := exclusiveRepair(ctx, path)
	if err != nil {
		if contended, ok := errors.AsType[*sqlitex.Contended](err); ok {
			return out, consumesAttempt(err), fault.Contention(contended.Error(), contended)
		}
		out.Failure = "failed to acquire exclusive database access for repair: " + cited(err)
		return out, consumesAttempt(err), nil
	}
	defer release()
	if why := scratchRoom(path); why != "" {
		out.Failure = why
		return out, false, nil
	}
	deadline, err := snapshotDeadline(path)
	if err == nil {
		err = timed(ctx, deadline, func(ctx context.Context) error { return guard.Snapshot(ctx, scratch, deadline) })
	}
	if err != nil {
		unlinkTriple(scratch)
		out.Failure = fmt.Sprintf("failed to snapshot %s for repair: %s", path, cited(err))
		return out, consumesAttempt(err), nil
	}
	// Remove scratch files afterward so an incomplete copy beside the DB is never mistaken for live state.
	defer func() {
		if failed := unlinkTriple(scratch); failed != "" {
			log.Warn().Str("path", scratch).Str("left", failed).Msg("Failed to clean up repair scratch files")
		}
	}()
	strategy, failure, unavailable := runStrategies(ctx, scratch)
	switch {
	case unavailable:
		out.Failure = "repaired copy could not be verified: " + failure
		return out, false, nil
	case strategy == "":
		out.Failure = failure
		attempted = true
	default:
		// Size promotion deadline from the repaired scratch copy footprint.
		promoteBy, err := snapshotDeadline(scratch)
		if err == nil {
			err = timed(ctx, promoteBy, func(ctx context.Context) error { return guard.Promote(ctx, scratch, promoteBy) })
		}
		if err != nil {
			out.Failure = "failed to promote repaired copy over database (database unchanged): " + cited(err)
			attempted = consumesAttempt(err)
			log.Error().Err(err).Str("path", path).Msg("Failed to promote repaired scratch copy over session database")
			break
		}
		out.Repaired, out.Strategy, attempted = true, strategy, true
		log.Warn().Str("strategy", strategy).Str("path", path).Msg("Repaired session database and promoted repaired pages in one transaction")
		s.restoreMode(ctx, guard.Conn(), path, before)
	}
	if !out.Repaired {
		log.Error().Str("path", path).Str("backup", out.Backup).Msg("Repair failed, leaving session database unchanged (restore backup or use Rescue if needed)")
	}
	return out, attempted, nil
}

// writable verifies write permissions (or adds owner write/search bits when inside icebath's own home directory)
// on the parent directory and database/WAL/SHM files, returning actionable chmod/chown errors otherwise.
func writable(path, home string, directoryOnly bool) error {
	if path == ":memory:" || strings.HasPrefix(path, "file:") {
		return nil
	}
	type target struct {
		path string
		dir  bool
	}
	targets := []target{{filepath.Dir(path), true}}
	if !directoryOnly {
		for _, file := range []string{path, path + "-wal", path + "-shm"} {
			if fsx.IsFile(file) {
				targets = append(targets, target{file, false})
			}
		}
	}
	for _, t := range targets {
		// Sidecars removed by a closing connection between listing and stat are absent, not read-only.
		if t.dir && !fsx.IsDir(t.path) || usable(t.path) {
			continue
		}
		x, noun := "", "file"
		if t.dir {
			x, noun = "x", "directory"
		}
		if home != "" && fsx.Within(fsx.Resolved(t.path), fsx.Resolved(home)) {
			if info, err := os.Stat(t.path); err == nil {
				// Preserve setgid/sticky bits while adding owner rw (and x on directories).
				mode := info.Mode() | 0o600
				if t.dir {
					mode |= 0o100
				}
				os.Chmod(t.path, mode)
			}
			if access(t.path) == nil {
				log.Info().Str("path", t.path).Msg("Fixed read-only session database " + noun + " permissions with chmod u+rw" + x)
				continue
			}
		}
		extra := ""
		if strings.HasSuffix(t.path, "-wal") {
			extra = " Do not delete the -wal file, because it contains committed data that will be checkpointed once writable."
		}
		return fmt.Errorf("cannot open %s because the %s %s is read-only for your user. "+
			"Run chmod u+rw%s '%s' (or sudo chown if owned by another user).%s", filepath.Base(path), noun, t.path, x,
			t.path, extra)
	}
	return nil
}

// usable reports whether path is accessible for read/write or does not exist.
func usable(path string) bool {
	err := access(path)
	return err == nil || errors.Is(err, fs.ErrNotExist) || access(path) == nil
}

// usesFile reports whether path resolves to this store's configured database file.
func (s *store) usesFile(path string) bool {
	file, err := s.file()
	return err == nil && (file == filepath.Clean(path) || fsx.Resolved(file) == fsx.Resolved(path))
}

// mended clears any latched corruption state for path (and this store's halted error if it uses path).
func (s *store) mended(path string) {
	unlatch(path)
	if s.usesFile(path) {
		s.mu.Lock()
		s.halted = nil
		s.mu.Unlock()
	}
}

// inspect computes the schema reconciliation plan for path without modifying it, returning *sqlitex.Mismatch on incompatible versions.
func inspect(ctx context.Context, path string, keys ...string) (sqlitex.Plan, error) {
	want, err := declare(ctx, keys...)
	if err != nil {
		return sqlitex.Plan{}, err
	}
	uri, err := sqlitex.URI(path, "mode=ro")
	if err != nil {
		return sqlitex.Plan{}, err
	}
	defer trackRepair(path)()
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return sqlitex.Plan{}, err
	}
	defer db.Close()
	return sqlitex.Inspect(ctx, db, want)
}

// changes formats a schema reconciliation plan into a comma-separated summary string.
func changes(plan sqlitex.Plan) string {
	var why []string
	for _, table := range plan.Missing {
		why = append(why, "the table "+table+" is missing")
	}
	for _, column := range plan.Added {
		table, name, _ := strings.Cut(column, ".")
		why = append(why, "column "+name+" in table "+table+" is missing")
	}
	for _, o := range plan.Dropped {
		kind := o.Type
		if kind == sqlitex.Virtual {
			kind = "virtual table"
		}
		why = append(why, kind+" "+o.Name+" differs from the current icebath schema")
	}
	return strings.Join(why, ", ")
}

func (s *store) repair(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	launch.StartupOf(ctx).Lease(repairLease, "sessions_repair")
	path, err := s.target(r)
	if err != nil {
		return err
	}
	// Repair connections require custom store SQLite functions registered.
	if err := registerFunctions(); err != nil {
		return err
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return &sessions.Unneeded{Text: "No session database exists at " + path + ", nothing to repair."}
	}
	checkOnly := path + " does not open cleanly. Run Repair in /storage to fix it."
	// Incompatible schema versions are quarantined aside rather than repaired in place, matching open behavior.
	_, layout := inspect(ctx, path, s.indexedKeys()...)
	if mismatch, other := errors.AsType[*sqlitex.Mismatch](layout); other {
		progress(path+" cannot open because it was created by another version of icebath: "+strings.Join(mismatch.Reasons, ", ")+".", sessions.ToneBad)
		if r.GetCheckOnly() {
			return errors.New(checkOnly)
		}
		return s.setAside(ctx, path, r.GetForce(), progress)
	}
	verdict := opensCleanly(ctx, path)
	if verdict.Unavailable {
		return fmt.Errorf("could not inspect %s, so nothing was changed: %s Retry shortly.", path, strs.Sentence(verdict.Reason))
	}
	if verdict.Healthy() {
		if layout != nil {
			return fmt.Errorf("could not inspect session database schema: %s", strs.Sentence(layout.Error()))
		}
		why, err := s.lagging(ctx, path)
		if err != nil {
			return fmt.Errorf("could not inspect session database schema: %s", strs.Sentence(cited(err)))
		}
		if why == "" {
			// Clear any stale corruption latch once the database passes health and schema checks.
			s.mended(path)
			return &sessions.Unneeded{Text: path + " opens cleanly, no repair needed."}
		}
		progress(path+" requires schema repair because "+why+".", sessions.ToneBad)
		if r.GetCheckOnly() {
			return errors.New(checkOnly)
		}
		return s.redeclare(ctx, path, r.GetBackup(), r.GetForce(), progress)
	}
	progress(path+" does not open cleanly: "+strs.Sentence(verdict.Reason), sessions.ToneBad)
	if r.GetCheckOnly() {
		return errors.New(checkOnly)
	}
	if r.GetBackup() {
		progress("Creating backup and repairing database...", sessions.ToneSaid)
	} else {
		progress("Repairing database...", sessions.ToneSaid)
	}
	var repaired sessions.Repaired
	operate := func() error {
		var err error
		repaired, err = s.surgery(ctx, path, r.GetBackup(), r.GetForce())
		return err
	}
	// Close store connections and block in-flight operations when repairing the active database.
	if s.usesFile(path) {
		err = s.exclusively(operate)
	} else {
		err = operate()
	}
	if repaired.Backup != "" {
		progress("  Backed up database to "+repaired.Backup+".", sessions.ToneSaid)
	}
	if err != nil {
		return err
	}
	if !repaired.Repaired {
		lines := []string{"Repair failed: " + strs.Sentence(repaired.Failure), "  The database was not modified."}
		source := path
		if repaired.Backup != "" {
			lines = append(lines, "  Backup saved at "+repaired.Backup+".")
			source = repaired.Backup
		}
		lines = append(lines, "  Preserve both files intact and do not delete them.", "",
			"  Next, run Rescue in /storage on "+source+".",
			"  It inspects recoverable data first without modifying the file, writes salvaged sessions into a new database,",
			"  and leaves the active database untouched.")
		return errors.New(strings.Join(lines, "\n"))
	}
	progress("  "+how(repaired.Strategy), sessions.ToneSaid)
	s.mended(path)
	progress(s.recovered(ctx, path), sessions.ToneGood)
	return nil
}

func (s *store) recovered(ctx context.Context, path string) string {
	uri, err := sqlitex.URI(path, "mode=ro")
	if err != nil {
		return "Repaired database."
	}
	defer trackRepair(path)()
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return "Repaired database."
	}
	defer db.Close()
	var count int64
	if db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&count) != nil {
		return "Repaired database."
	}
	return "Repaired database containing " + strs.Count(int(count), "session") + "."
}

// setAside quarantines an incompatible-version database under the first-open lock and initializes a fresh database in its place.
// Refuses if another process opens the file unless forced, or if an exclusive SQLite lock cannot be obtained.
func (s *store) setAside(ctx context.Context, path string, force bool, progress sessions.Progress) error {
	if err := exclusive("Moving database aside", path, force); err != nil {
		return err
	}
	var refused error
	err := s.reopen(ctx, path, func() error {
		_, release, err := exclusiveRepair(ctx, path)
		if err == nil {
			release()
		} else if contended, ok := errors.AsType[*sqlitex.Contended](err); ok {
			refused = fault.Contention(contended.Error(), contended)
			return refused
		}
		backup, err := sqlitex.Aside(path, sqlitex.OtherVersion)
		if err != nil {
			return fmt.Errorf("failed to move database aside: %w", err)
		}
		progress("  Moved incompatible database to "+backup+". Use Rescue in /storage on it to inspect recoverable sessions.", sessions.ToneSaid)
		return nil
	})
	if refused != nil {
		return refused
	}
	if err != nil {
		return fmt.Errorf("Repair failed: %s", strs.Sentence(err.Error()))
	}
	s.mended(path)
	progress("Initialized a new session database at "+path+".", sessions.ToneGood)
	return nil
}

// reopen releases path from this store if active, runs before under the first-open lock, and initializes a new store handle.
func (s *store) reopen(ctx context.Context, path string, before func() error) error {
	if s.usesFile(path) {
		return s.exclusively(func() error { return s.firstOpen(ctx, path, before) })
	}
	return s.firstOpen(ctx, path, before)
}

// firstOpen runs before under the first-open lock and opens path once via a temporary store.
func (s *store) firstOpen(ctx context.Context, path string, before func() error) error {
	return sqlitex.FirstOpen(path, 5*time.Second, func(locked bool) error {
		if !locked {
			return errors.New("another icebath process is currently opening the session database, retry repair shortly")
		}
		if err := before(); err != nil {
			return err
		}
		// Using a temporary store leaves the caller's store state untouched.
		db, err := (&store{config: s.config, registry: s.registry}).connect(ctx, path)
		if err != nil {
			return err
		}
		return db.Close()
	})
}

// copyBundle atomically publishes source and its journal sidecars to target via a staging file.
func copyBundle(source, target string) (string, error) {
	staging := filepath.Join(filepath.Dir(target), "."+filepath.Base(target)+".staging")
	// Clear any leftover staging bundle from an interrupted copy.
	sqlitex.Remove(staging)
	if err := sqlitex.Publish(source, staging, target); err != nil {
		return "", err
	}
	return target, nil
}
