package server

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webhooksconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// statusHeld marks events queued while icebath is paused.
const statusHeld = "held"

// heldReason is returned to senders and recorded in the delivery journal for held events.
const heldReason = "icebath is paused, so the event is queued and runs once icebath resumes."

// takingExt is the suffix appended to claim a held event file for processing.
const takingExt = ".taking"

// errHeldFull reports that the profile's paused webhook queue has reached its event or byte limit.
var errHeldFull = errors.New("The paused queue for this profile is full. Retry after it is resumed.")

// heldEvent stores a raw webhook request captured while icebath is paused.
type heldEvent struct {
	Hook   string      `json:"hook"`
	ID     string      `json:"id"`
	Entry  string      `json:"entry"`
	Header http.Header `json:"header"`
	Body   []byte      `json:"body"`
	Count  int         `json:"count,omitempty"`
	At     time.Time   `json:"at"`
	// Dispatching records when replay began processing this event, persisted before dispatch so a subsequent restart
	// checks whether a run already started.
	Dispatching time.Time `json:"dispatching,omitzero"`
}

// Pausing sets the callback that reports whether a profile is currently paused.
func (s *Service) Pausing(held func(profile string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pausing = held
}

// paused reports whether the profile is currently paused.
func (s *Service) paused(profile string) bool {
	s.mu.Lock()
	held := s.pausing
	s.mu.Unlock()
	return held != nil && held(profile)
}

// heldFolder returns the directory storing held events for a profile.
func heldFolder(cfg *config.Config) string {
	return filepath.Join(folder(cfg), "held")
}

// hold writes a raw webhook event to disk while the profile is paused.
func (s *Service) hold(cfg *config.Config, hook *Hook, header http.Header, body []byte, id, entry string) error {
	return s.holdCount(cfg, hook, header, body, id, entry, 1)
}

// holdCount writes a raw or coalesced webhook event to disk while the profile is paused, refusing writes past the queue limits.
func (s *Service) holdCount(cfg *config.Config, hook *Hook, header http.Header, body []byte, id, entry string, count int) error {
	data, err := json.Marshal(heldEvent{Hook: hook.Name, ID: id, Entry: entry, Header: header, Body: body, Count: max(count, 1),
		At: time.Now()})
	if err != nil {
		return err
	}
	dir := heldFolder(cfg)
	release, err := fsx.Lock(context.Background(), filepath.Join(folder(cfg), ".hold.lock"), lockWait)
	if err != nil {
		return err
	}
	defer release()
	queued, used, err := heldStats(dir)
	if err != nil {
		return err
	}
	most := cfg.GetInt(webhooksconfig.HeldMost)
	budget := cast.ToInt64(cfg.Get(webhooksconfig.HeldBytes))
	if (most > 0 && queued >= most) || (budget > 0 && used+int64(len(data)) > budget) {
		return errHeldFull
	}
	return fsx.Write(filepath.Join(dir, entry+".json"), data, 0o600)
}

// heldStats returns the count and total byte size of queued event files in dir. Missing directories return zero without error.
func heldStats(dir string) (int, int64, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	var count int
	var size int64
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") && !strings.HasSuffix(name, ".json"+takingExt) {
			continue
		}
		count++
		if info, err := entry.Info(); err == nil && !info.IsDir() {
			size += info.Size()
		}
	}
	return count, size, nil
}

// HeldUsage returns the number and total byte size of queued events for the profile.
func (s *Service) HeldUsage(cfg *config.Config) (int, int64) {
	count, size, err := heldStats(heldFolder(cfg))
	if err != nil {
		return 0, 0
	}
	return count, size
}

// Held returns the number of queued events for the profile.
func (s *Service) Held(cfg *config.Config) int {
	count, _ := s.HeldUsage(cfg)
	return count
}

// Unread returns how many of the profile's queued events the last replay could not read and left where they are, and the folder
// they are in.
func (s *Service) Unread(cfg *config.Config) (int, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.unread[cfg.Profile()]), heldFolder(cfg)
}

