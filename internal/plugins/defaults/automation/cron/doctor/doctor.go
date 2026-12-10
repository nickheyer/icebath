package doctor

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/models"
	cronconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/server"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Grace threshold before an active job's past-due next run is reported as overdue.
const overdue = 15 * time.Minute

type checks struct {
	scheduler *server.Scheduler
	host      *runner.Runner
	providers *provider.Registry
	catalog   *models.Registry
}

// Register adds scheduled job health checks, using catalog metadata to verify job speed support.
func Register(registry *doctor.Registry, scheduler *server.Scheduler, host *runner.Runner, providers *provider.Registry, catalog *models.Registry) {
	registry.Register(checks{scheduler: scheduler, host: host, providers: providers, catalog: catalog})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "cron.store", Title: "Scheduled jobs folder", Area: doctor.AreaAutomation, Order: 10, Run: c.store},
		{Name: "cron.jobs", Title: "Scheduled jobs", Area: doctor.AreaAutomation, Order: 11, Run: c.jobs},
		{Name: "cron.scheduler", Title: "Job scheduler", Area: doctor.AreaAutomation, Order: 12, Run: c.clock},
		{Name: "cron.incidents", Title: "Jobs that keep failing", Area: doctor.AreaAutomation, Order: 13, Run: c.incidents},
		{Name: "cron.delays", Title: "Jobs delayed by a limit", Area: doctor.AreaAutomation, Order: 14, Run: c.holds},
		{Name: "cron.pins", Title: "Paused and pinned jobs", Area: doctor.AreaAutomation, Order: 15, Run: c.pins},
		{Name: "cron.speeds", Title: "Job speeds", Area: doctor.AreaAutomation, Order: 16, Run: c.speeds},
	}
}

// speeds checks whether any runnable job requests a speed tier unsupported by its model/provider.
func (c checks) speeds(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	jobs, err := c.scheduler.List(cfg)
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	for _, job := range jobs {
		if !job.Runnable() || job.NoAgent {
			continue
		}
		name, model := job.Provider, job.Model
		if name == "" && model == "" {
			name, model = cfg.GetString(cronconfig.Provider), cfg.GetString(cronconfig.Model)
		}
		speed := server.Speed(cfg, job)
		if model, where, untiered := c.providers.Untiered(ctx, cfg, c.catalog.Host(), name, model, speed); untiered {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: job.Title() + " requests " + speed + " speed, which " + model +
				" does not support on " + where, Detail: "Runs default to normal speed", Key: "untiered:" + job.ID,
				Fix: "Choose another speed for the job on the Jobs screen, or set Speed to Normal in Jobs settings."})
		}
	}
	if len(out) == 0 {
		return []doctor.Finding{{Status: doctor.Good, Text: "All job speeds are supported by their models"}}, nil
	}
	return out, nil
}

// pins checks jobs pinned to missing providers, newly created agent jobs awaiting review, and timed pauses.
func (c checks) pins(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	jobs, err := c.scheduler.List(cfg)
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	var waiting []string
	for _, job := range jobs {
		id, title := job.ID, job.Title()
		if job.Runnable() && !c.scheduler.PinnedHere(cfg, job) {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Job " + title + " is pinned to removed provider " + job.Provider,
				Detail: "Runs fail because pinned jobs never fall back to other models.", Key: "pinned:" + id,
				Fix: "Pin it to another model on the Jobs screen, or unpin it to follow the main model.",
				Repair: func(ctx context.Context) (string, error) {
					unpinned := false
					if _, err := c.scheduler.Edit(ctx, cfg, id, server.Spec{Pinned: &unpinned}); err != nil {
						return "", err
					}
					return "Unpinned " + title + " so it follows the main model.", nil
				}})
		}
		if job.State == server.Paused && job.PausedReason == pausing.CreatedReason {
			waiting = append(waiting, title)
		}
		if job.State == server.Paused && !job.ResumeAt.IsZero() {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: "Job " + title + " is paused until " +
				job.ResumeAt.Local().Format(time.DateTime), Detail: "It resumes automatically then; missed runs follow its catch-up setting.",
				Key: "until:" + id})
		}
	}
	if len(waiting) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: strs.Agreeing(len(waiting), "job", "is", "are") +
			" awaiting approval before running",
			Detail: strs.And(waiting) + ". Created paused pending review.", Key: "waiting",
			Fix: "Review each on the Jobs screen and resume it when ready, or remove it."})
	}
	return out, nil
}

