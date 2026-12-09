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
	"regexp"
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
	// repairBudget is how many failed repairs of one damaged file the ledger beside it allows before the automatic repair stops trying
	// that file
	repairBudget = 3
	// keptBackups is how many forensic copies of a damaged database stay beside it, the newest ones
	keptBackups = 3
	// repairWait is how long a repair waits for the repair lock another process holds, sized for the slowest repair that runs
	// legitimately: a compaction of a database of several gigabytes
	repairWait = 120 * time.Second
	// snapshotRate is the slowest speed, in bytes each second, that a repair copy is given time for, so a large database is never cut off
	// by repairWait alone
	snapshotRate = 10 << 20
	// backupFloor and backupShare make the free space a forensic copy and a repair copy must leave on the disk: 256 MiB, or 2% of the
	// disk when that is more
	backupFloor = 256 << 20
	backupShare = 0.02
	// fingerprintSample is how many bytes of the head and of the tail of a file go into its fingerprint
	fingerprintSample = 64 << 10
	// repairLease is the progress lease a repair takes from the startup watchdog. A repair waits on the disk and uses little of the
	// processor, which the watchdog would otherwise read as a process that hangs
	repairLease = 15 * time.Minute
	// attemptsSuffix names the ledger beside a database that counts the failed repairs of the file in its current form
	attemptsSuffix = ".repair-attempts.json"
	// backupInfix and stagingInfix name a forensic copy beside a database and the staging copy it is written to first. The staging name
	// lies outside the copy's prefix, so a copy cut short is never counted, pruned in place of a whole one, or handed back as a copy
	backupInfix  = ".malformed-backup-"
	stagingInfix = ".backup-staging-"
)

// searchTables are the search indexes of the store, each a full text table SQLite keeps with shadow tables of its own
var searchTables = []string{"messages_fts", "messages_fts_trigram", "messages_fts_cjk"}

// volatileHeader are the byte ranges of a database header that move with every commit, the change counter and the number it is valid
// for, and not with a repair. A file whose schema is damaged still takes writes, so a fingerprint that kept them would change with every
// write and the ledger would never count past one failure
var volatileHeader = [][2]int{{24, 28}, {92, 96}}

// ftsObject matches the whole name of a search index table or one of its shadow tables. A table of another name that merely looks like
// one is never counted as a search index
var ftsObject = regexp.MustCompile(`^messages_fts(_trigram|_cjk)?(_data|_idx|_content|_docsize|_config|_segdir|_segments)?$`)

// integrityTree and integrityMissing find, in a line PRAGMA integrity_check writes, the root page of a damaged tree and the index a row
// is missing from
var (
	integrityTree    = regexp.MustCompile(`\bTree (\d+)\b`)
	integrityMissing = regexp.MustCompile(`missing from index (\S+)`)
)

// operationalCodes are the primary result codes of a statement that failed without SQLite finding damage in the file: an error in the
// statement or a missing table or module, a refused permission, an abort, a busy or locked database, a read-only file, an interrupt, a
// failed read or write, a full disk, a file that can't be opened, a lock protocol failure, an empty database and a changed schema
var operationalCodes = []int{1, 3, 4, 5, 6, 8, 9, 10, 13, 14, 15, 16, 17}

// how describes in words what a repair strategy did
func how(strategy string) string {
	switch strategy {
	case reconcileStrategy:
		return "It added the tables and columns the database lacked, and made its indexes, triggers and views the way this version of icebath " +
			"makes them."
	case "rebuild_fts":
		return "It rebuilt the search index."
	case "reindex_btree":
		return "It rebuilt the database indexes."
	case "dedup_schema":
		return "It removed doubled entries from the database layout."
	case "drop_fts_rebuild":
		return "It dropped the search index and built it again."
	case "repaired_by_other_process":
		return "Another icebath repaired it first."
	case "already_healthy":
		return "It was in good shape already."
	}
	return "It used the repair " + strategy + "."
}

// repairClaims holds the database files this process already repaired on its own while opening them, each by its path with links
// followed. An open repairs a file once at most, so a file the repair can't mend never loops through repairs and opens, and two openers of
// one file in this process never race into one repair
var repairClaims = struct {
	sync.Mutex
	paths map[string]bool
}{paths: map[string]bool{}}

// claimRepair claims the one automatic repair this process makes of the database at path, and reports whether this caller got it: the
// first caller for a path gets it, and every later caller is refused
func claimRepair(path string) bool {
	key := fsx.Written(path)
	repairClaims.Lock()
	defer repairClaims.Unlock()
	if repairClaims.paths[key] {
		return false
	}
	repairClaims.paths[key] = true
	return true
}

// repairOpen counts, by database file with its links followed, the connections that a repair or a probe of this process has open on
// it. rawSafe refuses a raw read of the file while any is open: closing the read's descriptor would drop the locks those connections
// hold, and another process could then write a file the repair believes it has alone
var repairOpen = struct {
	sync.Mutex
	paths map[string]int
}{paths: map[string]int{}}

