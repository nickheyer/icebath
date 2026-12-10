package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	cronv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/cron/v1/cronv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type service struct {
	config    *config.Config
	scheduler *Scheduler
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
	out := &cronv1.Job{Id: job.ID, Name: job.Name, Title: job.Title(), Prompt: job.Prompt, Schedule: job.Schedule.Display, State: job.Effective(),
		NextRun: stamp(job.NextRunAt), LastRun: stamp(job.LastRunAt), LastStatus: job.LastStatus, LastError: job.LastError,
		LastDeliveryError: job.LastDeliveryError, Deliver: job.Deliver, FailureDeliver: job.FailureDeliver, Repeat: job.RepeatDisplay(),
		Skills: job.Skills, Model: job.Model, Provider: job.Provider, Script: job.Script, Interpreter: job.Interpreter, NoAgent: job.NoAgent,
		Monitor: job.MonitorURL + job.MonitorScript, ContextFrom: job.Reads(), Continuity: job.Continuity(), Workdir: job.Workdir,
		Timezone: job.Timezone, Running: s.scheduler.Running(cfg, job.ID), FailureStreak: int32(job.FailureStreak),
		PausedReason: job.PausedReason, Effort: job.ReasoningEffort, Created: stamp(job.CreatedAt), Grace: int64(job.Grace / time.Second),
		CatchUp: job.CatchUpWord(), Attach: job.Attach, Session: job.Session, Limit: int64(job.Limit / time.Second),
		LastSaid: statusWords(job.LastStatus), Speed: job.Speed, Writable: job.Writable}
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
	return out
}

func (s *service) List(ctx context.Context, request *cronv1.ListRequest) (*cronv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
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
	return response, nil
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
		CatchUp: changes.CatchUp, Attach: changes.Attach, Pinned: changes.Pinned, Speed: changes.Speed}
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
	if changes.Toolsets != nil && changes.GetToolsets().GetRestricted() {
		toolsets := strs.List(changes.GetToolsets().GetNames())
		out.Toolsets = &toolsets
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
	changes := request.GetChanges()
	if changes == nil {
		changes = &cronv1.Changes{}
	}
	var job *Job
	if request.GetId() == "" {
		job, err = s.scheduler.Create(ctx, cfg, spec(changes, nil))
	} else {
		var found *Job
		if found, err = s.find(cfg, request.GetId()); err != nil {
			return nil, err
		}
		job, err = s.scheduler.Edit(ctx, cfg, found.ID, spec(changes, found))
		if err == nil && changes.Toolsets != nil && !changes.GetToolsets().GetRestricted() {
			job, err = s.scheduler.change(ctx, cfg, job.ID, func(j *Job) error { j.EnabledToolsets = nil; return nil })
		}
	}
	if err != nil {
		return nil, invalid(err)
	}
	return &cronv1.SaveResponse{Job: s.record(cfg, job)}, nil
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
	job, err := s.scheduler.PauseUntil(ctx, cfg, request.GetId(), "Paused by you", until)
	if err == nil && !until.IsZero() {
		return s.respond(cfg, job, err, "Paused until "+until.Format("Mon 2 Jan 15:04")+".")
	}
	return s.respond(cfg, job, err, "Paused.")
}

func (s *service) Resume(ctx context.Context, request *cronv1.JobRequest) (*cronv1.JobResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	at, err := untilIn(cfg, request.GetUntil())
	if err != nil {
		return nil, invalid(err)
	}
	job, err := s.scheduler.ResumeAt(ctx, cfg, request.GetId(), at)
	if err == nil && !job.ResumeAt.IsZero() {
		return s.respond(cfg, job, err, "Resumes "+job.ResumeAt.Local().Format("Mon 2 Jan 15:04")+".")
	}
	return s.respond(cfg, job, err, "Resumed.")
}

// untilIn parses an optional pause or resume timestamp in the profile's timezone.
func untilIn(cfg *config.Config, text string) (time.Time, error) {
	if strings.TrimSpace(text) == "" {
		return time.Time{}, nil
	}
	return ParseUntil(text, time.Now().In(zone(cfg)))
}

