package doctor

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/runner"
	runnerconfig "github.com/nickheyer/icebath/v2/internal/runner/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Runs in a row a service may die young before it counts as one that keeps dying
const dying = 3

// How long a service may be up and not ready before it counts as stuck
const unreadyFor = 2 * time.Minute

type checks struct {
	runner *runner.Runner
}

// Registers the checks of the runs nobody types into and of the services that keep icebath going: results given up on, runs going on far
// past the time they may take, and services that keep dying, stay down, did not stop or are not ready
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

// How far back the checks of the ledger look
const lookBack = 3 * 24 * time.Hour

// Attempts in a row of one thing that failed before it counts as one that keeps failing
const failing = 3

// Results of the last days given up on at a place or of unknown arrival, each sent again by its repair, and results waiting to be delivered
// for more than an hour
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
			finding := doctor.Finding{Status: doctor.Note, Text: "A result of " + title + " has waited " + strs.Rounded(time.Since(q.Created)) +
				" to be delivered to " + q.Address, Detail: strs.Line(cmp.Or(q.Held, q.Err)), Key: "waiting:" + id,
				Fix: "It is tried again on its own. Check that " + q.Address + " is set up, or drop it in /runs."}
			out = append(out, finding)
		case time.Since(q.Updated) > lookBack:
		case q.State == runner.DeliveryFailed:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "A result of " + title + " was given up at " + q.Address,
				Detail: strs.Line(q.Err), Key: "given:" + id, Repair: resend,
				Fix: "Put right what kept " + q.Address + " from taking it, then send it again in /runs."})
		case q.State == runner.DeliveryUnknown:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "A result of " + title + " may not have reached " + q.Address,
				Detail: strs.Line(q.Err), Key: "unknown:" + id, Repair: resend,
				Fix: "Look whether " + q.Address + " has it. Send it again in /runs only if it does not, as the place may get it twice."})
		}
	}
	return out, nil
}

// Runs of one job or other origin whose last attempts all failed, and runs of the last days cut off as an icebath ended and not taken up,
// but for those a stop was asked of, which nobody wants run again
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
			out = append(out, doctor.Finding{Status: doctor.Note, Text: titles[key] + " was cut off as an icebath ended and not taken up",
				Detail: strs.Line(a.Error), Key: "cut:" + a.Run, Fix: "Run it again if its work is still wanted."})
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
				Key: "failing:" + key.source + ":" + key.origin, Fix: "Open its runs in /runs to read why, and put that right."})
		}
	}
	return out, nil
}

// The services of this icebath and of the other icebaths of this computer: one that stays down for good, keeps dying, went past its time
// to stop or is not ready for long is wrong, and one a person took down is a fact worth knowing; each that icebath can start is started
// by its repair
func (c checks) services(context.Context, *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, standing := range c.runner.Services() {
		where, pid := "", 0
		if standing.Elsewhere {
			pid = standing.PID
			where = " in the window of process " + strconv.Itoa(pid)
			if standing.Server {
				where = " in icebath server, process " + strconv.Itoa(pid)
			}
		}
		key := standing.Name
		if pid != 0 {
			key += "@" + strconv.Itoa(pid)
		}
		up := c.repair(standing.Name, runner.VerbUp, pid)
		switch {
		case standing.Gone != "":
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: standing.Title + " stays down" + where, Detail: standing.Gone,
				Fix: "Put right what it says, then bring it up in /services.", Repair: up, Key: "gone:" + key})
		case standing.Failing >= dying:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: standing.Title + " keeps dying" + where,
				Detail: strs.Count(standing.Failing, "run") + " in a row ended within ten seconds, the last: " + standing.Last.Cause,
				Fix:    "Read why in the log of icebath, put it right, then start it again in /services.",
				Repair: c.repair(standing.Name, runner.VerbRestart, pid), Key: "dying:" + key})
		case standing.Late:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: standing.Title + " did not stop within its time" + where,
				Detail: "Stopping for " + strs.Rounded(time.Since(standing.Since)),
				Fix:    "It is left to end. If it stays so, stop icebath and start it again.", Key: "late:" + key})
		case standing.Up && !standing.Stopping && !standing.Ready && time.Since(standing.Since) > unreadyFor:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: standing.Title + " is not ready" + where,
				Detail: cmp.Or(standing.Unready, "It says nothing of why."), Fix: "Put right what it says; it is ready once it is.",
				Key: "unready:" + key})
		case standing.Held:
			out = append(out, doctor.Finding{Status: doctor.Note, Text: standing.Title + " is down, as a person took it down" + where,
				Fix: "Bring it up in /services when you want it back.", Repair: up, Key: "held:" + key})
		}
	}
	return out, nil
}

// Repair that asks the service the verb, answering what was done
func (c checks) repair(name, verb string, pid int) func(ctx context.Context) (string, error) {
	return func(context.Context) (string, error) {
		return c.runner.Control(name, verb, pid)
	}
}

// Runs that went on without progress past the idle limit; what their results came to is the check of the deliveries
func (c checks) runs(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	idle := cfg.GetDuration(runnerconfig.Idle)
	for _, record := range c.runner.Live(cfg.Profile()) {
		if idle > 0 && record.State == runner.Running && time.Since(record.Started) > 4*idle {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: cmp.Or(record.Title, record.Source) + " has run for " +
				strs.Span(time.Since(record.Started).Round(time.Minute)), Key: "long:" + record.ID,
				Fix: "Open it in /runs to see what it does, or stop it there."})
		}
	}
	return out, nil
}
