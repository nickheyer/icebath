package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// probeEvery is how often a store whose writes fail is probed again; dispatch waits for a passing probe before writing again.
const probeEvery = time.Minute

// LowFree is the free space below which the store is reported as running low, before writes start failing.
const LowFree = 100 << 20

// Degraded records one outage of a job store: set by the first failed write, updated by later ones, and cleared by the first save
// that lands.
type Degraded struct {
	Store string
	// Since is when the first write failed, and Recovered is when a save landed again (zero while the outage lasts).
	Since, Recovered time.Time
	// Error is the last failure.
	Error string
	// sites are the writes that failed, skipped holds the distinct "job@instant" runs not started, and probed is when dispatch last
	// tried to write or probe (zero until a dispatch write fails).
	sites   map[string]bool
	skipped map[string]bool
	probed  time.Time
}

// Skipped counts the distinct scheduled runs held during the outage.
func (d *Degraded) Skipped() int { return len(d.skipped) }

// health tracks job store outages in this process.
type health struct {
	mu sync.Mutex
	// down holds ongoing outages by store directory, and ended holds just-ended outages until a due scan's save lands, so one-time
	// jobs the outage held still fire once.
	down, ended map[string]*Degraded
}

// dispatchSites are writes whose failure throttles the next dispatch attempt.
var dispatchSites = map[string]bool{"advance": true}

// runKeys returns the distinct job and instant keys of jobs.
func runKeys(jobs []*Job) []string {
	keys := make([]string, 0, len(jobs))
	for _, job := range jobs {
		keys = append(keys, job.ID+"@"+job.NextRunAt.UTC().Format(time.RFC3339))
	}
	return keys
}

// fixOf is the user-facing remedy for an unwritable store.
func fixOf(dir string) string {
	return "Free disk space, remount it read-write, or fix permissions on " + dir + "."
}

// failedWrite records a failed write to cfg's job store at site. The first failure enters the degraded state, logs one warning and tells
// the profile; later failures only update the record. Callers skip the dispatch that needed the write, so no job runs without a saved
// advance.
func (s *Scheduler) failedWrite(cfg *config.Config, err error, consequence, site string, held []*Job) {
	dir := storeOf(cfg).dir
	h := &s.health
	h.mu.Lock()
	record := h.down[dir]
	entered := record == nil
	if entered {
		since := time.Now()
		// An outage not yet seen by a saved due scan carries over, keeping its start.
		if ended := h.ended[dir]; ended != nil {
			since = ended.Since
			delete(h.ended, dir)
		}
		record = &Degraded{Store: dir, Since: since, sites: map[string]bool{}, skipped: map[string]bool{}}
		h.down[dir] = record
	}
	added := !record.sites[site]
	record.sites[site] = true
	if dispatchSites[site] || !record.probed.IsZero() {
		record.probed = time.Now()
	}
	record.Error = strs.Full(err.Error())
	for _, key := range runKeys(held) {
		record.skipped[key] = true
	}
	h.mu.Unlock()
	switch {
	case entered:
		log.Warn().Str("profile", cfg.Profile()).Str("store", dir).Err(err).Str("site", site).
			Msg("Job store is unwritable; " + consequence + ". Scheduled jobs are held until it accepts writes again, then each due job runs once")
		s.host.Tell(cfg, "Scheduled jobs are held because the job store cannot be written: "+record.Error+" "+fixOf(dir)+
			" Each due job runs once when it accepts writes again.")
	case added:
		log.Info().Str("profile", cfg.Profile()).Str("store", dir).Err(err).Str("site", site).Msg("Job store is still unwritable; " + consequence)
	}
}

// savedWrite records that a jobs.json save landed for cfg, ending any outage of its store.
func (s *Scheduler) savedWrite(cfg *config.Config) {
	dir := storeOf(cfg).dir
	h := &s.health
	h.mu.Lock()
	record := h.down[dir]
	if record != nil {
		delete(h.down, dir)
		record.Recovered = time.Now()
		h.ended[dir] = record
	}
	h.mu.Unlock()
	if record == nil {
		return
	}
	log.Warn().Str("profile", cfg.Profile()).Str("store", dir).Int("skipped", record.Skipped()).
		Msg("Job store is writable again; held runs catch up once per job")
	told := "The job store accepts writes again."
	if n := record.Skipped(); n > 0 {
		told += " " + strs.Count(n, "held run") + " catch up once per job, following each job's catch-up setting."
	}
	s.host.Tell(cfg, told)
}

