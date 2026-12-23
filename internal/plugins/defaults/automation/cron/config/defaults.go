package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// Register adds the scheduled jobs settings section and populates available scheduler options.
func Register(cfg *config.Config, host *runner.Runner) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Jobs",
		About: "Scheduled prompts and result delivery",
		Group: config.GroupSessions,
		Order: 30,
		Settings: []config.Setting{
			{Key: AgentScheduling, Title: "Agent scheduling", About: "Allow the agent to create, edit and delete jobs.",
				Help: "When disabled, manage jobs yourself with /cron.", Default: false},
			{Key: AgentPaused, Title: "Pause new agent jobs", About: "Start agent-created jobs paused until you resume them.",
				Help: "When disabled, requested jobs may run immediately.", Default: false},
			{Key: CatchUp, Title: "Catch up", About: "Run missed jobs once when icebath restarts.",
				Default: true},
			{Key: Grace, Title: "Late-start window", About: "Maximum delay allowed for a scheduled run before skipping it.",
				Default: time.Duration(0), Unit: time.Minute, Empty: true, Advanced: true},
			{Key: Misfire, Title: "Scheduler fallback delay",
				About:   "Time to wait for an external scheduler before starting a missed run.",
				Help:    "One-time jobs run only if no more than 2 minutes late.",
				Default: 10 * time.Minute, Unit: time.Minute, Empty: true, Advanced: true},
			{Key: Wrap, Title: "Heading", About: "Include the job name above delivered results.", Default: true},
			{Key: InboxSurfaces, Title: "Inbox apps", About: "Apps whose new agent jobs file results into the inbox.",
				Help:    "Jobs created there without a delivery target go to the inbox instead of the chat they came from.",
				Default: []string{}, Entry: &config.Entry{Noun: "app"}, Advanced: true},
			{Key: Model, Title: "Model", About: "Default model for jobs.", Default: "", Empty: true, Picks: providerconfig.PickModel,
				Advanced: true},
			{Key: Provider, Title: "Provider", About: "Default model provider for jobs.", Default: "", Empty: true,
				Picks: providerconfig.PickProvider, Advanced: true},
			{Key: Speed, Title: "Speed", About: "Default processing tier for jobs.",
				Help:    "Slow uses a cheaper tier when supported, normal speed otherwise.",
				Default: provider.SpeedNormal, Options: provider.SpeedOptions(provider.NormalSpeed), Advanced: true},
			{Key: Nudge, Title: "Failure alert", About: "Consecutive failures before alerting you.", Default: 3,
				Empty: true, Counts: "failures", Least: config.Num(1)},
			{Key: RepeatAlert, Title: "Alert interval", About: "Minimum time between repeated failure alerts.",
				Default: 6 * time.Hour, Unit: time.Hour, Advanced: true},
			{Key: Retention, Title: "Retention", About: "How long to keep completed jobs.",
				Help: "Leave it at zero to keep completed jobs until you remove them.", Default: 7 * 24 * time.Hour,
				Unit: 24 * time.Hour, Empty: true, Unlimited: true, Advanced: true},
			{Key: Outputs, Title: "Outputs", About: "Saved run outputs to keep per job.", Default: 50,
				Counts: "outputs", Least: config.Num(1), Advanced: true},
			{Key: Script, Title: "Timeout", About: "Maximum script duration.", Default: 2 * time.Minute,
				Min: config.Bound(time.Second), Env: []string{"ICEBATH_CRON_SCRIPT_TIMEOUT"}, Advanced: true},
			{Key: Preflight, Title: "Preflight", About: "Check required skills and toolsets before running a job.",
				Help: "Fail immediately and report missing requirements.", Default: true, Advanced: true},
			{Key: RetryUnreachable, Title: "Retry when offline",
				About: "Retry jobs when the network or model is unavailable.",
				Help:  "Retries after 5, 15 and 30 minutes before the next run.", Default: true, Advanced: true},
			{Key: Tick, Title: "Interval", About: "Longest wait between checks for external schedulers and other processes.",
				Default: time.Minute, Min: config.Bound(5 * time.Second), Advanced: true},
			{Key: Scheduler, Title: "Scheduler", About: "Scheduler used to start jobs.",
				Help:    "External schedulers control timing, and icebath covers the runs they miss.",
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
