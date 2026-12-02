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
			{Key: Tools, Title: "Planner tools", About: "Let the agent of this profile list, add, link and unblock tasks on the board.",
				Help: "Workers the board starts always have the tools of their own task.", Default: false},
			{Key: Follow, Title: "Follow new tasks", About: "Follow a task made from a chat, so the chat hears when it is done or stuck.",
				Help: "A chat app gets a line, and a session of a window gets a note it reads.", Default: true},
			{Key: StopNudge, Title: "Finish reminder", About: "Send a worker back when it stops before it hands the task back.",
				Help: "It is sent back twice at most, then the run counts as failed.", Default: true, Env: []string{"ICEBATH_KANBAN_STOP_NUDGE"},
				Advanced: true},
			{Key: Recovery, Title: "Retries in place", About: "How often a worker goes on in the same session after the model failed.",
				Help: "Each waits longer: 15, 45, then 90 seconds. Going on after icebath stopped counts too.", Default: 3, Counts: "retries",
				Zero: "Off", Least: config.Num(0), Most: config.Num(10), Env: []string{"ICEBATH_KANBAN_TURN_RECOVERY"}, Advanced: true},
		},
	}, {
		Key:    DispatchKey,
		Global: true,
		Title:  "Dispatch",
		About:  "How the shared board starts tasks on this computer",
		Into:   Key,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Start tasks", About: "Start ready tasks as sessions of the profile each names.",
				Help: "Off, tasks wait in ready and no icebath of this computer starts them.", Default: true},
			{Key: Interval, Title: "Interval", About: "How often the board looks for tasks to start.", Help: "At least one second.",
				Default: time.Minute, Min: config.Bound(time.Second), Advanced: true},
			{Key: Folder, Title: "Folder", About: "Where the boards of this computer are kept.", Default: "", Zero: "The config folder",
				Path: &config.Path{Kind: config.PathFolder}, Env: []string{"ICEBATH_KANBAN_HOME"}, Apply: config.Restart, Advanced: true},
			{Key: FailureLimit, Title: "Failure limit", About: "Failed runs in a row after which a task is blocked for a person.",
				Help: "A task can set a limit of its own.", Default: 2, Counts: "failures", Least: config.Num(1)},
			{Key: MaxInProgress, Title: "Tasks at once", About: "Most board tasks running at the same time on this computer.",
				Help: "Left at zero, one for each 512 MB of memory this computer has, 2 at least and 8 at most. Fewer start while memory " +
					"runs low.", Default: 0, Counts: "tasks", Zero: "Sized to memory", Least: config.Num(0)},
			{Key: PerProfile, Title: "Tasks per profile", About: "Most board tasks one profile runs at the same time.", Default: 0,
				Counts: "tasks", Zero: "No limit", Least: config.Num(0)},
			{Key: MaxSpawn, Title: "Starts per pass", About: "Most tasks started in one look at a board.", Default: 0, Counts: "tasks",
				Zero: "No limit", Least: config.Num(0), Advanced: true},
			{Key: DefaultAssignee, Title: "Default profile", About: "Profile that takes ready tasks nobody was given.", Default: "",
				Zero: "Nobody", Options: profiles(cfg, config.Option{Title: "Nobody", About: "Tasks nobody was given wait in ready"})},
			{Key: Profiles, Title: "Allowed profiles", About: "Profiles the board may start tasks as.",
				Help: "Tasks of any other profile wait in ready.", Default: []string{}, Zero: "Any profile", Options: profiles(cfg)},
			{Key: Review, Title: "Start reviews", About: "Start tasks waiting for review as sessions of the reviewer.", Default: true},
			{Key: Cooldown, Title: "Rate limit pause", About: "How long a task stopped by a rate limit waits before it starts again.",
				Default: 5 * time.Minute, Min: config.Bound(0), Zero: "Next pass", Env: []string{"ICEBATH_KANBAN_RATE_LIMIT_COOLDOWN_SECONDS"},
				Advanced: true},
			{Key: StaleTimeout, Title: "Stale limit", About: "How long a task may run with no sign of progress before it is stopped.",
				Help: "A worker shows progress as it works and with its heartbeat tool.", Default: 4 * time.Hour, Min: config.Bound(0),
				Zero: "Never", Advanced: true},
			{Key: Reconcile, Title: "Recover lost tasks", About: "Put running tasks that no worker holds back in ready.", Default: true,
				Advanced: true},
			{Key: BusyTimeout, Title: "Lock wait", About: "How long a write to a board waits while another holds the lock.",
				Default: 2 * time.Minute, Unit: time.Millisecond, Min: config.Bound(time.Millisecond),
				Env: []string{"ICEBATH_KANBAN_BUSY_TIMEOUT_MS"}, Advanced: true},
			{Key: LogSize, Title: "Log size", About: "Size at which the log of a task rolls over.", Default: 2 << 20, Counts: config.Bytes,
				Least: config.Num(1), Advanced: true},
			{Key: LogCopies, Title: "Log copies", About: "Older logs of a task kept after it rolls over.", Default: 1, Counts: "copies",
				Zero: "None", Least: config.Num(0), Advanced: true},
			{Key: Decompose, Title: "Split triage", About: "Have the helper model split tasks in triage into routed tasks.",
				Help: "Off, a person writes them up with /kanban specify or splits them with /kanban decompose.", Default: true},
			{Key: DecomposePerPass, Title: "Splits per pass", About: "Most triage tasks split in one look at a board.", Default: 3,
				Counts: "tasks", Least: config.Num(1), Advanced: true},
			{Key: Promote, Title: "Start subtasks", About: "Move the subtasks of a split forward as soon as they are made.", Default: true,
				Advanced: true},
			{Key: Planner, Title: "Planner profile", About: "Profile that splits triage tasks and owns the plan they become.",
				Default: "", Zero: "The default profile",
				Options: profiles(cfg, config.Option{Title: "The default profile", About: "The profile named default"})},
			{Key: Notify, Title: "Chat updates", About: "Tell the chats that follow a task when it is done or stuck.", Default: true},
			{Key: Retention, Title: "Keep follows", About: "How long chats keep following a task that is done or blocked.",
				Default: 30 * 24 * time.Hour, Unit: 24 * time.Hour, Zero: "Forever", Advanced: true},
		},
	}, {
		Key:    HealthKey,
		Global: true,
		Title:  "Warnings",
		About:  "When a task on the board is flagged for a look",
		Into:   Key,
		Settings: []config.Setting{
			{Key: Failures, Title: "Failure warning", About: "Failed runs in a row before a task is flagged.", Default: 0, Counts: "failures",
				Zero: "The failure limit", Least: config.Num(0), Advanced: true},
			{Key: Crashes, Title: "Crash warning", About: "Crashed runs in a row before a task is flagged.", Default: 2, Counts: "crashes",
				Least: config.Num(1), Advanced: true},
			{Key: BlockedFor, Title: "Blocked warning", About: "How long a task may stay blocked with no reply before it is flagged.",
				Default: 24 * time.Hour, Unit: time.Hour, Zero: "At once", Advanced: true},
			{Key: Cycles, Title: "Cycle warning", About: "Times a task is blocked again after an unblock before it is flagged.", Default: 3,
				Counts: "times", Least: config.Num(1), Advanced: true},
			{Key: CycleWindow, Title: "Cycle window", About: "Time in which repeated blocks of one task are counted.", Default: 24 * time.Hour,
				Unit: time.Hour, Zero: "No warning", Advanced: true},
			{Key: Stranded, Title: "Waiting warning", About: "How long an assigned ready task may wait to start before it is flagged.",
				Default: 30 * time.Minute, Unit: time.Minute, Zero: "At once", Advanced: true},
			{Key: Lost, Title: "Lost worker warning", About: "How long a task may run with no worker before it is flagged.",
				Default: time.Hour, Unit: time.Minute, Zero: "At once", Advanced: true},
		},
	}})
}

// Values a setting may take that name the profiles of this computer, after the ones given; those given alone where the profiles can't be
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
