package status

import (
	"cmp"
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	runnerconfig "github.com/lotekrelay/icebath/v2/internal/runner/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// listed caps the number of recent completed runs shown in the full status report.
const listed = 8

type report struct {
	runner *runner.Runner
}

func Register(host *status.Status, rn *runner.Runner) status.Registrant {
	told := report{runner: rn}
	host.Register(told)
	return told
}

// Sections builds the Automation status section summarizing active/failed runs, schedule ownership, services, and pending deliveries.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	profile := ask.Config.Profile()
	live, recent := r.runner.Live(profile), r.runner.Recent(profile)
	failed := 0
	for _, record := range recent {
		if record.State == runner.Failed && time.Since(record.Ended) < 24*time.Hour {
			failed++
		}
	}
	runs := status.Row{Label: "Runs", Value: strs.Agreeing(len(live), "run", "is active", "are active") + " now", Mark: status.Plain}
	if len(live) == 0 {
		runs.Value = "None active"
	}
	if failed > 0 {
		runs.Value += ", " + strs.Agreeing(failed, "run", "failed", "failed") + " in the last day"
		runs.Mark = status.Warn
	}
	schedules := status.Row{Label: "Schedules", Value: "Owned by this process", Mark: status.Good}
	switch blocked := r.runner.Blocked(profile); {
	case r.runner.Claimed(profile):
	case blocked != "":
		schedules.Value, schedules.Mark, schedules.Notes = "Cannot run in this process", status.Bad, []string{blocked}
	case r.runner.Served(profile):
		// The holder may run in a container or on another host sharing the folder, or the lock may only be unreadable here.
		schedules.Value = "Owned by another icebath process"
		if pid, ok := r.runner.Owner(profile); ok {
			schedules.Value = "Owned by icebath process " + strconv.Itoa(pid) + " on this machine"
		}
	default:
		schedules.Value, schedules.Mark = "Not running", status.Warn
		schedules.Notes = []string{"The " + profile + " profile's scheduled jobs, loops and webhooks are not running. Start icebath, " +
			"which runs the schedules of every profile, or switch an embedded icebath server to the profile."}
	}
	standings := r.runner.Services()
	// Restrict profile-scoped connections to services claiming that profile, matching runner RPCs.
	if reaches, scoped := server.Scoped(ctx); scoped {
		standings = runner.Visible(standings, reaches)
	}
	var here, others []runner.Standing
	for _, standing := range standings {
		if standing.Elsewhere {
			others = append(others, standing)
			continue
		}
		here = append(here, standing)
	}
	services := status.Row{Label: "Services", Value: strs.Count(len(here), "service") + " here, all healthy", Mark: status.Good}
	unwell := 0
	for _, standing := range here {
		if standing.Unwell() != "" {
			unwell++
		}
	}
	switch {
	case len(here) == 0:
		services.Value, services.Mark = "None running in this process", status.Off
	case unwell > 0:
		services.Value, services.Mark = strs.Number(float64(unwell))+" of "+strs.Count(len(here), "service")+" unhealthy", status.Bad
	}
	if ask.Depth == status.Brief {
		rows := []status.Row{runs, services}
		if schedules.Mark == status.Warn || schedules.Mark == status.Bad {
			rows = append(rows, schedules)
		}
		return []status.Section{{Name: status.Automation, Rows: rows}}
	}
	for _, standing := range here {
		services.Rows = append(services.Rows, serviceRow(standing))
	}
	// Group services from other icebath processes into one row per process.
	var elsewhere []status.Row
	for _, standing := range others {
		label := "Embedded server services, process " + strconv.Itoa(standing.PID)
		if standing.Server {
			label = "Standalone server services, process " + strconv.Itoa(standing.PID)
		}
		if len(elsewhere) == 0 || elsewhere[len(elsewhere)-1].Label != label {
			elsewhere = append(elsewhere, status.Row{Label: label, Value: "Managed by another icebath process on this machine"})
		}
		elsewhere[len(elsewhere)-1].Rows = append(elsewhere[len(elsewhere)-1].Rows, serviceRow(standing))
	}
	titles := map[string]string{}
	for _, source := range r.runner.Sources() {
		titles[source.Name] = source.Title
	}
	parallel := status.Row{Label: "At once"}
	if most := ask.Config.GetInt(runnerconfig.MaxParallel); most > 0 {
		parallel.Value = strs.Count(most, "run")
	}
	for _, record := range live {
		row := status.Row{Label: title(record, titles), Value: "Running for " + strs.Rounded(time.Since(record.Started)), Mark: status.Good}
		switch record.State {
		case runner.Waiting:
			row.Value, row.Mark = "Waiting for a slot", status.Plain
		case runner.Left:
			row.Value, row.Mark = "Interrupted, awaiting recovery", status.Warn
		}
		runs.Rows = append(runs.Rows, row)
	}
	for _, record := range recent[:min(listed, len(recent))] {
		ended := " " + strs.Rounded(time.Since(record.Ended)) + " ago"
		row := status.Row{Label: title(record, titles), Value: "Done" + ended, Mark: status.Good}
		switch record.State {
		case runner.Failed:
			row.Value, row.Mark = "Failed"+ended, status.Bad
			if record.Reply.Failure != "" {
				row.Notes = []string{strs.Full(record.Reply.Failure)}
			}
		case runner.Stopped:
			row.Value, row.Mark = "Stopped"+ended, status.Plain
			if record.Reply.Failure != "" {
				row.Notes = []string{strs.Full(record.Reply.Failure)}
			}
		case runner.Interrupted:
			row.Value, row.Mark = "Interrupted"+ended, status.Warn
			if record.Reply.Failure != "" {
				row.Notes = []string{strs.Full(record.Reply.Failure)}
			}
		}
		if record.Attempt > 1 {
			row.Notes = append(row.Notes, "Recovered after icebath stopped ("+strs.Ordinal(record.Attempt)+" attempt).")
		}
		for _, sending := range record.Sent {
			switch {
			case sending.Delivered:
			case sending.Unknown:
				row.Mark = status.Warn
				row.Notes = append(row.Notes, "Delivery to "+sending.Address+" is unconfirmed. "+strs.Full(sending.Err))
			case sending.Held != "":
				row.Notes = append(row.Notes, "Waiting to deliver to "+sending.Address+". "+strs.Full(sending.Held))
			case !sending.Next.IsZero():
				row.Mark = status.Warn
				row.Notes = append(row.Notes, "Delivery to "+sending.Address+" pending retry at "+
					sending.Next.Local().Format(time.TimeOnly)+". "+strs.Full(sending.Err))
			default:
				row.Mark = status.Warn
				row.Notes = append(row.Notes, "Delivery to "+sending.Address+" failed. "+strs.Full(sending.Err))
			}
		}
		runs.Rows = append(runs.Rows, row)
	}
	rows := append([]status.Row{schedules, runs, r.results(ask.Config), parallel, services}, elsewhere...)
	return []status.Section{{Name: status.Automation, Rows: rows}}
}

