package sessions

// Capabilities declares the behavioral guarantees a Store supports so callers branch on capabilities rather than store names.
type Capabilities struct {
	// FullText reports whether Search supports full-text word matching.
	FullText bool
	// Substring reports whether Search supports arbitrary substring matching.
	Substring bool
	// Claims reports whether compression locks, turn leases, and delegation claims are atomic across processes.
	Claims bool
	// CrossProcess reports whether multiple local processes can share the store concurrently.
	CrossProcess bool
	// Remote reports whether the store runs on a remote host over the network.
	Remote bool
	// Reopen reports whether committed writes persist across LetGo and reopening (otherwise LetGo returns *fault.Unsupported).
	Reopen bool
	// Fences reports whether authority mutations reject stale epochs, revisions, and generations with *fault.Stale.
	Fences bool
	// Admissions reports whether the store implements the FIFO admission ledger with digest deduplication.
	Admissions bool
	// Receipts reports whether composite mutations atomically commit retry receipts for idempotency.
	Receipts bool
	// Admin reports whether the store supports physical Admin operations (otherwise they return *fault.Unsupported).
	Admin bool
}