// scanned ends the recovery window of cfg's store once a due scan's save lands, so normal grace applies again.
func (s *Scheduler) scanned(cfg *config.Config) {
	h := &s.health
	h.mu.Lock()
	delete(h.ended, storeOf(cfg).dir)
	h.mu.Unlock()
}

// blocked reports whether this check skips the dispatch writes for due jobs in cfg's store: the store is known unwritable and a probe
// at most once per probeEvery has not seen it accept a write. Held runs are recorded. Once the probe passes, the dispatch's own save
// confirms recovery or enters the outage again.
func (s *Scheduler) blocked(cfg *config.Config, due []*Job) bool {
	dir := storeOf(cfg).dir
	h := &s.health
	h.mu.Lock()
	record := h.down[dir]
	if record == nil || record.probed.IsZero() {
		h.mu.Unlock()
		return false
	}
	throttled := time.Since(record.probed) < probeEvery
	h.mu.Unlock()
	var err error
	if !throttled {
		err = probeStore(dir)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !throttled {
		record.probed = time.Now()
	}
	if err != nil {
		record.Error = strs.Full(err.Error())
	}
	stuck := throttled || err != nil
	if stuck {
		for _, key := range runKeys(due) {
			record.skipped[key] = true
		}
	}
	return stuck
}

// recheck probes a degraded store at most once per probeEvery when nothing is due, so no dispatch save would end the outage. A passing
// probe only creates a scratch file, so recovery is confirmed by a real jobs.json save.
func (s *Scheduler) recheck(ctx context.Context, cfg *config.Config) {
	store := storeOf(cfg)
	h := &s.health
	h.mu.Lock()
	record := h.down[store.dir]
	due := record != nil && time.Since(record.probed) >= probeEvery
	if due {
		record.probed = time.Now()
	}
	h.mu.Unlock()
	if !due {
		return
	}
	err := probeStore(store.dir)
	if err == nil {
		if err = store.rewrite(ctx); err == nil {
			s.savedWrite(cfg)
			return
		}
	}
	h.mu.Lock()
	record.Error = strs.Full(err.Error())
	h.mu.Unlock()
}

// covered reports whether a run due at due fell inside the current or just-ended outage of cfg's store, so it was held rather than
// missed.
func (s *Scheduler) covered(cfg *config.Config, due time.Time, allowed time.Duration) bool {
	dir := storeOf(cfg).dir
	h := &s.health
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, record := range []*Degraded{h.down[dir], h.ended[dir]} {
		if record != nil && !record.Since.After(due.Add(allowed)) && (record.Recovered.IsZero() || !due.After(record.Recovered)) {
			return true
		}
	}
	return false
}

// probeAt returns when a degraded store is next probed, or zero when cfg's store is healthy.
func (s *Scheduler) probeAt(cfg *config.Config) time.Time {
	h := &s.health
	h.mu.Lock()
	defer h.mu.Unlock()
	record := h.down[storeOf(cfg).dir]
	switch {
	case record == nil:
		return time.Time{}
	case record.probed.IsZero():
		return time.Now()
	}
	return record.probed.Add(probeEvery)
}

// forgetStores drops the outage state of stores whose profiles this process no longer schedules.
func (s *Scheduler) forgetStores(profiles []string) {
	kept := map[string]bool{}
	for _, profile := range profiles {
		kept[storeOf(s.config.In(profile)).dir] = true
	}
	h := &s.health
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, records := range []map[string]*Degraded{h.down, h.ended} {
		for dir := range records {
			if !kept[dir] {
				delete(records, dir)
			}
		}
	}
}

// Degraded returns a copy of the ongoing outage of cfg's job store in this process, or nil when its writes land.
func (s *Scheduler) Degraded(cfg *config.Config) *Degraded {
	h := &s.health
	h.mu.Lock()
	defer h.mu.Unlock()
	record := h.down[storeOf(cfg).dir]
	if record == nil {
		return nil
	}
	out := *record
	out.skipped = map[string]bool{}
	for key := range record.skipped {
		out.skipped[key] = true
	}
	out.sites = nil
	return &out
}

// StoreReport describes whether a job store accepts writes.
type StoreReport struct {
	Writable bool
	Error    string
	// Since is when the outage began, or when jobs.json was last written when only a probe saw the failure.
	Since time.Time
	Fix   string
	// Skipped counts runs held during the outage, as this process saw them.
	Skipped int
	// Free is the space this process can still write, or -1 when unknown; Low reports it is under LowFree.
	Free int64
	Low  bool
}

// StoreHealth reports cfg's job store: the outage this process recorded when it schedules the profile, or a write probe otherwise,
// because another process cannot see this process's record or trust markers in a folder nobody can write.
func (s *Scheduler) StoreHealth(cfg *config.Config) StoreReport {
	dir := storeOf(cfg).dir
	report := StoreReport{Writable: true, Free: -1}
	if fsx.IsDir(dir) {
		report.Free = freeBytes(dir)
		report.Low = report.Free >= 0 && report.Free < LowFree
	}
	if record := s.Degraded(cfg); record != nil {
		report.Writable, report.Error, report.Since, report.Fix, report.Skipped = false, record.Error, record.Since, fixOf(dir), record.Skipped()
		return report
	}
	if s.host.Claimed(cfg.Profile()) {
		return report
	}
	return s.ProbeStore(cfg)
}

// ProbeStore probes cfg's job store with a write shaped like a jobs.json save and reports the result.
func (s *Scheduler) ProbeStore(cfg *config.Config) StoreReport {
	store := storeOf(cfg)
	report := StoreReport{Writable: true, Free: -1}
	if fsx.IsDir(store.dir) {
		report.Free = freeBytes(store.dir)
		report.Low = report.Free >= 0 && report.Free < LowFree
	}
	err := probeStore(store.dir)
	if err == nil {
		return report
	}
	report.Writable, report.Error, report.Fix = false, strs.Full(err.Error()), fixOf(store.dir)
	if info, statErr := os.Stat(store.path()); statErr == nil {
		report.Since = info.ModTime()
	}
	return report
}

// probeStore checks that a jobs.json save would land in dir, returning nil when it would or when the store does not exist yet. It stages
// a payload the size of the current jobs.json plus a page beside the real save target and syncs it, so a full, over-quota or read-only
// target fails here the way the save would. It also refuses when jobs.json or the store lock exists but cannot be written.
func probeStore(dir string) error {
	if !fsx.IsDir(dir) {
		return nil
	}
	jobs := filepath.Join(dir, "jobs.json")
	size := int64(4096)
	if info, err := os.Stat(jobs); err == nil {
		size += info.Size()
	}
	target := jobs
	if resolved, err := filepath.EvalSymlinks(jobs); err == nil {
		target = resolved
	}
	for _, path := range []string{target, filepath.Join(dir, ".jobs.lock")} {
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return err
		default:
			f.Close()
		}
	}
	probe, err := os.CreateTemp(filepath.Dir(target), ".probe-*")
	if err != nil {
		return err
	}
	defer os.Remove(probe.Name())
	chunk := make([]byte, min(size, 64<<10))
	for left := size; left > 0; left -= int64(len(chunk)) {
		if _, err := probe.Write(chunk[:min(left, int64(len(chunk)))]); err != nil {
			probe.Close()
			return err
		}
	}
	if err := probe.Sync(); err != nil {
		probe.Close()
		return err
	}
	return probe.Close()
}

// StoreWords formats a store report for status and notices.
func StoreWords(report StoreReport) string {
	if report.Writable {
		return "accepts writes"
	}
	words := "cannot be written: " + report.Error
	if !report.Since.IsZero() {
		words += fmt.Sprintf(" Since %s.", report.Since.Local().Format(time.DateTime))
	}
	if report.Skipped > 0 {
		words += " " + strs.Count(report.Skipped, "run") + " held."
	}
	return words
}