// trackRepair counts one connection of this process to the database at path until the returned function runs, which the caller runs
// once the connection is closed. Running it again does nothing
func trackRepair(path string) func() {
	key := fsx.Resolved(path)
	repairOpen.Lock()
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

// exclusiveRepair takes the database at path alone for a repair through sqlitex.Exclusive, counted as a connection of this process for
// as long as it is held. The release lets the file go and ends the count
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

// probe reports whether the file opens and works cleanly, and why not, as opensCleanly finds it. A probe that could not run counts as not
// clean
func probe(ctx context.Context, path string) (bool, string) {
	verdict := opensCleanly(ctx, path)
	return verdict.Healthy(), verdict.Reason
}

// opensCleanly probes the existing database at path on a connection of its own and returns the verdict. It reads the journal mode, which
// is the first statement a damaged schema fails; runs the integrity check, whose first three problems are the reason; reads the sessions
// table; reads each search index; and writes a session and a message, which go through the triggers into the search indexes, then flushes
// each index so the buffered write reaches its tables the way a committed message does, and rolls everything back. So an index that
// refuses every new message while reads and the integrity check pass is found too. A search index that is not there, or that SQLite can't
// load, is fine, and so is a database whose tables are not made yet when the write meets that. A probe that could not run, because the
// context ended, another connection holds the file, the file can't be opened or written by this user, or the disk is full, is Unavailable:
// the store is then neither healthy nor due for a repair. The file is never made
func opensCleanly(ctx context.Context, path string) sessions.Verdict {
	if err := registerFunctions(); err != nil {
		return sessions.Verdict{Reason: "the functions the database calls could not be set up: " + cited(err), Unavailable: true}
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

// writeProbe writes a session and a message in a transaction it always rolls back, and flushes each search index inside it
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

// repairConn opens one connection to the existing database at path for a repair or a probe, with the query after the path, and sets the
// write barriers durableWrites sets. The connection counts for rawSafe until the returned function closes it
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

// durableWrites makes the writes of the connection reach the disk in order on macOS, where fsync does not order writes and a repair
// rewrites pages in place: checkpoints and commits sync in full. A database whose schema is damaged refuses both, and the repair goes on
// without them, so a strategy sets them again once the schema reads
func durableWrites(ctx context.Context, conn *sql.Conn) {
	if runtime.GOOS != "darwin" {
		return
	}
	conn.ExecContext(ctx, "PRAGMA checkpoint_fullfsync=1")
	conn.ExecContext(ctx, "PRAGMA synchronous=FULL")
}

// probeFailed returns the verdict for a probe that met err, with reason as its words
func probeFailed(err error, reason string) sessions.Verdict {
	return sessions.Verdict{Reason: reason, Unavailable: unprobed(err)}
}

// unprobed reports whether err stopped a probe without saying anything of the file's contents: the context ended, SQLite raised no error
// of its own, another connection holds the file, this user may not open or write it, the file can't be opened, or the disk is full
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

// operational reports whether err is a statement that SQLite refused without finding damage in the file
func operational(err error) bool {
	c, ok := code(err)
	return ok && slices.Contains(operationalCodes, c&0xff)
}

// notBuilt reports whether err names a table or a column that is not made yet, as in a new file whose open has not finished
func notBuilt(err error) bool {
	return holds(message(err), []string{"no such table", "no such column"})
}

// ftsUnavailable reports whether err says SQLite lacks the full text module or a tokenizer an index names
func ftsUnavailable(err error) bool {
	return holds(message(err), []string{"no such module", "no such tokenizer"})
}

// absent reports whether a search index statement failed because the index is not there or SQLite can't load it, which is no damage
func absent(err error) bool {
	c, ok := code(err)
	return ok && c&0xff == 1 && (notBuilt(err) || ftsUnavailable(err))
}

// consumesAttempt reports whether a failure before or after the strategies proves damage that a retry would meet again: SQLite found the
// file damaged or not a database. A lock, a timeout, a full disk or a failed read may clear, so they leave the budget of the file alone
func consumesAttempt(err error) bool {
	c, ok := code(err)
	return ok && (c&0xff == codeCorrupt || c&0xff == codeNotADB)
}

// structuralDamage reports whether the database at path has damage outside its search indexes, which no index rebuild can mend: the
// integrity check, read on a connection that can't write, names a tree or an index outside the search indexes, or the free page list, or
// the check itself fails on damage. A file that can't be opened, or that another connection holds, is not counted as damaged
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

// damageRaised reports whether a read failed on damage, an error of SQLite that is not one a statement meets without damage
func damageRaised(err error) bool {
	_, ok := code(err)
	return ok && !operational(err)
}

// damageStructural reports whether any object the integrity check names lies outside the search indexes: a tree whose root page belongs
// to an object that is not a search index table, an index outside them that a row is missing from, or the free page list. A line it can't
// read counts for nothing
func damageStructural(lines []string, roots map[int64]string) bool {
	for _, line := range lines {
		if strings.HasPrefix(line, "Freelist") {
			return true
		}
		if tree := integrityTree.FindStringSubmatch(line); tree != nil {
			root, err := strconv.ParseInt(tree[1], 10, 64)
			if name := roots[root]; err == nil && name != "" && !ftsObject.MatchString(name) {
				return true
			}
		}
		if missing := integrityMissing.FindStringSubmatch(line); missing != nil && !ftsObject.MatchString(missing[1]) {
			return true
		}
	}
	return false
}

// backupHeadroom returns the free space a copy must leave on a disk of total bytes, beyond the copy itself: 2% of the disk, and 256 MiB
// at least. A refused copy stops the repair, so a large fixed reserve would keep a repair from ever running on a small disk
func backupHeadroom(total int64) int64 {
	return max(backupFloor, int64(float64(total)*backupShare))
}

// diskBudget returns what a copy of the database at path takes, its main file and each journal beside it, the free bytes on its disk and
// the headroom a copy must leave there. why is set, and the sizes are zero, when a size can't be read, so the copy named by what is refused:
// the nearly full disk these checks are for is where reading the sizes fails most
func diskBudget(path, what string) (need, free, room int64, why string) {
	need, err := sqlitex.Footprint(path)
	if err != nil {
		return 0, 0, 0, fmt.Sprintf("the size of %s could not be read (%s), so the %s was refused rather than risk filling the disk", path,
			cited(err), what)
	}
	free, total, ok := fsx.Disk(filepath.Dir(path))
	if !ok {
		return 0, 0, 0, fmt.Sprintf("the free space on %s could not be read, so the %s was refused rather than risk filling the disk",
			filepath.Dir(path), what)
	}
	return need, free, backupHeadroom(total), ""
}

// backupShort returns why a forensic copy of need bytes of the database at path does not fit on its disk with free bytes and room of
// headroom, and an empty string when it fits
func backupShort(path string, need, free, room int64) string {
	if free-need >= room {
		return ""
	}
	return fmt.Sprintf("only %s is free on %s, and a copy of the damaged database takes %s and must leave %s free", bytesOf(free),
		filepath.Dir(path), bytesOf(need), bytesOf(room))
}

// scratchShort returns why the working copy of need bytes of the database at path does not fit on its disk with free bytes and room of
// headroom, and an empty string when it fits. A compaction of the copy may take twice its size again, and the same reserve then covers
// writing the repaired copy over the database
func scratchShort(path string, need, free, room int64) string {
	if free >= need+2*need+room {
		return ""
	}
	return fmt.Sprintf("only %s is free on %s: the working copy for the repair takes up to %s, compacting it may take another %s, and %s "+
		"must stay free. Free some space on the disk, then repair again", bytesOf(free), filepath.Dir(path), bytesOf(need), bytesOf(2*need),
		bytesOf(room))
}

// recoverHint tells what to do when a repair of the database at path can't make its forensic copy
func recoverHint(path string) string {
	return "Free some space on the disk, then repair again, or first see what can be rescued with Rescue in /storage on " + path + "."
}

// backupRoom returns why a forensic copy of the database at path is refused for the space on its disk, and an empty string when it fits.
// A full copy on a nearly full disk can stop every program on the computer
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

// scratchRoom returns why the working copy and its compaction don't fit on the disk of the database at path, and an empty string when
// they fit
func scratchRoom(path string) string {
	need, free, room, why := diskBudget(path, "repair copy")
	if why != "" {
		return why
	}
	return scratchShort(path, need, free, room)
}

// snapshotDeadline returns how long one copy of the database at path may take: as long as the slowest copy speed takes for the main file
// and each journal beside it, since a write-ahead log can hold committed rows the main file lacks yet, and repairWait at least. A file
// that is not there counts for nothing, as a journal can go between the listing and the look. The error is a file whose size can't be
// read for another reason, and the copy does not start then
func snapshotDeadline(path string) (time.Duration, error) {
	n, err := sqlitex.Footprint(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	return max(repairWait, time.Duration(float64(n)/snapshotRate*float64(time.Second))), nil
}

// timed runs a copy of a repair with a deadline of its own, and words a copy that the deadline stopped
func timed(ctx context.Context, deadline time.Duration, run func(context.Context) error) error {
	bounded, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	err := run(bounded)
	if err != nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("the copy took longer than %s, so it was stopped", strs.About(deadline))
	}
	return err
}

// rawSafe reports whether reading the bytes of the database at path is safe in this process: no store of this process has the file open,
// and no connection of a repair or a probe of this process has it open either. Closing a descriptor of a file drops every lock this
// process holds on it through POSIX locks, so a raw read under an open connection would let another process write while that connection
// believes it holds the file. The caller's own store is not asked, because a repair runs only once the caller closed its own connections
// to the file, and the open that repairs a damaged catalog holds its store's mu while it does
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

// fingerprint identifies the database at path in its current form for the repair ledger: its size and a hash of its first and last 64 KiB,
// with the header fields that move with every commit masked. The time of its last change is left out, because a damaged file still takes
// writes and every repair moves it. It is empty when reading the file is not safe or fails, and a caller never puts a key of another shape
// in its place, as the ledger compares keys for equality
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

// repairLedger records the failed repairs of a database in its current form, in the file beside it
type repairLedger struct {
	Fingerprint string `json:"fingerprint"`
	Failed      int    `json:"failed_attempts"`
	Last        string `json:"last_attempt"`
}

// readLedger returns the ledger beside the database at path. A ledger that is not there or does not read is an empty one
func readLedger(path string) repairLedger {
	var ledger repairLedger
	data, err := os.ReadFile(path + attemptsSuffix)
	if err != nil || json.Unmarshal(data, &ledger) != nil {
		return repairLedger{}
	}
	return ledger
}

// budgetSpent reports whether the database at path already used up its repairs: the ledger counts repairBudget failures against the file
// in its current form. When its fingerprint can't be read, the size the ledger recorded decides, since another connection would otherwise
// hide a spent budget on every try. A ledger that is not there or does not read, and a file that can't be read, are not spent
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

// spentText says that the repair of the database at path stopped because its budget is spent, and what to do instead
func spentText(path string) string {
	return fmt.Sprintf("the automatic repair already failed %d times on this exact file, so the damage is beyond what it mends, most likely "+
		"in the pages of a table. Restore a backup, or see what can be rescued with Rescue in /storage on %s: it first shows what can be "+
		"rescued without changing anything, then writes it into a new database and leaves this one as it is. Rescue copies the file first and "+
		"works on the copy. Do not open the database with a sqlite3 shell, since a shell that has the write-ahead log reset bug can split it "+
		"into two databases. To let the automatic repair try again anyway, delete %s", repairBudget, path, filepath.Base(path+attemptsSuffix))
}

// recordRepair updates the ledger beside the database at path after a repair that ran a strategy or mended the file. A mended file
// clears the ledger. A failure counts against the file in its form after the repair, adding to the count when the ledger names that form
// and starting over at one when it names another. When the fingerprint can't be read, the ledger keeps the form it recorded and still
// counts, since dropping the failure would let another connection reset the budget every time, and with no form recorded nothing is
// written. Failures to write the ledger are logged
func (s *store) recordRepair(path string, repaired bool) {
	ledgerPath := path + attemptsSuffix
	if repaired {
		if err := os.Remove(ledgerPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Warn().Err(err).Str("ledger", ledgerPath).Msg("The repair ledger of the session database could not be removed")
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
		log.Warn().Err(err).Str("ledger", ledgerPath).Msg("The repair ledger of the session database could not be updated")
	}
}

// malformedBackups returns the forensic copies of the database at path, newest first by name, without their journals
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

// pruneMalformed removes all but the keptBackups newest forensic copies of the database at path, each with its journals
func pruneMalformed(path string) {
	backups := malformedBackups(path)
	for _, stale := range backups[min(keptBackups, len(backups)):] {
		for _, victim := range append([]string{stale}, sqlitex.Journals(stale)...) {
			if err := os.Remove(victim); err != nil && !errors.Is(err, fs.ErrNotExist) {
				log.Warn().Err(err).Str("backup", victim).Msg("An old copy of the damaged session database could not be removed")
			}
		}
	}
}

// forensicBackup copies the bytes of the damaged database at path and its journals to path.malformed-backup-YYYYmmdd_HHMMSS, numbered
// when that name is taken, and returns the copy, or why it was refused. The bytes are copied as they are, since the file does not open
// cleanly and the copy is what a person reads when every strategy fails. It is refused while a store or a repair connection of this
// process has the file open, since the raw read would drop that connection's locks. Staging copies left by an earlier repair that stopped are removed first. When
// the newest earlier copy holds the same bytes, journals included, that copy is the answer and no new one is made. A copy that does not
// fit on the disk with its headroom is refused. After a new copy only the keptBackups newest stay
func (s *store) forensicBackup(path string) (string, string) {
	if !s.rawSafe(path) {
		reason := fmt.Sprintf("a session store or a repair of this process still has %s open, and copying its bytes would drop the locks "+
			"of that connection. Close the other session stores first", path)
		log.Error().Str("path", path).Msg("The damaged session database was not copied for a backup, because a connection of this process " +
			"has it open")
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
				log.Info().Str("backup", newest[0]).Msg("Kept the earlier copy of the damaged session database, which holds the same bytes")
				return newest[0], ""
			}
		}
	}
	if why := backupRoom(path); why != "" {
		log.Error().Str("path", path).Str("reason", why).Msg("The damaged session database was not copied for a backup")
		return "", why
	}
	if err := sqlitex.Publish(path, path+stagingInfix+stamp, backup); err != nil {
		log.Warn().Err(err).Str("path", path).Msg("The damaged session database could not be copied for a backup")
		return "", "the backup copy failed: " + cited(err)
	}
	pruneMalformed(path)
	return backup, ""
}

// unlinkTriple removes the database at path and every journal beside it, what is not there counting as removed, and returns what could
// not be removed, empty when everything went. A removal that the system refuses for a moment is tried ten times, 50 ms apart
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

// writerRefusal refuses a repair while another connection may write the database at path: a process the holder scan finds, what the scan
// could not inspect unless the repair is forced past it, and then a connection SQLite finds holding the file when the repair asks for the
// file alone. The store's own connections are closed first, as the last check counts them too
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

// modeBefore reads the journal mode of the database at path before a repair, and returns an empty string when the file can't be read,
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

// restoreMode sets the journal mode the settings ask for on the connection that has the repaired database alone, the way an open sets
// it: a file in write-ahead mode stays so, delete is set when the settings ask for it or the folder is shared with a virtual machine, a file
// on a network file system keeps its rollback journal unless Journal mode was chosen, and write-ahead mode is set otherwise, falling back to
// delete where the file system can't share its memory. It runs on the repair's own connection, because a new connection opened after the
// repair let go of the file could start a new log beside a log another process still writes. The repair is done by then, so a failure is
// logged and the next open sets the mode
func (s *store) restoreMode(ctx context.Context, conn *sql.Conn, path, before string) {
	current, known := diskMode(ctx, conn)
	if !known {
		log.Warn().Str("path", path).Msg("The journal mode of the repaired session database could not be read. The next open sets it")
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
		// The settings ask for delete, and a file left in another mode is a mode the open refuses to keep, as it says
		if err == nil && configured == sqliteconfig.Delete && after != sqliteconfig.Delete {
			err = fmt.Errorf("the journal mode is %q after the switch to delete", after)
		}
	case slices.Contains(fsx.NetworkKinds, kind) && !s.config.Configured(sqliteconfig.JournalMode):
		// A network file system starts no write-ahead log the user did not choose, so the file keeps the rollback journal it has
	default:
		after, err = setMode(ctx, conn, "WAL")
		switch text := strings.ToLower(fmt.Sprint(err)); {
		case err != nil && (strings.Contains(text, "locking protocol") || strings.Contains(text, "not authorized") ||
			strings.Contains(text, "disk i/o error")):
			// The file system can't share the memory of a write-ahead log
			after, err = setMode(ctx, conn, "DELETE")
		case err == nil && after == sqliteconfig.WAL:
			companions(ctx, conn)
		}
	}
	if err != nil {
		log.Warn().Err(err).Str("path", path).Msg("The journal mode of the repaired session database could not be set again. The next open sets it")
		return
	}
	if before != "" && after != before {
		log.Warn().Str("path", path).Str("before", before).Str("after", after).Msg("The repair changed the journal mode of the session database, " +
			"as the settings and the file system ask for")
	}
}

// repairStrategy is one way to mend a damaged copy of the database, run on a connection to the copy
type repairStrategy struct {
	name string
	run  func(ctx context.Context, conn *sql.Conn) error
}

// repairStrategies are the ways to mend a copy, least destructive first
var repairStrategies = []repairStrategy{
	{"rebuild_fts", rebuildSearch},
	{"reindex_btree", reindexTrees},
	{"dedup_schema", dedupSchema},
	{"drop_fts_rebuild", dropSearch},
}

// rebuildSearch rebuilds each search index from the messages it indexes, the least change that mends an index that refuses writes while
// reads work. An index that is not there, or that a statement fails on without damage, is passed over
func rebuildSearch(ctx context.Context, conn *sql.Conn) error {
	for _, table := range searchTables {
		if _, err := conn.ExecContext(ctx, `INSERT INTO `+table+`(`+table+`) VALUES ('rebuild')`); err != nil && !operational(err) {
			return err
		}
	}
	return nil
}

// reindexTrees rewrites every index from the rows of its table, which mends an index that holds the wrong number of entries
func reindexTrees(ctx context.Context, conn *sql.Conn) error {
	durableWrites(ctx, conn)
	_, err := conn.ExecContext(ctx, "REINDEX")
	return err
}

// dedupSchema removes doubled entries from the schema catalog, keeping the first entry of each type and name, search indexes included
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

// dropSearch removes every search index from the schema catalog and compacts the copy, the strategy that changes most. The indexes are
// made again from the messages at the next open. A compaction rebuilds the file from the schema SQLite can still read, so on a damaged
// catalog it drops every table it can't reach, which is why every strategy runs on a copy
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

// editMaster runs an edit of the schema catalog with writes to the catalog allowed, and moves the schema cookie when the edit changed
// something, so other connections drop the schema they keep and stop firing triggers into tables the edit removed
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

// bumpCookie moves the schema cookie one up, within SQLite's 32-bit range. An edit of the catalog leaves it as it was, unlike ordinary
// changes of the schema, and other connections compare it to know that the schema changed. A failure is logged
func bumpCookie(ctx context.Context, conn *sql.Conn) {
	var version int64
	err := conn.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&version)
	if err == nil {
		_, err = conn.ExecContext(ctx, fmt.Sprintf("PRAGMA schema_version=%d", (version+1)&0x7FFFFFFF))
	}
	if err != nil {
		log.Warn().Err(err).Msg("The schema cookie of the repaired session database could not be moved")
	}
}

// runStrategies runs each strategy on the copy at scratch, least destructive first, and probes the copy after each, until one leaves it
// opening cleanly. It returns that strategy, or the failure of the last one. A strategy that fails, whatever SQLite said, is that
// strategy's failure, and the next one runs. A probe that could not run says nothing of the copy, and ends the run as unavailable, as an
// ended context does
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
				log.Warn().Err(err).Str("strategy", step.name).Msg("A repair strategy failed on the copy of the session database")
			}
		}
		if ctx.Err() != nil {
			return "", cited(ctx.Err()), true
		}
		switch {
		case verdict.Unavailable:
			return "", verdict.Reason, true
		case verdict.Healthy():
			log.Warn().Str("strategy", step.name).Msg("A repair strategy mended the copy of the session database")
			return step.name, "", false
		}
		if final {
			failure = verdict.Reason
		}
	}
	return "", failure, false
}

