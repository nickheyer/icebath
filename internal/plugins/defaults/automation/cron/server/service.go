package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	cronv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/cron/v1/cronv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type service struct {
	config    *config.Config
	scheduler *Scheduler
	// The answers of the requests that carried a request ID, one set per RPC, so a request sent again gets the first answer
	saved     server.Receipts[*cronv1.SaveResponse]
	ran       server.Receipts[*cronv1.JobResponse]
	noted     server.Receipts[*cronv1.NotesResponse]
	filled    server.Receipts[*cronv1.SaveResponse]
	accepted  server.Receipts[*cronv1.SaveResponse]
	dismissed server.Receipts[*cronv1.DismissResponse]
	acked     server.Receipts[*cronv1.AckResponse]
	lifted    server.Receipts[*cronv1.LiftResponse]
	ticked    server.Receipts[*cronv1.TickResponse]
	offered   server.Receipts[*cronv1.CatalogResponse]
	cleared   server.Receipts[*cronv1.ClearSuggestionsResponse]
	resumed   server.Receipts[*cronv1.JobResponse]
	removed   server.Receipts[*cronv1.JobResponse]
}

// Register creates the cron Scheduler, registers its Connect service, and returns it.
func Register(registry *server.Registry, cfg *config.Config, host *runner.Runner, skillset *skills.Registry, toolset *tools.Registry) *Scheduler {
	scheduler := New(cfg, host, skillset, toolset)
	registry.Register(&service{config: cfg, scheduler: scheduler})
	return scheduler
}

func (s *service) Mount(services *connect.Server) {
	cronv1connect.RegisterCronServiceHandler(services, s)
}

// Guards keeps saving a job, which sets what it runs and the folders it writes without asking, and accepting a suggested one to the
// user.
func (s *service) Guards() map[string]string {
	return map[string]string{
		cronv1connect.CronServiceSaveProcedure:   server.CanLower,
		cronv1connect.CronServiceAcceptProcedure: server.CanLower,
		cronv1connect.CronServiceFillProcedure:   server.CanLower,
	}
}

func invalid(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := err.(*connect.Error); ok {
		return err
	}
	return connect.NewError(connect.CodeInvalidArgument, err.Error())
}

func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// record converts a Job into its protobuf representation.
func (s *service) record(cfg *config.Config, job *Job) *cronv1.Job {
	running := s.scheduler.Running(cfg, job.ID)
	out := &cronv1.Job{Id: job.ID, Name: job.Name, Title: job.Title(), Prompt: job.Prompt, Schedule: job.Schedule.Display, State: job.Effective(),
		NextRun: stamp(job.NextRunAt), LastRun: stamp(job.LastRunAt), LastStatus: job.LastStatus, LastError: job.LastError,
		LastDeliveryError: job.LastDeliveryError, Deliver: job.Deliver, FailureDeliver: job.FailureDeliver, Repeat: job.RepeatDisplay(),
		Skills: job.Skills, Model: job.Model, Provider: job.Provider, Script: job.Script, Interpreter: job.Interpreter, NoAgent: job.NoAgent,
		Monitor: job.MonitorURL + job.MonitorScript, ContextFrom: job.Reads(), Continuity: job.Continuity(), Workdir: job.Workdir,
		Timezone: job.Timezone, Running: running, FailureStreak: int32(job.FailureStreak),
		PausedReason: job.PausedReason, Effort: job.ReasoningEffort, Created: stamp(job.CreatedAt), Grace: int64(job.Grace / time.Second),
		CatchUp: job.CatchUpWord(), Attach: job.Attach, Session: job.Session, Limit: int64(job.Limit / time.Second),
		LastSaid: statusWords(job.LastStatus), Speed: job.Speed, Writable: job.Writable, Wrap: job.WrapWord(), Mirror: job.MirrorWord(),
		LastFireError: job.LastFireError, LastFireErrorAt: stamp(job.LastFireErrorAt), Queued: stamp(job.Queued), Kind: job.Schedule.Kind,
		DeliverShown: s.scheduler.host.Said(cfg, job.Deliver), FailureDeliverShown: s.scheduler.host.Said(cfg, failureAddresses(job))}
	if job.Triage != nil {
		out.Triage = &cronv1.Triage{Criteria: job.Triage.Criteria, Threshold: int32(job.Triage.Threshold), Format: job.Triage.Format}
	}
	if job.EnabledToolsets != nil {
		out.Toolsets, out.Restricted = *job.EnabledToolsets, true
	}
	if job.Repeat.Times != nil {
		out.RepeatTimes = int32(*job.Repeat.Times)
	}
	if open := s.scheduler.Incidents(cfg).Of(job.ID, true); len(open) > 0 {
		out.Incident = incidentRecord(open[0], job.Title())
	}
	setApart(out, job, s.scheduler.Holding(cfg, job))
	out.Pinned, out.ResumeAt = pausing.Pinned(job.Provider, job.Model), stamp(job.ResumeAt)
	explained := ExplainJob(cfg, job)
	out.Meaning = explained.Meaning
	for _, next := range explained.Next {
		out.NextRuns = append(out.NextRuns, timestamppb.New(next))
	}
	out.Actions = actions(job, running, out.Incident != nil, out.HeldBy != "")
	return out
}

