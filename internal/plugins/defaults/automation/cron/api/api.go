package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/api"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/server"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Register exposes HTTP API endpoints to list, create, read, update, pause, resume, run, and delete scheduled jobs.
func Register(registry *api.Registry, scheduler *server.Scheduler) {
	registry.Register(jobs{scheduler: scheduler})
}

// jobs wraps the scheduler for HTTP API job management.
type jobs struct {
	scheduler *server.Scheduler
}

// jobSpec specifies requested job fields. Nil fields are left unchanged on update.
type jobSpec struct {
	Name, Prompt, Schedule, Deliver *string
	Skills                          *[]string
	Repeat                          *int
	Model, Provider, Speed          *string
	// Enabled controls whether the job runs on schedule, and PausedReason explains why when the job is created paused or changed to paused.
	Enabled      *bool
	PausedReason string
	// Pinned locks the job to the current main model or lets it track main model changes again.
	Pinned *bool
}

// Returned when a requested job ID does not exist.
var errNoJob = errors.New("Job not found. Check the job list for valid job IDs.")

// Maximum rune lengths for job names and prompts.
const (
	nameLimit   = 200
	promptLimit = 5000
)

// jobIDLimit is the longest job ID the scheduler generates, in bytes.
const jobIDLimit = 64

// validJobID reports whether id is shaped like a job ID the scheduler generates: an ASCII letter or digit followed by up to 63 ASCII
// letters, digits, underscores, or hyphens. A path separator never passes.
func validJobID(id string) bool {
	if id == "" || len(id) > jobIDLimit {
		return false
	}
	for i := range len(id) {
		switch c := id[i]; {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		case (c == '_' || c == '-') && i > 0:
		default:
			return false
		}
	}
	return true
}

// fields lists the job fields mutable via PATCH. paused and paused_reason pause a job with a reason, like /cron edit.
var fields = []string{"name", "schedule", "prompt", "deliver", "skills", "skill", "repeat", "enabled", "paused", "paused_reason", "model",
	"provider", "pinned", "speed"}

func (j jobs) Routes() []api.Route {
	return []api.Route{
		{Name: "jobs", Method: http.MethodGet, Path: "/api/jobs", Handle: j.answer(j.listing)},
		{Name: "job_create", Method: http.MethodPost, Path: "/api/jobs", Handle: j.answer(j.making)},
		{Name: "job", Method: http.MethodGet, Path: "/api/jobs/{job_id}", Handle: j.answer(j.reading)},
		{Name: "job_update", Method: http.MethodPatch, Path: "/api/jobs/{job_id}", Handle: j.answer(j.changing)},
		{Name: "job_delete", Method: http.MethodDelete, Path: "/api/jobs/{job_id}", Handle: j.answer(j.deleting)},
		{Name: "job_pause", Method: http.MethodPost, Path: "/api/jobs/{job_id}/pause", Handle: j.answer(j.pausing)},
		{Name: "job_resume", Method: http.MethodPost, Path: "/api/jobs/{job_id}/resume", Handle: j.answer(j.resuming)},
		{Name: "job_run", Method: http.MethodPost, Path: "/api/jobs/{job_id}/run", Handle: j.answer(j.running)},
	}
}

// refusal represents an HTTP 4xx error message returned to API clients.
type refusal struct {
	status  int
	message string
}

func (f *refusal) Error() string { return f.message }

func refused(status int, message string, args ...any) *refusal {
	return &refusal{status: status, message: fmt.Sprintf(message, args...)}
}

// plain maps scheduler errors to HTTP 404 or 400 refusal errors.
func plain(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errNoJob):
		return refused(http.StatusNotFound, "%s", err.Error())
	}
	return refused(http.StatusBadRequest, "%s", strs.Full(err.Error()))
}

