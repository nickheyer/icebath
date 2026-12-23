package sessions

import (
	"context"
	"time"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// PhysicalAdmin is the capability required by Admin methods. Stores without Capabilities.Admin return fault.Unsupported for PhysicalAdmin.
const PhysicalAdmin = "physical_admin"

// WriteProbeLimit is the store size above which WriteHealth skips probing during active writes unless fixing is true.
const WriteProbeLimit int64 = 1 << 30

// WriteProbeSkipped is the reason returned by WriteHealth when the write probe is skipped.
const WriteProbeSkipped = "The session database write check was skipped, because another process is writing to it and it is larger " +
	"than 1 GB. Run /doctor fix to check it."

// BrowseReconcileBudget is the maximum duration ReconcileForBrowse retains the maintenance lock for schema catch-up.
const BrowseReconcileBudget = 3 * time.Second

// BrowseReconcilePurpose is the maintenance lock purpose recorded by ReconcileForBrowse.
const BrowseReconcilePurpose = "browse_schema_reconcile"

// VerifyLimit is the file size above which VerifyFile uses a fast structural probe instead of a full integrity check.
const VerifyLimit int64 = 2 << 30

// RecoveryChunk is the default row batch size used by RecoverTranscripts when Chunk is zero.
const RecoveryChunk = 1000

// IntegrityCheck status prefixes and values.
const (
	// IntegrityOK indicates the database file passed integrity checks.
	IntegrityOK = "ok"
	// IntegrityAbsent indicates the database file does not exist.
	IntegrityAbsent = "absent"
	// IntegrityIncomplete prefixes results that exceeded the check deadline (followed by ": exceeded <seconds>").
	IntegrityIncomplete = "check-incomplete"
	// IntegrityFailed prefixes results where the check could not execute (followed by ": <error>").
	IntegrityFailed = "check-failed"
)

// Admin provides low-level database file operations (schema reconciliation, compaction, profile repair, backup, and recovery).
// Methods fail with fault errors: fault.ErrCorrupt, fault.ErrReplaced, fault.ErrContention, fault.Drift, and fault.ErrLedgered.
type Admin interface {
	Reconciling
	Compacting
	ProfileRepair
	// HolderCount returns the number of processes with the store file open (including this process), or false if scanning fails.
	HolderCount() (int, bool)
	// DeletedSidecars returns processes holding deleted WAL or SHM sidecar files for the store.
	DeletedSidecars() []Holder
	// ForeignHolders returns external processes holding the store or its sidecars, including unsure entries for uninspectable targets.
	ForeignHolders() []Holder
	// HeldRefusal returns an error blocking action when other processes hold the store, or nil if clear.
	// Returns *HeldError if force can waive uninspectable holders.
	HeldRefusal(action string, force bool) error
	// LiveWriter reports whether an active process is writing to the store, failing closed to true if scanning fails.
	LiveWriter(ctx context.Context) bool
	// OpensCleanly verifies the store opens, reads all tables, and can roll back a test write.
	OpensCleanly(ctx context.Context) Verdict
	// StructuralDamage reports whether the store file has corruption outside its search index (returning false if locked or unreadable).
	StructuralDamage(ctx context.Context) bool
	// Exclusive opens an exclusive connection blocking other openers until release is called, or returns fault.ErrContention.
	Exclusive(ctx context.Context) (guard RepairGuard, release func(), err error)
	// WriteHealth probes write health with a rolled-back write (or on a copy if LiveWriter is true).
	// Above WriteProbeLimit it skips with WriteProbeSkipped unless fixing is true.
	WriteHealth(ctx context.Context, fixing bool) (Verdict, error)
	// IntegrityCheck runs a quick integrity check bounded by deadline, returning IntegrityOK, IntegrityAbsent, an IntegrityIncomplete/IntegrityFailed string, or the first error message.
	IntegrityCheck(ctx context.Context, deadline time.Duration) string
	// JournalMode returns the store file's SQLite journal mode, or false if unreadable.
	JournalMode(ctx context.Context) (string, bool)
	// SetJournalMode switches the store file journal mode between delete and wal when unheld, returning prior and resulting modes.
	// Contention returns fault.ErrContention, and other refusals return fault.ErrPermanent.
	SetJournalMode(ctx context.Context, mode string, force bool) (before, after string, err error)
	// RepairSchema rebuilds a damaged schema, optionally creating a backup first.
	RepairSchema(ctx context.Context, backup bool) (Repaired, error)
	// SessionRows counts all session rows (including archived and hidden) using a read-only connection.
	SessionRows(ctx context.Context) (int64, error)
	// RowCounts returns total session and message row counts, or false if unreadable.
	RowCounts(ctx context.Context) (sessions, messages int64, ok bool)
	// ChangeStamp returns a monotonic change token for the store, or false if unreadable.
	ChangeStamp() (int64, bool)
	// BackupTo writes a consistent database snapshot to path within timeout and reports whether it finished.
	BackupTo(ctx context.Context, path string, timeout time.Duration) (bool, error)
	// Preflight creates an emergency snapshot beside the store, retaining the newest two copies.
	Preflight(ctx context.Context) (Snapshot, error)
	// VerifyFile validates an arbitrary database file's size, header, and integrity (using a structural probe above limit, or VerifyLimit if zero).
	VerifyFile(ctx context.Context, path string, limit int64) Verified
	// RestoreFrom replaces store pages from snapshot without modifying snapshot, invoking before once under an exclusive write lock before mutating.
	RestoreFrom(ctx context.Context, snapshot string, before func() error) (bool, error)
	// EpochFloor returns the minimum runtime epoch preserved across a restore (0 if missing), or an error pointing to transcript rescue if unreadable.
	EpochFloor(ctx context.Context) (int64, error)
	// RecoverTranscripts rescues readable transcripts from a damaged source database into a new output file without opening source directly.
	// Returns ErrRecoverySafety or ErrRecoverySource on guard or missing-table failures.
	RecoverTranscripts(ctx context.Context, source, output string, recovery Recovery) (map[string]any, error)
	// LedgerRows reports whether the database at path contains rows in runtime ledger tables.
	LedgerRows(ctx context.Context, path string) (bool, error)
	// LedgerTable reports whether the database at path contains the admission ledger table, failing with fault.ErrCorrupt if not a valid database.
	LedgerTable(ctx context.Context, path string) (bool, error)
	// Diagnose runs in-process doctor checks on the store file and returns the combined Diagnosis.
	Diagnose(ctx context.Context, request *sessionsv1.DiagnoseRequest) (*sessionsv1.Diagnosis, error)
}

// Reconciling repairs missing declared tables or columns (schema drift) when no live process locks the store.
type Reconciling interface {
	// SchemaDrift returns a read error message identifying missing declared tables or columns, or "" if the schema matches.
	SchemaDrift(ctx context.Context) (string, error)
	// RepairDeclared reconciles the stored schema against the declared schema on a protected copy, optionally taking a backup first.
	RepairDeclared(ctx context.Context, backup bool) (Repaired, error)
	// ReconcileForBrowse adds missing tables and columns within BrowseReconcileBudget so read-only browsing can proceed.
	ReconcileForBrowse(ctx context.Context) (bool, error)
}

// Compacting reclaims free space and upgrades search index storage layouts.
type Compacting interface {
	// SearchOptimizable reports whether OptimizeSearch has pending work (false if unavailable or read-only).
	SearchOptimizable(ctx context.Context) (bool, error)
	// OptimizeSearch rebuilds the search index in the current layout and optionally vacuums, invoking progress between transactions.
	OptimizeSearch(ctx context.Context, vacuum bool, progress Progress) error
	// SearchDrift returns search index objects with layouts differing from the current layout.
	SearchDrift(ctx context.Context) ([]string, error)
	// SearchNotice reads search index storage status using a single read-only connection.
	SearchNotice(ctx context.Context) (SearchNotice, error)
	// Vacuum compacts the database file to reclaim free pages and returns the count of search indexes optimized first.
	Vacuum(ctx context.Context) (int, error)
	// FreeRatio returns the fraction of pages reclaimable by vacuum, or false if unreadable.
	FreeRatio(ctx context.Context) (float64, bool)
	// LogicalSize returns page count multiplied by page size, or false if unreadable.
	LogicalSize(ctx context.Context) (int64, bool)
	// VacuumBlockers returns external processes currently preventing a safe vacuum.
	VacuumBlockers() []Holder
	// TryMaintenance acquires the store's automatic maintenance lock and returns its release function, or false if already locked.
	TryMaintenance(ctx context.Context) (release func(), ok bool)
}

// ProfileRepair detects and fixes cross-profile inconsistencies in parents, routing rows, and chat key namespaces.
type ProfileRepair interface {
	// Crossed returns all cross-profile inconsistencies in the store.
	Crossed(ctx context.Context) (Crossed, error)
	// RoutingRows returns all chat routing rows.
	RoutingRows(ctx context.Context) ([]RoutingRow, error)
	// RoutingRow returns the first matching routing row for keys under scope, or false if none exists.
	RoutingRow(ctx context.Context, scope string, keys []string) (RoutingRow, bool, error)
	// MessageRows counts all message rows in the session regardless of visibility state.
	MessageRows(ctx context.Context, session string) (int64, error)
	// Relabel updates each session's profile to match its chat key namespace if still mismatched, returning the updated row count.
	Relabel(ctx context.Context, ids []string) (int64, error)
	// Sever clears cross-profile parent references if still mismatched, returning the updated row count.
	Sever(ctx context.Context, ids []string) (int64, error)
	// DropRoutingRows deletes the specified routing rows by scope and key, returning the deleted row count.
	DropRoutingRows(ctx context.Context, rows []RoutingRow) (int64, error)
	// AddRoutingRows inserts missing routing rows without overwriting existing keys, returning the inserted row count.
	AddRoutingRows(ctx context.Context, rows []RoutingRow) (int64, error)
	// ChatProfiles returns profiles containing chat keys that route the specified chat on platform.
	ChatProfiles(ctx context.Context, platform, chat string) ([]string, error)
	// TopicCrossings lists chat topic bindings labelled with a profile other than the one owning their chat key.
	TopicCrossings(ctx context.Context) ([]TopicCrossing, error)
	// RelabelTopic moves a topic binding to its key's profile if it is still crossed and that profile has no binding for the same topic,
	// reporting whether it moved.
	RelabelTopic(ctx context.Context, crossing TopicCrossing) (bool, error)
}

// TopicCrossing is a chat topic binding whose label disagrees with the profile owning its chat key.
type TopicCrossing struct {
	// Profile is the label the binding carries, and KeyProfile the profile owning its chat key.
	Profile, KeyProfile string
	Chat, Thread, Key   string
	Session             string
}

// Verdict is the result of a store health probe.
type Verdict struct {
	// Reason describes why the probe failed or could not run (empty when healthy).
	Reason string
	// Unavailable reports that the probe could not run, leaving store health undetermined.
	Unavailable bool
}

// Healthy reports whether the probe ran and succeeded.
func (v Verdict) Healthy() bool {
	return v.Reason == "" && !v.Unavailable
}

// Holder identifies a process holding the store or a sidecar file, or an uninspectable target.
type Holder struct {
	// PID is the process ID (0 when the entry is unsure and has no known process).
	PID int
	// Target is the open file path, or the reason inspection failed when Unsure is true.
	Target string
	// Unsure reports that a process or file could not be inspected.
	Unsure bool
}

// RepairGuard runs operations on an exclusive store connection.
type RepairGuard interface {
	// CheckpointPassive checkpoints committed WAL frames into the main database without blocking.
	CheckpointPassive(ctx context.Context) error
}

// Repaired is the result of a schema repair.
type Repaired struct {
	// Repaired reports whether the schema is valid after repair.
	Repaired bool
	// Strategy identifies the repair approach used, and Backup is the pre-repair backup path if taken.
	Strategy, Backup string
	// Failure describes why the repair failed (empty on success).
	Failure string
	// JournalBefore is the journal mode recorded prior to repair.
	JournalBefore string
}

// SearchNotice summarizes search index storage layout status.
type SearchNotice struct {
	// Drift lists search index objects differing from the current layout.
	Drift []string
	// Inline reports whether the search index still stores message text inline.
	Inline bool
	// Interrupted reports whether a prior search optimization or cleanup left incomplete tables.
	Interrupted bool
}

// Snapshot describes an emergency backup created by Preflight.
type Snapshot struct {
	// Path is the backup file path (empty if the store file does not exist).
	Path string
	// Bytes is the backup file size.
	Bytes int64
	// Message explains why no snapshot was created.
	Message string
}

// Verified is the result of VerifyFile.
type Verified struct {
	// Valid reports whether all checks passed.
	Valid bool
	// Message summarizes the verification outcome or first failure.
	Message string
	// Size is the file size in bytes when Sized is true.
	Size  int64
	Sized bool
}

// Recovery configures RecoverTranscripts.
type Recovery struct {
	// Inspect reports readable tables without writing an output file.
	Inspect bool
	// Work is the scratch directory for the source snapshot (uses a temp dir if empty).
	Work string
	// Chunk is the row batch size per copy step (defaults to RecoveryChunk, and negative fails with ErrRecoverySafety).
	Chunk int
	// Partial salvages readable tables even when the source is not fully recoverable.
	Partial bool
	// Progress receives status updates between copy steps.
	Progress Progress
}

// RoutingRow represents a chat routing table entry.
type RoutingRow struct {
	// Scope is the routing namespace and Key is the chat key.
	Scope, Key string
	// Entry is the JSON routing payload.
	Entry string
	// Updated is the row's last modification time.
	Updated time.Time
}

// Crossed groups cross-profile inconsistencies by kind, sorted by start time and ID.
type Crossed struct {
	// Parents lists sessions with a parent in another profile.
	Parents []Crossing
	// Routed lists sessions targeted by a routing row in another profile.
	Routed []Crossing
	// Mislabelled lists sessions with a chat key namespace in another profile without a routing mismatch.
	Mislabelled []Crossing
}

// Crossing describes a single session with a cross-profile mismatch.
type Crossing struct {
	// Session, Profile, and Key identify the session, its profile, and its chat key.
	Session, Profile, Key string
	// KeyProfile is the profile owning the chat key or routing row.
	KeyProfile string
	// Parent and ParentProfile identify the parent session and its profile.
	Parent, ParentProfile string
	// Messages is the session's message count.
	Messages int64
	// Ledgered reports whether admission or worker ledgers still reference the session.
	Ledgered bool
}

// RecoveryKind classifies RecoverTranscripts errors so errors.Is matches a kind and its ancestors.
type RecoveryKind struct {
	parent *RecoveryKind
	text   string
}

var (
	// ErrRecovery matches all RecoverTranscripts failures.
	ErrRecovery = &RecoveryKind{text: "The session database rescue failed, so nothing was written."}
	// ErrRecoverySafety indicates a pre-flight path or safety check failure.
	ErrRecoverySafety = &RecoveryKind{parent: ErrRecovery, text: "The session database rescue did not start, because a path that it " +
		"would read or write failed a safety check."}
	// ErrRecoverySource indicates missing readable tables in the damaged source database.
	ErrRecoverySource = &RecoveryKind{parent: ErrRecovery, text: "The session database rescue did not start, because the damaged " +
		"file has no readable copy of a table that the rescue needs."}
)

// Error returns the default message for this recovery kind.
func (k *RecoveryKind) Error() string { return k.text }

// Is reports whether target is a recovery kind ancestor of k.
func (k *RecoveryKind) Is(target error) bool {
	for at := k.parent; at != nil; at = at.parent {
		if target == error(at) {
			return true
		}
	}
	return false
}

// With wraps err with a custom error message belonging to this recovery kind.
func (k *RecoveryKind) With(text string, err error) error {
	return &recoveryFailure{kind: k, text: text, err: err}
}

// recoveryFailure pairs a RecoveryKind with a custom message and underlying error.
type recoveryFailure struct {
	kind *RecoveryKind
	text string
	err  error
}

func (e *recoveryFailure) Error() string        { return e.text }
func (e *recoveryFailure) Is(target error) bool { return target == error(e.kind) || e.kind.Is(target) }
func (e *recoveryFailure) Unwrap() error        { return e.err }