// surgery repairs the damaged database at path, never on the only copy of it. A file whose repairs failed repairBudget times in its
// current form is left alone. Repairs run one process at a time under path.repair.lock, which a repair waits repairWait for. When another
// process holds the lock past that, the file is probed again: when the other repair mended it, the answer is repaired_by_other_process,
// and otherwise the repair is refused. Under the lock the budget is read again, since a repair queued ahead may have spent it. A process
// the holder scan finds holding the file, what the scan could not inspect unless force goes past it, and any connection SQLite finds
// holding it refuse the repair before anything is copied. The locked part makes a forensic copy first when backup is set, then takes the
// file alone, copies it whole through SQLite, runs the strategies on that copy, and writes the mended copy over the file through SQLite,
// page by page in one transaction, on the connection that kept every other connection out from the copy to the end. The file keeps its
// identity, so a process that held it reads the mended pages and none is left writing a file the path no longer names. The journal mode
// is set again on that connection. The ledger counts a failure only once a strategy ran on the copy, or when SQLite found the file
// damaged, so a lock, a timeout or a full disk never spends the budget. The error is a refusal that changed nothing in the file, and every
// other failure is in Repaired.Failure. The store's own connections to the file are closed first
func (s *store) surgery(ctx context.Context, path string, backup, force bool) (sessions.Repaired, error) {
	launch.StartupOf(ctx).Lease(repairLease, "sessions_repair")
	var out sessions.Repaired
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		out.Failure = "there is no session database at " + path + " to repair"
		return out, nil
	} else if err != nil {
		out.Failure = fmt.Sprintf("the session database at %s can't be read: %s", path, cited(err))
		return out, nil
	}
	if s.budgetSpent(path) {
		out.Failure = spentText(path)
		return out, nil
	}
	release, held, holder, err := fsx.LockRecorded(ctx, path+".repair.lock", repairWait)
	if !held {
		// The other repair may have mended the file while this one waited
		if opensCleanly(ctx, path).Healthy() {
			return sessions.Repaired{Repaired: true, Strategy: "repaired_by_other_process"}, nil
		}
		if err != nil {
			log.Warn().Err(err).Str("path", path).Msg("The repair lock of the session database could not be taken, so the repair stopped " +
				"rather than run without it")
			return out, fault.Contention(fmt.Sprintf("The repair lock for %s could not be taken (%s), so the repair stopped rather than race "+
				"another icebath that may be repairing the file. Try again in a moment.", path, cited(err)), err)
		}
		log.Warn().Str("path", path).Str("holder", holder.String()).Dur("waited", repairWait).Msg("Another process held the repair lock " +
			"of the session database, so this repair stopped rather than race it")
		return out, fault.Contention(fmt.Sprintf("Another icebath is repairing %s right now (%s), so this repair stopped rather than race "+
			"it. Run it again once the other finishes.", path, holder.String()), nil)
	}
	defer release()
	var attempted bool
	var refused error
	if s.budgetSpent(path) {
		out.Failure = spentText(path)
	} else if refused = writerRefusal(ctx, path, force); refused == nil {
		// A repaired file comes back in the journal mode of its copy, so the mode is read first to tell a change afterwards
		before := modeBefore(ctx, path)
		out, attempted, refused = s.surgeryLocked(ctx, path, backup, before)
		if out.Repaired {
			out.JournalBefore = before
		}
	}
	// The ledger changes under the repair lock, so two repairs never lose each other's count, and a repair that stopped before any
	// strategy ran on the copy counts nothing
	if attempted || out.Repaired {
		s.recordRepair(path, out.Repaired)
	}
	return out, refused
}