func (s *service) List(ctx context.Context, request *cronv1.ListRequest) (*cronv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.list(cfg, s.scheduler.StoreHealth)
}

// list builds the List answer for cfg's profile, with health telling the health of its job store.
func (s *service) list(cfg *config.Config, health func(cfg *config.Config) StoreReport) (*cronv1.ListResponse, error) {
	jobs, err := s.scheduler.List(cfg)
	if err != nil {
		return nil, err
	}
	response := &cronv1.ListResponse{}
	for _, job := range jobs {
		response.Jobs = append(response.Jobs, s.record(cfg, job))
	}
	clock, why := s.scheduler.Clock(cfg)
	if !clock.Inside {
		response.Scheduler = clock.Title
	}
	response.SchedulerProblem = why
	response.Holds = s.holds(cfg, jobs)
	response.Store = storeRecord(health(cfg))
	response.Notice = s.scheduler.Unscheduled(cfg, jobs)
	// A damaged suggestions file does not keep the jobs from being listed.
	if suggested, err := s.scheduler.Pending(cfg); err != nil {
		response.SuggestionsProblem = strs.Full(err.Error())
	} else {
		response.Suggestions = suggestionRecords(suggested)
	}
	return response, nil
}

// storeRecord converts a store health report to protobuf.
func storeRecord(report StoreReport) *cronv1.StoreHealth {
	return &cronv1.StoreHealth{Writable: report.Writable, Error: report.Error, Since: stamp(report.Since), Fix: report.Fix,
		Skipped: int32(report.Skipped), Free: max(report.Free, 0), Low: report.Low}
}

// Monitor classifies text as either a monitor URL or a monitor script path.
func Monitor(text string) (address, script string) {
	text = strings.TrimSpace(text)
	if lower := strings.ToLower(text); strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return text, ""
	}
	return "", text
}

// Reading normalizes context-source job references and appends or omits "self" based on continuity.
func Reading(from []string, continuity bool) []string {
	kept := []string{}
	for _, ref := range from {
		if ref = strings.TrimSpace(ref); ref != "" && !strings.EqualFold(ref, "self") {
			kept = append(kept, ref)
		}
	}
	if continuity {
		kept = append(kept, "self")
	}
	return kept
}

func seconds(n int64) *time.Duration {
	length := time.Duration(max(n, 0)) * time.Second
	return &length
}

