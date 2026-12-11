package server

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	cronconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/incidents"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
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

// failedRun records a job failure in the incident book and reports whether an alert should be sent now.
func (s *Scheduler) failedRun(ctx context.Context, cfg *config.Config, job *Job, failure, output string) (*incidents.Incident, bool) {
	now := time.Now()
	gap := cfg.GetDuration(cronconfig.RepeatAlert)
	// Redact profile values and secrets unconditionally because the incidents file persists across restarts.
	mask := func(text string) string { return scrubbed(cfg, text, redact.Mode{Force: true}) }
	var held *incidents.Incident
	opened, due := false, true
	err := storeOf(cfg).changeIncidents(ctx, func(book *incidents.Book) error {
		var i *incidents.Incident
		i, opened = book.Failed(job.ID, failure, output, now, mask)
		due = i.Due(now, gap)
		copied := *i
		held = &copied
		return nil
	})
	if err != nil {
		log.Warn().Str("job", job.ID).Err(err).Msg("Failed to save scheduled job incidents; reporting failure directly")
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
	err := storeOf(cfg).changeIncidents(context.Background(), func(book *incidents.Book) error {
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
	err := storeOf(cfg).changeIncidents(ctx, func(book *incidents.Book) error {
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

// Ack acknowledges incident id so repeated failures with the same error stop alerting.
func (s *Scheduler) Ack(ctx context.Context, cfg *config.Config, id string) (*incidents.Incident, error) {
	var held *incidents.Incident
	acked := false
	err := storeOf(cfg).changeIncidents(ctx, func(book *incidents.Book) error {
		i := book.Get(id)
		if i == nil {
			return errNoIncident(id)
		}
		acked = book.Ack(id, time.Now())
		copied := *i
		held = &copied
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.raise(cfg, held.Job)
	if acked {
		job := &Job{ID: held.Job}
		if jobs, err := storeOf(cfg).Load(); err == nil {
			if found, err := Find(jobs, held.Job); err == nil {
				job = found
			}
		}
		s.tellIncident(cfg, job, held)
	}
	return held, nil
}

// errNoIncident indicates that the requested incident ID does not exist.
type errNoIncident string

func (e errNoIncident) Error() string {
	return "Incident " + string(e) + " not found. Run /cron incidents to list incidents."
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