// RunHeld replays queued events for profile (or all active profiles if empty) in chronological order.
func (s *Service) RunHeld(ctx context.Context, profile string) {
	profiles := []string{profile}
	if profile == "" {
		profiles = s.host.Scheduled()
	}
	for _, name := range profiles {
		if ctx.Err() != nil {
			return
		}
		if name == "" || !s.host.Scheduling(name) || s.paused(name) {
			continue
		}
		s.runHeldOf(ctx, s.config.In(name))
	}
}

// runHeldOf replays queued events for a single profile oldest first and updates their journal entries.
func (s *Service) runHeldOf(ctx context.Context, cfg *config.Config) {
	if s.Held(cfg) == 0 {
		s.mu.Lock()
		delete(s.unread, cfg.Profile())
		s.mu.Unlock()
		return
	}
	dir := heldFolder(cfg)
	// A concurrent resume or a previous schedule owner may still be using a .taking file.
	release, free, err := fsx.TryLock(filepath.Join(dir, "replay.lock"))
	if err != nil {
		log.Warn().Str("profile", cfg.Profile()).Err(err).Msg("Failed to lock held webhook events")
		return
	}
	if !free {
		return
	}
	defer release()
	if ctx.Err() != nil || !s.host.Scheduling(cfg.Profile()) || s.paused(cfg.Profile()) {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			s.mu.Lock()
			delete(s.unread, cfg.Profile())
			s.mu.Unlock()
		} else {
			log.Warn().Str("profile", cfg.Profile()).Err(err).Msg("Failed to read held webhook events")
		}
		return
	}
	// Recover any orphaned .taking files left by an earlier interrupted replay before listing queued events.
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json"+takingExt) {
			continue
		}
		taking := filepath.Join(dir, entry.Name())
		restored := strings.TrimSuffix(taking, takingExt)
		if !fsx.Exists(restored) {
			_ = os.Rename(taking, restored)
		}
	}
	entries, err = os.ReadDir(dir)
	if err != nil {
		return
	}
	type queued struct {
		event heldEvent
		path  string
	}
	var items []queued
	// Keeps unreadable event files for future retries without blocking other queued events (e.g., wrong permissions or a directory
	// at the event path), warning once per file until its error changes.
	unread := map[string]string{}
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.unread == nil {
			s.unread = map[string]map[string]string{}
		}
		if len(unread) == 0 {
			delete(s.unread, cfg.Profile())
		} else {
			s.unread[cfg.Profile()] = unread
		}
	}()
	s.mu.Lock()
	warned := s.unread[cfg.Profile()]
	s.mu.Unlock()
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if unread[path] = err.Error(); warned[path] != unread[path] {
				log.Warn().Str("path", path).Err(err).Msg("Held webhook event could not be read. Keeping it to retry on future replays")
			}
			continue
		}
		var event heldEvent
		if err := json.Unmarshal(data, &event); err != nil {
			log.Warn().Str("path", path).Err(err).Msg("Dropping unreadable held webhook event")
			os.Remove(path)
			continue
		}
		items = append(items, queued{event: event, path: path})
	}
	slices.SortStableFunc(items, func(a, b queued) int { return a.event.At.Compare(b.event.At) })
	journal := s.journal(cfg)
	for _, item := range items {
		if ctx.Err() != nil || !s.host.Scheduling(cfg.Profile()) || s.paused(cfg.Profile()) {
			return
		}
		taking := item.path + takingExt
		if os.Rename(item.path, taking) != nil {
			continue
		}
		if ctx.Err() != nil || !s.host.Scheduling(cfg.Profile()) || s.paused(cfg.Profile()) {
			_ = os.Rename(taking, item.path)
			return
		}
		// Process each event at most once. If replay crashed before deleting the file, check both the journal (for a
		// non-held status or run ID) and prior dispatch markers (run ledger or queued cron job) to avoid duplicate runs.
		if received, found := journal.find(item.event.Entry); found && (received.Status != statusHeld || received.Run != "") {
			s.replayed(taking)
			continue
		}
		if !item.event.Dispatching.IsZero() {
			if run, taken := s.acted(ctx, cfg, item.event); taken {
				journal.update(context.WithoutCancel(ctx), item.event.Entry, func(r *Received) {
					r.Status, r.Reason, r.Code, r.Run = statusAccepted, "", http.StatusAccepted, run
				})
				s.replayed(taking)
				continue
			}
		}
		item.event.Dispatching = time.Now()
		if data, err := json.Marshal(item.event); err == nil {
			err = fsx.Write(taking, data, 0o600)
			if err != nil {
				// The event is still acted on: left alone it would never run, and what the mark guards against needs the process
				// to stop within the next moments as well.
				log.Warn().Str("path", taking).Err(err).Msg("Failed to mark a held webhook event as being replayed")
			}
		}
		result := s.retake(ctx, cfg, item.event)
		if ctx.Err() != nil && result.run == "" && (result.status == statusFailed || result.status == statusIgnored) {
			_ = os.Rename(taking, item.path)
			return
		}
		journal.update(context.WithoutCancel(ctx), item.event.Entry, func(r *Received) {
			r.Status, r.Reason, r.Code, r.Run = result.status, result.reason, result.code, result.run
		})
		s.replayed(taking)
	}
}

