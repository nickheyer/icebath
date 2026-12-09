package app

import (
	"cmp"
	"fmt"
	"strconv"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	cronv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
	runnerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/runner/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// attemptsPage is the number of attempts that one attempts list page reads
const attemptsPage = 200

// olderAttempts is the choice ID that reads the next attempts list page
const olderAttempts = "older"

// attemptList is one list of ledger attempts. Subject is the owner for the attempts in the list and page titles, busy is the note while a
// page reads, none is the note when the ledger has no matching attempts, and request picks the attempts and the page offset
type attemptList struct {
	subject, busy, none string
	request             *runnerv1.AttemptsRequest
}

// attempts lists every attempt for the job's runs and result deliveries, newest first, from the runner's ledger: when it happened, how and
// why it ended, its tokens and cost, and where a result went. Opening an attempt shows it in full
func (j *jobs) attempts(job *cronv1.Job) tea.Cmd {
	title := plain(job.GetTitle())
	return j.ledger(attemptList{subject: title, busy: "Reading attempts for " + title + "...",
		none:    title + " has no attempts in the ledger yet.",
		request: &runnerv1.AttemptsRequest{Profile: j.profile, Origin: job.GetId(), Limit: attemptsPage}})
}

// sessionAttempts lists every run attempt in the session from the runner's ledger, newest first, for every job and feature that ran there
func (j *jobs) sessionAttempts(session string) tea.Cmd {
	shown := plain(session)
	return j.ledger(attemptList{subject: "Session " + shown, busy: "Reading attempts in the session...",
		none:    "The ledger has no attempts in session " + shown + ".",
		request: &runnerv1.AttemptsRequest{Profile: j.profile, Session: session, Limit: attemptsPage}})
}

// ledger reads the list page at the request offset and shows it. A full page ends with a choice that reads the next page, and picking an
// attempt opens it in full
func (j *jobs) ledger(list attemptList) tea.Cmd {
	j.hub.Busy(list.busy)
	return tui.Call(j.hub, func() (*runnerv1.AttemptsResponse, error) {
		return j.runners.Attempts(j.kit.Env.Ctx, list.request)
	}, func(read *runnerv1.AttemptsResponse) tea.Cmd {
		j.hub.Quiet()
		attempts := read.GetAttempts()
		offset := int(list.request.GetOffset())
		switch {
		case len(attempts) == 0 && offset > 0:
			return j.hub.Done("The ledger has no older attempts for " + list.subject + ".")
		case len(attempts) == 0:
			return j.hub.Done(list.none)
		}
		choices := attemptChoices(attempts)
		if len(attempts) >= attemptsPage {
			choices = append(choices, tui.Choice{ID: olderAttempts, Title: "Older attempts",
				Detail: "Read the next " + strconv.Itoa(attemptsPage) + " attempts in the ledger", Verb: "Next"})
		}
		var intro []string
		if offset > 0 {
			intro = []string{fmt.Sprintf("Attempts %d to %d, newest first.", offset+1, offset+len(attempts))}
		}
		return j.kit.PickFrom(j.hub, list.subject+" attempts", intro, "Read", choices, "", func(choice tui.Choice) tea.Cmd {
			if choice.ID == olderAttempts {
				next := list
				next.request = proto.Clone(list.request).(*runnerv1.AttemptsRequest)
				next.request.Offset = int32(offset + len(attempts))
				return j.ledger(next)
			}
			for _, a := range attempts {
				if a.GetId() == choice.ID {
					return j.hub.Push(j.attempt(list.subject+" · "+choice.Title, a))
				}
			}
			return nil
		})
	})
}

// attemptChoices returns a choice for each ledger attempt: when it was claimed and what it was, a run or a result delivered to an address,
// with how it ended as the detail. The address and the outcome are the ledger's stored words, made safe to draw. The list keeps room for
// one more choice
func attemptChoices(attempts []*runnerv1.Attempt) []tui.Choice {
	choices := make([]tui.Choice, len(attempts), len(attempts)+1)
	for i, a := range attempts {
		what := fmt.Sprintf("Run, attempt %d", a.GetNumber())
		if a.GetKind() == "delivery" {
			what = fmt.Sprintf("Result to %s, try %d", plain(a.GetAddress()), a.GetNumber())
		}
		choices[i] = tui.Choice{ID: a.GetId(), Title: strs.Relative(a.GetClaimed().AsTime()) + " · " + what,
			Detail: strs.Capital(plain(cmp.Or(a.GetOutcome(), a.GetStatus())))}
	}
	return choices
}

// attempt returns a page that shows one attempt in full: its labeled values as kit facts at the page width, then its error. The page for a
// run attempt in a session lists every attempt in that session. The ledger's stored words show safe to draw
func (j *jobs) attempt(title string, a *runnerv1.Attempt) *cards.Page {
	at := func(stamp *timestamppb.Timestamp) string {
		if stamp == nil {
			return ""
		}
		return stamp.AsTime().Local().Format("2006-01-02 15:04:05")
	}
	exit, tokens := "", ""
	if a.GetExited() {
		exit = strconv.Itoa(int(a.GetExit()))
	}
	if a.GetInputTokens()+a.GetOutputTokens() > 0 {
		tokens = fmt.Sprintf("%d in, %d out, cost %.4f", a.GetInputTokens(), a.GetOutputTokens(), a.GetCost())
	}
	facts := []render.Fact{{Label: "Status", Value: plain(a.GetStatus())}, {Label: "Due", Value: at(a.GetScheduled())},
		{Label: "Started", Value: at(a.GetStarted())}, {Label: "Ended", Value: at(a.GetFinished())},
		{Label: "Exit code", Value: exit}, {Label: "Tokens", Value: tokens}, {Label: "Session", Value: plain(a.GetSession())},
		{Label: "Delivered to", Value: plain(a.GetAddress())}, {Label: "Outcome", Value: plain(a.GetOutcome())}}
	var failed []string
	if a.GetError() != "" {
		failed = []string{render.Warm(strs.Full(drawable(a.GetError())), j.kit.Env.Theme)}
	}
	spec := cards.PageSpec{Title: plain(title), Key: "cron.attempt", Context: attemptContext, Lines: func(w int) []string {
		return render.Blocks(render.Facts(facts, w, j.kit.Env.Theme), failed)
	}}
	if session := a.GetSession(); session != "" {
		spec.Actions = map[string]func(*cards.Page) tea.Cmd{"cron.session": func(*cards.Page) tea.Cmd { return j.sessionAttempts(session) }}
		spec.Hints = func(*cards.Page) []wm.Hint { return []wm.Hint{{Action: "cron.session", Label: "session"}} }
	}
	return cards.NewPage(j.kit.Env, spec)
}