// surgeryLocked is the part of surgery that runs under the repair lock, with before the journal mode the file had. It also reports
// whether the repair counts against the budget
func (s *store) surgeryLocked(ctx context.Context, path string, backup bool, before string) (out sessions.Repaired, attempted bool,
	refused error) {
	scratch := path + ".repair-scratch"
	if failed := unlinkTriple(scratch); failed != "" {
		out.Failure = "a working copy an earlier repair left could not be removed before the check: " + failed
		return out, false, nil
	}
	// A repair queued behind another may find the file mended, and repairing it again could undo that
	verdict := opensCleanly(ctx, path)
	switch {
	case verdict.Healthy():
		out.Repaired, out.Strategy = true, "already_healthy"
		return out, false, nil
	case verdict.Unavailable:
		out.Failure = "the database could not be checked before the repair: " + verdict.Reason
		return out, false, nil
	}
	if backup {
		// The forensic copy comes before the file is taken alone, since its raw read would drop the locks of that connection
		kept, why := s.forensicBackup(path)
		out.Backup = kept
		if kept == "" {
			out.Failure = "the backup was refused, so the repair stopped rather than change the only copy of the damaged database: " + why
			return out, false, nil
		}
	}
	guard, release, err := exclusiveRepair(ctx, path)
	if err != nil {
		if contended, ok := errors.AsType[*sqlitex.Contended](err); ok {
			return out, consumesAttempt(err), fault.Contention(contended.Error(), contended)
		}
		out.Failure = "the database could not be taken alone for the repair: " + cited(err)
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
		out.Failure = fmt.Sprintf("a whole copy of %s to repair could not be made: %s", path, cited(err))
		return out, consumesAttempt(err), nil
	}
	// A half mended copy beside the database could be taken for the real one
	defer func() {
		if failed := unlinkTriple(scratch); failed != "" {
			log.Warn().Str("path", scratch).Str("left", failed).Msg("The working copy of the session database repair could not be removed")
		}
	}()
	strategy, failure, unavailable := runStrategies(ctx, scratch)
	switch {
	case unavailable:
		out.Failure = "the repaired copy could not be checked: " + failure
		return out, false, nil
	case strategy == "":
		out.Failure = failure
		attempted = true
	default:
		// The promotion copies the mended copy, so the time it may take follows the size of that copy
		promoteBy, err := snapshotDeadline(scratch)
		if err == nil {
			err = timed(ctx, promoteBy, func(ctx context.Context) error { return guard.Promote(ctx, scratch, promoteBy) })
		}
		if err != nil {
			out.Failure = "the repaired copy could not be written over the database, which is unchanged: " + cited(err)
			attempted = consumesAttempt(err)
			log.Error().Err(err).Str("path", path).Msg("The repaired copy of the session database could not be written over it")
			break
		}
		out.Repaired, out.Strategy, attempted = true, strategy, true
		log.Warn().Str("strategy", strategy).Str("path", path).Msg("Repaired the session database and wrote the repaired copy over it in " +
			"one transaction")
		s.restoreMode(ctx, guard.Conn(), path, before)
	}
	if !out.Repaired {
		log.Error().Str("path", path).Str("backup", out.Backup).Msg("The repair could not mend the session database. Nothing it held was " +
			"changed or lost, and a backup may need to be restored")
	}
	return out, attempted, nil
}

