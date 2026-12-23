package server

import (
	"os"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/incidents"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/outages"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	cronv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
)

// storedJobs returns the jobs of cfg's job store, failing the test when it cannot be read.
func storedJobs(t *testing.T, cfg *config.Config) []*Job {
	t.Helper()
	jobs, err := storeOf(cfg).Load()
	if err != nil {
		t.Fatal(err)
	}
	return jobs
}

// TestSaveWithARequestIDMakesOneJob verifies that Save sent again with the same request ID answers the job the first one made without
// making another, and that another request ID or none makes a new job.
func TestSaveWithARequestIDMakesOneJob(t *testing.T) {
	sched, cfg, _, _, _, _ := writing(t)
	srv := &service{config: cfg, scheduler: sched}
	save := func(id string) *cronv1.SaveResponse {
		t.Helper()
		saved, err := srv.Save(t.Context(), &cronv1.SaveRequest{Changes: &cronv1.Changes{Schedule: proto.String("every 2h"),
			Prompt: proto.String("Summarize the news.")}, RequestId: id})
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}
	before := len(storedJobs(t, cfg))
	first := save("save-a")
	if again := save("save-a"); !proto.Equal(again, first) || len(storedJobs(t, cfg)) != before+1 {
		t.Fatalf("Save sent again with its request ID = %v with %d new jobs, want the first answer %v with one", again,
			len(storedJobs(t, cfg))-before, first)
	}
	if other := save("save-b"); other.GetJob().GetId() == first.GetJob().GetId() || len(storedJobs(t, cfg)) != before+2 {
		t.Errorf("Save with another request ID = job %s with %d new jobs, want a second job", other.GetJob().GetId(),
			len(storedJobs(t, cfg))-before)
	}
	if bare := save(""); bare.GetJob().GetId() == first.GetJob().GetId() || len(storedJobs(t, cfg)) != before+3 {
		t.Errorf("Save with no request ID = job %s with %d new jobs, want a third job", bare.GetJob().GetId(), len(storedJobs(t, cfg))-before)
	}
}

// TestRunWithARequestIDQueuesItsContextOnce verifies that Run sent again with the same request ID while the job runs answers as the first
// one did and queues its one-time context once, and that another request ID or none queues the context again.
func TestRunWithARequestIDQueuesItsContextOnce(t *testing.T) {
	sched, cfg, _, job, _, _ := writing(t)
	srv := &service{config: cfg, scheduler: sched}
	release, free, err := fsx.TryLock(storeOf(cfg).running(job.ID))
	if err != nil || !free {
		t.Fatalf("taking the run lock of %s = %v, %v, want it free", job.ID, free, err)
	}
	t.Cleanup(release)
	const extra = "Look at the newest entry first."
	run := func(id string) *cronv1.JobResponse {
		t.Helper()
		ran, err := srv.Run(t.Context(), &cronv1.RunRequest{Id: job.ID, Context: extra, RequestId: id})
		if err != nil {
			t.Fatal(err)
		}
		return ran
	}
	queued := func() int {
		t.Helper()
		found, err := Find(storedJobs(t, cfg), job.ID)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(found.ManualRunPrompt, extra)
	}
	first := run("run-a")
	if first.GetMessage() != Queued.Error() || queued() != 1 {
		t.Fatalf("Run while the job runs = %q with the context queued %d times, want it queued once", first.GetMessage(), queued())
	}
	if again := run("run-a"); !proto.Equal(again, first) || queued() != 1 {
		t.Errorf("Run sent again with its request ID = %v with the context queued %d times, want the first answer with it queued once",
			again, queued())
	}
	run("run-b")
	if queued() != 2 {
		t.Errorf("Run with another request ID left the context queued %d times, want twice", queued())
	}
	run("")
	if queued() != 3 {
		t.Errorf("Run with no request ID left the context queued %d times, want three times", queued())
	}
}

