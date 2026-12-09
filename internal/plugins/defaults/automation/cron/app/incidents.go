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

// incidentWords describes an incident in a sentence: its ID, its state, its kind of failure and how many failures since when, plus how to
// stop the failure reports while it is open. The stored words read safe to draw
func incidentWords(i *cronv1.Incident) string {
	said := "Incident " + plain(i.GetId()) + ", " + plain(i.GetState()) + ": " + strings.ReplaceAll(plain(i.GetKind()), "_", " ") + ", " +
		strs.Count(int(i.GetFailures()), "failure") + " since " + strs.Relative(i.GetFirst().AsTime()) + "."
	if i.GetState() == "detected" || i.GetState() == "alerted" {
		said += " Acknowledge it to stop failure reports."
	}
	return said
}

// incidentsRead is a job's incidents with its failed attempts from the runner's ledger
type incidentsRead struct {
	incidents *cronv1.IncidentsResponse
	failed    []*runnerv1.Attempt
}

// incidents lists a job's incidents on a page, newest activity first, each with its last error, above the runner's ledger entries for its
// failed attempts. Picking an open incident acknowledges it
func (j *jobs) incidents(job *cronv1.Job) tea.Cmd {
	j.hub.Busy("Reading incidents for " + plain(job.GetTitle()) + "...")
	return tui.Call(j.hub, func() (incidentsRead, error) {
		listed, err := j.service.Incidents(j.kit.Env.Ctx, &cronv1.IncidentsRequest{Profile: j.profile, Job: job.GetId()})
		if err != nil {
			return incidentsRead{}, err
		}
		// When the ledger can't be read, the incidents show without the ledger note
		return incidentsRead{incidents: listed, failed: j.failedRuns(job)}, nil
	}, func(read incidentsRead) tea.Cmd {
		j.hub.Quiet()
		found := read.incidents.GetIncidents()
		if len(found) == 0 {
			return j.hub.Done(job.GetTitle() + " has no incidents.")
		}
		var notes []string
		if n := len(read.failed); n > 0 {
			notes = []string{"The ledger has " + strs.Count(n, "failed run") + ". Newest: " + strs.Relative(read.failed[0].GetClaimed().AsTime()) + "."}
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

// incidentChoices returns a choice for each incident: its ID and state, and as the detail how many failures it counts, when the last came
// and its last error on one line. The incident's stored words and the error the run left read safe to draw
func incidentChoices(found []*cronv1.Incident) []tui.Choice {
	choices := make([]tui.Choice, len(found))
	for i, incident := range found {
		choices[i] = tui.Choice{ID: incident.GetId(), Title: plain(incident.GetId()) + " · " + plain(incident.GetState()),
			Detail: strs.Count(int(incident.GetFailures()), "failure") + ", last " + strs.Relative(incident.GetLast().AsTime()) + ": " +
				plain(incident.GetError())}
	}
	return choices
}

// failedPage is the number of failed run attempts that one ledger read returns
const failedPage = 500

// failedRuns reads every failed run attempt for the job from the runner's ledger, newest first, one page at a time. It returns nil when the
// ledger can't be read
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

// acking is the question asked along the bottom of the list before an incident is acknowledged
func acking(incident *cronv1.Incident) cards.Question {
	return cards.Question{Text: "Acknowledge incident " + plain(incident.GetId()) + "? Failures with the same error are no longer reported. " +
		"A failure with another error opens a new incident.", Verb: "Acknowledge"}
}

// ack acknowledges an open incident after the question, so its failures are no longer reported. For an incident that is not open, it shows
// the state instead
func (j *jobs) ack(incident *cronv1.Incident) tea.Cmd {
	if incident == nil {
		return nil
	}
	if incident.GetState() != "detected" && incident.GetState() != "alerted" {
		return j.hub.Done("Incident " + incident.GetId() + " is " + incident.GetState() + " already.")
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