func (s *service) Remove(ctx context.Context, request *cronv1.JobRequest) (*cronv1.JobResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	job, err := s.scheduler.Remove(ctx, cfg, request.GetId())
	return s.respond(cfg, job, err, "Removed.")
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
	if err := s.scheduler.Fire(ctx, cfg, request.GetId(), request.GetContext()); err != nil {
		return nil, invalid(err)
	}
	job, err := s.find(cfg, request.GetId())
	return s.respond(cfg, job, err, "Running now. Results will be sent to the job's delivery target.")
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
	message := "Job was not running."
	if s.scheduler.Cancel(cfg, job.ID) > 0 {
		message = "Stopping active run."
	}
	return s.respond(cfg, job, nil, message)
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
		return nil, connect.NewError(connect.CodeNotFound, "Output file no longer exists. Refresh the runs list to see available outputs.")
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
	notes, err := s.scheduler.Notes(ctx, cfg, job.ID)
	if err != nil {
		return nil, err
	}
	return &cronv1.NotesResponse{Notes: notes}, nil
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
	if err := s.scheduler.Note(ctx, cfg, job.ID, request.GetKey(), request.GetValue()); err != nil {
		return nil, invalid(err)
	}
	notes, err := s.scheduler.Notes(ctx, cfg, job.ID)
	if err != nil {
		return nil, err
	}
	return &cronv1.NotesResponse{Notes: notes}, nil
}

func (s *service) Blueprints(ctx context.Context, request *cronv1.BlueprintsRequest) (*cronv1.BlueprintsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &cronv1.BlueprintsResponse{}
	for _, b := range s.scheduler.host.Blueprints(cfg) {
		out := &cronv1.Blueprint{Key: b.Key, Title: b.Title, Description: b.Description, Category: b.Category, Deliver: b.Deliver,
			Skills: b.Skills, Plugin: b.Plugin}
		for _, slot := range b.Slots {
			// Populate valid day choices and enforce strict selection for day-recurrence slots.
			if slot.Kind == runner.SlotDays {
				slot.Options, slot.Strict = dayChoices, true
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
	b, err := blueprint(s.scheduler.host.Blueprints(cfg), request.GetKey())
	if err != nil {
		return nil, invalid(err)
	}
	schedule, prompt, err := fill(b, request.GetValues())
	if err != nil {
		return nil, invalid(err)
	}
	name := strs.Filled(request.GetName(), b.Title)
	deliver := strs.Filled(request.GetDeliver(), b.Deliver)
	loaded := b.Skills
	job, err := s.scheduler.Create(ctx, cfg, Spec{Name: &name, Prompt: &prompt, Schedule: &schedule, Skills: &loaded, Deliver: &deliver,
		FromSuggestion: "blueprint:" + b.Key})
	if err != nil {
		return nil, invalid(err)
	}
	return &cronv1.SaveResponse{Job: s.record(cfg, job)}, nil
}

func (s *service) Suggestions(ctx context.Context, request *cronv1.SuggestionsRequest) (*cronv1.SuggestionsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	all, err := storeOf(cfg).Suggestions()
	if err != nil {
		return nil, err
	}
	response := &cronv1.SuggestionsResponse{}
	for _, g := range all {
		if g.Status == Pending {
			response.Suggestions = append(response.Suggestions, &cronv1.Suggestion{Id: g.ID, Title: g.Title, Description: g.Description,
				Source: g.Source, Schedule: g.Schedule, Prompt: g.Prompt})
		}
	}
	return response, nil
}

func (s *service) Accept(ctx context.Context, request *cronv1.SuggestionRequest) (*cronv1.SaveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	job, err := s.scheduler.Accept(ctx, cfg, request.GetId())
	if err != nil {
		return nil, invalid(err)
	}
	return &cronv1.SaveResponse{Job: s.record(cfg, job)}, nil
}

func (s *service) Dismiss(ctx context.Context, request *cronv1.SuggestionRequest) (*cronv1.DismissResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if _, err := storeOf(cfg).Answer(ctx, request.GetId(), Dismissed, ""); err != nil {
		return nil, invalid(err)
	}
	return &cronv1.DismissResponse{}, nil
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
