package server

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	cronconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/incidents"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// toldKept is the maximum number of incident changes retained in memory for monitoring.
const toldKept = 200

// tellings tracks registered incident hooks and recent incident state changes.
type tellings struct {
	mu      sync.Mutex
	hooks   *hooks.Hooks
	seq     int
	changes []Change
}

// Change records a single incident state transition for monitoring.
type Change struct {
	Seq                       int
	Profile, Job, State, Kind string
	At                        time.Time
}

// Hearing sets the hooks host notified when job incidents open, alert, or close.
func (s *Scheduler) Hearing(host *hooks.Hooks) {
	s.told.mu.Lock()
	defer s.told.mu.Unlock()
	s.told.hooks = host
}

// Changes returns recent incident state transitions in chronological order.
func (s *Scheduler) Changes() []Change {
	s.told.mu.Lock()
	defer s.told.mu.Unlock()
	return append([]Change(nil), s.told.changes...)
}

// incidentsPath returns the path to the profile's incidents file.
func (s *Store) incidentsPath() string { return filepath.Join(s.dir, incidents.File) }

// Incidents loads the profile's incident book from disk.
func (s *Scheduler) Incidents(cfg *config.Config) *incidents.Book {
	data, _ := os.ReadFile(storeOf(cfg).incidentsPath())
	return incidents.Read(data)
}

// changeIncidents locks, loads, mutates, and persists the profile's incident book.
func (s *Store) changeIncidents(ctx context.Context, change func(book *incidents.Book) error) error {
	release, err := fsx.Lock(ctx, filepath.Join(s.dir, ".incidents.lock"), lockWait)
	if err != nil {
		return err
	}
	defer release()
	data, _ := os.ReadFile(s.incidentsPath())
	book := incidents.Read(data)
	if err := change(book); err != nil {
		return err
	}
	return fsx.Write(s.incidentsPath(), book.Bytes(), 0o600)
}

// changeIncidents changes cfg's incident book under its lock and, once the book is saved, tells a watch of the job list, since each job
// carries its open incident. job is the job whose incidents change.
func (s *Scheduler) changeIncidents(ctx context.Context, cfg *config.Config, job string, change func(book *incidents.Book) error) error {
	if err := storeOf(cfg).changeIncidents(ctx, change); err != nil {
		return err
	}
	s.raise(cfg, job)
	return nil
}

// failedRun records a job failure in the incident book and reports whether an alert should be sent now.
func (s *Scheduler) failedRun(ctx context.Context, cfg *config.Config, job *Job, failure, output string) (*incidents.Incident, bool) {
	now := time.Now()
	gap := cfg.GetDuration(cronconfig.RepeatAlert)
	// Redact profile values and secrets unconditionally because the incidents file persists across restarts.
	mask := func(text string) string { return scrubbed(cfg, text, redact.Mode{Force: true}) }
	var held *incidents.Incident
	opened, due := false, true
	err := s.changeIncidents(ctx, cfg, job.ID, func(book *incidents.Book) error {
		var i *incidents.Incident
		i, opened = book.Failed(job.ID, failure, output, now, mask)
		due = i.Due(now, gap)
		copied := *i
		held = &copied
		return nil
	})
	if err != nil {
		log.Warn().Str("job", job.ID).Err(err).Msg("Failed to save scheduled job incidents, so the failure is reported directly")
		return nil, true
	}
	if opened {
		s.tellIncident(cfg, job, held)
	}
	return held, due
}

// alerted records an alert for an incident unless it was closed concurrently.
func (s *Scheduler) alerted(cfg *config.Config, job *Job, id string) {
	var held *incidents.Incident
	err := s.changeIncidents(context.Background(), cfg, job.ID, func(book *incidents.Book) error {
		if book.Told(id, time.Now()) {
			copied := *book.Get(id)
			held = &copied
		}
		return nil
	})
	if err != nil {
		log.Warn().Str("job", job.ID).Err(err).Msg("Failed to record scheduled job incident alert")
		return
	}
	if held != nil {
		s.tellIncident(cfg, job, held)
	}
}

