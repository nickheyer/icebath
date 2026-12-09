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

// Changes of incidents this process told of, the newest kept, which monitoring reads
const toldKept = 200

// How the incidents of the jobs are told: the hooks that hear of them, and the changes of this process monitoring follows
type tellings struct {
	mu      sync.Mutex
	hooks   *hooks.Hooks
	seq     int
	changes []Change
}

// One change of an incident, as monitoring tells of it
type Change struct {
	Seq                       int
	Profile, Job, State, Kind string
	At                        time.Time
}

// Hands over the hooks host, whose hooks hear of each incident of a job as it opens, is told and closes
func (s *Scheduler) Hearing(host *hooks.Hooks) {
	s.told.mu.Lock()
	defer s.told.mu.Unlock()
	s.told.hooks = host
}

// Changes of incidents this process told of, oldest first
func (s *Scheduler) Changes() []Change {
	s.told.mu.Lock()
	defer s.told.mu.Unlock()
	return append([]Change(nil), s.told.changes...)
}

// File of the profile's cron folder its incidents are kept in
func (s *Store) incidentsPath() string { return filepath.Join(s.dir, incidents.File) }

// Incidents reads the profile's incidents from their file
func (s *Scheduler) Incidents(cfg *config.Config) *incidents.Book {
	data, _ := os.ReadFile(storeOf(cfg).incidentsPath())
	return incidents.Read(data)
}

// changeIncidents applies change to the profile's incidents under their file's lock, and saves them when change returns nil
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

// What a failed run of the job does to its incidents: the incident of its kind, made or added to, and whether the notice of this failure
// goes out: once as the incident opens, again only after the gap of the settings, never once a user acknowledged it. Nil and true
// where the incidents could not be kept, so the failure is told rather than lost
func (s *Scheduler) failedRun(ctx context.Context, cfg *config.Config, job *Job, failure, output string) (*incidents.Incident, bool) {
	now := time.Now()
	gap := cfg.GetDuration(cronconfig.RepeatAlert)
	// The incidents file outlives restarts, so its error has the values the profile holds and its secrets masked whatever the profile says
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
		log.Warn().Str("job", job.ID).Err(err).Msg("A scheduled job's incidents could not be saved, so its failure is reported directly")
		return nil, true
	}
	if opened {
		s.tellIncident(cfg, job, held)
	}
	return held, due
}

// Notes that the notice of the incident went out, unless a user closed it meanwhile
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
		log.Warn().Str("job", job.ID).Err(err).Msg("Could not record that a scheduled job's incident was reported")
		return
	}
	if held != nil {
		s.tellIncident(cfg, job, held)
	}
}

// A run of the job that went well resolves its open incidents
func (s *Scheduler) recovered(ctx context.Context, cfg *config.Config, job *Job) {
	var resolved []incidents.Incident
	err := storeOf(cfg).changeIncidents(ctx, func(book *incidents.Book) error {
		for _, i := range book.Recovered(job.ID, time.Now()) {
			resolved = append(resolved, *i)
		}
		return nil
	})
	if err != nil {
		log.Warn().Str("job", job.ID).Err(err).Msg("Could not resolve the incidents for a scheduled job after a successful run")
		return
	}
	for i := range resolved {
		s.tellIncident(cfg, job, &resolved[i])
	}
}

// Acknowledges the incident of the id as a user asks, so failures of its kind are no longer told, a failure with another error opening
// an incident of its own. The incident as it is after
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

// Refusal of an incident that is not there
type errNoIncident string

func (e errNoIncident) Error() string {
	return "There is no incident " + string(e) + ". /cron incidents lists them."
}

// Takes the incidents of a job that went out of the profile's
func (s *Scheduler) forgetIncidents(ctx context.Context, cfg *config.Config, job string) {
	if err := storeOf(cfg).changeIncidents(ctx, func(book *incidents.Book) error {
		book.Forget(job)
		return nil
	}); err != nil {
		log.Warn().Str("job", job).Err(err).Msg("Could not delete the incidents for a removed scheduled job")
	}
}

// Tells of the incident as it stands: to the hooks of the profile, in the background, and to monitoring through the changes kept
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
		Msg("A scheduled job incident changed")
	if host == nil || !host.Has(cfg, hooks.CronIncident) {
		return
	}
	event := hooks.JobIncident{Profile: cfg.Profile(), Job: i.Job, Name: redact.Egress(cfg.Profile(), job.Title(), false, false), ID: i.ID,
		State: i.State, Kind: i.Kind, Error: i.Error, Failures: i.Failures, First: epoch(i.First), Last: epoch(i.Last)}
	go host.Fire(context.Background(), cfg, event)
}

// Instant in seconds since the epoch, as the hooks take times
func epoch(t time.Time) float64 {
	return float64(t.UnixNano()) / 1e9
}
