package status

import (
	"cmp"
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	runnerconfig "github.com/nickheyer/icebath/v2/internal/runner/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Runs that ended the full report lists
const listed = 8

type report struct {
	runner *runner.Runner
}

func Register(host *status.Status, rn *runner.Runner) {
	host.Register(report{runner: rn})
}

// The runs nobody types into of the profile and the services of this icebath: how many runs go on and how many failed of late, and
// whether every service is well, in the brief report; who runs the profile's schedules, its limit, each run going on and the last that
// ended, each service of this icebath and of every other icebath of this computer in the full one
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	profile := ask.Config.Profile()
	live, recent := r.runner.Live(profile), r.runner.Recent(profile)
	failed := 0
	for _, record := range recent {
		if record.State == runner.Failed && time.Since(record.Ended) < 24*time.Hour {
			failed++
		}
	}
	runs := status.Row{Label: "Runs", Value: strs.Agreeing(len(live), "run", "goes on", "go on") + " now", Mark: status.Plain}
	if len(live) == 0 {
		runs.Value = "None going on"
	}
	if failed > 0 {
		runs.Value += ", " + strs.Agreeing(failed, "run", "failed", "failed") + " in the last day"
		runs.Mark = status.Warn
	}
	schedules := status.Row{Label: "Schedules", Value: "Run by this icebath", Mark: status.Good}
	switch {
	case r.runner.Claimed(profile):
	case r.runner.Served(profile):
		schedules.Value = "Run by another icebath of this computer"
	default:
		schedules.Value, schedules.Mark = "Not running", status.Warn
		schedules.Notes = []string{"No icebath runs the scheduled jobs, loops and webhooks of " + profile + " now. Open icebath on it, or start " +
			"icebath server."}
	}
	var here, others []runner.Standing
	for _, standing := range r.runner.Services() {
		if standing.Elsewhere {
			others = append(others, standing)
			continue
		}
		here = append(here, standing)
	}
	services := status.Row{Label: "Services", Value: strs.Count(len(here), "service") + " here, all well", Mark: status.Good}
	unwell := 0
	for _, standing := range here {
		if standing.Unwell() != "" {
			unwell++
		}
	}
	switch {
	case len(here) == 0:
		services.Value, services.Mark = "None run in this icebath", status.Off
	case unwell > 0:
		services.Value, services.Mark = strs.Number(float64(unwell))+" of "+strs.Count(len(here), "service")+" not well", status.Bad
	}
	if ask.Depth == status.Brief {
		rows := []status.Row{runs, services}
		if schedules.Mark == status.Warn {
			rows = append(rows, schedules)
		}
		return []status.Section{{Name: status.Automation, Rows: rows}}
	}
	for _, standing := range here {
		services.Rows = append(services.Rows, serviceRow(standing))
	}
	// The services of the other icebaths of this computer, each icebath a row of its own
	var elsewhere []status.Row
	for _, standing := range others {
		label := "Services of a window, process " + strconv.Itoa(standing.PID)
		if standing.Server {
			label = "Services of icebath server, process " + strconv.Itoa(standing.PID)
		}
		if len(elsewhere) == 0 || elsewhere[len(elsewhere)-1].Label != label {
			elsewhere = append(elsewhere, status.Row{Label: label, Value: "Kept by another icebath of this computer"})
		}
		elsewhere[len(elsewhere)-1].Rows = append(elsewhere[len(elsewhere)-1].Rows, serviceRow(standing))
	}
	titles := map[string]string{}
	for _, source := range r.runner.Sources() {
		titles[source.Name] = source.Title
	}
	parallel := status.Row{Label: "At once", Value: "No limit"}
	if most := ask.Config.GetInt(runnerconfig.MaxParallel); most > 0 {
		parallel.Value = "Up to " + strs.Count(most, "run")
	}
	for _, record := range live {
		row := status.Row{Label: title(record, titles), Value: "Running for " + strs.Rounded(time.Since(record.Started)), Mark: status.Good}
		switch record.State {
		case runner.Waiting:
			row.Value, row.Mark = "Waiting for a free place", status.Plain
		case runner.Left:
			row.Value, row.Mark = "Cut off, waiting to be taken up", status.Warn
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
			row.Value, row.Mark = "Cut off"+ended, status.Warn
			if record.Reply.Failure != "" {
				row.Notes = []string{strs.Full(record.Reply.Failure)}
			}
		}
		if record.Attempt > 1 {
			row.Notes = append(row.Notes, "Taken up again after icebath stopped, as its "+strs.Ordinal(record.Attempt)+" attempt.")
		}
		for _, sending := range record.Sent {
			switch {
			case sending.Delivered:
			case sending.Unknown:
				row.Mark = status.Warn
				row.Notes = append(row.Notes, "Whether it reached "+sending.Address+" is not known. "+strs.Full(sending.Err))
			case sending.Held != "":
				row.Notes = append(row.Notes, "Waiting to be delivered to "+sending.Address+". "+strs.Full(sending.Held))
			case !sending.Next.IsZero():
				row.Mark = status.Warn
				row.Notes = append(row.Notes, "Not delivered to "+sending.Address+" yet, tried again at "+
					sending.Next.Local().Format(time.TimeOnly)+". "+strs.Full(sending.Err))
			default:
				row.Mark = status.Warn
				row.Notes = append(row.Notes, "Not delivered to "+sending.Address+". "+strs.Full(sending.Err))
			}
		}
		runs.Rows = append(runs.Rows, row)
	}
	rows := append([]status.Row{schedules, runs, r.results(ask.Config), parallel, services}, elsewhere...)
	return []status.Section{{Name: status.Automation, Rows: rows}}
}