// spec converts a protobuf Changes payload into a Spec, preserving existing context references when only one side is updated.
func spec(changes *cronv1.Changes, job *Job) Spec {
	out := Spec{Name: changes.Name, Prompt: changes.Prompt, Schedule: changes.Schedule, Model: changes.Model, Provider: changes.Provider,
		Effort: changes.Effort, Script: changes.Script, Interpreter: changes.Interpreter, NoAgent: changes.NoAgent,
		Deliver: changes.Deliver, FailureDeliver: changes.FailureDeliver, Workdir: changes.Workdir, Timezone: changes.Timezone,
		CatchUp: changes.CatchUp, Attach: changes.Attach, Pinned: changes.Pinned, Speed: changes.Speed, Wrap: changes.Wrap, Mirror: changes.Mirror}
	if changes.Triage != nil {
		out.Triage = &Triage{Criteria: changes.GetTriage().GetCriteria(), Threshold: int(changes.GetTriage().GetThreshold()),
			Format: changes.GetTriage().GetFormat()}
	}
	if job == nil {
		out.Paused, out.PausedReason = changes.Paused, changes.PausedReason
	}
	if changes.Skills != nil {
		names := changes.GetSkills().GetNames()
		out.Skills = &names
	}
	if changes.Writable != nil {
		folders := changes.GetWritable().GetNames()
		out.Writable = &folders
	}
	if changes.Monitor != nil {
		address, script := Monitor(changes.GetMonitor())
		out.MonitorURL, out.MonitorScript = &address, &script
	}
	if changes.RepeatTimes != nil {
		times := int(changes.GetRepeatTimes())
		out.Repeat = &times
	}
	switch {
	case changes.Toolsets != nil && changes.GetToolsets().GetRestricted():
		toolsets := strs.List(changes.GetToolsets().GetNames())
		out.Toolsets = &toolsets
	case changes.Toolsets != nil:
		out.Unrestricted = true
	}
	if changes.ContextFrom != nil || changes.Continuity != nil {
		from, continuity := []string{}, false
		if job != nil {
			from, continuity = job.Reads(), job.Continuity()
		}
		if changes.ContextFrom != nil {
			from = changes.GetContextFrom().GetNames()
		}
		if changes.Continuity != nil {
			continuity = changes.GetContinuity()
		}
		reading := Reading(from, continuity)
		out.ContextFrom = &reading
	}
	if changes.Grace != nil {
		out.Grace = seconds(changes.GetGrace())
	}
	if changes.Limit != nil {
		out.Limit = seconds(changes.GetLimit())
	}
	return out
}

func (s *service) Save(ctx context.Context, request *cronv1.SaveRequest) (*cronv1.SaveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.saved.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), request.GetRequestId(), func() (*cronv1.SaveResponse, error) {
		// The save goes on when its caller goes away, so the same request sent again reads the job it made.
		ctx := context.WithoutCancel(ctx)
		changes := request.GetChanges()
		if changes == nil {
			changes = &cronv1.Changes{}
		}
		var job *Job
		var err error
		if request.GetId() == "" {
			job, err = s.scheduler.Create(ctx, cfg, spec(changes, nil))
		} else {
			var found *Job
			if found, err = s.find(cfg, request.GetId()); err != nil {
				return nil, err
			}
			job, err = s.scheduler.Edit(ctx, cfg, found.ID, spec(changes, found))
		}
		if job == nil {
			return nil, invalid(err)
		}
		return s.savedJob(cfg, job, err, s.scheduler.Notices(cfg, job, changes.GetDeliver(), request.GetId() == "")), nil
	})
}

// savedJob answers a save of job, which is stored. unregistered is why the profile's external scheduler could not register the job yet,
// nil when it did or none takes registrations: the job is saved either way, so the answer carries it with the reason as a notice, and a
// request sent again with its request ID reads that answer instead of saving another job.
func (s *service) savedJob(cfg *config.Config, job *Job, unregistered error, notices []string) *cronv1.SaveResponse {
	if unregistered != nil {
		notices = append(notices, strs.Full(unregistered.Error()))
	}
	return &cronv1.SaveResponse{Job: s.record(cfg, job), Notices: notices}
}