// writable refuses, or mends, a database file or folder that this user can't write, before the first connection opens it: the folder
// the file is in, then the file and its write-ahead log and shared memory when they are there, or the folder alone when directoryOnly is
// set. A path that is not on disk is passed over. Inside the settings folder home, which icebath owns, a read-only one gets read and
// write access for its owner, and search access for a folder, and the open goes on. Anything else is refused with the file named and the
// command that fixes it. A write-ahead log is never removed, since it holds saved data that goes into the database once it is writable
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
		// A journal that a closing connection removed between the listing and this check is gone, not read-only
		if t.dir && !fsx.IsDir(t.path) || usable(t.path) {
			continue
		}
		x, noun := "", "file"
		if t.dir {
			x, noun = "x", "folder"
		}
		if home != "" && fsx.Within(fsx.Resolved(t.path), fsx.Resolved(home)) {
			if info, err := os.Stat(t.path); err == nil {
				// The whole mode goes back with the owner's bits added, so a folder keeps its setgid or sticky bit
				mode := info.Mode() | 0o600
				if t.dir {
					mode |= 0o100
				}
				os.Chmod(t.path, mode)
			}
			if access(t.path) == nil {
				log.Info().Str("path", t.path).Msg("The session database " + noun + " was read-only, so icebath made it writable with chmod u+rw" + x)
				continue
			}
		}
		extra := ""
		if strings.HasSuffix(t.path, "-wal") {
			extra = " Do not delete the -wal file, because it holds saved data that goes into the database once the file is writable."
		}
		return fmt.Errorf("icebath can't open %s, because the %s %s is read-only for your user and the session database must be written. "+
			"Make it writable with chmod u+rw%s '%s', or with sudo chown when another user owns it.%s", filepath.Base(path), noun, t.path, x,
			t.path, extra)
	}
	return nil
}

