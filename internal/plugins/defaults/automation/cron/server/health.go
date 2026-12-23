package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// probeEvery sets the interval between write probes for a degraded store, and noticeRepeat sets the recovery flap debounce.
const (
	probeEvery   = time.Minute
	noticeRepeat = time.Hour
)

const (
	eventUnwritable = "unwritable"
	eventRecovered  = "recovered"
)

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

// health tracks job store outages and home-channel transition notices in this process.
type health struct {
	mu sync.Mutex
	// Ongoing outages by store directory, and just-ended outages retained until a due scan save lands so held one-time jobs still fire once
	down, ended map[string]*Degraded
	// Home-channel outage and recovery announcement state per store directory, plus chat connection subscription state
	notices   map[string]*storeNotice
	listening bool
}

// noticeItem represents one queued home-channel transition for a job store.
type noticeItem struct {
	event  string
	record Degraded
}

// storeNotice coordinates debounced, ordered home-channel transition notices for one canonical job store path.
type storeNotice struct {
	cfg *config.Config
	// Tracks whether the current outage owes a recovery notice once healthy and whether an outage notice reached a connected home chat
	announced, delivered bool
	timer                *time.Timer
	timerGen             uint64
	queue                []noticeItem
	running              bool
}

// storeKey returns the canonical path for dir, resolving symlinks when present so shared or symlinked cron directories share one record.
func storeKey(dir string) string {
	if resolved, err := fsx.Real(dir); err == nil {
		return resolved
	}
	return filepath.Clean(dir)
}

// copyDegraded clones d for asynchronous notice delivery.
func copyDegraded(d *Degraded) Degraded {
	if d == nil {
		return Degraded{}
	}
	out := *d
	out.skipped = make(map[string]bool, len(d.skipped))
	for key := range d.skipped {
		out.skipped[key] = true
	}
	out.sites = nil
	return out
}

// dispatchSites are writes whose failure throttles the next dispatch attempt.
var dispatchSites = sync.OnceValue(func() map[string]bool { return map[string]bool{"advance": true} })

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
// the profile. Later failures only update the record. Callers skip the dispatch that needed the write, so no job runs without a saved
// advance.
func (s *Scheduler) failedWrite(cfg *config.Config, err error, consequence, site string, held []*Job) {
	dir := storeKey(storeOf(cfg).dir)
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
	if dispatchSites()[site] || !record.probed.IsZero() {
		record.probed = time.Now()
	}
	record.Error = strs.Full(err.Error())
	for _, key := range runKeys(held) {
		record.skipped[key] = true
	}
	snapshot := copyDegraded(record)
	h.mu.Unlock()
	// The job list reports the health of the store, so clients hear the outage and the runs it holds.
	s.raise(cfg)
	switch {
	case entered:
		log.Warn().Str("profile", cfg.Profile()).Str("store", dir).Err(err).Str("site", site).
			Msg("Job store is unwritable, so " + consequence + ". Scheduled jobs are held until it accepts writes again, then each due job runs once")
		if s.host != nil {
			s.host.Tell(cfg, "Scheduled jobs are held because the job store cannot be written: "+snapshot.Error+" "+fixOf(dir)+
				" Each due job runs once when it accepts writes again.")
		}
		s.noteUnwritable(cfg, snapshot)
	case added:
		log.Info().Str("profile", cfg.Profile()).Str("store", dir).Err(err).Str("site", site).Msg("Job store is still unwritable, so " + consequence)
	}
}

// savedWrite records that a jobs.json save landed for cfg, ending any outage of its store.
func (s *Scheduler) savedWrite(cfg *config.Config) {
	dir := storeKey(storeOf(cfg).dir)
	h := &s.health
	h.mu.Lock()
	record := h.down[dir]
	var snapshot Degraded
	if record != nil {
		delete(h.down, dir)
		record.Recovered = time.Now()
		h.ended[dir] = record
		snapshot = copyDegraded(record)
	}
	h.mu.Unlock()
	if record == nil {
		return
	}
	s.raise(cfg)
	log.Warn().Str("profile", cfg.Profile()).Str("store", dir).Int("skipped", snapshot.Skipped()).
		Msg("Job store is writable again, and held runs catch up once per job")
	told := "The job store accepts writes again."
	if n := snapshot.Skipped(); n > 0 {
		told += " " + strs.Count(n, "held run") + " catch up once per job, following each job's catch-up setting."
	}
	if s.host != nil {
		s.host.Tell(cfg, told)
	}
	s.noteRecovered(cfg, snapshot)
}