// answer validates the job_id path parameter and writes any refusal errors as JSON responses.
func (j jobs) answer(handle func(w http.ResponseWriter, r *http.Request, cfg *config.Config, id string) error) api.Handler {
	return func(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
		id := r.PathValue("job_id")
		var err error = refused(http.StatusBadRequest, "%s is not a valid job ID. Check the job list for valid job IDs.", id)
		if id == "" || validJobID(id) {
			err = handle(w, r, cfg, id)
		}
		if told, ok := errors.AsType[*refusal](err); ok {
			api.Refuse(w, told.status, "", told.message)
			return nil
		}
		return err
	}
}

// answered writes a JSON job response or converts err into a client refusal.
func answered(w http.ResponseWriter, job *server.Job, err error) error {
	if err != nil {
		return plain(err)
	}
	api.Write(w, http.StatusOK, map[string]any{"job": job})
	return nil
}

// specOf decodes and validates a job request body, rejecting immutable fields when strict is true.
func specOf(w http.ResponseWriter, r *http.Request, strict bool) (jobSpec, error) {
	var body map[string]json.RawMessage
	if err := api.Decode(w, r, &body); err != nil {
		return jobSpec{}, err
	}
	var spec jobSpec
	if strict {
		var unknown []string
		for name := range body {
			if !slices.Contains(fields, name) {
				unknown = append(unknown, name)
			}
		}
		if slices.Sort(unknown); len(unknown) > 0 {
			return jobSpec{}, refused(http.StatusBadRequest, "Cannot modify %s. Editable fields: %s.", strs.And(unknown),
				strs.And(fields))
		}
	}
	text := func(name string) (*string, error) {
		raw, ok := body[name]
		if !ok || string(raw) == "null" {
			return nil, nil
		}
		var value string
		if json.Unmarshal(raw, &value) != nil {
			return nil, refused(http.StatusBadRequest, "Field %s must be a string.", name)
		}
		return &value, nil
	}
	var err error
	for name, into := range map[string]**string{"name": &spec.Name, "prompt": &spec.Prompt, "schedule": &spec.Schedule, "deliver": &spec.Deliver,
		"model": &spec.Model, "provider": &spec.Provider, "speed": &spec.Speed} {
		if *into, err = text(name); err != nil {
			return jobSpec{}, err
		}
	}
	if spec.Name != nil {
		if *spec.Name = strings.TrimSpace(*spec.Name); utf8.RuneCountInString(*spec.Name) > nameLimit {
			return jobSpec{}, refused(http.StatusBadRequest, "Job name exceeds the %d-character limit.", nameLimit)
		}
	}
	if spec.Prompt != nil && utf8.RuneCountInString(*spec.Prompt) > promptLimit {
		return jobSpec{}, refused(http.StatusBadRequest, "Job prompt exceeds the %d-character limit.", promptLimit)
	}
	// Accept skills as either a string list or a single skill name under "skills" or "skill".
	for _, name := range []string{"skills", "skill"} {
		raw, ok := body[name]
		if !ok || string(raw) == "null" {
			continue
		}
		var many []string
		var one string
		switch {
		case json.Unmarshal(raw, &many) == nil:
		case json.Unmarshal(raw, &one) == nil:
			many = []string{one}
		default:
			return jobSpec{}, refused(http.StatusBadRequest, "Field %s must be a list of skill names.", name)
		}
		spec.Skills = &many
	}
	if raw, ok := body["repeat"]; ok && string(raw) != "null" {
		var times int
		if err := json.Unmarshal(raw, &times); err != nil || times < 1 {
			return jobSpec{}, refused(http.StatusBadRequest,
				"Field repeat must be a positive integer run count.")
		}
		spec.Repeat = &times
	}
	// null changes nothing in the pause state, the same as for every other field. Unmarshaling null into a bool succeeds and keeps false,
	// so without this check {"enabled":null} would pause the job and {"paused":null} would resume it.
	for _, name := range []string{"enabled", "paused"} {
		raw, ok := body[name]
		if !ok || string(raw) == "null" {
			continue
		}
		var on bool
		if json.Unmarshal(raw, &on) != nil {
			return jobSpec{}, refused(http.StatusBadRequest, "Field %s must be a boolean.", name)
		}
		if name == "paused" {
			on = !on
		}
		spec.Enabled = &on
	}
	// paused_reason says why the job is paused, whichever of enabled and paused pauses it, and a request that does not pause the job
	// leaves the reason unused.
	why, err := text("paused_reason")
	if err != nil {
		return jobSpec{}, err
	}
	if why != nil && spec.Enabled != nil && !*spec.Enabled {
		spec.PausedReason = strings.TrimSpace(*why)
	}
	if raw, ok := body["pinned"]; ok && string(raw) != "null" {
		var pinned bool
		if json.Unmarshal(raw, &pinned) != nil {
			return jobSpec{}, refused(http.StatusBadRequest, "Field pinned must be a boolean.")
		}
		spec.Pinned = &pinned
	}
	return spec, nil
}

