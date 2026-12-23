package doctor

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	runnerconfig "github.com/lotekrelay/icebath/v2/internal/runner/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// unreadyFor is how long a running service may remain unready before Doctor flags it.
const unreadyFor = 2 * time.Minute

type checks struct {
	runner *runner.Runner
}

// Register registers Doctor checks for background services, stalled runs, delivery failures, and attempt streaks.
func Register(host *doctor.Doctor, rn *runner.Runner) {
	host.Register(checks{runner: rn})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "runner.services", Title: "Services", Area: doctor.AreaAutomation, Order: 20, Run: c.services},
		{Name: "runner.runs", Title: "Runs", Area: doctor.AreaAutomation, Order: 30, Run: c.runs},
		{Name: "runner.deliveries", Title: "Deliveries", Area: doctor.AreaAutomation, Order: 31, Run: c.deliveries},
		{Name: "runner.attempts", Title: "Attempts", Area: doctor.AreaAutomation, Order: 32, Run: c.attempts},
	}
}

// lookBack limits how far back Doctor checks completed delivery failures and unrecovered interruptions.
const lookBack = 3 * 24 * time.Hour

// failing is the consecutive failure count before Doctor warns on a job or source origin.
const failing = 3

// deliveries reports pending deliveries stuck over an hour and recent failed or unconfirmed deliveries.
func (c checks) deliveries(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	queued, err := c.runner.Deliveries(cfg, "", 500, runner.DeliveryWaiting, runner.DeliveryFailed, runner.DeliveryUnknown)
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	for _, q := range queued {
		title, id := cmp.Or(q.Title, q.Source, "a run"), q.ID
		resend := func(context.Context) (string, error) { return c.runner.Resend(cfg, id) }
		switch {
		case q.State == runner.DeliveryWaiting && time.Since(q.Created) > time.Hour:
			finding := doctor.Finding{Status: doctor.Note, Text: "Delivery for " + title + " to " + q.Address + " has waited " +
				strs.Rounded(time.Since(q.Created)), Detail: strs.Line(cmp.Or(q.Held, q.Err)), Key: "waiting:" + id,
				Fix: "Delivery retries automatically. Check that " + q.Address + " is configured, or discard the result with /runs drop " +
					id + "."}
			out = append(out, finding)
		case time.Since(q.Updated) > lookBack:
		case q.State == runner.DeliveryFailed:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Delivery for " + title + " to " + q.Address + " failed",
				Detail: strs.Line(q.Err), Key: "given:" + id, Repair: resend,
				Fix: "Resolve the delivery error at " + q.Address + ", then send it again with /runs resend " + id + "."})
		case q.State == runner.DeliveryUnknown:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Delivery for " + title + " to " + q.Address + " may not have arrived",
				Detail: strs.Line(q.Err), Key: "unknown:" + id, Repair: resend,
				Fix: "Check whether " + q.Address + " received the result. Send it again with /runs resend " + id + " only if it did " +
					"not, to avoid duplicates."})
		}
	}
	return out, nil
}

// attempts reports origins with consecutive recent failures and unrecovered interrupted runs.
func (c checks) attempts(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	attempts, err := c.runner.Attempts(cfg, runner.Query{Kind: runner.KindRun, Limit: 500})
	if err != nil {
		return nil, err
	}
	type thing struct{ source, origin string }
	streak, ended := map[thing]int{}, map[thing]bool{}
	titles := map[thing]string{}
	var out []doctor.Finding
	for _, a := range attempts {
		key := thing{a.Source, a.Origin}
		titles[key] = cmp.Or(titles[key], a.Title, a.Origin, a.Source)
		cut := a.Status == runner.AttemptInterrupted && a.Halt != runner.HaltAsked && time.Since(a.Claimed) < lookBack
		if cut && !slices.ContainsFunc(attempts, func(b runner.Attempt) bool { return b.Run == a.Run && b.Number > a.Number }) {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: titles[key] + " was interrupted by shutdown and has not resumed",
				Detail: strs.Line(a.Error), Key: "cut:" + a.Run, Fix: "Run it again if the work is still needed."})
		}
		switch {
		case ended[key] || a.Status == runner.AttemptClaimed || a.Status == runner.AttemptRunning || a.Status == runner.AttemptMissed:
		case a.Status == runner.AttemptFailed:
			streak[key]++
		default:
			ended[key] = true
		}
	}
	for key, count := range streak {
		if count >= failing && key.origin != "" {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: titles[key] + " failed its last " + strs.Count(count, "attempt"),
				Key: "failing:" + key.source + ":" + key.origin, Fix: "Review its recent runs with /runs and resolve the error."})
		}
	}
	return out, nil
}