// notes returns the job's notepad with each entry's update time.
func (s *service) notes(ctx context.Context, cfg *config.Config, id string) (*cronv1.NotesResponse, error) {
	entries, err := storeOf(cfg).Entries(ctx, id)
	if err != nil {
		return nil, err
	}
	response := &cronv1.NotesResponse{Notes: map[string]string{}, Updated: map[string]*timestamppb.Timestamp{}}
	for key, entry := range entries {
		response.Notes[key] = entry.Value
		if !entry.Updated.IsZero() {
			response.Updated[key] = timestamppb.New(entry.Updated)
		}
	}
	return response, nil
}

func (s *service) respond(cfg *config.Config, job *Job, err error, message string) (*cronv1.JobResponse, error) {
	if err != nil {
		return nil, invalid(err)
	}
	return &cronv1.JobResponse{Job: s.record(cfg, job), Message: message}, nil
}

func (s *service) Pause(ctx context.Context, request *cronv1.JobRequest) (*cronv1.JobResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	until, err := untilIn(cfg, request.GetUntil())
	if err != nil {
		return nil, invalid(err)
	}
	job, err := s.scheduler.PauseUntil(ctx, cfg, request.GetId(), strs.Filled(strs.Full(strings.TrimSpace(request.GetReason())), "Paused by you"),
		until)
	if err == nil && !until.IsZero() {
		return s.respond(cfg, job, err, "Paused until "+until.Format("Mon 2 Jan 15:04")+".")
	}
	return s.respond(cfg, job, err, "Paused.")
}

func (s *service) Resume(ctx context.Context, request *cronv1.ResumeRequest) (*cronv1.JobResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	at, err := untilIn(cfg, request.GetUntil())
	if err != nil {
		return nil, invalid(err)
	}
	key := request.GetRequestId()
	return s.resumed.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), key, func() (*cronv1.JobResponse, error) {
		// A resume asked for with a request ID registers the job with its clock even when its caller goes away, so the same request
		// sent again reads its answer instead of finding the job resumed.
		work := ctx
		if key != "" {
			work = context.WithoutCancel(ctx)
		}
		job, err := s.scheduler.ResumeAt(work, cfg, request.GetId(), at)
		if err == nil && !job.ResumeAt.IsZero() {
			return s.respond(cfg, job, err, "Resumes "+job.ResumeAt.Local().Format("Mon 2 Jan 15:04")+".")
		}
		return s.respond(cfg, job, err, "Resumed.")
	})
}

// untilIn parses an optional pause or resume timestamp in the profile's timezone.
func untilIn(cfg *config.Config, text string) (time.Time, error) {
	if strings.TrimSpace(text) == "" {
		return time.Time{}, nil
	}
	return ParseUntil(text, time.Now().In(zone(cfg)))
}

func (s *service) Remove(ctx context.Context, request *cronv1.RemoveRequest) (*cronv1.JobResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.removed.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), key, func() (*cronv1.JobResponse, error) {
		work := ctx
		if key != "" {
			work = context.WithoutCancel(ctx)
		}
		job, err := s.scheduler.Remove(work, cfg, request.GetId())
		return s.respond(cfg, job, err, "Removed.")
	})
}

func (s *service) find(cfg *config.Config, id string) (*Job, error) {
	jobs, err := storeOf(cfg).Load()
	if err != nil {
		return nil, err
	}
	job, err := Find(jobs, id)
	return job, invalid(err)
}