// listing returns jobs for the profile, optionally including paused jobs.
func (j jobs) listing(w http.ResponseWriter, r *http.Request, cfg *config.Config, _ string) error {
	listed, err := j.List(r.Context(), cfg, api.Flag(r.URL.Query().Get("include_disabled"), false))
	if err != nil {
		return plain(err)
	}
	if listed == nil {
		listed = []*server.Job{}
	}
	api.Write(w, http.StatusOK, map[string]any{"jobs": listed})
	return nil
}

// making validates and creates a scheduled job requiring a name and schedule.
func (j jobs) making(w http.ResponseWriter, r *http.Request, cfg *config.Config, _ string) error {
	spec, err := specOf(w, r, false)
	if err != nil {
		return err
	}
	switch {
	case spec.Name == nil || *spec.Name == "":
		return refused(http.StatusBadRequest, "Job name is required.")
	case spec.Schedule == nil || strings.TrimSpace(*spec.Schedule) == "":
		return refused(http.StatusBadRequest, "Job schedule is required (for example, every 2h).")
	}
	job, err := j.Create(r.Context(), cfg, spec)
	return answered(w, job, err)
}

// reading returns a single job by ID.
func (j jobs) reading(w http.ResponseWriter, r *http.Request, cfg *config.Config, id string) error {
	job, err := j.Get(r.Context(), cfg, id)
	return answered(w, job, err)
}

// changing updates mutable fields on a job.
func (j jobs) changing(w http.ResponseWriter, r *http.Request, cfg *config.Config, id string) error {
	spec, err := specOf(w, r, true)
	if err != nil {
		return err
	}
	job, err := j.Update(r.Context(), cfg, id, spec)
	return answered(w, job, err)
}

// deleting removes a job by ID.
func (j jobs) deleting(w http.ResponseWriter, r *http.Request, cfg *config.Config, id string) error {
	if err := j.Delete(r.Context(), cfg, id); err != nil {
		return plain(err)
	}
	api.Write(w, http.StatusOK, map[string]any{"ok": true})
	return nil
}

// pausing pauses a job with an optional reason.
func (j jobs) pausing(w http.ResponseWriter, r *http.Request, cfg *config.Config, id string) error {
	var body struct {
		Reason string `json:"reason"`
	}
	if err := api.Optional(w, r, &body); err != nil {
		return err
	}
	job, err := j.Pause(r.Context(), cfg, id, strings.TrimSpace(body.Reason))
	return answered(w, job, err)
}

// resuming re-enables a paused job on its schedule.
func (j jobs) resuming(w http.ResponseWriter, r *http.Request, cfg *config.Config, id string) error {
	job, err := j.Resume(r.Context(), cfg, id)
	return answered(w, job, err)
}

// running triggers an immediate job run with optional per-run prompt context.
func (j jobs) running(w http.ResponseWriter, r *http.Request, cfg *config.Config, id string) error {
	var body struct {
		Prompt string `json:"prompt"`
	}
	if err := api.Optional(w, r, &body); err != nil {
		return err
	}
	if utf8.RuneCountInString(body.Prompt) > promptLimit {
		return refused(http.StatusBadRequest, "Job prompt exceeds the %d-character limit.", promptLimit)
	}
	job, err := j.Run(r.Context(), cfg, id, body.Prompt)
	return answered(w, job, err)
}

