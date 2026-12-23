package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Runs",
		About: "Unattended agent runs",
		Group: config.GroupSessions,
		Order: 40,
		Settings: []config.Setting{
			{Key: MaxParallel, Title: "Parallel", About: "Maximum concurrent runs per profile.",
				Help: "Shared by scheduled jobs, webhooks, loops and background tasks across this computer. Extra runs wait for a slot.", Default: 3, Empty: true, Counts: "runs"},
			{Key: Idle, Title: "Idle", About: "Stop a run after this much inactivity.", Help: "Leave blank for no limit.",
				Default: 30 * time.Minute, Empty: true, Env: []string{"ICEBATH_RUN_IDLE_LIMIT"}, Advanced: true},
			{Key: Kept, Title: "History", About: "Completed runs to keep in history.", Default: 50, Counts: "runs",
				Least: config.Num(1), Advanced: true},
			{Key: DeliveryTries, Title: "Tries", About: "Maximum delivery attempts per result.",
				Help: "Failed deliveries stay on disk. Retry delays grow fourfold up to an hour. Requested delays are capped at 15 minutes.", Default: 3, Counts: "tries", Least: config.Num(1), Most: config.Num(20),
				Advanced: true},
			{Key: DeliveryBackoff, Title: "Backoff", About: "Initial delay before retrying a failed delivery.",
				Default: 30 * time.Second, Min: config.Bound(time.Second), Max: config.Bound(time.Hour), Advanced: true},
			{Key: DeliveryGiveUp, Title: "Give up after", About: "Maximum time to retry delivery, measured from the first attempt.",
				Help: "Stops retries even if attempts remain. Undelivered results appear in the run record, notifications and Doctor.", Default: 24 * time.Hour,
				Min: config.Bound(time.Minute), Advanced: true},
			{Key: TakeUp, Title: "Recover runs", About: "Recover unfinished runs after an unexpected shutdown.",
				Help: "The originating feature decides whether to resume, restart or mark a run interrupted.", Default: true, Advanced: true},
			{Key: TakeUpWithin, Title: "Recovery window", About: "Maximum age of an interruption eligible for recovery.",
				Help: "Older runs remain marked as interrupted.", Default: time.Hour, Empty: true, Advanced: true},
			{Key: LedgerKept, Title: "Attempts kept", About: "Completed run and delivery attempts to retain.",
				Default: 1000, Counts: "attempts", Least: config.Num(10), Advanced: true},
			{Key: LedgerAge, Title: "Attempts age", About: "Retention period for completed run and delivery attempts.",
				Default: 30 * 24 * time.Hour, Empty: true, Advanced: true},
			{Key: LedgerJournal, Title: "Ledger journal", About: "How the run ledger writes changes to disk.", Default: JournalWAL,
				Help: "Use Rollback journal on network drives. The ledger switches on the next exclusive open.",
				Options: config.Options(
					config.Option{Value: JournalWAL, Title: "Write-ahead log", About: "Faster, readers never wait for a write"},
					config.Option{Value: JournalDelete, Title: "Rollback journal", About: "Works on network drives and VM shared folders"},
				), Apply: config.Restart, Advanced: true},
			{Key: Drain, Title: "Shutdown", About: "Maximum wait for active runs during shutdown.", Default: 30 * time.Second,
				Advanced: true},
			{Key: FinishFloor, Title: "Finish before stop", About: "Time scheduled jobs and API runs get to finish when icebath stops.",
				Help: "Other runs stop at once. 0 stops them at once too.", Default: 30 * time.Second,
				Min: config.Bound(0), Advanced: true},
			{Key: ServiceStop, Title: "Service stop", About: "Shutdown timeout before stopping waiting for a service.",
				Help: "Services run in the background. Stop timeouts are logged.", Default: 5 * time.Second, Min: config.Bound(time.Second), Max: config.Bound(time.Minute), Advanced: true},
		},
	}})
}