// usable reports whether this user may read and write the file or folder at path, or nothing is there anymore
func usable(path string) bool {
	err := access(path)
	return err == nil || errors.Is(err, fs.ErrNotExist) || access(path) == nil
}

// usesFile reports whether the file at path is the database file the settings name, which the store keeps open, by its path or by the
// file its links lead to
func (s *store) usesFile(path string) bool {
	file, err := s.file()
	return err == nil && (file == filepath.Clean(path) || fsx.Resolved(file) == fsx.Resolved(path))
}

// mended forgets the damage the process latched for the database at path once a repair verified the file, and the halt of the store's
// own handle when the file is the one the store uses, since the halt described the file the repair rewrote
func (s *store) mended(path string) {
	unlatch(path)
	if s.usesFile(path) {
		s.mu.Lock()
		s.halted = nil
		s.mu.Unlock()
	}
}

// inspect reads, without changing the file, what bringing it into this version's layout takes. It returns a *sqlitex.Mismatch when the file
// has another layout. keys are the model settings keys the store keeps an index of, which the file has too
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

// changes describes in words what a plan changes. It returns an empty string when the plan changes nothing
func changes(plan sqlitex.Plan) string {
	var why []string
	for _, table := range plan.Missing {
		why = append(why, "the table "+table+" is missing")
	}
	for _, column := range plan.Added {
		table, name, _ := strings.Cut(column, ".")
		why = append(why, "the column "+name+" in the table "+table+" is missing")
	}
	for _, o := range plan.Dropped {
		kind := o.Type
		if kind == sqlitex.Virtual {
			kind = "virtual table"
		}
		why = append(why, "the "+kind+" "+o.Name+" differs from what this version of icebath makes")
	}
	return strings.Join(why, ", ")
}