// noteUnwritable cancels any pending recovery notice for snapshot.Store or queues an outage notice for connected home chats.
func (s *Scheduler) noteUnwritable(cfg *config.Config, snapshot Degraded) {
	if s.host == nil {
		return
	}
	s.listenHomes()
	h := &s.health
	h.mu.Lock()
	n := h.notice(snapshot.Store)
	if cfg != nil {
		n.cfg = cfg
	}
	start := false
	if n.timer != nil {
		// Cancelling the pending recovery leaves the prior outage notice in effect without duplicating it.
		n.timer.Stop()
		n.timer = nil
		n.timerGen++
	} else if !n.announced {
		n.announced = true
		n.queue = append(n.queue, noticeItem{event: eventUnwritable, record: snapshot})
		if !n.running {
			n.running = true
			start = true
		}
	}
	profile := noticeProfile(n.cfg)
	h.mu.Unlock()
	if start {
		s.host.Go(profile, func(ctx context.Context) { s.drainNotices(ctx, snapshot.Store) })
	}
}

// noteRecovered schedules a debounced recovery notice for snapshot.Store when an outage notice was announced.
func (s *Scheduler) noteRecovered(cfg *config.Config, snapshot Degraded) {
	if s.host == nil {
		return
	}
	h := &s.health
	h.mu.Lock()
	n := h.notices[snapshot.Store]
	if n == nil || !n.announced || n.timer != nil {
		h.mu.Unlock()
		return
	}
	if cfg != nil {
		n.cfg = cfg
	}
	n.timerGen++
	gen := n.timerGen
	n.timer = time.AfterFunc(noticeRepeat, func() { s.recoveryDue(snapshot.Store, gen, snapshot) })
	h.mu.Unlock()
}

// recoveryDue queues a recovery notice once the flap debounce elapses while the store remains announced.
func (s *Scheduler) recoveryDue(dir string, gen uint64, snapshot Degraded) {
	if s.host == nil {
		return
	}
	h := &s.health
	h.mu.Lock()
	n := h.notices[dir]
	if n == nil || n.timerGen != gen {
		h.mu.Unlock()
		return
	}
	n.timer = nil
	start := false
	if n.announced {
		n.queue = append(n.queue, noticeItem{event: eventRecovered, record: snapshot})
		if !n.running {
			n.running = true
			start = true
		}
	}
	profile := noticeProfile(n.cfg)
	h.mu.Unlock()
	if start {
		s.host.Go(profile, func(ctx context.Context) { s.drainNotices(ctx, dir) })
	}
}

// listenHomes subscribes once to chat app connection changes so a store that degraded before adapters connected announces once they do.
func (s *Scheduler) listenHomes() {
	h := &s.health
	h.mu.Lock()
	if h.listening || s.host == nil {
		h.mu.Unlock()
		return
	}
	h.listening = true
	h.mu.Unlock()
	stop := s.host.ListenHomes(s.homeMoved)
	if ctx := s.host.Context(); ctx != nil {
		context.AfterFunc(ctx, func() {
			stop()
			s.stopNotices()
		})
	}
}

// homeMoved queues an outage notice when a profile's chat app connection comes up while its job store is degraded and unannounced.
func (s *Scheduler) homeMoved(profile string) {
	if s.host == nil {
		return
	}
	cfg := s.host.Settings(profile)
	if cfg == nil {
		return
	}
	dir := storeKey(storeOf(cfg).dir)
	h := &s.health
	h.mu.Lock()
	record := h.down[dir]
	if record == nil {
		h.mu.Unlock()
		return
	}
	n := h.notice(dir)
	n.cfg = cfg
	start := false
	if !n.delivered && !slices.ContainsFunc(n.queue, func(item noticeItem) bool { return item.event == eventUnwritable }) {
		n.announced = true
		n.queue = append(n.queue, noticeItem{event: eventUnwritable, record: copyDegraded(record)})
		if !n.running {
			n.running = true
			start = true
		}
	}
	target := noticeProfile(n.cfg)
	h.mu.Unlock()
	if start {
		s.host.Go(target, func(ctx context.Context) { s.drainNotices(ctx, dir) })
	}
}