// services checks local and peer icebath services for fatal stops, crash loops, shutdown timeouts, unreadiness, and manual stops.
func (c checks) services(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	standings := c.runner.Services()
	// Restrict profile-scoped connections to services claiming that profile, matching runner RPCs.
	if reaches, scoped := server.Scoped(ctx); scoped {
		standings = runner.Visible(standings, reaches)
	}
	for _, standing := range standings {
		where, pid := "", 0
		if standing.Elsewhere {
			pid = standing.PID
			where = " in a program with an embedded icebath server, process " + strconv.Itoa(pid)
			if standing.Server {
				where = " in a standalone icebath server, process " + strconv.Itoa(pid)
			}
		}
		key, named := standing.Name, standing.Name
		if pid != 0 {
			key += "@" + strconv.Itoa(pid)
			named += " " + strconv.Itoa(pid)
		}
		up := c.repair(standing.Name, runner.VerbUp, pid)
		switch {
		case standing.Gone != "":
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: standing.Title + " has stopped" + where, Detail: standing.Gone,
				Fix: "Resolve the reported error, then start it with /services up " + named + ".", Repair: up, Key: "gone:" + key})
		case standing.Failing >= runner.Crashing:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: standing.Title + " keeps crashing" + where,
				Detail: strs.Count(standing.Failing, "run") + " in a row ended within ten seconds. Last error: " + standing.Last.Cause,
				Fix:    "Check the icebath log, resolve the error, then restart it with /services restart " + named + ".",
				Repair: c.repair(standing.Name, runner.VerbRestart, pid), Key: "dying:" + key})
		case standing.Late:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: standing.Title + " exceeded its shutdown timeout" + where,
				Detail: "Stopping for " + strs.Rounded(time.Since(standing.Since)),
				Fix:    "Shutdown is still pending. Restart icebath if it remains stuck.", Key: "late:" + key})
		case standing.Up && !standing.Stopping && !standing.Ready && time.Since(standing.Since) > unreadyFor:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: standing.Title + " is not ready" + where,
				Detail: cmp.Or(standing.Unready, "No reason reported."), Fix: "Resolve the reported issue so the service can become ready.",
				Key: "unready:" + key})
		case standing.Held:
			out = append(out, doctor.Finding{Status: doctor.Note, Text: standing.Title + " was stopped manually" + where,
				Fix: "Start it with /services up " + named + " when needed.", Repair: up, Key: "held:" + key})
		}
	}
	return out, nil
}

// repair returns a repair callback that executes verb on service name in process pid.
func (c checks) repair(name, verb string, pid int) func(ctx context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		if _, scoped := server.Scoped(ctx); scoped {
			return "", errors.New(runner.HostOnly)
		}
		return c.runner.Control(name, verb, pid)
	}
}

// runs flags active runs exceeding four times the profile idle limit.
func (c checks) runs(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	idle := cfg.GetDuration(runnerconfig.Idle)
	for _, record := range c.runner.Live(cfg.Profile()) {
		if idle > 0 && record.State == runner.Running && time.Since(record.Started) > 4*idle {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: cmp.Or(record.Title, record.Source) + " has run for " +
				strs.Span(time.Since(record.Started).Round(time.Minute)), Key: "long:" + record.ID,
				Fix: "Look at what it does with /runs, or stop it with /runs stop " + record.ID + "."})
		}
	}
	return out, nil
}
