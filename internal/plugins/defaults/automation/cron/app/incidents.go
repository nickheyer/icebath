package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	cronv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
	runnerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/runner/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// What an incident is, in a sentence: its id, how it stands, its kind of failure, how many failures since when, and what stops telling it
func incidentWords(i *cronv1.Incident) string {
	said := "Incident " + i.GetId() + ", " + i.GetState() + ": " + strings.ReplaceAll(i.GetKind(), "_", " ") + ", " +
		strs.Count(int(i.GetFailures()), "failure") + " since " + render.Relative(i.GetFirst().AsTime()) + "."
	if i.GetState() == "detected" || i.GetState() == "alerted" {
		said += " Acknowledge it to stop telling its failures."
	}
	return said
}

// The incidents of a job and its failed attempts as the ledger keeps them
type incidentsRead struct {
	incidents *cronv1.IncidentsResponse
	failed    []*runnerv1.Attempt
}

// incidents lists a job's incidents on a page, newest activity first, each with its last error, above the runner's ledger entries for its
// failed attempts. Picking an open incident acknowledges it
func (j *jobs) incidents(job *cronv1.Job) tea.Cmd {
	j.hub.Busy("Reading incidents for " + job.GetTitle() + "...")
	return tui.Call(j.hub, func() (incidentsRead, error) {
		listed, err := j.service.Incidents(j.kit.Env.Ctx, &cronv1.IncidentsRequest{Profile: j.profile, Job: job.GetId()})
		if err != nil {
			return incidentsRead{}, err
		}
		read := incidentsRead{incidents: listed}
		// The ledger that can't be read leaves the incidents as they are
		if attempts, err := j.runners.Attempts(j.kit.Env.Ctx, &runnerv1.AttemptsRequest{Profile: j.profile, Origin: job.GetId(), Kind: "run",
			Limit: 500}); err == nil {
			for _, a := range attempts.GetAttempts() {
				if a.GetStatus() == "failed" {
					read.failed = append(read.failed, a)
				}
			}
		}
		return read, nil
	}, func(read incidentsRead) tea.Cmd {
		j.hub.Quiet()
		found := read.incidents.GetIncidents()
		if len(found) == 0 {
			return j.hub.Done(job.GetTitle() + " has no incidents.")
		}
		var notes []string
		if n := len(read.failed); n > 0 {
			notes = []string{"The ledger has " + strs.Count(n, "failed run") + ". Newest: " + render.Relative(read.failed[0].GetClaimed().AsTime()) + "."}
		}
		choices := make([]tui.Choice, len(found))
		for i, incident := range found {
			choices[i] = tui.Choice{ID: incident.GetId(), Title: incident.GetId() + " · " + incident.GetState(),
				Detail: strs.Count(int(incident.GetFailures()), "failure") + ", last " + render.Relative(incident.GetLast().AsTime()) + ": " +
					strs.Line(incident.GetError())}
		}
		return j.kit.PickFrom(j.hub, job.GetTitle()+" incidents", notes, "Acknowledge", choices, "", func(choice tui.Choice) tea.Cmd {
			for _, incident := range found {
				if incident.GetId() == choice.ID {
					return j.ack(incident)
				}
			}
			return nil
		})
	})
}

// Acknowledges an open incident after the question, so its failures are no longer told. One closed already is said to be
func (j *jobs) ack(incident *cronv1.Incident) tea.Cmd {
	if incident == nil {
		return nil
	}
	if incident.GetState() != "detected" && incident.GetState() != "alerted" {
		return j.hub.Done("Incident " + incident.GetId() + " is " + incident.GetState() + " already.")
	}
	j.list.Confirm(cards.Question{Text: "Acknowledge incident " + incident.GetId() + "? Failures with the same error are no longer reported. A failure with " +
		"another error opens a new incident.", Verb: "Acknowledge"}, func() tea.Cmd {
		j.hub.Busy("Acknowledging...")
		return tui.Call(j.hub, func() (*cronv1.AckResponse, error) {
			return j.service.Ack(j.kit.Env.Ctx, &cronv1.AckRequest{Profile: j.profile, Id: incident.GetId()})
		}, func(response *cronv1.AckResponse) tea.Cmd {
			return tea.Batch(j.hub.Done(response.GetSaid()), j.load(nil))
		})
	})
	return nil
}