func (s *store) repair(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	launch.StartupOf(ctx).Lease(repairLease, "sessions_repair")
	path, err := s.target(r)
	if err != nil {
		return err
	}
	// A repair reads and rebuilds the store through its own connections, which need the store's functions
	if err := registerFunctions(); err != nil {
		return err
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return &sessions.Unneeded{Text: "There is no session database at " + path + ", so there is nothing to repair."}
	}
	checkOnly := path + " does not open cleanly. Use Repair in /storage to mend it."
	// A file with another layout is not damage to mend. The repair moves the full file aside and starts a new database, which is what
	// opening the file does too
	_, layout := inspect(ctx, path, s.indexedKeys()...)
	if mismatch, other := errors.AsType[*sqlitex.Mismatch](layout); other {
		progress(path+" does not open, because it was made by another version of icebath: "+strings.Join(mismatch.Reasons, ", ")+".", sessions.ToneBad)
		if r.GetCheckOnly() {
			return errors.New(checkOnly)
		}
		return s.setAside(ctx, path, r.GetForce(), progress)
	}
	verdict := opensCleanly(ctx, path)
	if verdict.Unavailable {
		return fmt.Errorf("icebath could not check %s, so nothing was changed: %s Try again in a moment.", path, strs.Sentence(verdict.Reason))
	}
	if verdict.Healthy() {
		if layout != nil {
			return fmt.Errorf("icebath could not check the session database layout: %s", strs.Sentence(layout.Error()))
		}
		why, err := s.lagging(ctx, path)
		if err != nil {
			return fmt.Errorf("icebath could not check the session database layout: %s", strs.Sentence(cited(err)))
		}
		if why == "" {
			// A file that opens cleanly proves that damage the process latched for it is gone
			s.mended(path)
			return &sessions.Unneeded{Text: path + " opens cleanly, so it does not need a repair."}
		}
		progress(path+" does not open cleanly, because "+why+".", sessions.ToneBad)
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
		progress("Repairing it, after making a backup...", sessions.ToneSaid)
	} else {
		progress("Repairing it...", sessions.ToneSaid)
	}
	var repaired sessions.Repaired
	operate := func() error {
		var err error
		repaired, err = s.surgery(ctx, path, r.GetBackup(), r.GetForce())
		return err
	}
	// The repair works on the file in use only while the store has it closed and this process has no read or write in flight
	if s.usesFile(path) {
		err = s.exclusively(operate)
	} else {
		err = operate()
	}
	if repaired.Backup != "" {
		progress("  Backed up the database to "+repaired.Backup+".", sessions.ToneSaid)
	}
	if err != nil {
		return err
	}
	if !repaired.Repaired {
		lines := []string{"The repair failed: " + strs.Sentence(repaired.Failure), "  The database was not changed."}
		source := path
		if repaired.Backup != "" {
			lines = append(lines, "  The backup is kept at "+repaired.Backup+".")
			source = repaired.Backup
		}
		lines = append(lines, "  Keep both the database and the backup, and do not delete them.", "",
			"  Next, use Rescue in /storage on "+source+".",
			"  It first shows what can be rescued without changing anything, then writes what it can into a new database,",
			"  and leaves the database in use unchanged.")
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
		return "Repaired the database."
	}
	defer trackRepair(path)()
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return "Repaired the database."
	}
	defer db.Close()
	var count int64
	if db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&count) != nil {
		return "Repaired the database."
	}
	return "Repaired the database, which holds " + strs.Count(int(count), "session") + "."
}

