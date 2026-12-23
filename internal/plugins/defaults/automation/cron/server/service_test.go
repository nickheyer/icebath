package server

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/incidents"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	cronv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/cron/v1/cronv1connect"
)

// noticeTargets offers the notice delivery target, where a job with no chat to report to delivers.
type noticeTargets struct{}

func (noticeTargets) Sources() []runner.Source { return nil }

func (noticeTargets) Targets(*config.Config) []runner.Target {
	return []runner.Target{{Kind: noticeTarget, Title: "Notice", Deliver: func(context.Context, *config.Config, string, runner.Delivery) error {
		return nil
	}}}
}

// listedJob returns the job with id from a List answer, failing the test when it is missing.
func listedJob(t *testing.T, response *cronv1.ListResponse, id string) *cronv1.Job {
	t.Helper()
	for _, job := range response.GetJobs() {
		if job.GetId() == id {
			return job
		}
	}
	t.Fatalf("job %s is missing from the list %v", id, response.GetJobs())
	return nil
}

// TestAckRefusesAnIncidentThatIsNoLongerOpen verifies that the Ack RPC acknowledges an open incident, refuses a resolved one and one
// already acknowledged with FailedPrecondition, leaving them as they were, and refuses an unknown incident with NotFound.
func TestAckRefusesAnIncidentThatIsNoLongerOpen(t *testing.T) {
	sched, cfg, job, other, _, _ := writing(t)
	srv := &service{config: cfg, scheduler: sched}
	ctx := t.Context()
	var open, resolved string
	if err := storeOf(cfg).changeIncidents(ctx, func(book *incidents.Book) error {
		i, _ := book.Failed(job.ID, "timed out waiting for the model", "", time.Now(), nil)
		r, _ := book.Failed(other.ID, "quota exceeded", "", time.Now(), nil)
		book.Recovered(other.ID, time.Now())
		open, resolved = i.ID, r.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	acked, err := srv.Ack(ctx, &cronv1.AckRequest{Id: open})
	if err != nil || acked.GetIncident().GetState() != incidents.Closed || acked.GetIncident().GetAcked() == nil ||
		acked.GetIncident().GetJobName() != job.Title() || !strings.HasPrefix(acked.GetSaid(), "Acknowledged incident "+open+".") {
		t.Fatalf("acknowledging the open incident = %+v, %v, want it closed and confirmed", acked, err)
	}
	for _, c := range []struct{ id, state string }{{open, incidents.Closed}, {resolved, incidents.Resolved}} {
		before := *sched.Incidents(cfg).Get(c.id)
		_, err := srv.Ack(ctx, &cronv1.AckRequest{Id: c.id})
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "Incident "+c.id+" is already "+c.state+".") {
			t.Errorf("acknowledging the %s incident = %v, want FailedPrecondition saying it is already %s", c.state, err, c.state)
		}
		after := sched.Incidents(cfg).Get(c.id)
		if after == nil || after.State != before.State || !after.Acked.Equal(before.Acked) || !after.Closed.Equal(before.Closed) {
			t.Errorf("the refused acknowledgement changed incident %s from %+v to %+v", c.id, before, after)
		}
	}
	if _, err := srv.Ack(ctx, &cronv1.AckRequest{Id: "nothing_000000000000"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("acknowledging an unknown incident = %v, want NotFound", err)
	}
}

// TestNoteRenameMovesTheNote verifies that Note with from moves a note to its new key in one step, keeping its value, and refuses a
// rename onto a key another note holds, a rename of a key the notepad does not have, and a rename past the notepad's limit, each leaving
// the notepad as it was, while a Note without from still sets a key in place, a note sent back with its key unchanged and no value keeps
// the stored note, and a rename with a value sets the new value as it moves the note.
func TestNoteRenameMovesTheNote(t *testing.T) {
	sched, cfg, _, job, _, _ := writing(t)
	srv := &service{config: cfg, scheduler: sched}
	ctx := t.Context()
	notes := func() map[string]string {
		t.Helper()
		read, err := srv.Notes(ctx, &cronv1.JobRequest{Id: job.ID})
		if err != nil {
			t.Fatal(err)
		}
		return read.GetNotes()
	}
	same := func(want map[string]string, what string) {
		t.Helper()
		if got := notes(); len(got) != len(want) || !func() bool {
			for key, value := range want {
				if got[key] != value {
					return false
				}
			}
			return true
		}() {
			t.Errorf("%s left the notepad %v, want %v", what, got, want)
		}
	}
	for key, value := range map[string]string{"style": "short", "audience": "team"} {
		if _, err := srv.Note(ctx, &cronv1.NoteRequest{Id: job.ID, Key: key, Value: value}); err != nil {
			t.Fatal(err)
		}
	}
	renamed, err := srv.Note(ctx, &cronv1.NoteRequest{Id: job.ID, From: "style", Key: "tone"})
	if err != nil || len(renamed.GetNotes()) != 2 || renamed.GetNotes()["tone"] != "short" || renamed.GetNotes()["style"] != "" ||
		renamed.GetUpdated()["tone"] == nil {
		t.Fatalf("renaming style to tone = %+v, %v, want tone holding short and no style", renamed, err)
	}
	kept := map[string]string{"tone": "short", "audience": "team"}
	if _, err := srv.Note(ctx, &cronv1.NoteRequest{Id: job.ID, From: "tone", Key: "audience"}); err == nil ||
		!strings.Contains(err.Error(), "already has a key audience") {
		t.Errorf("renaming tone onto audience = %v, want it refused", err)
	}
	same(kept, "a rename onto an existing key")
	if _, err := srv.Note(ctx, &cronv1.NoteRequest{Id: job.ID, From: "missing", Key: "other"}); err == nil ||
		!strings.Contains(err.Error(), "has no key missing") {
		t.Errorf("renaming a key the notepad does not have = %v, want it refused", err)
	}
	same(kept, "a rename of a missing key")
	if _, err := srv.Note(ctx, &cronv1.NoteRequest{Id: job.ID, Key: "audience", Value: "everyone"}); err != nil {
		t.Fatal(err)
	}
	kept["audience"] = "everyone"
	same(kept, "a note set without from")
	for _, key := range []string{"a", "b", "c"} {
		if _, err := srv.Note(ctx, &cronv1.NoteRequest{Id: job.ID, Key: key, Value: strings.Repeat("x", maxNoteValue-4)}); err != nil {
			t.Fatal(err)
		}
		kept[key] = strings.Repeat("x", maxNoteValue-4)
	}
	if _, err := srv.Note(ctx, &cronv1.NoteRequest{Id: job.ID, From: "tone", Key: strings.Repeat("k", maxNoteKey),
		Value: strings.Repeat("y", maxNoteValue)}); err == nil || !strings.Contains(err.Error(), "notepad would exceed") {
		t.Errorf("a rename past the notepad's limit = %v, want it refused", err)
	}
	same(kept, "a rename past the notepad's limit")
	// A note sent back as it was read, its key unchanged and no value given, keeps the stored note.
	if _, err := srv.Note(ctx, &cronv1.NoteRequest{Id: job.ID, From: "tone", Key: "tone"}); err != nil {
		t.Errorf("a note sent back unchanged = %v, want it kept", err)
	}
	same(kept, "a note sent back unchanged")
	// A rename that gives a value moves the note and sets the value in the same write.
	if _, err := srv.Note(ctx, &cronv1.NoteRequest{Id: job.ID, From: "tone", Key: "voice", Value: "brief"}); err != nil {
		t.Fatal(err)
	}
	delete(kept, "tone")
	kept["voice"] = "brief"
	same(kept, "a rename with a new value")
}

// TestAJobCarriesItsKindActionsQueuedRunAndDeliveryLabels verifies that a listed job reports its schedule kind, the actions its state
// offers, the run-now waiting behind its current run, and labels for where its results and failures go.
func TestAJobCarriesItsKindActionsQueuedRunAndDeliveryLabels(t *testing.T) {
	sched, cfg, job, _, _, _ := writing(t)
	srv := &service{config: cfg, scheduler: sched}
	ctx := t.Context()
	queued := time.Now().Add(-time.Minute).Truncate(time.Second)
	if _, err := storeOf(cfg).Update(ctx, job.ID, func(stored *Job) error {
		stored.Queued = queued
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	read, err := srv.List(ctx, &cronv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	got := listedJob(t, read, job.ID)
	if got.GetKind() != KindInterval || got.GetQueued() == nil || !got.GetQueued().AsTime().Equal(queued) {
		t.Errorf("listed job kind %q, queued %v, want interval queued at %v", got.GetKind(), got.GetQueued(), queued)
	}
	if want := []string{ActEdit, ActRun, ActPause, ActPauseUntil, ActIncidents, ActOutputs, ActAttempts, ActNotes, ActRemove}; !slices.Equal(
		got.GetActions(), want) {
		t.Errorf("a scheduled job offers %v, want %v", got.GetActions(), want)
	}
	if shown := got.GetDeliverShown(); shown == "" || shown != sched.host.Said(cfg, got.GetDeliver()) {
		t.Errorf("deliver_shown = %q, want the label of %q", shown, got.GetDeliver())
	}
	if shown := got.GetFailureDeliverShown(); shown == "" || shown != sched.host.Said(cfg, failureAddresses(&Job{Deliver: got.GetDeliver()})) {
		t.Errorf("failure_deliver_shown = %q, want the label of where failures of %q go", shown, got.GetDeliver())
	}
	paused, err := srv.Pause(ctx, &cronv1.JobRequest{Id: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{ActEdit, ActRun, ActResume, ActResumeAt, ActIncidents, ActOutputs, ActAttempts, ActNotes, ActRemove}; !slices.Equal(
		paused.GetJob().GetActions(), want) {
		t.Errorf("a paused job offers %v, want %v", paused.GetJob().GetActions(), want)
	}
	if next := paused.GetJob().GetNextRuns(); len(next) != 0 {
		t.Errorf("a paused interval job lists the run times %v, want none until it is resumed", next)
	}
}

// TestIncidentsCountTheFailedRunsOfAJob verifies that Incidents for a job reports how many of its runs failed in the run ledger and when
// the newest of them was, counting no failed run of another job or another source, and that a listing for every job leaves both unset.
func TestIncidentsCountTheFailedRunsOfAJob(t *testing.T) {
	sched, cfg, job, other, _, _ := writing(t)
	srv := &service{config: cfg, scheduler: sched}
	ctx := t.Context()
	failed := func(source, origin string) {
		t.Helper()
		_, err := sched.host.Run(ctx, runner.Request{Profile: cfg.Profile(), Source: source, Origin: origin, Title: "Failing run",
			Deliver: runner.Local, Failure: runner.Local, Unattended: true,
			Prepare: func(context.Context, *runner.Run) (string, *runner.Reply, error) {
				return "", &runner.Reply{Failure: "The script exited 2."}, nil
			}})
		if err != nil {
			t.Fatal(err)
		}
	}
	failed(Source, job.ID)
	failed(Source, job.ID)
	failed(Source, other.ID)
	failed("webhooks", job.ID)
	counted, err := srv.Incidents(ctx, &cronv1.IncidentsRequest{Job: job.ID})
	if err != nil || counted.GetFailedRuns() != 2 || counted.GetLastFailedRun() == nil {
		t.Fatalf("Incidents for the job = %+v, %v, want 2 failed runs and the time of the newest", counted, err)
	}
	every, err := srv.Incidents(ctx, &cronv1.IncidentsRequest{})
	if err != nil || every.GetFailedRuns() != 0 || every.GetLastFailedRun() != nil {
		t.Errorf("Incidents for every job = %+v, %v, want no failed run count", every, err)
	}
}

// TestFillWithoutATargetReportsBack verifies that a job filled from a blueprint that names no delivery target reports back to where it
// was set up, which is icebath's notices for a job set up with no chat, while local keeps its results in its outputs only.
func TestFillWithoutATargetReportsBack(t *testing.T) {
	sched, cfg, _, _, _, _ := writing(t)
	sched.host.Register(noticeTargets{})
	sched.host.Register(blueprintSource{items: []runner.Blueprint{{Key: "feed", Title: "Morning feed", Schedule: "0 9 * * *",
		Prompt: "Summarize the feed."}}})
	srv := &service{config: cfg, scheduler: sched}
	filled, err := srv.Fill(t.Context(), &cronv1.FillRequest{Key: "feed"})
	if err != nil || filled.GetJob().GetDeliver() != noticeTarget {
		t.Fatalf("filling a blueprint with no target = %+v, %v, want a job delivering to %s", filled.GetJob(), err, noticeTarget)
	}
	quiet, err := srv.Fill(t.Context(), &cronv1.FillRequest{Key: "feed", Name: "Quiet feed", Deliver: runner.Local})
	if err != nil || quiet.GetJob().GetDeliver() != runner.Local {
		t.Fatalf("filling a blueprint with local = %+v, %v, want a job delivering to local", quiet.GetJob(), err)
	}
}

// TestWatchSendsTheListAgainOnlyWhenItChanges verifies that Watch sends the List answer at once, sends it again once a job changes,
// sends nothing more while nothing changes, and sends it again when a suggestion is made and when an incident of a job opens and is
// acknowledged.
func TestWatchSendsTheListAgainOnlyWhenItChanges(t *testing.T) {
	sched, cfg, _, job, _, _ := writing(t)
	sched.Changing(hooks.NewChanges())
	services := connect.NewServer()
	cronv1connect.RegisterCronServiceHandler(services, &service{config: cfg, scheduler: sched})
	client := cronv1connect.NewCronServiceClient(connect.NewClient(connectinprocess.New(services)))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stream, err := client.Watch(ctx, &cronv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil || len(first.GetJobs()) != 2 || listedJob(t, first, job.ID).GetState() != Scheduled {
		t.Fatalf("the first answer = %+v, %v, want both jobs with %s scheduled", first, err, job.ID)
	}
	if _, err := sched.Pause(ctx, cfg, job.ID, "Paused by the test."); err != nil {
		t.Fatal(err)
	}
	second, err := stream.Receive()
	if err != nil || listedJob(t, second, job.ID).GetState() != Paused {
		t.Fatalf("the answer after the pause = %+v, %v, want %s paused", second, err, job.ID)
	}
	// One reader takes every later answer, so no two receives of the stream ever run at once.
	more := make(chan *cronv1.ListResponse, 8)
	go func() {
		for {
			again, err := stream.Receive()
			if err != nil {
				close(more)
				return
			}
			more <- again
		}
	}()
	next := func(what string) *cronv1.ListResponse {
		t.Helper()
		select {
		case answer, ok := <-more:
			if !ok {
				t.Fatalf("the stream ended before the answer after %s", what)
			}
			return answer
		case <-time.After(10 * time.Second):
			t.Fatalf("Watch sent nothing after %s", what)
		}
		return nil
	}
	select {
	case again := <-more:
		t.Fatalf("Watch sent the answer again with nothing changed: %+v", again)
	case <-time.After(2 * time.Second):
	}
	if _, err := sched.Suggest(ctx, cfg, Suggestion{Title: "Weekly notes", Prompt: "Summarize the week.", Schedule: "every 1h"}); err != nil {
		t.Fatal(err)
	}
	if suggested := next("a suggestion"); !slices.ContainsFunc(suggested.GetSuggestions(), func(g *cronv1.Suggestion) bool {
		return g.GetTitle() == "Weekly notes" && g.GetSource() == "agent"
	}) {
		t.Fatalf("the answer after a suggestion = %+v, want the suggestion listed", suggested.GetSuggestions())
	}
	opened, _ := sched.failedRun(ctx, cfg, job, "timed out waiting for the model", "")
	if opened == nil {
		t.Fatal("the failed run opened no incident")
	}
	if failing := listedJob(t, next("a failed run"), job.ID); failing.GetIncident().GetId() != opened.ID {
		t.Fatalf("the job after a failed run carries incident %+v, want %s", failing.GetIncident(), opened.ID)
	}
	if _, err := sched.Ack(ctx, cfg, opened.ID); err != nil {
		t.Fatal(err)
	}
	if acked := listedJob(t, next("the acknowledgement"), job.ID); acked.GetIncident() != nil {
		t.Fatalf("the job after the acknowledgement carries incident %+v, want none open", acked.GetIncident())
	}
}
