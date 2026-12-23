package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Server lifecycle settings, shared by every profile of a settings folder: the restart loop guard, the idle self-suspend and idle exit,
// and serving sessions without chat apps or schedules.
const (
	Lifecycle = "lifecycle"
	// LoopRestarts is how many restarts in a row, each within LoopGap of the one before, turn off automatic resume of interrupted
	// replies for that boot and quiet the home chat stop notices (0 turns the guard off).
	LoopRestarts = Lifecycle + ".loop_restarts"
	// LoopWindow is the least gap that still links two restarts, so widening it never makes the guard less sensitive.
	LoopWindow = Lifecycle + ".loop_window"
	// LoopGap is the longest gap between two restarts that keeps them in one loop.
	LoopGap = Lifecycle + ".loop_gap"
	// Suspend asks the host to suspend this machine once the server has been idle for SuspendIdle.
	Suspend = Lifecycle + ".suspend"
	// SuspendIdle is how long the server must go without messages, clients or work before it asks for a suspend.
	SuspendIdle = Lifecycle + ".suspend_idle"
	// SuspendURL is the HTTPS address the server posts to when it asks the host to suspend this machine.
	SuspendURL = Lifecycle + ".suspend_url"
	// IdleExit is how long a server no service manager runs may stay idle before it exits (0 keeps it running).
	IdleExit = Lifecycle + ".idle_exit"
	// SessionsOnly serves sessions without connecting chat apps or firing scheduled jobs; a job run asked for by someone still runs.
	SessionsOnly = Lifecycle + ".sessions_only"
)

// registerLifecycle registers the server lifecycle settings.
func registerLifecycle(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Lifecycle,
		Global: true,
		Title:  "Server lifecycle",
		About:  "Restart loops, idle suspend and sessions-only serving",
		Group:  config.GroupApp,
		Order:  63,
		Settings: []config.Setting{
			{Key: LoopRestarts, Title: "Restart loop limit", About: "Restarts in a row that pause automatic resume and stop notices.",
				Help:    "Restarts closer together than the loop gap chain into a loop. Messages are still answered. 0 turns the guard off.",
				Default: 3, Counts: "restarts", Least: config.Num(0), Advanced: true},
			{Key: LoopWindow, Title: "Restart loop window", About: "Shortest gap between restarts that still links them into a loop.",
				Default: time.Minute, Min: config.Bound(time.Second), Advanced: true},
			{Key: LoopGap, Title: "Restart loop gap", About: "Longest gap between two restarts that keeps them in one loop.",
				Help:    "The loop ends once the server stays up longer than this.",
				Default: 5 * time.Minute, Min: config.Bound(time.Second), Advanced: true},
			{Key: Suspend, Title: "Suspend when idle", About: "Ask the host to suspend this machine when nothing has happened for a while.",
				Help: "Needs a suspend address unless this machine can suspend itself, as a Fly machine can. Chat apps must reach icebath " +
					"through a connector that holds messages while it sleeps, or be off.",
				Default: false, Advanced: true},
			{Key: SuspendIdle, Title: "Idle before suspend", About: "Time without messages, clients or work before the machine is suspended.",
				Default: 2 * time.Minute, Min: config.Bound(time.Minute), Advanced: true,
				ShownWhen: &config.When{Key: Suspend, Is: []string{"true"}}},
			// The request carries nothing but the address, so the address carries whatever tells the host the request comes from this
			// machine, as the status report's does, and it is a secret as that one is.
			{Key: SuspendURL, Title: "Suspend address", About: "HTTPS address icebath posts to when it asks the host to suspend this machine.",
				Help:    "The host answers 2xx when it accepts. A refusal is asked again later, waiting longer each time.",
				Default: "", Empty: true, Env: []string{"ICEBATH_SLEEP_URL"}, Starts: []string{"https://"}, Secret: true, Private: true,
				Advanced: true},
			{Key: IdleExit, Title: "Exit when idle", About: "Time a server started by hand waits with nothing to do before it exits.",
				Help:    "Servers a service manager runs never exit this way. Connected chat apps, scheduled jobs and clients keep it running.",
				Default: time.Duration(0), Empty: true, Min: config.Bound(0), Advanced: true},
			{Key: SessionsOnly, Title: "Sessions only", About: "Serve sessions without connecting chat apps or running scheduled jobs.",
				Help:    "A job someone runs by hand still runs. Use it for a server beside another one that owns the chat apps and schedules.",
				Default: false, Apply: config.Restart, Advanced: true},
		},
	}})
}