// holds reports active provider rate-limit delays and pending model-unreachable retries.
func (c checks) holds(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	jobs, err := c.scheduler.List(cfg)
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	for _, h := range c.scheduler.Holds(cfg).Active(time.Now()) {
		var held []string
		for _, job := range jobs {
			if by := c.scheduler.Holding(cfg, job); by != nil && by.Provider == h.Provider && job.Runnable() {
				held = append(held, job.Title())
			}
		}
		name := h.Provider
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: name + " rate limit is delaying " + strs.Count(len(held), "job") + " until " +
			h.Until.Local().Format(time.DateTime), Detail: strs.Line(h.Error), Key: "held:" + name,
			Fix: "Runs wait until the limit clears and follow each job's catch-up setting. Lift the delay to run them sooner.",
			Repair: func(ctx context.Context) (string, error) {
				if _, err := c.scheduler.Lift(ctx, cfg, name); err != nil {
					return "", err
				}
				return "Lifted delay on " + name + "; queued jobs will resume on the next check.", nil
			}})
	}
	for _, job := range jobs {
		if job.Retry != nil {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: "Job " + job.Title() + " could not reach its model",
				Detail: job.Retry.Said(), Key: "retry:" + job.ID})
		}
	}
	return out, nil
}

// incidents reports open failure incidents for jobs in the profile.
func (c checks) incidents(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	jobs, err := c.scheduler.List(cfg)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, job := range jobs {
		names[job.ID] = job.Title()
	}
	var out []doctor.Finding
	for _, i := range c.scheduler.Incidents(cfg).Of("", true) {
		id := i.ID
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Job " + cmp.Or(names[i.Job], i.Job) + " is failing repeatedly",
			Detail: strs.Count(i.Failures, "failure") + " since " + i.First.Local().Format(time.DateTime) + ": " + strs.Line(i.Error), Key: "open:" + id,
			Fix: "Fix its prompt or settings on the Jobs screen, or pause it with /cron pause. Use /cron ack " + id + " to silence alerts.",
			Repair: func(ctx context.Context) (string, error) {
				if _, err := c.scheduler.Ack(ctx, cfg, id); err != nil {
					return "", err
				}
				return "Acknowledged incident " + id + "; failure alerts silenced.", nil
			}})
	}
	return out, nil
}

// clock checks scheduler availability, recent polling errors, and external scheduler misfires.
func (c checks) clock(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	clock, why := c.scheduler.Clock(cfg)
	if why != "" {
		named := cfg.GetString(cronconfig.Scheduler)
		return []doctor.Finding{{Status: doctor.Warn, Text: "Scheduler " + named + " is not active", Detail: why,
			Fix: "Enable and start the plugin for " + named + " in /extensions, or set Scheduler to Built in under Jobs in /settings.",
			Key: "absent", Repair: func(context.Context) (string, error) {
				return "Switched to icebath's built-in clock", cfg.Set(cronconfig.Scheduler, cronconfig.Builtin)
			}}}, nil
	}
	var out []doctor.Finding
	// Report the most recent scheduler poll failure; the next tick retries automatically.
	if p := c.scheduler.Pulse(); p.Fault != "" {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Scheduled job poll failed at " + p.FaultAt.Local().Format(time.DateTime),
			Detail: strs.Full(p.Fault), Key: "fault",
			Fix: "Check that cron/jobs.json in the profile folder is readable. The next check retries automatically."})
	}
	if clock.Inside {
		return out, nil
	}
	if cfg.GetDuration(cronconfig.Misfire) <= 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Fallback for missed " + clock.Name + " runs is disabled",
			Detail: "Scheduler fallback delay under Jobs in /settings is off, so missed runs are skipped.", Key: "misfire-off"})
	}
	if missed := c.scheduler.Pulse().Unfired[cfg.Profile()]; missed > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Scheduler " + clock.Name + " missed " + strs.Count(missed, "run") +
			" past the grace window; icebath fired them late", Key: "unfired",
			Fix: "Verify that " + clock.Name + " is running and synced, or switch Scheduler to Built in under Jobs."})
	}
	if driving := c.scheduler.Driving(cfg.Profile()); driving.Clock == clock.Name && driving.Failure == "" {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Scheduler " + clock.Name + " is active",
			Detail: strs.Count(driving.Fired, "fire") + " since " + driving.Since.Format(time.DateTime)})
	}
	return out, nil
}