func (s *service) Run(ctx context.Context, request *cronv1.RunRequest) (*cronv1.JobResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(request.GetContext()) != "" {
		job, err := s.find(cfg, request.GetId())
		if err != nil {
			return nil, err
		}
		if err := held(ctx, job, "Giving context for a run of"); err != nil {
			return nil, err
		}
	}
	// A run asked for with a request ID is started, and waited for, even when its caller goes away, so the same request sent again
	// reads its answer instead of starting another run.
	work := ctx
	if request.GetRequestId() != "" {
		work = context.WithoutCancel(ctx)
	}
	return s.ran.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), request.GetRequestId(), func() (*cronv1.JobResponse, error) {
		message := "Running now. Results will be sent to the job's delivery target."
		var done Done
		var err error
		if request.GetWait() {
			done, err = s.scheduler.FireWaiting(work, cfg, request.GetId(), request.GetContext())
			message = "Ran now: " + doneWords(done) + "."
		} else {
			err = s.scheduler.Fire(work, cfg, request.GetId(), request.GetContext())
		}
		switch {
		case errors.Is(err, Queued):
			message = Queued.Error()
		case err != nil:
			return nil, invalid(err)
		}
		job, err := s.find(cfg, request.GetId())
		out, err := s.respond(cfg, job, err, message)
		if out != nil && done.Status != "" {
			out.Outcome, out.Failure = done.Status, done.Failure
		}
		return out, err
	})
}

func (s *service) Cancel(ctx context.Context, request *cronv1.JobRequest) (*cronv1.JobResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	job, err := s.find(cfg, request.GetId())
	if err != nil {
		return nil, err
	}
	stopped, err := s.scheduler.Stop(cfg, job.ID, request.GetReason())
	if err != nil {
		return nil, err
	}
	return s.respond(cfg, job, nil, stopped.Message())
}

func (s *service) Outputs(ctx context.Context, request *cronv1.JobRequest) (*cronv1.OutputsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	job, err := s.find(cfg, request.GetId())
	if err != nil {
		return nil, err
	}
	runs, err := storeOf(cfg).Runs(job.ID)
	if err != nil {
		return nil, err
	}
	response := &cronv1.OutputsResponse{}
	for _, run := range runs {
		response.Outputs = append(response.Outputs, &cronv1.Output{Path: run.Path, At: timestamppb.New(run.At), Size: run.Size})
	}
	return response, nil
}

func (s *service) Output(ctx context.Context, request *cronv1.OutputRequest) (*cronv1.OutputResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	job, err := s.find(cfg, request.GetId())
	if err != nil {
		return nil, err
	}
	dir := storeOf(cfg).outputs(job.ID)
	path := filepath.Clean(request.GetPath())
	if !fsx.Within(path, dir) {
		return nil, connect.NewError(connect.CodePermissionDenied, "That file is not an output of this job.")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, "Output file no longer exists. List the job's outputs again to see the ones kept.")
	}
	return &cronv1.OutputResponse{Text: string(data)}, nil
}

func (s *service) Notes(ctx context.Context, request *cronv1.JobRequest) (*cronv1.NotesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	job, err := s.find(cfg, request.GetId())
	if err != nil {
		return nil, err
	}
	return s.notes(ctx, cfg, job.ID)
}

func (s *service) Note(ctx context.Context, request *cronv1.NoteRequest) (*cronv1.NotesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	job, err := s.find(cfg, request.GetId())
	if err != nil {
		return nil, err
	}
	if err := held(ctx, job, "Changing the notepad of"); err != nil {
		return nil, err
	}
	return s.noted.Once(ctx, cfg.Profile()+"\x00"+job.ID, request.GetRequestId(), func() (*cronv1.NotesResponse, error) {
		// The write goes on when its caller goes away, so the same request sent again reads the notepad it left.
		ctx := context.WithoutCancel(ctx)
		var err error
		if from := strings.TrimSpace(request.GetFrom()); from != "" {
			err = s.scheduler.Rename(ctx, cfg, job.ID, from, request.GetKey(), request.GetValue())
		} else {
			err = s.scheduler.Note(ctx, cfg, job.ID, request.GetKey(), request.GetValue())
		}
		if err != nil {
			return nil, invalid(err)
		}
		return s.notes(ctx, cfg, job.ID)
	})
}

