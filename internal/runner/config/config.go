package config

import "time"

const (
	Key = "runner"
	// MaxParallel caps concurrent unattended runs per profile across all icebath processes.
	MaxParallel = Key + ".max_parallel"
	// Idle is the inactivity timeout before stopping an active run.
	Idle = Key + ".idle_limit"
	// Kept is the number of completed run records retained per profile.
	Kept = Key + ".kept_runs"
	// Drain is the maximum wait for active runs during shutdown.
	Drain = Key + ".drain_timeout"
	// FinishFloor is how long the runs of a source that finishes, such as a scheduled job or an API run, may keep running on their own
	// when the process stops, before they are stopped like every other run (0 stops them at once).
	FinishFloor = Key + ".finish_floor"
	// ServiceStop is the default shutdown timeout for services without a custom limit.
	ServiceStop = Key + ".service_stop"
	// DeliveryTries, DeliveryBackoff, and DeliveryGiveUp configure retry attempts, initial delay (quadrupling per retry), and max retry age.
	DeliveryTries   = Key + ".delivery_tries"
	DeliveryBackoff = Key + ".delivery_backoff"
	DeliveryGiveUp  = Key + ".delivery_give_up"
	// TakeUp enables recovery of interrupted runs on startup within TakeUpWithin.
	TakeUp       = Key + ".take_up"
	TakeUpWithin = Key + ".take_up_within"
	// LedgerKept and LedgerAge control retention count and age for completed ledger attempts and deliveries.
	LedgerKept = Key + ".ledger_kept"
	LedgerAge  = Key + ".ledger_age"
	// LedgerJournal selects the SQLite journal mode (JournalWAL or JournalDelete).
	LedgerJournal = Key + ".ledger_journal"
)

// FinishReserve is the part of the shutdown watchdog's leash a stop keeps for the teardown after the runs that finish on their own,
// such as stopping the runs still going and closing the stores, so waiting for those runs never runs into the watchdog.
const FinishReserve = 10 * time.Second

// SQLite journal modes for LedgerJournal.
const (
	JournalWAL    = "wal"
	JournalDelete = "delete"
)

// PickDeliver is the picker key for delivery target addresses in job and webhook forms.
const PickDeliver = "deliver"
