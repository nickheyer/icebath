package config

const (
	Key = "runner"
	// Most runs nobody types into that one profile runs at once, scheduled jobs, webhooks and the like together, across every icebath
	MaxParallel = Key + ".max_parallel"
	// Longest a run may go without its reply moving before it is stopped
	Idle = Key + ".idle_limit"
	// Runs that ended kept in the list of runs of each profile
	Kept = Key + ".kept_runs"
	// Longest icebath waits for runs going on as it stops
	Drain = Key + ".drain_timeout"
	// Longest a service may take to stop once asked, for a service that names no time of its own
	ServiceStop = Key + ".service_stop"
	// Times a result is sent to a place before it is given up, the wait before the first try again, four times as long for each next, and
	// how long after its first try a result is given up whatever tries are left
	DeliveryTries   = Key + ".delivery_tries"
	DeliveryBackoff = Key + ".delivery_backoff"
	DeliveryGiveUp  = Key + ".delivery_give_up"
	// Runs an icebath that ended without a stop left cut off are taken up again as their feature asks, those cut off longer ago than the
	// time failing
	TakeUp       = Key + ".take_up"
	TakeUpWithin = Key + ".take_up_within"
	// Attempts of runs and deliveries that ended the ledger of each profile keeps, and for how long
	LedgerKept = Key + ".ledger_kept"
	LedgerAge  = Key + ".ledger_age"
	// How the ledger of each profile writes changes to disk: JournalWAL or JournalDelete
	LedgerJournal = Key + ".ledger_journal"
)

// Values of LedgerJournal: a write-ahead log kept beside the ledger, or a rollback journal deleted as each write ends
const (
	JournalWAL    = "wal"
	JournalDelete = "delete"
)

// Kind of thing the picker of delivery addresses picks, which the forms of scheduled jobs and webhooks open
const PickDeliver = "deliver"
