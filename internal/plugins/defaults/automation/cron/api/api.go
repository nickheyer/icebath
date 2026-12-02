package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/api"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/server"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Programs manage the scheduled jobs of a profile over the HTTP API: they list, make, read, change, pause, resume, run and delete them
func Register(registry *api.Registry, scheduler *server.Scheduler) {
	registry.Register(jobs{scheduler: scheduler})
}

// The scheduler as what keeps the jobs programs manage
type jobs struct {
	scheduler *server.Scheduler
}

// What a program sets of a job: nil fields are left as they are when it changes
type jobSpec struct {
	Name, Prompt, Schedule, Deliver *string
	Skills                          *[]string
	Repeat                          *int
	Model, Provider, Speed          *string
	// Whether the job runs on its schedule, and why not when a program pauses it as it makes it
	Enabled      *bool
	PausedReason string
	// Held to the main model as it is now, or let follow it again
	Pinned *bool
}

// A job that is not there
var errNoJob = errors.New("There is no job of that id. The id of each job is in the list of the jobs.")

// Longest a job's name and its prompt may be
const (
	nameLimit   = 200
	promptLimit = 5000
)

// Ids of jobs as the routes take them: the scheduler makes them, so any plain word of letters and digits is one, and nothing that could
// name something else in a path is
var jobID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// Fields a program may change of a job
var fields = []string{"name", "schedule", "prompt", "deliver", "skills", "skill", "repeat", "enabled", "model", "provider", "pinned", "speed"}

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

// What a request of the jobs routes was refused for, which a program is told in plain words
type refusal struct {
	status  int
	message string
}

func (f *refusal) Error() string { return f.message }

func refused(status int, message string, args ...any) *refusal {
	return &refusal{status: status, message: fmt.Sprintf(message, args...)}
}

// What the scheduler failed for as a program is told it: a job that is not there as not found, anything else as a request refused
func plain(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errNoJob):
		return refused(http.StatusNotFound, "%s", err.Error())
	}
	return refused(http.StatusBadRequest, "%s", strs.Full(err.Error()))
}

// Runs a handler of the jobs routes on the id its path names, and answers what it was refused for in plain words, as programs that
// manage jobs read them; anything else it failed for is answered as every route of the API answers it
func (j jobs) answer(handle func(w http.ResponseWriter, r *http.Request, cfg *config.Config, id string) error) api.Handler {
	return func(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
		id := r.PathValue("job_id")
		var err error = refused(http.StatusBadRequest, "%s is no id of a job. The id of each job is in the list of the jobs.", id)
		if id == "" || jobID.MatchString(id) {
			err = handle(w, r, cfg, id)
		}
		if told, ok := errors.AsType[*refusal](err); ok {
			api.Write(w, told.status, map[string]any{"error": told.message})
			return nil
		}
		return err
	}
}

// Answers with the job, or with what the scheduler failed for
func answered(w http.ResponseWriter, job *server.Job, err error) error {
	if err != nil {
		return plain(err)
	}
	api.Write(w, http.StatusOK, map[string]any{"job": job})
	return nil
}

// What a request sets of a job, each field checked; fields a program may not change of a job are refused when strict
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
			return jobSpec{}, refused(http.StatusBadRequest, "A program can't change %s of a job. It changes %s.", strs.And(unknown),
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
			return nil, refused(http.StatusBadRequest, "The %s of the request is no text. Send it as text.", name)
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
			return jobSpec{}, refused(http.StatusBadRequest, "The name is longer than the %d characters the name of a job may be.", nameLimit)
		}
	}
	if spec.Prompt != nil && utf8.RuneCountInString(*spec.Prompt) > promptLimit {
		return jobSpec{}, refused(http.StatusBadRequest, "The prompt is longer than the %d characters the prompt of a job may be.", promptLimit)
	}
	// Skills come as a list, or one alone under either name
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
			return jobSpec{}, refused(http.StatusBadRequest, "The %s of the request is no list of skill names. Send the names as a list.", name)
		}
		spec.Skills = &many
	}
	if raw, ok := body["repeat"]; ok && string(raw) != "null" {
		var times int
		if err := json.Unmarshal(raw, &times); err != nil || times < 1 {
			return jobSpec{}, refused(http.StatusBadRequest,
				"The repeat of the request is no whole number above zero. Send how many times the job runs.")
		}
		spec.Repeat = &times
	}
	for _, name := range []string{"enabled", "paused"} {
		raw, ok := body[name]
		if !ok {
			continue
		}
		var on bool
		if json.Unmarshal(raw, &on) != nil {
			return jobSpec{}, refused(http.StatusBadRequest, "The %s of the request is neither true nor false. Send one of them.", name)
		}
		if name == "paused" {
			on = !on
			if why, _ := text("paused_reason"); why != nil {
				spec.PausedReason = strings.TrimSpace(*why)
			}
		}
		spec.Enabled = &on
	}
	if raw, ok := body["pinned"]; ok && string(raw) != "null" {
		var pinned bool
		if json.Unmarshal(raw, &pinned) != nil {
			return jobSpec{}, refused(http.StatusBadRequest, "The pinned of the request is neither true nor false. Send one of them.")
		}
		spec.Pinned = &pinned
	}
	return spec, nil
}

// Lists the jobs of the profile, those that are paused among them where the request asks for them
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

// Makes a job of what the request sets, which needs a name and a schedule
func (j jobs) making(w http.ResponseWriter, r *http.Request, cfg *config.Config, _ string) error {
	spec, err := specOf(w, r, false)
	if err != nil {
		return err
	}
	switch {
	case spec.Name == nil || *spec.Name == "":
		return refused(http.StatusBadRequest, "The job has no name. Send one as name.")
	case spec.Schedule == nil || strings.TrimSpace(*spec.Schedule) == "":
		return refused(http.StatusBadRequest, "The job has no schedule. Send one as schedule, such as every 2h.")
	}
	job, err := j.Create(r.Context(), cfg, spec)
	return answered(w, job, err)
}