func (s *service) Blueprints(ctx context.Context, request *cronv1.BlueprintsRequest) (*cronv1.BlueprintsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &cronv1.BlueprintsResponse{}
	for _, b := range s.scheduler.Catalog(cfg) {
		out := &cronv1.Blueprint{Key: b.Key, Title: b.Title, Description: b.Description, Category: b.Category, Deliver: b.Deliver,
			Skills: b.Skills, Plugin: b.Plugin}
		for _, slot := range b.Slots {
			// Populate valid day choices and enforce strict selection for day-recurrence slots.
			if slot.Kind == runner.SlotDays {
				slot.Options, slot.Strict = dayChoices(), true
			}
			out.Slots = append(out.Slots, &cronv1.Slot{Name: slot.Name, Kind: slot.Kind, Label: slot.Label, Default: slot.Default,
				Options: slot.Options, Optional: slot.Optional, Help: slot.Help, Strict: slot.Strict})
		}
		response.Blueprints = append(response.Blueprints, out)
	}
	return response, nil
}

func (s *service) Fill(ctx context.Context, request *cronv1.FillRequest) (*cronv1.SaveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.filled.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*cronv1.SaveResponse, error) {
		// The job is made when its caller goes away, so the same request sent again reads it instead of making another.
		job, err := s.scheduler.Instantiate(context.WithoutCancel(ctx), cfg, request.GetKey(), request.GetValues(), request.GetDeliver(),
			request.GetName(), nil, nil, "")
		if job == nil {
			return nil, invalid(err)
		}
		return s.savedJob(cfg, job, err, nil), nil
	})
}

func (s *service) Suggestions(ctx context.Context, request *cronv1.SuggestionsRequest) (*cronv1.SuggestionsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	listed, err := s.scheduler.Pending(cfg)
	if err != nil {
		return nil, err
	}
	return &cronv1.SuggestionsResponse{Suggestions: suggestionRecords(listed)}, nil
}

// suggestionRecords converts suggestions to protobuf, in their order.
func suggestionRecords(listed []*Suggestion) []*cronv1.Suggestion {
	var out []*cronv1.Suggestion
	for _, g := range listed {
		out = append(out, suggestionRecord(g))
	}
	return out
}

// suggestionRecord converts a suggestion to protobuf.
func suggestionRecord(g *Suggestion) *cronv1.Suggestion {
	return &cronv1.Suggestion{Id: g.ID, Title: g.Title, Description: g.Description, Source: g.Source, Schedule: g.Schedule, Prompt: g.Prompt}
}

func (s *service) Accept(ctx context.Context, request *cronv1.SuggestionRequest) (*cronv1.SaveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.accepted.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), request.GetRequestId(), func() (*cronv1.SaveResponse, error) {
		// The job is made when its caller goes away, so the same request sent again reads it instead of being told it was accepted.
		job, err := s.scheduler.Accept(context.WithoutCancel(ctx), cfg, request.GetId(), nil, nil, "")
		if job == nil {
			return nil, invalid(err)
		}
		return s.savedJob(cfg, job, err, s.scheduler.Notices(cfg, job, "", true)), nil
	})
}

func (s *service) Catalog(ctx context.Context, request *cronv1.CatalogRequest) (*cronv1.CatalogResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.offered.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*cronv1.CatalogResponse, error) {
		added, err := s.scheduler.Starters(context.WithoutCancel(ctx), cfg)
		if err != nil {
			return nil, err
		}
		return &cronv1.CatalogResponse{Added: suggestionRecords(added)}, nil
	})
}