// find looks up a job strictly by ID, returning errNoJob if not found.
func (j jobs) find(cfg *config.Config, id string) (*server.Job, error) {
	listed, err := j.scheduler.List(cfg)
	if err != nil {
		return nil, err
	}
	for _, job := range listed {
		if job.ID == id {
			return job, nil
		}
	}
	return nil, errNoJob
}

// scheduled converts a jobSpec into a scheduler Spec.
func (s jobSpec) scheduled() server.Spec {
	return server.Spec{Name: s.Name, Prompt: s.Prompt, Schedule: s.Schedule, Deliver: s.Deliver, Skills: s.Skills, Repeat: s.Repeat, Model: s.Model,
		Provider: s.Provider, Pinned: s.Pinned, Speed: s.Speed}
}

// List returns jobs for the profile, including paused jobs only when paused is true.
func (j jobs) List(_ context.Context, cfg *config.Config, paused bool) ([]*server.Job, error) {
	listed, err := j.scheduler.List(cfg)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(listed, func(job *server.Job) bool { return !job.Enabled && !paused }), nil
}

// Get returns the job with the given ID.
func (j jobs) Get(_ context.Context, cfg *config.Config, id string) (*server.Job, error) {
	return j.find(cfg, id)
}

// Create creates a scheduled job, defaulting delivery to local and applying initial pause state atomically.
func (j jobs) Create(ctx context.Context, cfg *config.Config, from jobSpec) (*server.Job, error) {
	// Default delivery to local file output because API-created jobs have no interactive origin session.
	if from.Deliver == nil || strings.TrimSpace(*from.Deliver) == "" {
		local := runner.Local
		from.Deliver = &local
	}
	// Apply initial pause in the create call so the job cannot fire before being paused.
	spec := from.scheduled()
	if from.Enabled != nil && !*from.Enabled {
		paused := true
		spec.Paused = &paused
		if strings.TrimSpace(from.PausedReason) != "" {
			spec.PausedReason = &from.PausedReason
		}
	}
	return j.scheduler.Create(ctx, cfg, spec)
}

// Update modifies fields on an existing job, applying any pause or resume change atomically.
func (j jobs) Update(ctx context.Context, cfg *config.Config, id string, from jobSpec) (*server.Job, error) {
	if _, err := j.find(cfg, id); err != nil {
		return nil, err
	}
	// Apply pause/resume in the same edit call so validation errors roll back everything cleanly.
	spec := from.scheduled()
	if from.Enabled != nil {
		paused := !*from.Enabled
		spec.Paused = &paused
		if paused && strings.TrimSpace(from.PausedReason) != "" {
			spec.PausedReason = &from.PausedReason
		}
	}
	return j.scheduler.Edit(ctx, cfg, id, spec)
}

// Delete removes the job with the given ID.
func (j jobs) Delete(ctx context.Context, cfg *config.Config, id string) error {
	if _, err := j.find(cfg, id); err != nil {
		return err
	}
	_, err := j.scheduler.Remove(ctx, cfg, id)
	return err
}

// Pause disables a job's schedule with an optional reason.
func (j jobs) Pause(ctx context.Context, cfg *config.Config, id, why string) (*server.Job, error) {
	if _, err := j.find(cfg, id); err != nil {
		return nil, err
	}
	return j.scheduler.Pause(ctx, cfg, id, why)
}

// Resume re-enables a paused job on its schedule.
func (j jobs) Resume(ctx context.Context, cfg *config.Config, id string) (*server.Job, error) {
	if _, err := j.find(cfg, id); err != nil {
		return nil, err
	}
	return j.scheduler.Resume(ctx, cfg, id)
}

// Run triggers an immediate execution of the job with optional extra prompt text, then returns the updated job.
func (j jobs) Run(ctx context.Context, cfg *config.Config, id, extra string) (*server.Job, error) {
	if _, err := j.find(cfg, id); err != nil {
		return nil, err
	}
	// A run queued behind the job's current run is accepted, and the job shows it as queued.
	if err := j.scheduler.Fire(ctx, cfg, id, extra); err != nil && !errors.Is(err, server.Queued) {
		return nil, err
	}
	return j.find(cfg, id)
}
