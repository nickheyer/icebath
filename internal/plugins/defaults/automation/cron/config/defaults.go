package config

import (
	"time"

	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// The settings of the jobs, the schedulers the runner host knows of the profile offered by the setting that picks one
func Register(cfg *config.Config, host *runner.Runner) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Jobs",
		About: "Prompts the agent runs on a schedule, and where their results go",
		Group: config.GroupSessions,
		Order: 30,
		Settings: []config.Setting{
			{Key: AgentScheduling, Title: "Agent", About: "Whether the agent may make, change and remove jobs itself.",
				Help: "Off, only you schedule jobs, from the Jobs screen.", Default: false},
			{Key: AgentPaused, Title: "Agent jobs wait", About: "Whether a job the agent makes starts paused until you resume it.",
				Help: "Off, the agent decides, making paused a job it proposes rather than one you asked for.", Default: false},
			{Key: CatchUp, Title: "Catchup", About: "Whether a job that should have run while icebath was off runs once when it is back.",
				Default: true},
			{Key: Grace, Title: "Grace", About: "How late a run of the built-in clock may still start before it is skipped to the next.",
				Help: "Left at zero, half the time between two runs, between 2 minutes and 2 hours.", Default: time.Duration(0), Unit: time.Minute,
				Zero: "From the schedule", Advanced: true},
			{Key: Misfire, Title: "Late start allowance",
				About:   "How long an outside scheduler may leave a run unfired before icebath fires it.",
				Help:    "A job that runs once is fired only when no more than 2 minutes late. Zero leaves every run to the outside scheduler.",
				Default: 10 * time.Minute, Unit: time.Minute, Zero: "Never", Advanced: true},
			{Key: Wrap, Title: "Heading", About: "Whether a delivered result starts with a line naming its job.", Default: true},
			{Key: Model, Title: "Model", About: "The model of jobs that name none.", Default: "", Zero: "The main model", Advanced: true},
			{Key: Provider, Title: "Provider", About: "The provider of the model of jobs that name none.", Default: "", Zero: "The main provider",
				Advanced: true},
			{Key: Speed, Title: "Speed", About: "How fast the provider serves jobs that name no speed, and at what price.",
				Help:    "Slow asks for the cheaper tier a provider keeps for work that can wait. A model without the tier runs at normal speed.",
				Default: auxiliaryconfig.NormalSpeed.Value, Options: auxiliaryconfig.Speeds(auxiliaryconfig.NormalSpeed), Advanced: true},
			{Key: Nudge, Title: "Nudge", About: "After how many failed runs in a row you are told to look at a job.", Default: 3,
				Zero: "Never", Counts: "failures"},
			{Key: RepeatAlert, Title: "Cooldown", About: "The least time between two alerts that a job keeps failing.",
				Default: 6 * time.Hour, Unit: time.Hour, Advanced: true},
			{Key: Retention, Title: "Retention", About: "How long a job that made all its runs stays listed.", Default: 7 * 24 * time.Hour,
				Unit: 24 * time.Hour, Zero: "Removed at once", Advanced: true},
			{Key: Outputs, Title: "Outputs", About: "How many outputs of past runs are kept for each job.", Default: 50,
				Counts: "outputs", Least: config.Num(1), Advanced: true},
			{Key: Script, Title: "Timeout", About: "How long a job's script may run before it is stopped.", Default: 2 * time.Minute,
				Min: config.Bound(time.Second), Env: []string{"ICEBATH_CRON_SCRIPT_TIMEOUT"}, Advanced: true},
			{Key: Preflight, Title: "Preflight", About: "Check that a job's skills and toolsets are there before it runs.",
				Help: "A job missing one fails at once, saying what is missing.", Default: true, Advanced: true},
			{Key: RetryUnreachable, Title: "Retry when offline",
				About: "Run a job again later when the network or the model could not be reached.",
				Help: "Again after 5, 15 and 30 minutes, never past the next run, and only when the model answered nothing yet. The failure is " +
					"told once the retries end.", Default: true, Advanced: true},
			{Key: Tick, Title: "Interval", About: "How often icebath looks for jobs that are due.", Default: time.Minute,
				Min: config.Bound(5 * time.Second), Advanced: true},
			{Key: Scheduler, Title: "Scheduler", About: "What decides when the jobs run.",
				Help:    "An outside scheduler decides in this icebath's place, and a job it never fires is fired here once the grace passed.",
				Default: Builtin, OptionsOf: func(values *config.Config) []config.Option {
					var options []config.Option
					for _, clock := range host.Clocks(values) {
						options = append(options, config.Option{Value: clock.Name, Title: clock.Title, About: clock.About})
					}
					return options
				}, Advanced: true},
		},
	}})
}
