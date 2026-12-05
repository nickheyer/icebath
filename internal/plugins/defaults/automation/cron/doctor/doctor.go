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

// How late past its time a job's next run may be before the doctor says nothing runs it
const overdue = 15 * time.Minute

type checks struct {
	scheduler *server.Scheduler
	host      *runner.Runner
	providers *provider.Registry
	catalog   *models.Registry
}

// Register adds the scheduled job checks. catalog gives the facts of each job's model, which tell whether it has the speed a job asks for.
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

// Jobs whose speed, their own or Speed of the jobs settings, asks for a tier the model they run on does not have on its provider, whose
// runs then go at normal speed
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
			out = append(out, doctor.Finding{Status: doctor.Note, Text: job.Title() + " asks for " + speed + " speed, which " + model +
				" does not have on " + where, Detail: "its runs go at normal speed", Key: "untiered:" + job.ID,
				Fix: "Pick another speed for the job on the Jobs screen, or set Speed to Normal in the jobs settings."})
		}
	}
	if len(out) == 0 {
		return []doctor.Finding{{Status: doctor.Good, Text: "Every job asks for a speed its model has"}}, nil
	}
	return out, nil
}

// Jobs pinned to a provider the profile no longer has, whose runs fail with no fallback, the repair unpinning them. Jobs made paused that
// wait for a person to look at them. And jobs paused until a time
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
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The job " + title + " is pinned to " + job.Provider + ", which this " +
				"profile no longer has", Detail: "Its runs fail, and a pinned job never falls back to other models.", Key: "pinned:" + id,
				Fix: "Pin it to another model on the Jobs screen, or unpin it so it follows the main model.",
				Repair: func(ctx context.Context) (string, error) {
					unpinned := false
					if _, err := c.scheduler.Edit(ctx, cfg, id, server.Spec{Pinned: &unpinned}); err != nil {
						return "", err
					}
					return "Unpinned " + title + ", so it follows the main model.", nil
				}})
		}
		if job.State == server.Paused && job.PausedReason == pausing.CreatedReason {
			waiting = append(waiting, title)
		}
		if job.State == server.Paused && !job.ResumeAt.IsZero() {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: "The job " + title + " is paused until " +
				job.ResumeAt.Local().Format(time.DateTime), Detail: "It resumes automatically then, and a missed run follows its catch-up setting.",
				Key: "until:" + id})
		}
	}
	if len(waiting) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: strs.Agreeing(len(waiting), "job", "waits", "wait") +
			" for you to look at " + agree(len(waiting), "it", "them") + " and resume " + agree(len(waiting), "it", "them"),
			Detail: strs.And(waiting) + ". Each was made paused, awaiting approval.", Key: "waiting",
			Fix: "Open each on the Jobs screen, and resume it once its prompt and schedule are right, or remove it."})
	}
	return out, nil
}

// The word for one or for several
func agree(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// Providers whose limit holds jobs back, each with when it lifts, the repair lifting it. And the jobs whose model could not be reached,
// waiting for a run again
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
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The " + name + " limit is delaying " + strs.Count(len(held), "job") + " until " +
			h.Until.Local().Format(time.DateTime), Detail: strs.Line(h.Error), Key: "held:" + name,
			Fix: "Their runs wait until the limit lifts, and each missed run follows its catch-up setting. Lift the delay to run them sooner.",
			Repair: func(ctx context.Context) (string, error) {
				if _, err := c.scheduler.Lift(ctx, cfg, name); err != nil {
					return "", err
				}
				return "Lifted the delay on " + name + ", so its jobs run again at the next check.", nil
			}})
	}
	for _, job := range jobs {
		if job.Retry != nil {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: "The job " + job.Title() + " could not reach its model",
				Detail: job.Retry.Said(), Key: "retry:" + job.ID})
		}
	}
	return out, nil
}

// Open incidents of the jobs of the profile: each job that keeps failing, with its kind of failure and its last error. Acknowledging one
// stops telling of its failures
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
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The job " + cmp.Or(names[i.Job], i.Job) + " keeps failing",
			Detail: strs.Count(i.Failures, "failure") + " since " + i.First.Local().Format(time.DateTime) + ": " + strs.Line(i.Error), Key: "open:" + id,
			Fix: "Fix its prompt or settings on the Jobs screen, or pause it with /cron pause. /cron ack " + id + " stops telling its failures.",
			Repair: func(ctx context.Context) (string, error) {
				if _, err := c.scheduler.Ack(ctx, cfg, id); err != nil {
					return "", err
				}
				return "Acknowledged incident " + id + ", so its failures are no longer told.", nil
			}})
	}
	return out, nil
}