// results summarizes pending, failed, and unconfirmed deliveries for cfg.
func (r report) results(cfg *config.Config) status.Row {
	row := status.Row{Label: "Results", Value: "No pending deliveries", Mark: status.Good}
	queued, err := r.runner.Deliveries(cfg, "", 500, runner.DeliveryWaiting, runner.DeliverySending, runner.DeliveryFailed,
		runner.DeliveryUnknown)
	if err != nil {
		row.Value, row.Mark, row.Notes = "Unavailable", status.Bad, []string{strs.Full(err.Error())}
		return row
	}
	waiting, given, unknown := 0, 0, 0
	for _, q := range queued {
		switch {
		case q.State == runner.DeliveryWaiting || q.State == runner.DeliverySending:
			waiting++
		case time.Since(q.Updated) > 24*time.Hour:
		case q.State == runner.DeliveryFailed:
			given++
		case q.State == runner.DeliveryUnknown:
			unknown++
		}
	}
	if waiting > 0 {
		row.Value = strs.Count(waiting, "delivery") + " pending"
	}
	if given > 0 {
		row.Value += ", " + strs.Number(float64(given)) + " failed in the last day"
		row.Mark = status.Warn
	}
	if unknown > 0 {
		row.Value += ", " + strs.Count(unknown, "delivery") + " unconfirmed"
		row.Mark = status.Warn
	}
	return row
}

// serviceRow formats a single service status row with health, last exit, start count, and managed profiles.
func serviceRow(standing runner.Standing) status.Row {
	row := status.Row{Label: standing.Title, Value: standing.Said(), Mark: status.Good}
	switch standing.Health() {
	case runner.HealthFailed:
		row.Mark = status.Bad
	case runner.HealthStopped:
		row.Mark = status.Off
	case runner.HealthUnwell:
		row.Mark = status.Warn
	}
	if why := standing.Unwell(); why != "" {
		row.Notes = append(row.Notes, why)
	}
	if standing.Last.Died() && !strings.Contains(standing.Unwell(), standing.Last.Cause) {
		row.Notes = append(row.Notes, "Last run ended "+strs.Rounded(time.Since(standing.Last.At))+" ago after "+
			strs.Rounded(standing.Last.Ran)+": "+standing.Last.Cause)
	}
	if standing.Starts > 1 {
		row.Notes = append(row.Notes, "Started "+strs.Count(standing.Starts, "time")+", "+strs.Count(standing.Deaths, "crash")+".")
	}
	if len(standing.Profiles) > 0 {
		row.Notes = append(row.Notes, "Profiles: "+strs.And(standing.Profiles)+".")
	}
	return row
}

// title returns the display label for record.
func title(record runner.Record, titles map[string]string) string {
	return cmp.Or(record.Title, titles[record.Source], record.Source)
}
