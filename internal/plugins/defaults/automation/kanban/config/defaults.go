package config

import (
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Task board",
		About: "How this profile works on the shared task board",
		Group: config.GroupSessions,
		Order: 50,
		Settings: []config.Setting{
			{Key: Tools, Title: "Planner tools", About: "Allow this profile to list, add, link and unblock board tasks.",
				Help: "Board workers always have tools for their assigned task.", Default: false},
			{Key: Follow, Title: "Follow new tasks", About: "Subscribe the originating session or chat to task completion and blockage updates.",
				Help: "Post updates to the chat or send them to the session as notes.", Default: true},
			{Key: StopNudge, Title: "Finish reminder", About: "Resume workers that stop without reporting a task result.",
				Help: "Retry at most twice, then mark the run failed.", Default: true, Env: []string{"ICEBATH_KANBAN_STOP_NUDGE"},
				Advanced: true},
			{Key: Recovery, Title: "Session retries", About: "Retries in the same worker session after model failures.",
				Help: "Wait 15, 45, then 90 seconds. Recovery after shutdown also counts.", Default: 3, Counts: "retries",
				Least: config.Num(0), Most: config.Num(10), Env: []string{"ICEBATH_KANBAN_TURN_RECOVERY"}, Advanced: true},
		},
	}, {
		Key:    DispatchKey,
		Global: true,
		Title:  "Dispatch",
		About:  "How the shared board starts tasks on this computer",
		Into:   Key,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Start tasks", About: "Start ready tasks using their assigned profiles.",
				Help: "When disabled, ready tasks wait across all instances on this computer.", Default: true},
			{Key: Interval, Title: "Interval", About: "Time between checks for ready tasks.", Default: time.Minute,
				Min: config.Bound(time.Second), Advanced: true},
			{Key: Folder, Title: "Folder", About: "Folder for this computer's boards.", Default: "kanban",
				Path: &config.Path{Kind: config.PathFolder, InSettings: true}, Env: []string{"ICEBATH_KANBAN_HOME"}, Apply: config.Restart,
				Advanced: true},
			{Key: FailureLimit, Title: "Failure limit", About: "Consecutive failed runs before a task requires human attention.",
				Help: "Individual tasks can override this limit.", Default: 2, Counts: "failures", Least: config.Num(1)},
			{Key: MaxInProgress, Title: "Tasks at once", About: "Maximum concurrent board tasks on this computer.",
				Help: "Start fewer tasks when memory is low.", Default: 0, Counts: "tasks", Empty: true, Least: config.Num(1)},
			{Key: PerProfile, Title: "Tasks per profile", About: "Maximum concurrent board tasks per profile.", Default: 0,
				Counts: "tasks", Empty: true, Least: config.Num(1)},
			{Key: MaxSpawn, Title: "Starts per pass", About: "Maximum tasks started per scheduling pass.", Default: 0, Counts: "tasks",
				Empty: true, Least: config.Num(1), Advanced: true},
			{Key: DefaultAssignee, Title: "Fallback profile", About: "Profile used for unassigned ready tasks.", Default: "",
				Empty: true, Options: profiles(cfg)},
			{Key: Profiles, Title: "Allowed profiles", About: "Profiles allowed to run board tasks.",
				Help: "Tasks assigned to other profiles remain ready.", Default: []string{}, Empty: true, Options: profiles(cfg)},
			{Key: Review, Title: "Start reviews", About: "Start review sessions using the assigned reviewer.", Default: true},
			{Key: Cooldown, Title: "Rate limit pause", About: "Delay before retrying a rate-limited task.",
				Default: 5 * time.Minute, Min: config.Bound(0), Env: []string{"ICEBATH_KANBAN_RATE_LIMIT_COOLDOWN_SECONDS"},
				Advanced: true},
			{Key: StaleTimeout, Title: "Stale limit", About: "Stop tasks after this much inactivity.",
				Help: "Work activity and heartbeat calls reset this timer.", Default: 4 * time.Hour, Min: config.Bound(0),
				Empty: true, Advanced: true},
			{Key: Reconcile, Title: "Recover lost tasks", About: "Return tasks without an active worker to Ready.", Default: true,
				Advanced: true},
			{Key: BusyTimeout, Title: "Lock wait", About: "Maximum wait for a board write lock.",
				Default: 2 * time.Minute, Unit: time.Millisecond, Min: config.Bound(time.Millisecond),
				Env: []string{"ICEBATH_KANBAN_BUSY_TIMEOUT_MS"}, Advanced: true},
			{Key: LogSize, Title: "Log size", About: "Task log size that triggers rotation.", Default: 2 << 20, Counts: config.Bytes,
				Least: config.Num(1), Advanced: true},
			{Key: LogCopies, Title: "Log copies", About: "Rotated log files to keep per task.", Default: 1, Counts: "copies",
				Least: config.Num(0), Advanced: true},
			{Key: Decompose, Title: "Split triage", About: "Use the helper model to split and assign triage tasks.",
				Help: "When disabled, use /kanban specify or /kanban decompose manually.", Default: true},
			{Key: DecomposePerPass, Title: "Splits per pass", About: "Maximum triage tasks split per scheduling pass.", Default: 3,
				Counts: "tasks", Least: config.Num(1), Advanced: true},
			{Key: Promote, Title: "Start subtasks", About: "Advance subtasks as soon as they are created.", Default: true,
				Advanced: true},
			{Key: Planner, Title: "Planner profile", About: "Profile responsible for splitting triage tasks and managing their plans.",
				Default: profile.Default, Options: profiles(cfg)},
			{Key: Notify, Title: "Task notifications", About: "Notify subscribed sessions and chats when a task completes or gets blocked.",
				Default: true},
			{Key: Retention, Title: "Subscription retention", About: "How long to retain subscriptions to completed or blocked tasks.",
				Default: 30 * 24 * time.Hour, Unit: 24 * time.Hour, Empty: true, Advanced: true},
		},
	}, {
		Key:    HealthKey,
		Global: true,
		Title:  "Warnings",
		About:  "When to flag tasks for attention",
		Into:   Key,
		Settings: []config.Setting{
			{Key: Failures, Title: "Failure warning", About: "Failed runs in a row before a task is flagged.", Default: 0, Counts: "failures",
				Follows: FailureLimit, Empty: true, Least: config.Num(1), Advanced: true},
			{Key: Crashes, Title: "Crash warning", About: "Crashed runs in a row before a task is flagged.", Default: 2, Counts: "crashes",
				Least: config.Num(1), Advanced: true},
			{Key: BlockedFor, Title: "Blocked warning", About: "Time a blocked task can go without a response before a warning.",
				Default: 24 * time.Hour, Unit: time.Hour, Advanced: true},
			{Key: Cycles, Title: "Cycle warning", About: "Repeated blockages after unblocking that trigger a warning.", Default: 3,
				Counts: "times", Least: config.Num(1), Advanced: true},
			{Key: CycleWindow, Title: "Cycle window", About: "Window for counting repeated task blockages.", Default: 24 * time.Hour,
				Unit: time.Hour, Empty: true, Advanced: true},
			{Key: Stranded, Title: "Waiting warning", About: "Maximum wait for an assigned ready task before a warning.",
				Default: 30 * time.Minute, Unit: time.Minute, Advanced: true},
			{Key: Lost, Title: "Lost worker warning", About: "Time without a worker before flagging a running task.",
				Default: time.Hour, Unit: time.Minute, Advanced: true},
		},
	}})
}

// Values a setting may take that name the profiles of this computer, after the ones given. Those given alone where the profiles can't be
// listed
func profiles(cfg *config.Config, first ...config.Option) func() []config.Option {
	return func() []config.Option {
		out := slices.Clone(first)
		names, err := profile.Names(cfg)
		if err != nil {
			return out
		}
		for _, name := range names {
			out = append(out, config.Option{Value: name, Title: name})
		}
		return out
	}
}
