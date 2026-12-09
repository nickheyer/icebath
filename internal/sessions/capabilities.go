package sessions

// Capabilities lists the facts a store declares about itself, so callers branch on what a store does and never on the store's name.
// Every store states all ten facts, and a fact is true only once the store's code keeps the promise behind it. A true fact means the
// store meets the contract behind the fact. It does not promise identical internals, and two stores can rank search hits differently.
type Capabilities struct {
	// FullText reports whether Search finds messages by whole words through a full-text index
	FullText bool
	// Substring reports whether Search finds messages by any part of a word
	Substring bool
	// Claims reports whether the store takes compression locks, turn leases and delegation claims inside one transaction, so two
	// processes never win the same claim
	Claims bool
	// CrossProcess reports whether processes on one computer share the store at the same time and read each other's writes
	CrossProcess bool
	// Remote reports whether the store runs on another computer and is reached over the network
	Remote bool
	// Reopen reports whether committed writes survive LetGo and the store's next open. A store without Reopen refuses LetGo with
	// *fault.Unsupported
	Reopen bool
	// Fences reports whether every authority verb refuses a stale epoch, revision or generation with *fault.Stale, and checks the three
	// in the order the verb's contract gives
	Fences bool
	// Admissions reports whether the store keeps the admission ledger: admit, claim, settle, cancel, recover and resolve, with digest
	// dedup and first-in first-out order per session. A turn that a crash cut off blocks its session until the user resolves that turn
	Admissions bool
	// Receipts reports whether a composite change commits its retry receipt in the same transaction as the change itself, so an exact
	// repeat gets the stored result back instead of running again
	Receipts bool
	// Admin reports whether the store answers the physical admin verbs on its file: integrity checks, journal mode, schema repair,
	// index upkeep, compaction, backup and restore. A store without Admin answers those verbs with *fault.Unsupported
	Admin bool
}