// The results of the profile's runs as its queue keeps them: how many wait to be delivered, and how many of the last day were given up or
// may not have arrived
func (r report) results(cfg *config.Config) status.Row {
	row := status.Row{Label: "Results", Value: "None waiting to be delivered", Mark: status.Good}
	queued, err := r.runner.Deliveries(cfg, "", 500, runner.DeliveryWaiting, runner.DeliverySending, runner.DeliveryFailed,
		runner.DeliveryUnknown)
	if err != nil {
		row.Value, row.Mark, row.Notes = "Can't be read", status.Bad, []string{strs.Full(err.Error())}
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
		row.Value = strs.Agreeing(waiting, "result", "waits", "wait") + " to be delivered"
	}
	if given > 0 {
		row.Value += ", " + strs.Number(float64(given)) + " given up in the last day"
		row.Mark = status.Warn
	}
	if unknown > 0 {
		row.Value += ", " + strs.Agreeing(unknown, "result", "may not have arrived", "may not have arrived")
		row.Mark = status.Warn
	}
	return row
}

// A service as the report says it: how it stands, why it is not well, how its last run ended, its starts and the profiles it works for
func serviceRow(standing runner.Standing) status.Row {
	row := status.Row{Label: standing.Title, Value: standing.Said(), Mark: status.Good}
	switch {
	case standing.Gone != "" || standing.Failing >= 3 || standing.Late:
		row.Mark = status.Bad
	case standing.Held || !standing.Wanted:
		row.Mark = status.Off
	case standing.Unwell() != "":
		row.Mark = status.Warn
	}
	if why := standing.Unwell(); why != "" {
		row.Notes = append(row.Notes, why)
	}
	if standing.Last.Died() && !strings.Contains(standing.Unwell(), standing.Last.Cause) {
		row.Notes = append(row.Notes, "Its last run ended "+strs.Rounded(time.Since(standing.Last.At))+" ago after "+
			strs.Rounded(standing.Last.Ran)+": "+standing.Last.Cause)
	}
	if standing.Starts > 1 {
		row.Notes = append(row.Notes, "Started "+strs.Count(standing.Starts, "time")+", "+strs.Agreeing(standing.Deaths, "run", "died", "died")+".")
	}
	if len(standing.Profiles) > 0 {
		row.Notes = append(row.Notes, "Works for "+strs.And(standing.Profiles)+".")
	}
	return row
}

// What a person calls the run: its title, else what started it
func title(record runner.Record, titles map[string]string) string {
	return cmp.Or(record.Title, titles[record.Source], record.Source)
}
