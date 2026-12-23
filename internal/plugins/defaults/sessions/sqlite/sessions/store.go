package sessions

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

const name = "sqlite"

type store struct {
	config *config.Config
	// Session registry used to fire deletion hooks and supply the owner key for this process.
	registry *sessions.Registry

	// Shared lock for normal reads and writes; exclusive lock for closing or rewriting the database file.
	gate sync.RWMutex
	mu   sync.Mutex
	// Writer connection serialized across all writes in this process.
	db *sql.DB
	// Reader connection pool. Under WAL mode, readers are read-only and never block behind writes.
	reader *sql.DB
	// File locks protecting the WAL file from concurrent closes in this process, released before closing.
	guard *sqlitex.Guard
	// SQLite application ID observed when opening the database (0 if unknown), used to detect out-of-band file overwrites.
	application uint32
	path        string
	// Device and inode numbers of the open database file, used to detect file replacement.
	dev, ino uint64
	// Current WAL generation at the database path and recovery state after the generation disappears.
	wal walGeneration
	// Monotonic counter incremented each time the database is opened or released, used by Database() to distinguish instances.
	opened uint64
	// True once Close has closed the database so the next open logs a reopen notice.
	reopenNotice bool
	// Active SQLite journal mode after opening.
	mode string
	// Latched error when file replacement, structural corruption, or missing WAL is detected, blocking further writes.
	halted error
	// Backoff between attempts to open a database file that failed to open.
	opening openBackoff
	// True while search indexes are out of sync after corruption so queries fall back to scanning.
	stale   atomic.Bool
	trigram atomic.Bool
	bigram  atomic.Bool
	// True while background search index recovery is running.
	mending atomic.Bool
	// Backoff state shared between background recovery and RetrySearchRecovery for rebuilding detached search indexes.
	retrying recoveryRetry
	// True when a session-owned write failed due to ownership transfer; writeWithin notifies the registry after transaction rollback.
	lost atomic.Bool
	// True while follow is draining usage deltas and switching database paths so concurrent callers yield to the first.
	// Usage flush writes mark their context with usageApplyKey to bypass the switch.
	following atomic.Bool
	// Queued usage deltas and background writer state.
	usage usageQueue
	// Server context controlling store background tasks (nil before server start and after Close).
	background context.Context
	// Cancel function and WaitGroup for store background goroutines drained by Close.
	ending   context.CancelFunc
	errands  sync.WaitGroup
	writes   atomic.Int64
	feedMu   sync.Mutex
	watchers map[chan []string]struct{}
	// pollEnd cancels the active poll goroutine, pollDone closes when it exits, and pollBased closes once its initial read completes.
	pollEnd   context.CancelFunc
	pollDone  chan struct{}
	pollBased chan struct{}
	// Signals the active poll loop to stop once the last watcher disconnects.
	feedGone chan struct{}
}

func Register(registry *sessions.Registry, cfg *config.Config) {
	registry.Register(&store{config: cfg, registry: registry, watchers: map[chan []string]struct{}{}, feedGone: make(chan struct{}, 1)})
}

// deleted notifies session deletion hooks grouped by profile in sorted profile order and removes session sidecar files unless preserved
// by archival (byProfile maps each profile name read during deletion to its removed session IDs).
func (s *store) deleted(ctx context.Context, byProfile map[string][]string, reason, primary string) {
	for _, profile := range slices.Sorted(maps.Keys(byProfile)) {
		s.registry.Deleted(ctx, s.config.In(profile), byProfile[profile], reason, primary)
	}
}

func (s *store) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{name: s}
}

// Title returns the display name shown in the session store picker.
func (s *store) Title() string { return "SQLite" }

// About returns the short description shown in the session store picker.
func (s *store) About() string { return "A database file on this computer" }

func (s *store) Close() error {
	// Stop background workers and the poll loop first so neither reopens the file after closing.
	s.mu.Lock()
	ending := s.ending
	s.background, s.ending = nil, nil
	s.mu.Unlock()
	if ending != nil {
		ending()
	}
	s.errands.Wait()
	s.stopPoll()
	// Flush queued usage updates before closing; subsequent deltas apply directly.
	s.stopUsage(true)
	s.gate.Lock()
	defer s.gate.Unlock()
	s.mu.Lock()
	open := s.db != nil
	s.mu.Unlock()
	err := s.shut()
	s.mu.Lock()
	// If the database stayed open (for example, when a lock could not be released), do not mark it for reopen logging.
	s.reopenNotice = s.reopenNotice || open && s.db == nil
	s.mu.Unlock()
	return err
}

// currentPath returns the open database path under mu, falling back to the configured database file path when closed.
func (s *store) currentPath() string {
	s.mu.Lock()
	path := s.path
	s.mu.Unlock()
	if path != "" {
		return path
	}
	configured, _ := s.file()
	return configured
}

// Database returns an identifier for the currently open database instance combining path, device, inode, and open generation so
// reopened or replaced files produce distinct identifiers.
func (s *store) Database() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.path + "\x00" + strconv.FormatUint(s.dev, 10) + ":" + strconv.FormatUint(s.ino, 10) + "\x00" + strconv.FormatUint(s.opened, 10)
}

// Epochs returns the facet managing store epoch claims and reads for this process.
func (s *store) Epochs() authority.Epochs {
	return epochs{s}
}

// Runtime returns the runtime authority facet handling receipted mutations, deferred/chat picks, viewer closes, ledger ends, and
// retirement queries.
func (s *store) Runtime() authority.Runtime {
	return runtimes{s}
}

// Ledger returns the facet managing session input queues, turn claims, and settlement records.
func (s *store) Ledger() authority.Admissions {
	return ledger{s}
}

// Bindings returns the facet managing local session creation receipts, API route bindings, and session access bindings.
func (s *store) Bindings() authority.Bindings {
	return bindings{s}
}

// Coordination returns the facet managing cross-process compression locks, turn leases, cleanup streaks, handoffs, and delegation ledgers.
func (s *store) Coordination() authority.Coordination {
	return coordination{s}
}

// Subagents returns the facet managing per-profile subagent records.
func (s *store) Subagents() authority.Subagents {
	return subagents{s}
}

// Workers returns the facet managing worker execution ledgers and receipted execution writes.
func (s *store) Workers() workers.Executions {
	return executions{s}
}

// Routing returns the facet managing chat routing indexes, peer bindings, session identity recovery, and topic tables.
func (s *store) Routing() sessions.Routing {
	return routing{s}
}

// Deliveries returns the facet managing pending final replies for chats and retry cleanup passes.
func (s *store) Deliveries() sessions.Deliveries {
	return deliveries{s}
}
