package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/runner"
	cronv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
	runnerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/runner/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// incidentWords formats a single-line summary of an incident, including acknowledgement instructions when open.
func incidentWords(i *cronv1.Incident) string {
	said := "Incident " + plain(i.GetId()) + " (" + plain(i.GetState()) + "): " + strings.ReplaceAll(plain(i.GetKind()), "_", " ") + ", " +
		strs.Count(int(i.GetFailures()), "failure") + " since " + strs.Relative(i.GetFirst().AsTime()) + "."
	if i.GetState() == "detected" || i.GetState() == "alerted" {
		said += " Acknowledge it to silence failure alerts."
	}
	return said
}

// incidentsRead pairs a job's incidents with its failed ledger attempts.
type incidentsRead struct {
	incidents *cronv1.IncidentsResponse
	failed    []*runnerv1.Attempt
}

// incidents fetches a job's incidents and failed ledger runs, allowing the user to acknowledge an open incident.
func (j *jobs) incidents(job *cronv1.Job) tea.Cmd {
	j.hub.Busy("Loading incidents for " + plain(job.GetTitle()) + "...")
	return tui.Call(j.hub, func() (incidentsRead, error) {
		listed, err := j.service.Incidents(j.kit.Env.Ctx, &cronv1.IncidentsRequest{Profile: j.profile, Job: job.GetId()})
		if err != nil {
			return incidentsRead{}, err
		}
		// Omit ledger counts if the ledger query fails.
		return incidentsRead{incidents: listed, failed: j.failedRuns(job)}, nil
	}, func(read incidentsRead) tea.Cmd {
		j.hub.Quiet()
		found := read.incidents.GetIncidents()
		if len(found) == 0 {
			return j.hub.Done("No incidents for " + job.GetTitle() + ".")
		}
		var notes []string
		if n := len(read.failed); n > 0 {
			notes = []string{"Ledger contains " + strs.Count(n, "failed run") + " (latest: " + strs.Relative(read.failed[0].GetClaimed().AsTime()) + ")."}
		}
		return j.kit.PickFrom(j.hub, plain(job.GetTitle())+" incidents", notes, "Acknowledge", incidentChoices(found), "",
			func(choice tui.Choice) tea.Cmd {
				for _, incident := range found {
					if incident.GetId() == choice.ID {
						return j.ack(incident)
					}
				}
				return nil
			})
	})
}

// incidentChoices builds sanitized picker choices for job incidents.
func incidentChoices(found []*cronv1.Incident) []tui.Choice {
	choices := make([]tui.Choice, len(found))
	for i, incident := range found {
		choices[i] = tui.Choice{ID: incident.GetId(), Title: plain(incident.GetId()) + " · " + plain(incident.GetState()),
			Detail: strs.Count(int(incident.GetFailures()), "failure") + ", last " + strs.Relative(incident.GetLast().AsTime()) + ": " +
				plain(incident.GetError())}
	}
	return choices
}

// failedPage is the page size used when querying failed run attempts from the ledger.
const failedPage = 500

// failedRuns fetches all failed run attempts for job from the ledger, returning nil if unreadable.
func (j *jobs) failedRuns(job *cronv1.Job) []*runnerv1.Attempt {
	var failed []*runnerv1.Attempt
	for {
		page, err := j.runners.Attempts(j.kit.Env.Ctx, &runnerv1.AttemptsRequest{Profile: j.profile, Origin: job.GetId(),
			Kind: runner.KindRun, Status: runner.AttemptFailed, Limit: failedPage, Offset: int32(len(failed))})
		if err != nil {
			return nil
		}
		failed = append(failed, page.GetAttempts()...)
		if len(page.GetAttempts()) < failedPage {
			return failed
		}
	}
}

// acking returns the confirmation prompt for acknowledging an incident.
func acking(incident *cronv1.Incident) cards.Question {
	return cards.Question{Text: "Acknowledge incident " + plain(incident.GetId()) + "? Failures with this error will no longer trigger alerts; " +
		"new errors will open a new incident.", Verb: "Acknowledge"}
}

// ack prompts for confirmation and acknowledges an open incident, or reports its status if already closed.
func (j *jobs) ack(incident *cronv1.Incident) tea.Cmd {
	if incident == nil {
		return nil
	}
	if incident.GetState() != "detected" && incident.GetState() != "alerted" {
		return j.hub.Done("Incident " + incident.GetId() + " is already " + incident.GetState() + ".")
	}
	j.list.Confirm(acking(incident), func() tea.Cmd {
		j.hub.Busy("Acknowledging...")
		return tui.Call(j.hub, func() (*cronv1.AckResponse, error) {
			return j.service.Ack(j.kit.Env.Ctx, &cronv1.AckRequest{Profile: j.profile, Id: incident.GetId()})
		}, func(response *cronv1.AckResponse) tea.Cmd {
			return tea.Batch(j.hub.Done(response.GetSaid()), j.load(nil))
		})
	})
	return nil
}