// store verifies that the profile's scheduled jobs file is readable and the cron directory is writable.
func (c checks) store(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if _, err := c.scheduler.List(cfg); err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Cannot read scheduled jobs", Detail: doctor.Said(err),
			Fix: "Repair or move cron/jobs.json in the profile folder. Jobs cannot run until this is resolved.", Key: "unread"}}, nil
	}
	if err := c.scheduler.Writable(cfg); err != nil {
		dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), "cron")
		return []doctor.Finding{{Status: doctor.Fail, Text: "Scheduled jobs folder is not writable", Detail: doctor.Said(err),
			Fix: "Make " + dir + " writable by the icebath user, or free disk space. Runs cannot be saved until this is resolved.",
			Key: "unwritable"}}, nil
	}
	return nil, nil
}

// jobs validates each scheduled job in the profile for failures, missing scripts or folders, invalid time zones, and overdue runs.
func (c checks) jobs(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	jobs, err := c.scheduler.List(cfg)
	if err != nil {
		return nil, nil
	}
	var out []doctor.Finding
	fine := 0
	for _, job := range jobs {
		found := c.judged(cfg, job)
		if len(found) == 0 {
			fine++
		}
		out = append(out, found...)
	}
	if fine > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(fine, "scheduled job", "looks", "look") + " fine"})
	}
	return out, nil
}

// judged returns diagnostic findings for a single job.
func (c checks) judged(cfg *config.Config, job *server.Job) []doctor.Finding {
	name := cmp.Or(job.Name, job.ID)
	key := func(what string) string { return what + ":" + job.ID }
	open := "Open " + name + " in /cron to view its runs."
	var out []doctor.Finding
	active := job.Enabled && job.State != server.Paused && job.State != server.Completed
	switch {
	case job.FailureStreak >= 3:
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: name + " failed its last " + strs.Count(job.FailureStreak, "run"),
			Detail: strs.Line(job.LastError), Fix: open + " Resolve the reported error or pause the job.", Key: key("failing")})
	case job.LastStatus == "error":
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: name + " failed its last run", Detail: strs.Line(job.LastError),
			Fix: open, Key: key("failed")})
	}
	if job.LastDeliveryError != "" {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Failed to deliver last result of " + name,
			Detail: strs.Line(job.LastDeliveryError), Fix: "Check the delivery destination for " + name + " in /cron.", Key: key("undelivered")})
	}
	if active && job.NoAgent && job.Script == "" {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: name + " is agentless without a script",
			Fix: "Assign a script to " + name + " in /cron, or enable agent execution.", Key: key("empty")})
	}
	if active && job.Script != "" {
		if _, err := c.host.Script(cfg, job.Script, job.Interpreter); err != nil {
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Script for " + name + " cannot run", Detail: doctor.Said(err),
				Fix: strs.Full(err.Error()), Key: key("script")})
		}
	}
	if active && job.Workdir != "" {
		if _, err := os.Stat(fsx.ExpandHome(job.Workdir)); errors.Is(err, fs.ErrNotExist) {
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Working folder for " + name + " is missing", Detail: job.Workdir,
				Fix: "Choose an existing folder for " + name + " in /cron.", Key: key("workdir")})
		}
	}
	if job.Timezone != "" {
		if _, err := time.LoadLocation(job.Timezone); err != nil {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Invalid time zone for " + name + "; falling back to profile time zone",
				Detail: job.Timezone, Fix: "Set a valid time zone such as Europe/Paris for " + name + " in /cron.", Key: key("zone")})
		}
	}
	switch {
	case active && job.NextRunAt.IsZero():
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: name + " is enabled without a next run time", Key: key("unscheduled"),
			Fix: "Check the schedule for " + name + " in /cron, or pause and resume it."})
	case active && time.Since(job.NextRunAt) > overdue:
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: name + " is overdue by " + strs.Span(time.Since(job.NextRunAt).Round(time.Minute)),
			Key: key("overdue"), Fix: "Scheduled jobs are not running for this profile. Start icebath server or keep an icebath session open."})
	}
	return out
}