func (s *service) ClearSuggestions(ctx context.Context, request *cronv1.ClearSuggestionsRequest) (*cronv1.ClearSuggestionsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.cleared.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*cronv1.ClearSuggestionsResponse, error) {
		cleared, err := s.scheduler.ClearSuggestions(context.WithoutCancel(ctx), cfg)
		if err != nil {
			return nil, err
		}
		return &cronv1.ClearSuggestionsResponse{Cleared: int32(cleared)}, nil
	})
}

func (s *service) Tick(ctx context.Context, request *cronv1.TickRequest) (*cronv1.TickResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.ticked.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*cronv1.TickResponse, error) {
		// The check goes on when its caller goes away, so the same request sent again reads the runs it started.
		started, err := s.scheduler.Tick(context.WithoutCancel(ctx), cfg)
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		return &cronv1.TickResponse{Started: int32(started), Said: TickWords(started)}, nil
	})
}

func (s *service) Status(ctx context.Context, request *cronv1.StatusRequest) (*cronv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	standing, err := s.scheduler.Status(ctx, cfg)
	if err != nil {
		return nil, err
	}
	response := &cronv1.StatusResponse{Served: standing.Served, Scheduler: standing.Scheduler, SchedulerProblem: standing.Problem,
		Store: storeRecord(standing.Store), Active: int32(standing.Active), Running: int32(standing.Running),
		Overdue: int32(standing.Overdue), Lines: standing.Lines}
	if t := standing.Ticker; t != nil && standing.Inside {
		response.Ticker = &cronv1.Ticker{Pid: int32(t.PID), Host: t.Host, Beat: stamp(t.Beat), Good: stamp(t.Good), Error: t.Error,
			Fix: standing.Fix, Alive: standing.Alive, Fresh: standing.Fresh}
	}
	if standing.Next != nil {
		response.Next = s.record(cfg, standing.Next)
	}
	return response, nil
}

func (s *service) Doctor(ctx context.Context, request *cronv1.DoctorRequest) (*cronv1.DoctorResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	found, checked, err := s.scheduler.Diagnose(cfg)
	if err != nil {
		return nil, err
	}
	response := &cronv1.DoctorResponse{Checked: int32(checked)}
	for _, i := range found {
		problem := i.Problem
		if i.Detail != "" {
			problem += ": " + i.Detail
		}
		response.Issues = append(response.Issues, &cronv1.Issue{Job: i.Job, JobName: i.Name, Problem: problem, Fix: i.Fix, Severe: i.Severe})
	}
	return response, nil
}

func (s *service) Dismiss(ctx context.Context, request *cronv1.SuggestionRequest) (*cronv1.DismissResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.dismissed.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), request.GetRequestId(), func() (*cronv1.DismissResponse, error) {
		if _, err := s.scheduler.Dismiss(context.WithoutCancel(ctx), cfg, request.GetId()); err != nil {
			return nil, invalid(err)
		}
		return &cronv1.DismissResponse{}, nil
	})
}

func (s *service) Preview(ctx context.Context, request *cronv1.PreviewRequest) (*cronv1.PreviewResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	loc := zone(cfg)
	if tz := strings.TrimSpace(request.GetTimezone()); tz != "" {
		z, err := time.LoadLocation(tz)
		if err != nil {
			return &cronv1.PreviewResponse{Problem: "Unknown timezone " + tz + ". Use an IANA name such as America/New_York."}, nil
		}
		loc = z
	}
	now := time.Now().In(loc)
	schedule, err := ParseSchedule(request.GetSchedule(), now)
	if err != nil {
		return &cronv1.PreviewResponse{Problem: err.Error()}, nil
	}
	// Use the job ID for H offsets when available, or a placeholder hash for previews.
	schedule.Hash = request.GetJob()
	explained := Explain(schedule, loc, 5)
	response := &cronv1.PreviewResponse{Display: schedule.Display, Meaning: explained.Meaning, Note: explained.Note}
	for _, next := range explained.Next {
		response.Next = append(response.Next, timestamppb.New(next))
	}
	return response, nil
}
