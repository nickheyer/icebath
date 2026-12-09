package sessions

import (
	"context"
	"time"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// PhysicalAdmin is the capability the admin verbs need, which Capabilities.Admin declares. A store that does not declare it answers every
// admin verb with a fault.Unsupported naming PhysicalAdmin, so callers branch on the flag or on that answer and never on a store name.
const PhysicalAdmin = "physical_admin"

// WriteProbeLimit is the store size above which WriteHealth skips its probe while a live process writes to the store, unless the caller
// is fixing the store.
const WriteProbeLimit int64 = 1 << 30

// WriteProbeSkipped is the reason WriteHealth gives when it skipped its probe, which the doctor shows as a notice.
const WriteProbeSkipped = "The session database write check was skipped, because another process is writing to it and it is larger " +
	"than 1 GB. Run /doctor fix to check it."

// BrowseReconcileBudget is how long ReconcileForBrowse may keep the store's maintenance lock for its schema catch-up. A server that
// starts meanwhile waits for the budget to run out.
const BrowseReconcileBudget = 3 * time.Second

// BrowseReconcilePurpose is the purpose that the maintenance lock records while ReconcileForBrowse keeps it.
const BrowseReconcilePurpose = "browse_schema_reconcile"

// VerifyLimit is the file size above which VerifyFile runs a cheap structural probe in place of a full integrity check.
const VerifyLimit int64 = 2 << 30

// RecoveryChunk is how many rows RecoverTranscripts copies in each step when the caller leaves the count at zero.
const RecoveryChunk = 1000

// IntegrityCheck answers with one of these words or with the first problem that the check found.
const (
	// IntegrityOK is the answer for a sound file
	IntegrityOK = "ok"
	// IntegrityAbsent is the answer when no store file exists
	IntegrityAbsent = "absent"
	// IntegrityIncomplete starts the answer when the check ran past its deadline, followed by ": exceeded" and the deadline in seconds
	IntegrityIncomplete = "check-incomplete"
	// IntegrityFailed starts the answer when the check could not run, followed by ": " and the error
	IntegrityFailed = "check-failed"
)

// Admin runs physical operations on the store file, outside the session contracts. Each verb acts on the file the store has open, and
// the verbs with a path act on a database file with no live store behind it. Upkeep.Stats gives the store's row counts and file facts.
// Reconciling brings a lagging schema back to the declared one, Compacting gives back free space and keeps the search index storage in
// the current layout, and ProfileRepair settles the rows where a profile disagrees with itself. Errors come from the fault family:
// fault.ErrCorrupt, fault.ErrReplaced, fault.ErrContention, fault.Drift and fault.ErrLedgered.
type Admin interface {
	Reconciling
	Compacting
	ProfileRepair
	// HolderCount returns how many processes have the store file open, this process included, and false when the scan can't count them
	HolderCount() (int, bool)
	// DeletedSidecars returns each process that has a deleted write-ahead log or shared memory file for the store open, this process
	// included
	DeletedSidecars() []Holder
	// ForeignHolders returns each other process that has the store file or one sidecar file open. A process or file that the scan could
	// not inspect is an unsure holder, so the answer fails closed
	ForeignHolders() []Holder
	// HeldRefusal returns why action may not run while other processes have the store open, or nil when no other process does. The
	// refusal is a *HeldError when force can override it, and a plain error when nothing can override it. Force only waives holders
	// that the scan could not inspect, never a process that it found
	HeldRefusal(action string, force bool) error
	// LiveWriter reports whether a live process writes to the store. A scan that can't tell counts as a writer
	LiveWriter(ctx context.Context) bool
	// OpensCleanly probes whether the store opens, reads every table and takes a write that it rolls back
	OpensCleanly(ctx context.Context) Verdict
	// StructuralDamage reports whether the store file has damage outside its search index. A file that can't be opened or is locked
	// reports false
	StructuralDamage(ctx context.Context) bool
	// Exclusive opens a connection that keeps every other opener out of the store file until release runs, and returns the operations
	// that run on that connection. It fails with fault.ErrContention when it can't keep the other openers out
	Exclusive(ctx context.Context) (guard RepairGuard, release func(), err error)
	// WriteHealth probes whether a write to the store fails, and rolls the write back. While a live process writes to the store, the
	// probe runs on a copy. When that store is larger than WriteProbeLimit and the caller is not fixing it, WriteHealth skips the probe
	// and gives the reason WriteProbeSkipped. A copy that fails returns the store error
	WriteHealth(ctx context.Context, fixing bool) (Verdict, error)
	// IntegrityCheck runs a quick integrity check on the store file, which stops at deadline when deadline is above zero. It answers
	// IntegrityOK, IntegrityAbsent, an answer starting with IntegrityIncomplete or IntegrityFailed, or the first problem found, and it
	// never fails
	IntegrityCheck(ctx context.Context, deadline time.Duration) string
	// JournalMode returns the store file's journal mode, and false when the mode can't be read
	JournalMode(ctx context.Context) (string, bool)
	// SetJournalMode switches the store file to mode, delete or wal, while no other process has it open, and returns the modes that the
	// file header reported before and after. A file already in mode returns that mode twice. Force waives only a holder scan that could
	// not finish, never a holder that the scan found. A holder, or an opener that appears before the switch, fails with
	// fault.ErrContention, and every other refusal fails with fault.ErrPermanent and its reason
	SetJournalMode(ctx context.Context, mode string, force bool) (before, after string, err error)
	// RepairSchema rebuilds a damaged schema, with a backup copy first when backup is set
	RepairSchema(ctx context.Context, backup bool) (Repaired, error)
	// SessionRows counts every session row in the store, archived and hidden rows too, on a read-only connection
	SessionRows(ctx context.Context) (int64, error)
	// RowCounts returns how many session and message rows the store has, and false when the counts can't be read
	RowCounts(ctx context.Context) (sessions, messages int64, ok bool)
	// ChangeStamp returns a value that changes whenever the store content changes, and false when the value can't be read
	ChangeStamp() (int64, bool)
	// BackupTo writes a consistent copy of the store to path within timeout and reports whether the copy completed
	BackupTo(ctx context.Context, path string, timeout time.Duration) (bool, error)
	// Preflight publishes an emergency copy beside the store and keeps the newest two copies. A store file that does not exist gives a
	// Snapshot with no path and a message. A copy that fails, or fails its check, returns an error and keeps the earlier copies
	Preflight(ctx context.Context) (Snapshot, error)
	// VerifyFile checks a database file with no live store behind it: its size, its header, then a full integrity check, or a cheap
	// structural probe for a file larger than limit. A zero limit means VerifyLimit
	VerifyFile(ctx context.Context, path string, limit int64) Verified
	// RestoreFrom replaces the store pages with the pages in snapshot, and never changes snapshot. Before runs once, right before the
	// store first changes, while no other writer can commit. When before fails, nothing is published
	RestoreFrom(ctx context.Context, snapshot string, before func() error) (bool, error)
	// EpochFloor returns the runtime epoch that a restore over the store file must keep, read on a read-only connection. A missing file
	// or epoch table gives 0, and an epoch that can't be read fails with a refusal that points to the transcript rescue
	EpochFloor(ctx context.Context) (int64, error)
	// RecoverTranscripts copies the readable transcripts from the damaged database at source into the new file output without opening
	// source itself, and returns a report on what it copied or, with Recovery.Inspect, on which tables are readable. A guard that refuses
	// fails with ErrRecoverySafety, and a source without a readable copy of a needed table fails with ErrRecoverySource
	RecoverTranscripts(ctx context.Context, source, output string, recovery Recovery) (map[string]any, error)
	// LedgerRows reports whether the database file at path has rows in the runtime ledgers
	LedgerRows(ctx context.Context, path string) (bool, error)
	// LedgerTable reports whether the database file at path has the admission ledger table, with rows or without, read on a read-only
	// connection that never changes the file. A file that is not a database fails with fault.ErrCorrupt
	LedgerTable(ctx context.Context, path string) (bool, error)
	// Diagnose runs the doctor checks on the store file and returns the findings in one record, read in process by the doctor
	Diagnose(ctx context.Context, request *sessionsv1.DiagnoseRequest) (*sessionsv1.Diagnosis, error)
}

// Reconciling brings a store that lags the declared schema back to the declared schema. A missing table or column is drift and not
// damage, and no verb runs while a live process owns the store.
type Reconciling interface {
	// SchemaDrift returns the read error that points to a declared table or column missing from the stored schema, or an empty string.
	// It reads on a connection that never creates or changes the file, and any other read error fails with its store error
	SchemaDrift(ctx context.Context) (string, error)
	// RepairDeclared brings the stored schema back to the declared schema on a protected copy and copies the result back, with a backup
	// copy first when backup is set
	RepairDeclared(ctx context.Context, backup bool) (Repaired, error)
	// ReconcileForBrowse adds the missing tables and columns within BrowseReconcileBudget, so that a read-only browse can go ahead, and
	// reports whether it did
	ReconcileForBrowse(ctx context.Context) (bool, error)
}

// Compacting gives back free space in the store file and keeps the search index storage in the current layout.
type Compacting interface {
	// SearchOptimizable reports whether OptimizeSearch has work: an older search index layout, an unfinished optimize, or an empty index
	// beside stored messages. It is false when the search index is unavailable or the store is read-only
	SearchOptimizable(ctx context.Context) (bool, error)
	// OptimizeSearch rebuilds the search index storage in the current layout, then vacuums the file when vacuum is set. It calls progress
	// between its transactions, never inside one
	OptimizeSearch(ctx context.Context, vacuum bool, progress Progress) error
	// SearchDrift returns the search index objects with a layout that differs from the current layout
	SearchDrift(ctx context.Context) ([]string, error)
	// SearchNotice returns what the notice about the search index storage reads, from one read-only connection
	SearchNotice(ctx context.Context) (SearchNotice, error)
	// Vacuum rewrites the file to give back free pages, and returns how many search indexes it optimized first
	Vacuum(ctx context.Context) (int, error)
	// FreeRatio returns the share of pages that a vacuum would give back, and false when the share can't be read
	FreeRatio(ctx context.Context) (float64, bool)
	// LogicalSize returns the page count times the page size, and false when the size can't be read
	LogicalSize(ctx context.Context) (int64, bool)
	// VacuumBlockers returns each other process that makes a vacuum unsafe now
	VacuumBlockers() []Holder
	// TryMaintenance takes the store's automatic maintenance lock and returns the release, or false when another process has the lock
	TryMaintenance(ctx context.Context) (release func(), ok bool)
}

// ProfileRepair finds and settles the store rows where a profile disagrees with itself: a parent in another profile, a route in one
// profile that leads to a session in another profile, and a chat key in a namespace other than the session profile.
type ProfileRepair interface {
	// Crossed lists the crossings in the store, read only
	Crossed(ctx context.Context) (Crossed, error)
	// RoutingRows returns every chat routing row
	RoutingRows(ctx context.Context) ([]RoutingRow, error)
	// RoutingRow returns the row for the first key in keys that has a row under scope, and false when no key has one
	RoutingRow(ctx context.Context, scope string, keys []string) (RoutingRow, bool, error)
	// MessageRows counts every message row in the session, in any state
	MessageRows(ctx context.Context, session string) (int64, error)
	// Relabel sets the profile on each session to the profile that owns its chat key namespace, checked again in the write, and returns
	// how many rows changed
	Relabel(ctx context.Context, ids []string) (int64, error)
	// Sever clears the parent on each session with a parent in another profile, only while that is still true, and returns how many rows
	// changed
	Sever(ctx context.Context, ids []string) (int64, error)
	// DropRoutingRows deletes the routing rows by scope and key and returns how many went
	DropRoutingRows(ctx context.Context, rows []RoutingRow) (int64, error)
	// AddRoutingRows inserts the routing rows that are missing, keeps any row already there for a key, and returns how many it added
	AddRoutingRows(ctx context.Context, rows []RoutingRow) (int64, error)
	// ChatProfiles returns the profiles with chat keys that route the chat on the platform
	ChatProfiles(ctx context.Context, platform, chat string) ([]string, error)
}

// Verdict is the answer from a health probe on the store file.
type Verdict struct {
	// Reason says why the store failed the probe, or why the probe could not run. It is empty when the store passed
	Reason string
	// Unavailable reports that the probe itself could not run, so the store is neither healthy nor due for a repair
	Unavailable bool
}

// Healthy reports whether the probe ran and the store passed it.
func (v Verdict) Healthy() bool {
	return v.Reason == "" && !v.Unavailable
}

// Holder is a process that has the store file or one sidecar file open, or an unsure entry for something a holder scan could not
// inspect.
type Holder struct {
	// PID is the process id. An unsure entry without a process has a zero PID
	PID int
	// Target is the file that the process has open, or why the scan could not inspect it when the entry is unsure
	Target string
	// Unsure reports that the scan could not inspect a process or a file, so a process may have the store open
	Unsure bool
}

// RepairGuard runs operations on the one connection that keeps every other opener out of the store file.
type RepairGuard interface {
	// CheckpointPassive copies the committed write-ahead log frames into the store file without waiting for anyone
	CheckpointPassive(ctx context.Context) error
}

// Repaired is the outcome from a schema repair.
type Repaired struct {
	// Repaired reports whether the stored schema is sound after the repair
	Repaired bool
	// Strategy is the repair that ran, and Backup is the copy taken first, empty when no copy was taken
	Strategy, Backup string
	// Failure says why the repair failed, empty when it did not fail
	Failure string
	// JournalBefore is the journal mode the file had before the repair
	JournalBefore string
}

// SearchNotice is what the notice about the search index storage reads.
type SearchNotice struct {
	// Drift lists the search index objects with a layout that differs from the current layout
	Drift []string
	// Inline reports that the search index still stores message text inside itself
	Inline bool
	// Interrupted reports that a search storage optimize, or the trash tables it leaves, did not finish
	Interrupted bool
}

// Snapshot is an emergency copy that Preflight published beside the store.
type Snapshot struct {
	// Path is the copy, empty when the store file does not exist, and Message then says why no copy was made
	Path string
	// Bytes is the copy size
	Bytes int64
	// Message says why no copy was made
	Message string
}

// Verified is the answer from VerifyFile.
type Verified struct {
	// Valid reports whether the file passed every check
	Valid bool
	// Message says how the file passed, or which check it failed
	Message string
	// Size is the file size in bytes, and Sized is false when the file could not be measured
	Size  int64
	Sized bool
}

// Recovery sets how RecoverTranscripts reads a damaged database.
type Recovery struct {
	// Inspect reports which tables are readable and writes nothing
	Inspect bool
	// Work is the folder for the source snapshot, a temporary folder when empty
	Work string
	// Chunk is how many rows each copy step takes, RecoveryChunk when zero. A negative count fails with ErrRecoverySafety
	Chunk int
	// Partial keeps what the rescue can save from a source that is not fully recoverable, where the rescue would otherwise refuse it
	Partial bool
	// Progress gets a line between the copy steps, never inside one
	Progress Progress
}

// RoutingRow is one chat routing row in the store.
type RoutingRow struct {
	// Scope is the routing namespace and Key the chat key in it
	Scope, Key string
	// Entry is the stored routing entry, as JSON
	Entry string
	// Updated is when the row last changed
	Updated time.Time
}

// Crossed lists the crossings in the store, with each kind sorted by start time and id.
type Crossed struct {
	// Parents are the sessions with a parent in another profile
	Parents []Crossing
	// Routed are the sessions reached by a routing row in another profile
	Routed []Crossing
	// Mislabelled are the sessions with a chat key in another profile's namespace, when no routing row leads to them
	Mislabelled []Crossing
}

// Crossing is a session with a profile that disagrees with its chat key, its parent or a route.
type Crossing struct {
	// Session is the session id, Profile is the session profile, and Key is the session chat key
	Session, Profile, Key string
	// KeyProfile is the profile that owns the chat key or the route
	KeyProfile string
	// Parent is the parent session and ParentProfile is the parent profile
	Parent, ParentProfile string
	// Messages is how many message rows the session has
	Messages int64
	// Ledgered reports that the admission or worker ledger still refers to the session, so the session can't be moved
	Ledgered bool
}

// RecoveryKind is a class of RecoverTranscripts failure. errors.Is matches a kind against itself and against every kind above it.
type RecoveryKind struct {
	parent *RecoveryKind
	text   string
}

var (
	// ErrRecovery matches every RecoverTranscripts failure
	ErrRecovery = &RecoveryKind{text: "The session database rescue failed, so nothing was written."}
	// ErrRecoverySafety is a guard on a path or on an existing file that refused the rescue before it began. A kind of ErrRecovery
	ErrRecoverySafety = &RecoveryKind{parent: ErrRecovery, text: "The session database rescue did not start, because a path that it " +
		"would read or write failed a safety check."}
	// ErrRecoverySource is a damaged database without a readable copy of a table that the rescue needs. A kind of ErrRecovery
	ErrRecoverySource = &RecoveryKind{parent: ErrRecovery, text: "The session database rescue did not start, because the damaged " +
		"file has no readable copy of a table that the rescue needs."}
)

// Error returns the usual sentence for the kind.
func (k *RecoveryKind) Error() string { return k.text }

// Is reports whether target is a kind above this kind.
func (k *RecoveryKind) Is(target error) bool {
	for at := k.parent; at != nil; at = at.parent {
		if target == error(at) {
			return true
		}
	}
	return false
}

// With returns a failure with the kind that says text in place of the usual sentence and wraps err, which may be nil.
func (k *RecoveryKind) With(text string, err error) error {
	return &recoveryFailure{kind: k, text: text, err: err}
}

// recoveryFailure is a RecoverTranscripts failure that RecoveryKind.With makes
type recoveryFailure struct {
	kind *RecoveryKind
	text string
	err  error
}

func (e *recoveryFailure) Error() string        { return e.text }
func (e *recoveryFailure) Is(target error) bool { return target == error(e.kind) || e.kind.Is(target) }
func (e *recoveryFailure) Unwrap() error        { return e.err }