// recovered resolves open incidents for job after a successful run.
func (s *Scheduler) recovered(ctx context.Context, cfg *config.Config, job *Job) {
	var resolved []incidents.Incident
	err := s.changeIncidents(ctx, cfg, job.ID, func(book *incidents.Book) error {
		for _, i := range book.Recovered(job.ID, time.Now()) {
			resolved = append(resolved, *i)
		}
		return nil
	})
	if err != nil {
		log.Warn().Str("job", job.ID).Err(err).Msg("Failed to resolve scheduled job incidents after successful run")
		return
	}
	for i := range resolved {
		s.tellIncident(cfg, job, &resolved[i])
	}
}

// Ack acknowledges open incident id so repeated failures with the same error stop alerting. A missing incident is refused with NotFound,
// and one that is resolved or already closed with FailedPrecondition, leaving the incident book unchanged.
func (s *Scheduler) Ack(ctx context.Context, cfg *config.Config, id string) (*incidents.Incident, error) {
	var held *incidents.Incident
	err := storeOf(cfg).changeIncidents(ctx, func(book *incidents.Book) error {
		i := book.Get(id)
		if i == nil {
			return server.Refuse(connect.CodeNotFound, errNoIncident(id))
		}
		if !book.Ack(id, time.Now()) {
			return server.Refuse(connect.CodeFailedPrecondition, shutIncident{id: id, state: i.State})
		}
		copied := *i
		held = &copied
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.raise(cfg, held.Job)
	job := &Job{ID: held.Job}
	if jobs, err := storeOf(cfg).Load(); err == nil {
		if found, err := Find(jobs, held.Job); err == nil {
			job = found
		}
	}
	s.tellIncident(cfg, job, held)
	return held, nil
}

// errNoIncident indicates that the requested incident ID does not exist.
type errNoIncident string

func (e errNoIncident) Error() string {
	return "Incident " + string(e) + " not found. Run /cron incidents to list incidents."
}

// shutIncident refuses acknowledging an incident that is no longer open: a run that went well resolved it, or it was acknowledged
// already.
type shutIncident struct{ id, state string }

func (e shutIncident) Error() string {
	return "Incident " + e.id + " is already " + e.state + "."
}

// AckSaid returns the confirmation of an acknowledged incident.
func AckSaid(i *incidents.Incident) string {
	return "Acknowledged incident " + i.ID + ". Repeated failures with the same error will not be reported. A different error opens a new incident."
}

// forgetIncidents removes all incidents belonging to a deleted job.
func (s *Scheduler) forgetIncidents(ctx context.Context, cfg *config.Config, job string) {
	if err := storeOf(cfg).changeIncidents(ctx, func(book *incidents.Book) error {
		book.Forget(job)
		return nil
	}); err != nil {
		log.Warn().Str("job", job).Err(err).Msg("Failed to delete incidents for removed scheduled job")
	}
}

// tellIncident records an incident transition for monitoring and dispatches configured hooks.
func (s *Scheduler) tellIncident(cfg *config.Config, job *Job, i *incidents.Incident) {
	s.told.mu.Lock()
	s.told.seq++
	s.told.changes = append(s.told.changes, Change{Seq: s.told.seq, Profile: cfg.Profile(), Job: i.Job, State: i.State, Kind: i.Kind,
		At: time.Now()})
	if over := len(s.told.changes) - toldKept; over > 0 {
		s.told.changes = append([]Change(nil), s.told.changes[over:]...)
	}
	host := s.told.hooks
	s.told.mu.Unlock()
	log.Info().Str("profile", cfg.Profile()).Str("job", i.Job).Str("incident", i.ID).Str("state", i.State).Str("kind", i.Kind).
		Msg("Scheduled job incident changed")
	if host == nil || !host.Has(cfg, hooks.CronIncident) {
		return
	}
	event := hooks.JobIncident{Profile: cfg.Profile(), Job: i.Job, Name: redact.Egress(cfg.Profile(), job.Title(), false, false), ID: i.ID,
		State: i.State, Kind: i.Kind, Error: i.Error, Failures: i.Failures, First: epoch(i.First), Last: epoch(i.Last)}
	go host.Fire(context.Background(), cfg, event)
}

// epoch converts t to Unix timestamp seconds.
func epoch(t time.Time) float64 {
	return float64(t.UnixNano()) / 1e9
}