// stopNotices cancels all pending recovery debounce timers during runner shutdown.
func (s *Scheduler) stopNotices() {
	h := &s.health
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, n := range h.notices {
		if n.timer != nil {
			n.timer.Stop()
			n.timer = nil
			n.timerGen++
		}
		n.queue = nil
	}
}

// notice returns or creates the storeNotice entry for dir while h.mu is held.
func (h *health) notice(dir string) *storeNotice {
	if h.notices == nil {
		h.notices = map[string]*storeNotice{}
	}
	n := h.notices[dir]
	if n == nil {
		n = &storeNotice{}
		h.notices[dir] = n
	}
	return n
}

// noticeProfile extracts the profile name from cfg, or returns empty for the default profile.
func noticeProfile(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	return cfg.Profile()
}

// drainNotices delivers queued home-channel transitions for dir in order, re-checking live store state at delivery time.
func (s *Scheduler) drainNotices(ctx context.Context, dir string) {
	h := &s.health
	for {
		h.mu.Lock()
		n := h.notices[dir]
		if n == nil || len(n.queue) == 0 || ctx.Err() != nil {
			if n != nil {
				n.running = false
			}
			h.mu.Unlock()
			return
		}
		item := n.queue[0]
		n.queue = n.queue[1:]
		current := h.down[dir]
		degraded := current != nil
		var fallback *config.Config
		switch item.event {
		case eventUnwritable:
			if !degraded {
				// Store recovered before the outage notice was sent, so nothing is owed.
				n.announced = false
				n.delivered = false
				if n.timer != nil {
					n.timer.Stop()
					n.timer = nil
					n.timerGen++
				}
				h.mu.Unlock()
				continue
			}
			if n.delivered {
				h.mu.Unlock()
				continue
			}
			item.record = copyDegraded(current)
			fallback = n.cfg
			h.mu.Unlock()
			reached := s.broadcastStoreNotice(ctx, dir, fallback, item.event, unwritableWords(item.record))
			h.mu.Lock()
			if n = h.notices[dir]; n != nil {
				if reached {
					n.delivered = true
				} else {
					n.announced = false
					n.delivered = false
					if h.down[dir] == nil && n.timer != nil {
						n.timer.Stop()
						n.timer = nil
						n.timerGen++
					}
				}
			}
			h.mu.Unlock()
		case eventRecovered:
			if degraded || !n.announced || !n.delivered {
				if !degraded {
					n.announced = false
					n.delivered = false
				}
				h.mu.Unlock()
				continue
			}
			n.announced = false
			n.delivered = false
			fallback = n.cfg
			h.mu.Unlock()
			s.broadcastStoreNotice(ctx, dir, fallback, item.event, recoveredWords(item.record))
		default:
			h.mu.Unlock()
		}
	}
}

// broadcastStoreNotice posts words to connected home chats for every served profile sharing dir.
func (s *Scheduler) broadcastStoreNotice(ctx context.Context, dir string, fallback *config.Config, event, words string) bool {
	if s.host == nil {
		return false
	}
	cfgs := s.storeConfigs(dir, fallback)
	if len(cfgs) == 0 {
		return false
	}
	log.Info().Str("event", event).Str("store", dir).Msg("Broadcasting scheduled job store notice to home chats")
	reached := false
	for _, cfg := range cfgs {
		if s.warnProfileHomes(ctx, dir, event, cfg, words) {
			reached = true
		}
	}
	return reached
}

// warnProfileHomes delivers words to cfg's home chats while isolating panics so notice delivery never disrupts scheduler workers.
func (s *Scheduler) warnProfileHomes(ctx context.Context, dir, event string, cfg *config.Config, words string) (reached bool) {
	defer func() {
		if r := recover(); r != nil {
			log.Warn().Str("event", event).Str("store", dir).Str("profile", cfg.Profile()).Interface("panic", r).
				Msg("Scheduled job store notice failed")
		}
	}()
	return s.host.WarnHomes(ctx, cfg, words)
}

// storeConfigs returns settings for every scheduled profile using dir, including fallback when needed.
func (s *Scheduler) storeConfigs(dir string, fallback *config.Config) []*config.Config {
	seen := map[string]bool{}
	var out []*config.Config
	add := func(cfg *config.Config) {
		if cfg == nil {
			return
		}
		profile := cfg.Profile()
		if seen[profile] || storeKey(storeOf(cfg).dir) != dir {
			return
		}
		seen[profile] = true
		out = append(out, cfg)
	}
	if s.host != nil {
		for _, profile := range s.host.Scheduled() {
			add(s.host.Settings(profile))
		}
	}
	add(fallback)
	return out
}

