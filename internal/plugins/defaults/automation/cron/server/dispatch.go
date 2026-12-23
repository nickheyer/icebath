package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// A dispatch hold is a stretch when this process schedules a profile but does not start its due jobs: the profile is paused, or the
// scheduler stopped while icebath drains active runs before exiting. A one-time job that came due during a hold counts its grace from
// the end of the hold instead of its due time, so it runs once when dispatch resumes, while a hold that never ended within the grace
// still retires it. The hold is stamped in the job store so it crosses a restart.

// heldFile is the dispatch hold record in a profile's job store.
const heldFile = "dispatch_held.json"

const (
	// holdSlack is how much longer a hold may have lasted than its last stamp. A held profile is stamped again at least this often.
	holdSlack = time.Minute
	// holdMost bounds the extension: only a one-time job due within this long of the hold's end is extended, because a pause has no
	// time limit and a reminder due hours into it is stale.
	holdMost = 30 * time.Minute
)

// dispatchHold is the stamped span of the current or last hold of a store.
type dispatchHold struct {
	Since time.Time `json:"since"`
	Last  time.Time `json:"last"`
}

// readHold reads the hold record of the store in dir.
func readHold(dir string) (dispatchHold, bool) {
	data, err := os.ReadFile(filepath.Join(dir, heldFile))
	if err != nil {
		return dispatchHold{}, false
	}
	var held dispatchHold
	if json.Unmarshal(data, &held) != nil || held.Since.IsZero() || held.Last.IsZero() {
		return dispatchHold{}, false
	}
	return held, true
}

// writeHold stamps the hold record of the store in dir. A store that does not exist yet has no jobs to hold, and an unwritable store
// is reported by store health, so failures are left to it.
func writeHold(dir string, held dispatchHold) {
	if !fsx.IsDir(dir) {
		return
	}
	data, err := json.Marshal(held)
	if err == nil {
		fsx.Replace(filepath.Join(dir, heldFile), data, 0o600)
	}
}

// noteHeld records that dispatch for cfg's store is held at now. A hold another process was still stamping continues, and anything older
// starts a new hold. The start is kept in memory so a failed write mid-hold cannot reset it.
func (s *Scheduler) noteHeld(cfg *config.Config, now time.Time) {
	dir := storeOf(cfg).dir
	s.mu.Lock()
	since, ok := s.holding[dir]
	if !ok {
		since = now
		if held, found := readHold(dir); found && now.Sub(held.Last) <= 2*holdSlack {
			since = held.Since
		}
		s.holding[dir] = since
	}
	s.mu.Unlock()
	writeHold(dir, dispatchHold{Since: since, Last: now})
}

// noteDispatching ends this process's hold on cfg's store, stamping when it ended.
func (s *Scheduler) noteDispatching(cfg *config.Config, now time.Time) {
	dir := storeOf(cfg).dir
	s.mu.Lock()
	since, ok := s.holding[dir]
	delete(s.holding, dir)
	s.mu.Unlock()
	if ok {
		writeHold(dir, dispatchHold{Since: since, Last: now})
	}
}

// heldNow stamps every hold this process still has open at now without ending it, for a scheduler that stops holding while the
// process exits.
func (s *Scheduler) heldNow(now time.Time) {
	s.mu.Lock()
	open := make(map[string]time.Time, len(s.holding))
	for dir, since := range s.holding {
		open[dir] = since
	}
	s.mu.Unlock()
	for dir, since := range open {
		writeHold(dir, dispatchHold{Since: since, Last: now})
	}
}

// holds reports whether this process has an open hold.
func (s *Scheduler) holds() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.holding) > 0
}

// graceStart returns when a one-time job due at due starts its grace of allowed in the store at dir: the end of a hold it came due in,
// or its due time otherwise.
func graceStart(dir string, due time.Time, allowed time.Duration) time.Time {
	held, ok := readHold(dir)
	if !ok || due.Before(held.Since.Add(-allowed)) || due.After(held.Last.Add(holdSlack)) || due.Before(held.Last.Add(-holdMost)) {
		return due
	}
	if end := held.Last.Add(holdSlack); end.After(due) {
		return end
	}
	return due
}

// Close stamps the end of every hold this process still has open as it exits. The record stays in the store, so the next process
// counts the one-time jobs that came due while icebath stopped from the end of this hold.
func (s *Scheduler) Close() error {
	s.heldNow(time.Now())
	return nil
}