// Whether the scheduler the setting picks decides when the profile's jobs run: one that is not here, can't decide or stopped leaves them to
// this icebath's own clock, and jobs an outside scheduler never fired were fired here once their grace passed
func (c checks) clock(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	clock, why := c.scheduler.Clock(cfg)
	if why != "" {
		named := cfg.GetString(cronconfig.Scheduler)
		return []doctor.Finding{{Status: doctor.Warn, Text: "The scheduler " + named + " is not scheduling the jobs", Detail: why,
			Fix: "Turn on and start the plugin for " + named + " in /extensions, or set Scheduler to Built in under Jobs in /settings.",
			Key: "absent", Repair: func(context.Context) (string, error) {
				return "icebath's built-in clock schedules the jobs", cfg.Set(cronconfig.Scheduler, cronconfig.Builtin)
			}}}, nil
	}
	var out []doctor.Finding
	// The last look for jobs that could not read them, which the next look tries again
	if p := c.scheduler.Pulse(); p.Fault != "" {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The look for jobs due at " + p.FaultAt.Local().Format(time.DateTime) +
			" failed", Detail: strs.Full(p.Fault), Key: "fault",
			Fix: "Check that cron/jobs.json in the profile's folder is readable. The next check retries automatically."})
	}
	if clock.Inside {
		return out, nil
	}
	if cfg.GetDuration(cronconfig.Misfire) <= 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Runs the scheduler " + clock.Name + " never fires are not fired here",
			Detail: "Late start allowance under Jobs in /settings is off, so missed runs are skipped.", Key: "misfire-off"})
	}
	if missed := c.scheduler.Pulse().Unfired[cfg.Profile()]; missed > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The scheduler " + clock.Name + " let " + strs.Count(missed, "run") +
			" pass the grace unfired, so this icebath fired them late", Key: "unfired",
			Fix: "Check that the service behind " + clock.Name + " is up and knows every job, or pick Built in as Scheduler under Jobs."})
	}
	if driving := c.scheduler.Driving(cfg.Profile()); driving.Clock == clock.Name && driving.Failure == "" {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "The scheduler " + clock.Name + " decides when the jobs run",
			Detail: strs.Count(driving.Fired, "fire") + " since " + driving.Since.Format(time.DateTime)})
	}
	return out, nil
}

// Whether the jobs of the profile read, and the folder they are kept in takes writes
func (c checks) store(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if _, err := c.scheduler.List(cfg); err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Cannot read this profile's scheduled jobs", Detail: doctor.Said(err),
			Fix: "Repair or move aside cron/jobs.json in the profile folder. Jobs cannot run until this is resolved.", Key: "unread"}}, nil
	}
	if err := c.scheduler.Writable(cfg); err != nil {
		dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), "cron")
		return []doctor.Finding{{Status: doctor.Fail, Text: "The scheduled jobs folder is not writable", Detail: doctor.Said(err),
			Fix: "Make " + dir + " writable by the icebath user, or free disk space. Runs cannot be saved until this is resolved.",
			Key: "unwritable"}}, nil
	}
	return nil, nil
}

// What is wrong with each job the profile keeps, as alpha's cron doctor finds it: its last run failed or was not delivered, it fails again
// and again, its next run is long overdue or missing, its script or folder is gone, or its time zone is no zone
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

// What is wrong with one job
func (c checks) judged(cfg *config.Config, job *server.Job) []doctor.Finding {
	name := cmp.Or(job.Name, job.ID)
	key := func(what string) string { return what + ":" + job.ID }
	open := "Open " + name + " in /cron to see its runs."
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
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The last result of " + name + " was not delivered",
			Detail: strs.Line(job.LastDeliveryError), Fix: "Check the delivery destination for " + name + " in /cron.", Key: key("undelivered")})
	}
	if active && job.NoAgent && job.Script == "" {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: name + " is agentless and has no script, so it does nothing",
			Fix: "Give " + name + " a script in /cron, or let it run the agent.", Key: key("empty")})
	}
	if active && job.Script != "" {
		if _, err := c.host.Script(cfg, job.Script, job.Interpreter); err != nil {
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The script for " + name + " can't run", Detail: doctor.Said(err),
				Fix: strs.Full(err.Error()), Key: key("script")})
		}
	}
	if active && job.Workdir != "" {
		if _, err := os.Stat(fsx.ExpandHome(job.Workdir)); errors.Is(err, fs.ErrNotExist) {
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The folder for " + name + " is missing", Detail: job.Workdir,
				Fix: "Choose an existing folder for " + name + " in /cron.", Key: key("workdir")})
		}
	}
	if job.Timezone != "" {
		if _, err := time.LoadLocation(job.Timezone); err != nil {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The time zone for " + name + " is not valid, so it runs in the profile's time zone",
				Detail: job.Timezone, Fix: "Set the time zone for " + name + " to a name such as Europe/Paris in /cron.", Key: key("zone")})
		}
	}
	switch {
	case active && job.NextRunAt.IsZero():
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: name + " is on but has no next run", Key: key("unscheduled"),
			Fix: "Check the schedule for " + name + " in /cron, or pause and resume it."})
	case active && time.Since(job.NextRunAt) > overdue:
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: name + " should have run " + strs.Span(time.Since(job.NextRunAt).Round(time.Minute)) +
			" ago", Key: key("overdue"), Fix: "This profile's schedules are not running. Start icebath server, or keep an icebath window " +
			"open on the profile."})
	}
	return out
}