// unwritableWords formats the home-chat warning for a job store outage.
func unwritableWords(record Degraded) string {
	detail := strings.TrimSpace(strings.TrimSuffix(record.Error, "."))
	if detail == "" {
		detail = "write failed"
	}
	return fmt.Sprintf("⚠️ Scheduled job store %s is not writable (%s) since %s. Scheduled jobs are skipped until it accepts writes "+
		"again. Fix: %s", record.Store, detail, record.Since.Local().Format(time.RFC3339), fixOf(record.Store))
}

// recoveredWords formats the home-chat recovery notice once a job store accepts writes again.
func recoveredWords(record Degraded) string {
	return fmt.Sprintf("✅ Scheduled job store %s is writable again after %s, catching up once per job.", record.Store,
		strs.Count(record.Skipped(), "skipped run"))
}

// scanned ends the recovery window of cfg's store once a due scan's save lands, so normal grace applies again.
func (s *Scheduler) scanned(cfg *config.Config) {
	h := &s.health
	h.mu.Lock()
	delete(h.ended, storeKey(storeOf(cfg).dir))
	h.mu.Unlock()
}

// blocked reports whether this check skips the dispatch writes for due jobs in cfg's store: the store is known unwritable and a probe
// at most once per probeEvery has not seen it accept a write. Held runs are recorded. Once the probe passes, the dispatch's own save
// confirms recovery or enters the outage again.
func (s *Scheduler) blocked(cfg *config.Config, due []*Job) bool {
	dir := storeKey(storeOf(cfg).dir)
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
	dir := storeKey(store.dir)
	h := &s.health
	h.mu.Lock()
	record := h.down[dir]
	due := record != nil && time.Since(record.probed) >= probeEvery
	if due {
		record.probed = time.Now()
	}
	h.mu.Unlock()
	if !due {
		return
	}
	err := probeStore(dir)
	if err == nil {
		if err = store.rewrite(ctx); err == nil {
			s.savedWrite(cfg)
			return
		}
	}
	h.mu.Lock()
	if current := h.down[dir]; current != nil {
		current.Error = strs.Full(err.Error())
	}
	h.mu.Unlock()
}

// covered reports whether a run due at due fell inside the current or just-ended outage of cfg's store, so it was held rather than
// missed.
func (s *Scheduler) covered(cfg *config.Config, due time.Time, allowed time.Duration) bool {
	dir := storeKey(storeOf(cfg).dir)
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
	record := h.down[storeKey(storeOf(cfg).dir)]
	switch {
	case record == nil:
		return time.Time{}
	case record.probed.IsZero():
		return time.Now()
	}
	return record.probed.Add(probeEvery)
}

// forgetStores drops outage records for stores on profiles this process no longer schedules.
func (s *Scheduler) forgetStores(profiles []string) {
	kept := map[string]bool{}
	for _, profile := range profiles {
		kept[storeKey(storeOf(s.config.In(profile)).dir)] = true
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
	for dir, n := range h.notices {
		if !kept[dir] {
			if n.timer != nil {
				n.timer.Stop()
				n.timer = nil
				n.timerGen++
			}
			n.queue = nil
			delete(h.notices, dir)
		}
	}
}

// Degraded returns a copy of any ongoing outage on cfg's job store in this process, or nil when writes land.
func (s *Scheduler) Degraded(cfg *config.Config) *Degraded {
	h := &s.health
	h.mu.Lock()
	defer h.mu.Unlock()
	record := h.down[storeKey(storeOf(cfg).dir)]
	if record == nil {
		return nil
	}
	out := copyDegraded(record)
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
	// Free is the space this process can still write, or -1 when unknown, and Low reports it is under LowFree.
	Free int64
	Low  bool
}

// StoreHealth reports cfg's job store: the outage this process recorded when it schedules the profile, or a write probe otherwise,
// because another process cannot see this process's record or trust markers in a folder nobody can write.
func (s *Scheduler) StoreHealth(cfg *config.Config) StoreReport {
	dir := storeKey(storeOf(cfg).dir)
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
	if resolved, err := fsx.Real(jobs); err == nil {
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
