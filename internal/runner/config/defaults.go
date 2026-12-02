package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Runs",
		About: "Replies the agent writes with nobody at the keyboard",
		Group: config.GroupSessions,
		Order: 40,
		Settings: []config.Setting{
			{Key: MaxParallel, Title: "Parallel", About: "How many runs one profile may have going at the same time.",
				Help: "Scheduled jobs, webhooks, loops and background tasks count together, in every icebath of this computer. A run over the " +
					"limit waits for a free place.", Default: 3, Zero: "No limit", Counts: "runs"},
			{Key: Idle, Title: "Idle", About: "How long a run may go without progress before it is stopped.",
				Default: 10 * time.Minute, Zero: "Never", Env: []string{"ICEBATH_RUN_IDLE_LIMIT"}, Advanced: true},
			{Key: Kept, Title: "History", About: "How many runs that ended stay in the list of runs.", Default: 50, Counts: "runs",
				Least: config.Num(1), Advanced: true},
			{Key: DeliveryTries, Title: "Tries", About: "How many times a result is sent to a place before it is given up.",
				Help: "A result that could not be sent waits on disk and is tried again, each wait four times the one before, up to an hour, " +
					"or as long as the place asks, up to 15 minutes.", Default: 3, Counts: "tries", Least: config.Num(1), Most: config.Num(20),
				Advanced: true},
			{Key: DeliveryBackoff, Title: "Backoff", About: "How long a failed delivery waits before it is tried again.",
				Default: 30 * time.Second, Min: config.Bound(time.Second), Max: config.Bound(time.Hour), Advanced: true},
			{Key: DeliveryGiveUp, Title: "Give up after", About: "How long after the first try a result that was not delivered is given up.",
				Help: "Whatever tries are left. The run's record, a notice and Doctor tell of each result given up.", Default: 24 * time.Hour,
				Min: config.Bound(time.Minute), Advanced: true},
			{Key: TakeUp, Title: "Take up again", About: "Take up again the runs an icebath that ended without a stop left unfinished.",
				Help: "Each goes on, starts again or is told as cut off, as the feature that started it asks.", Default: true, Advanced: true},
			{Key: TakeUpWithin, Title: "Take up within", About: "How long after it was cut off a run is still taken up again.",
				Help: "One cut off longer ago is told as cut off and not taken up.", Default: time.Hour, Zero: "Any time",
				Advanced: true},
			{Key: LedgerKept, Title: "Attempts kept", About: "How many attempts of runs and deliveries that ended the ledger keeps.",
				Default: 1000, Counts: "attempts", Least: config.Num(10), Advanced: true},
			{Key: LedgerAge, Title: "Attempts age", About: "How long the ledger keeps an attempt of a run or a delivery that ended.",
				Default: 30 * 24 * time.Hour, Zero: "Forever", Advanced: true},
			{Key: Drain, Title: "Shutdown", About: "How long icebath waits for runs to end as it stops.", Default: 30 * time.Second,
				Advanced: true},
			{Key: ServiceStop, Title: "Service stop", About: "How long a service may take to stop before icebath stops waiting for it.",
				Help: "Services are what icebath keeps going by itself, such as the chat apps and scheduled jobs. One that takes longer is " +
					"said in the log.", Default: 5 * time.Second, Min: config.Bound(time.Second), Max: config.Bound(time.Minute), Advanced: true},
		},
	}})
}