// Tells one job
func (j jobs) reading(w http.ResponseWriter, r *http.Request, cfg *config.Config, id string) error {
	job, err := j.Get(r.Context(), cfg, id)
	return answered(w, job, err)
}

// Changes what the request sets of a job
func (j jobs) changing(w http.ResponseWriter, r *http.Request, cfg *config.Config, id string) error {
	spec, err := specOf(w, r, true)
	if err != nil {
		return err
	}
	job, err := j.Update(r.Context(), cfg, id, spec)
	return answered(w, job, err)
}

// Deletes a job
func (j jobs) deleting(w http.ResponseWriter, r *http.Request, cfg *config.Config, id string) error {
	if err := j.Delete(r.Context(), cfg, id); err != nil {
		return plain(err)
	}
	api.Write(w, http.StatusOK, map[string]any{"ok": true})
	return nil
}

// Pauses a job, for the reason the request gives where it gives one
func (j jobs) pausing(w http.ResponseWriter, r *http.Request, cfg *config.Config, id string) error {
	var body struct {
		Reason string `json:"reason"`
	}
	if r.ContentLength != 0 {
		if err := api.Decode(w, r, &body); err != nil {
			return err
		}
	}
	job, err := j.Pause(r.Context(), cfg, id, strings.TrimSpace(body.Reason))
	return answered(w, job, err)
}

// Has a paused job run on its schedule again
func (j jobs) resuming(w http.ResponseWriter, r *http.Request, cfg *config.Config, id string) error {
	job, err := j.Resume(r.Context(), cfg, id)
	return answered(w, job, err)
}

// Runs a job now, with what the request adds to its prompt for this run alone
func (j jobs) running(w http.ResponseWriter, r *http.Request, cfg *config.Config, id string) error {
	var body struct {
		Prompt string `json:"prompt"`
	}
	if r.ContentLength != 0 {
		if err := api.Decode(w, r, &body); err != nil {
			return err
		}
	}
	if utf8.RuneCountInString(body.Prompt) > promptLimit {
		return refused(http.StatusBadRequest, "The prompt is longer than the %d characters the prompt of a job may be.", promptLimit)
	}
	job, err := j.Run(r.Context(), cfg, id, body.Prompt)
	return answered(w, job, err)
}

// The job of the id as the scheduler keeps it, errNoJob for none: the name of a job is no id of one, though the scheduler's own commands
// take it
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

// What a program sets of a job as the scheduler takes it
func (s jobSpec) scheduled() server.Spec {
	return server.Spec{Name: s.Name, Prompt: s.Prompt, Schedule: s.Schedule, Deliver: s.Deliver, Skills: s.Skills, Repeat: s.Repeat, Model: s.Model,
		Provider: s.Provider, Pinned: s.Pinned, Speed: s.Speed}
}

// The jobs of the profile, those that are paused among them only when asked for
func (j jobs) List(_ context.Context, cfg *config.Config, paused bool) ([]*server.Job, error) {
	listed, err := j.scheduler.List(cfg)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(listed, func(job *server.Job) bool { return !job.Enabled && !paused }), nil
}

// The job of the id
func (j jobs) Get(_ context.Context, cfg *config.Config, id string) (*server.Job, error) {
	return j.find(cfg, id)
}

// Makes a job, paused at once where the program says so
func (j jobs) Create(ctx context.Context, cfg *config.Config, from jobSpec) (*server.Job, error) {
	// Results go to the file of the job unless the program says where else, as nobody sits where the job was made
	if from.Deliver == nil || strings.TrimSpace(*from.Deliver) == "" {
		local := runner.Local
		from.Deliver = &local
	}
	// Made paused in the one save, as alpha's is, so it never runs between its making and its pause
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

// Changes what the program sets of the job of the id, pausing or resuming it where the program says so
func (j jobs) Update(ctx context.Context, cfg *config.Config, id string, from jobSpec) (*server.Job, error) {
	if _, err := j.find(cfg, id); err != nil {
		return nil, err
	}
	// Paused or resumed in the one save of the change, as alpha's is, so a change the scheduler refuses keeps nothing of itself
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

// Deletes the job of the id
func (j jobs) Delete(ctx context.Context, cfg *config.Config, id string) error {
	if _, err := j.find(cfg, id); err != nil {
		return err
	}
	_, err := j.scheduler.Remove(ctx, cfg, id)
	return err
}

// Pauses the job of the id for the reason given
func (j jobs) Pause(ctx context.Context, cfg *config.Config, id, why string) (*server.Job, error) {
	if _, err := j.find(cfg, id); err != nil {
		return nil, err
	}
	return j.scheduler.Pause(ctx, cfg, id, why)
}

// Has the paused job of the id run on its schedule again
func (j jobs) Resume(ctx context.Context, cfg *config.Config, id string) (*server.Job, error) {
	if _, err := j.find(cfg, id); err != nil {
		return nil, err
	}
	return j.scheduler.Resume(ctx, cfg, id)
}

// Runs the job of the id now, with more for the agent to go on for this run alone, and tells the job as it stands after
func (j jobs) Run(ctx context.Context, cfg *config.Config, id, extra string) (*server.Job, error) {
	if _, err := j.find(cfg, id); err != nil {
		return nil, err
	}
	if err := j.scheduler.Fire(ctx, cfg, id, extra); err != nil {
		return nil, err
	}
	return j.find(cfg, id)
}