// TestNoteWithARequestIDRenamesOnce verifies that a rename by Note sent again with the same request ID answers the notepad the first one
// left, where doing it again would be refused because the old key is gone, and that another request ID or none renames again and is
// refused.
func TestNoteWithARequestIDRenamesOnce(t *testing.T) {
	sched, cfg, _, job, _, _ := writing(t)
	srv := &service{config: cfg, scheduler: sched}
	if _, err := srv.Note(t.Context(), &cronv1.NoteRequest{Id: job.ID, Key: "style", Value: "short"}); err != nil {
		t.Fatal(err)
	}
	rename := func(id string) (*cronv1.NotesResponse, error) {
		return srv.Note(t.Context(), &cronv1.NoteRequest{Id: job.ID, From: "style", Key: "tone", RequestId: id})
	}
	first, err := rename("note-a")
	if err != nil || first.GetNotes()["tone"] != "short" {
		t.Fatalf("renaming style to tone = %v, %v, want tone holding short", first, err)
	}
	if again, err := rename("note-a"); err != nil || !proto.Equal(again, first) {
		t.Errorf("the rename sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
	}
	for _, id := range []string{"note-b", ""} {
		if _, err := rename(id); err == nil || !strings.Contains(err.Error(), "has no key style") {
			t.Errorf("the rename with request ID %q = %v, want it done again and refused", id, err)
		}
	}
}

// TestFillWithARequestIDMakesOneJob verifies that Fill sent again with the same request ID answers the job the first one made without
// making another, and that another request ID or none makes a new job.
func TestFillWithARequestIDMakesOneJob(t *testing.T) {
	sched, cfg, _, _, _, _ := writing(t)
	sched.host.Register(noticeTargets{})
	sched.host.Register(blueprintSource{items: []runner.Blueprint{{Key: "feed", Title: "Morning feed", Schedule: "0 9 * * *",
		Prompt: "Summarize the feed."}}})
	srv := &service{config: cfg, scheduler: sched}
	fill := func(id, name string) *cronv1.SaveResponse {
		t.Helper()
		filled, err := srv.Fill(t.Context(), &cronv1.FillRequest{Key: "feed", Name: name, RequestId: id})
		if err != nil {
			t.Fatal(err)
		}
		return filled
	}
	before := len(storedJobs(t, cfg))
	first := fill("fill-a", "Feed A")
	if again := fill("fill-a", "Feed A"); !proto.Equal(again, first) || len(storedJobs(t, cfg)) != before+1 {
		t.Fatalf("Fill sent again with its request ID = %v with %d new jobs, want the first answer %v with one", again,
			len(storedJobs(t, cfg))-before, first)
	}
	if other := fill("fill-b", "Feed B"); other.GetJob().GetId() == first.GetJob().GetId() || len(storedJobs(t, cfg)) != before+2 {
		t.Errorf("Fill with another request ID = job %s with %d new jobs, want a second job", other.GetJob().GetId(),
			len(storedJobs(t, cfg))-before)
	}
	if bare := fill("", "Feed C"); bare.GetJob().GetId() == first.GetJob().GetId() || len(storedJobs(t, cfg)) != before+3 {
		t.Errorf("Fill with no request ID = job %s with %d new jobs, want a third job", bare.GetJob().GetId(), len(storedJobs(t, cfg))-before)
	}
}

// TestAnswersToASuggestionWithARequestIDAreGivenOnce verifies that Accept and Dismiss sent again with the same request ID answer as the
// first one did, making one job, where doing the work again would be refused because the suggestion is answered, and that another request
// ID or none does the work again and is refused.
func TestAnswersToASuggestionWithARequestIDAreGivenOnce(t *testing.T) {
	sched, cfg, _, _, _, _ := writing(t)
	sched.host.Register(noticeTargets{})
	srv := &service{config: cfg, scheduler: sched}
	pending, err := sched.Pending(cfg)
	if err != nil || len(pending) < 2 {
		t.Fatalf("pending suggestions = %v, %v, want at least two starters", pending, err)
	}
	accept := func(id string) (*cronv1.SaveResponse, error) {
		return srv.Accept(t.Context(), &cronv1.SuggestionRequest{Id: pending[0].ID, RequestId: id})
	}
	before := len(storedJobs(t, cfg))
	first, err := accept("accept-a")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := accept("accept-a"); err != nil || !proto.Equal(again, first) || len(storedJobs(t, cfg)) != before+1 {
		t.Errorf("Accept sent again with its request ID = %v, %v with %d new jobs, want the first answer %v with one", again, err,
			len(storedJobs(t, cfg))-before, first)
	}
	for _, id := range []string{"accept-b", ""} {
		if _, err := accept(id); err == nil || !strings.Contains(err.Error(), "was already accepted") {
			t.Errorf("Accept with request ID %q = %v, want it done again and refused", id, err)
		}
	}
	dismiss := func(id string) error {
		_, err := srv.Dismiss(t.Context(), &cronv1.SuggestionRequest{Id: pending[1].ID, RequestId: id})
		return err
	}
	for range 2 {
		if err := dismiss("dismiss-a"); err != nil {
			t.Errorf("Dismiss with request ID dismiss-a = %v, want the first answer each time", err)
		}
	}
	for _, id := range []string{"dismiss-b", ""} {
		if err := dismiss(id); err == nil || !strings.Contains(err.Error(), "was already dismissed") {
			t.Errorf("Dismiss with request ID %q = %v, want it done again and refused", id, err)
		}
	}
}

// TestAckWithARequestIDAnswersOnce verifies that Ack sent again with the same request ID answers the acknowledgement the first one made,
// where doing it again would be refused because the incident is closed, and that another request ID or none acknowledges again and is
// refused with FailedPrecondition.
func TestAckWithARequestIDAnswersOnce(t *testing.T) {
	sched, cfg, job, _, _, _ := writing(t)
	srv := &service{config: cfg, scheduler: sched}
	var open string
	if err := storeOf(cfg).changeIncidents(t.Context(), func(book *incidents.Book) error {
		i, _ := book.Failed(job.ID, "timed out waiting for the model", "", time.Now(), nil)
		open = i.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ack := func(id string) (*cronv1.AckResponse, error) {
		return srv.Ack(t.Context(), &cronv1.AckRequest{Id: open, RequestId: id})
	}
	first, err := ack("ack-a")
	if err != nil || first.GetIncident().GetState() != incidents.Closed {
		t.Fatalf("acknowledging the open incident = %v, %v, want it closed", first, err)
	}
	if again, err := ack("ack-a"); err != nil || !proto.Equal(again, first) {
		t.Errorf("Ack sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
	}
	for _, id := range []string{"ack-b", ""} {
		if _, err := ack(id); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Errorf("Ack with request ID %q = %v, want it done again and refused with FailedPrecondition", id, err)
		}
	}
}

// TestLiftWithARequestIDAnswersOnce verifies that Lift sent again with the same request ID answers the delay the first one lifted, where
// doing it again would be refused because no delay is left, and that another request ID or none lifts again and is refused.
func TestLiftWithARequestIDAnswersOnce(t *testing.T) {
	sched, cfg, _, _, _, _ := writing(t)
	srv := &service{config: cfg, scheduler: sched}
	now := time.Now()
	if err := storeOf(cfg).changeHolds(t.Context(), func(book *outages.Book) error {
		book.Hold(outages.Hold{Provider: "vendor-a", Until: now.Add(time.Hour), Since: now}, now)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	lift := func(id string) (*cronv1.LiftResponse, error) {
		return srv.Lift(t.Context(), &cronv1.LiftRequest{Provider: "vendor-a", RequestId: id})
	}
	first, err := lift("lift-a")
	if err != nil || first.GetHold().GetProvider() != "vendor-a" {
		t.Fatalf("lifting the delay on vendor-a = %v, %v, want it lifted", first, err)
	}
	if again, err := lift("lift-a"); err != nil || !proto.Equal(again, first) {
		t.Errorf("Lift sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
	}
	for _, id := range []string{"lift-b", ""} {
		if _, err := lift(id); err == nil || !strings.Contains(err.Error(), "No active delay for vendor-a") {
			t.Errorf("Lift with request ID %q = %v, want it done again and refused", id, err)
		}
	}
}

// TestTickWithARequestIDChecksOnce verifies that Tick sent again with the same request ID answers as the first one did without checking
// the jobs again, which would write the scheduler heartbeat, and that another request ID or none checks them again.
func TestTickWithARequestIDChecksOnce(t *testing.T) {
	sched, cfg, _, _, _, _ := writing(t)
	srv := &service{config: cfg, scheduler: sched}
	tick := func(id string) *cronv1.TickResponse {
		t.Helper()
		ticked, err := srv.Tick(t.Context(), &cronv1.TickRequest{RequestId: id})
		if err != nil {
			t.Fatal(err)
		}
		return ticked
	}
	beat := func() time.Time {
		t.Helper()
		ticker, err := readTicker(storeOf(cfg))
		if err != nil || ticker == nil {
			t.Fatalf("the scheduler heartbeat = %v, %v, want one written by the check", ticker, err)
		}
		return ticker.Beat
	}
	// Each check writes the heartbeat with the time it ran, so the checks are spaced past the coarsest clock a system keeps.
	const apart = 50 * time.Millisecond
	first := tick("tick-a")
	checked := beat()
	time.Sleep(apart)
	if again := tick("tick-a"); !proto.Equal(again, first) || !beat().Equal(checked) {
		t.Errorf("Tick sent again with its request ID = %v with the heartbeat at %v, want the first answer %v without a check",
			again, beat(), first)
	}
	for _, id := range []string{"tick-b", ""} {
		time.Sleep(apart)
		tick(id)
		if now := beat(); !now.After(checked) {
			t.Errorf("Tick with request ID %q left the heartbeat at %v, want a check after %v", id, now, checked)
		} else {
			checked = now
		}
	}
}

// TestCatalogWithARequestIDAnswersOnce verifies that Catalog sent again with the same request ID answers the starters the first one
// added, where doing it again would add none, and that another request ID or none adds again and finds nothing left to add.
func TestCatalogWithARequestIDAnswersOnce(t *testing.T) {
	sched, cfg, _, _, _, _ := writing(t)
	srv := &service{config: cfg, scheduler: sched}
	if err := os.WriteFile(storeOf(cfg).suggestions(), []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}
	offer := func(id string) *cronv1.CatalogResponse {
		t.Helper()
		offered, err := srv.Catalog(t.Context(), &cronv1.CatalogRequest{RequestId: id})
		if err != nil {
			t.Fatal(err)
		}
		return offered
	}
	first := offer("catalog-a")
	if len(first.GetAdded()) == 0 {
		t.Fatalf("Catalog on a profile with no suggestions added %v, want the starters", first.GetAdded())
	}
	if again := offer("catalog-a"); !proto.Equal(again, first) {
		t.Errorf("Catalog sent again with its request ID = %v, want the first answer %v", again, first)
	}
	for _, id := range []string{"catalog-b", ""} {
		if added := offer(id).GetAdded(); len(added) != 0 {
			t.Errorf("Catalog with request ID %q added %v, want it done again with nothing left to add", id, added)
		}
	}
}

// TestClearSuggestionsWithARequestIDAnswersOnce verifies that ClearSuggestions sent again with the same request ID answers the count the
// first one cleared, where doing it again would clear none, and that another request ID or none clears again and finds nothing left.
func TestClearSuggestionsWithARequestIDAnswersOnce(t *testing.T) {
	sched, cfg, _, _, _, _ := writing(t)
	srv := &service{config: cfg, scheduler: sched}
	answered := `[{"id":"a1","title":"A","status":"accepted"},{"id":"a2","title":"B","status":"accepted"},` +
		`{"id":"d1","title":"C","status":"dismissed"}]`
	if err := os.WriteFile(storeOf(cfg).suggestions(), []byte(answered), 0o600); err != nil {
		t.Fatal(err)
	}
	sweep := func(id string) int32 {
		t.Helper()
		cleared, err := srv.ClearSuggestions(t.Context(), &cronv1.ClearSuggestionsRequest{RequestId: id})
		if err != nil {
			t.Fatal(err)
		}
		return cleared.GetCleared()
	}
	if first, again := sweep("clear-a"), sweep("clear-a"); first != 2 || again != 2 {
		t.Errorf("ClearSuggestions and the same request sent again cleared %d and %d, want 2 both times", first, again)
	}
	for _, id := range []string{"clear-b", ""} {
		if cleared := sweep(id); cleared != 0 {
			t.Errorf("ClearSuggestions with request ID %q cleared %d, want it done again with nothing left", id, cleared)
		}
	}
}

// TestResumeAndRemoveWithARequestIDActOnce verifies that Resume and Remove sent again with the same request ID answer as the first one
// did, where doing it again would be refused because the job runs already or is gone, and that another request ID or none does it again
// and is refused.
func TestResumeAndRemoveWithARequestIDActOnce(t *testing.T) {
	sched, cfg, _, _, _, _ := writing(t)
	srv := &service{config: cfg, scheduler: sched}
	ctx := t.Context()
	saved, err := srv.Save(ctx, &cronv1.SaveRequest{Changes: &cronv1.Changes{Schedule: proto.String("every 2h"),
		Prompt: proto.String("Summarize the news."), Paused: proto.Bool(true)}})
	if err != nil {
		t.Fatal(err)
	}
	job := saved.GetJob().GetId()
	resume := func(id string) (*cronv1.JobResponse, error) {
		return srv.Resume(ctx, &cronv1.ResumeRequest{Id: job, RequestId: id})
	}
	resumed, err := resume("resume-a")
	if err != nil {
		t.Fatalf("resuming the paused job: %v", err)
	}
	if again, err := resume("resume-a"); err != nil || !proto.Equal(again, resumed) {
		t.Errorf("Resume sent again with its request ID = %v, %v, want the first answer %v", again, err, resumed)
	}
	for _, id := range []string{"resume-b", ""} {
		if _, err := resume(id); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("Resume of a running job with request ID %q = %v, want it done again and refused", id, err)
		}
	}
	remove := func(id string) (*cronv1.JobResponse, error) {
		return srv.Remove(ctx, &cronv1.RemoveRequest{Id: job, RequestId: id})
	}
	removed, err := remove("remove-a")
	if err != nil {
		t.Fatalf("removing the job: %v", err)
	}
	if again, err := remove("remove-a"); err != nil || !proto.Equal(again, removed) {
		t.Errorf("Remove sent again with its request ID = %v, %v, want the first answer %v", again, err, removed)
	}
	for _, id := range []string{"remove-b", ""} {
		if _, err := remove(id); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("Remove of a removed job with request ID %q = %v, want it done again and refused", id, err)
		}
	}
}
