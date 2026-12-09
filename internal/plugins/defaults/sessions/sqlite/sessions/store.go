package sessions

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

const name = "sqlite"

type store struct {
	config *config.Config
	// The registry that keeps this store. Its hooks hear about the sessions the store removes, and it knows the key for this process
	registry *sessions.Registry

	// Every read and write takes the gate shared. The tasks that close or rewrite the database file take it exclusively
	gate sync.RWMutex
	mu   sync.Mutex
	// The writer connection of the open file, the one connection every write of this process takes in turn
	db *sql.DB
	// The connections that serve reads of the open file. Under a write-ahead log they are read-only, so a read never waits for a write
	reader *sql.DB
	// The locks that keep the write-ahead log of the open file safe from a close elsewhere in this process, released before the file closes
	guard *sqlitex.Guard
	// Application id in the header of the open file when the store opened it, which shows a copy written over the file. Zero when unknown
	application uint32
	path        string
	// Device and inode numbers of the open file, which show when another file replaces it
	dev, ino uint64
	// The generation of the write-ahead log beside the open file, and what the store did once that generation was gone from the path
	wal walGeneration
	// Number of times the store opened or released a file. Database uses it to distinguish one open database from the next
	opened uint64
	// Set when Close closed the open file, so the read or write that opens the file again after that close says so in the log
	reopenNotice bool
	// Journal mode the file runs in once opened
	mode string
	// Set when the file is found replaced or structurally corrupt, or the write-ahead log it writes into is gone from the path. The store
	// refuses every write after that
	halted error
	// Set while the search indexes are left out of step after damage, so searches scan instead
	stale   atomic.Bool
	trigram atomic.Bool
	bigram  atomic.Bool
	// Set while this process rebuilds the search indexes in the background
	mending atomic.Bool
	// The backoff of the rebuild of detached search indexes, which the background mending and RetrySearchRecovery share
	retrying recoveryRetry
	// Set when a write this process made as a session's owner was refused because another process took the session over. writeWithin
	// tells the registry once the transaction is over
	lost atomic.Bool
	// The usage deltas queued for the store's usage writer, and the state of that writer
	usage usageQueue
	// The running server's context, which ends the store's background work. It is nil until the server starts and after Close
	background context.Context
	// ending ends background, and errands counts the goroutines that run under it, which Close waits for
	ending   context.CancelFunc
	errands  sync.WaitGroup
	writes   atomic.Int64
	feedMu   sync.Mutex
	watchers map[chan []string]struct{}
	// pollEnd ends the running poll and pollDone closes once it returned, both nil while no poll runs
	pollEnd  context.CancelFunc
	pollDone chan struct{}
	// Signal that wakes the poll when the last watcher leaves, so the poll ends
	feedGone chan struct{}
}

func Register(registry *sessions.Registry, cfg *config.Config) {
	registry.Register(&store{config: cfg, registry: registry, watchers: map[chan []string]struct{}{}, feedGone: make(chan struct{}, 1)})
}

// deleted tells the session hooks about the sessions removed from the store, and removes their files beside the store unless an archive
// only hid them, one call per profile in the order of the profile names. byProfile has the sessions by the profile that each one was on,
// read in the transaction that removed them (profilesOf)
func (s *store) deleted(ctx context.Context, byProfile map[string][]string, reason, primary string) {
	for _, profile := range slices.Sorted(maps.Keys(byProfile)) {
		s.registry.Deleted(ctx, s.config.In(profile), byProfile[profile], reason, primary)
	}
}

func (s *store) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{name: s}
}

// Title returns the store name for the list where the user picks a session store
func (s *store) Title() string { return "SQLite" }

// About returns the store description for the list where the user picks a session store
func (s *store) About() string { return "A database file on this computer" }

func (s *store) Close() error {
	// The server's background work and the poll end first, so none of them opens the file again once it closed
	s.mu.Lock()
	ending := s.ending
	s.background, s.ending = nil, nil
	s.mu.Unlock()
	if ending != nil {
		ending()
	}
	s.errands.Wait()
	s.stopPoll()
	// The queued usage lands before the file closes, and every delta after the close applies at once
	s.stopUsage(true)
	s.gate.Lock()
	defer s.gate.Unlock()
	s.mu.Lock()
	open := s.db != nil
	s.mu.Unlock()
	err := s.shut()
	s.mu.Lock()
	// A close that kept the file open, as one whose lost log could not be kept does, leaves nothing to open again
	s.reopenNotice = s.reopenNotice || open && s.db == nil
	s.mu.Unlock()
	return err
}

// Database returns a name for the open database: its file path, the device and inode the file had when the store opened or rewrote it,
// and the number of times the store opened or released a file before. The same file closed and opened again, or another file in its
// place, gets a new name
func (s *store) Database() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.path + "\x00" + strconv.FormatUint(s.dev, 10) + ":" + strconv.FormatUint(s.ino, 10) + "\x00" + strconv.FormatUint(s.opened, 10)
}

// Epochs returns the facet that begins and reads the epoch of this process on the open store file
func (s *store) Epochs() authority.Epochs {
	return epochs{s}
}

// Runtime returns the facet of the runtime authority: the receipted mutation commands, the deferred and chat picks, the viewer closes, the
// ledger-gated ends and the reads of retirement
func (s *store) Runtime() authority.Runtime {
	return runtimes{s}
}

// Ledger returns the facet that admits inputs to sessions and keeps their queue, their claims by turns and their settlements
func (s *store) Ledger() authority.Admissions {
	return ledger{s}
}

// Bindings returns the facet that keeps the creation receipts of local sessions, the route bindings of API sessions and the bindings
// that decide who may read the history of a session
func (s *store) Bindings() authority.Bindings {
	return bindings{s}
}

// Coordination returns the facet for the compression locks, turn leases, cleanup streaks, handoffs and delegation ledger that the
// processes sharing the store coordinate through
func (s *store) Coordination() authority.Coordination {
	return coordination{s}
}

// Subagents returns the facet that keeps the subagent records of each profile
func (s *store) Subagents() authority.Subagents {
	return subagents{s}
}

// Workers returns the facet that keeps the ledger of executions and runs the receipt transaction of each write an execution makes
func (s *store) Workers() workers.Executions {
	return executions{s}
}

// Routing returns the facet that keeps the routing index of the chat apps, the chat peers of sessions, the repair of sessions that lost
// their chat identity and the topic tables of the chat apps
func (s *store) Routing() sessions.Routing {
	return routing{s}
}

// Deliveries returns the facet that keeps the final replies owed to chats, from their record before the send to the sweeps that send
// them again
func (s *store) Deliveries() sessions.Deliveries {
	return deliveries{s}
}