// replayed deletes the file for a processed held event.
func (s *Service) replayed(taking string) {
	if err := os.Remove(taking); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Warn().Str("path", taking).Err(err).Msg("Failed to remove replayed held webhook event")
	}
}

// acted reports whether an interrupted replay already triggered a run for event, returning its run ID if found in the ledger.
// Checks both the run ledger (by eventKey) and any queued scheduled job for cron-triggered routes.
func (s *Service) acted(ctx context.Context, cfg *config.Config, event heldEvent) (run string, taken bool) {
	key := eventKey(event.Hook, event.Entry)
	if key == "" {
		return "", false
	}
	if attempts, err := s.host.Attempts(cfg, runner.Query{Kind: runner.KindRun, Event: key, Limit: 1}); err == nil && len(attempts) > 0 {
		return attempts[0].Run, true
	}
	hooks, err := s.routes(ctx, cfg)
	if err != nil {
		return "", false
	}
	if hook := hooks[normalName(event.Hook)]; hook != nil && hook.CronJob != "" {
		if scheduler, err := s.host.Scheduler(); err == nil {
			if took, err := scheduler.Took(ctx, cfg, hook.CronJob, key); err == nil && took {
				return "", true
			}
		}
	}
	return "", false
}

// retake dispatches a previously held event against the current webhook configuration.
func (s *Service) retake(ctx context.Context, cfg *config.Config, event heldEvent) answered {
	hooks, err := s.routes(ctx, cfg)
	if err != nil {
		return answered{code: http.StatusServiceUnavailable, status: statusFailed, reason: strs.Full(err.Error())}
	}
	hook := hooks[normalName(event.Hook)]
	switch {
	case hook == nil:
		return answered{code: http.StatusNotFound, status: statusFailed, reason: "The webhook was removed while icebath was paused."}
	case hook.Disabled:
		return answered{code: http.StatusForbidden, status: statusRefused, reason: "The webhook was disabled while icebath was paused."}
	case hook.Problem != "":
		return answered{code: http.StatusServiceUnavailable, status: statusFailed, reason: "The route is declared in the settings and is " +
			"invalid: " + hook.Problem}
	}
	payload, ok := parseBody(event.Body)
	if !ok {
		return answered{code: http.StatusBadRequest, status: statusFailed, reason: "Request body must be JSON or form-encoded."}
	}
	if hook.Owner != "" {
		taken, code, _, done := s.owned(ctx, cfg, hook, payload, s.journal(cfg), event.ID)
		if done {
			return answered{code: code, status: statusReceived, reason: strs.Full(taken.Display)}
		}
		return s.takeOwned(cfg, hook, taken, eventType(event.Header, payload), event.ID, event.Entry)
	}
	return s.take(ctx, cfg, hook, event.Header, event.Body, payload, eventType(event.Header, payload), event.ID, event.Entry,
		max(event.Count, 1))
}