// setAside moves a database with another layout aside under the lock for its first open, and starts a new database in its place. A
// process that holds the file would go on writing the moved file while a new database starts at the path, so the move is refused while
// the holder scan finds one, or finds what it could not inspect unless force goes past it, and while SQLite finds another connection
// holding the file right before the move
func (s *store) setAside(ctx context.Context, path string, force bool, progress sessions.Progress) error {
	if err := exclusive("Moving the database aside", path, force); err != nil {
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
			return fmt.Errorf("the database could not be moved aside: %w", err)
		}
		progress("  Moved the database to "+backup+". To see which sessions can be brought back, use Rescue in /storage on it.", sessions.ToneSaid)
		return nil
	})
	if refused != nil {
		return refused
	}
	if err != nil {
		return fmt.Errorf("The repair failed: %s", strs.Sentence(err.Error()))
	}
	s.mended(path)
	progress("Started a new session database at "+path+".", sessions.ToneGood)
	return nil
}

// reopen opens the file at the path again under the lock for its first open, after the function readies it. When the store has that file in
// use, the store releases the file first and opens it again on the next request
func (s *store) reopen(ctx context.Context, path string, before func() error) error {
	if s.usesFile(path) {
		return s.exclusively(func() error { return s.firstOpen(ctx, path, before) })
	}
	return s.firstOpen(ctx, path, before)
}

// firstOpen readies the file with the function and opens it with a separate store, under the lock for its first open
func (s *store) firstOpen(ctx context.Context, path string, before func() error) error {
	return sqlitex.FirstOpen(path, 5*time.Second, func(locked bool) error {
		if !locked {
			return errors.New("another icebath is opening the session database right now. Run the repair again in a moment")
		}
		if err := before(); err != nil {
			return err
		}
		// A separate store opens the file, so the store in use keeps its state for its own file
		db, err := (&store{config: s.config, registry: s.registry}).connect(ctx, path)
		if err != nil {
			return err
		}
		return db.Close()
	})
}

// copyBundle copies the bytes of the database and its journals to target through staging names beside it, the main file moved into place
// last, so a copy cut short leaves nothing at target, and returns target
func copyBundle(source, target string) (string, error) {
	staging := filepath.Join(filepath.Dir(target), "."+filepath.Base(target)+".staging")
	// A staging copy that an earlier copy left when it was cut short goes first
	sqlitex.Remove(staging)
	if err := sqlitex.Publish(source, staging, target); err != nil {
		return "", err
	}
	return target, nil
}
