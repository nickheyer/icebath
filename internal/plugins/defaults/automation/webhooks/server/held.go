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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// statusHeld marks events queued while icebath is paused.
const statusHeld = "held"

// heldReason is returned to senders and recorded in the delivery journal for held events.
const heldReason = "icebath is paused; the event is queued and will run when resumed."

// takingExt is the suffix appended to claim a held event file for processing.
const takingExt = ".taking"

// heldEvent stores a raw webhook request captured while icebath is paused.
type heldEvent struct {
	Hook   string      `json:"hook"`
	ID     string      `json:"id"`
	Entry  string      `json:"entry"`
	Header http.Header `json:"header"`
	Body   []byte      `json:"body"`
	Count  int         `json:"count,omitempty"`
	At     time.Time   `json:"at"`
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

// holdCount writes a raw or coalesced webhook event to disk while the profile is paused.
func (s *Service) holdCount(cfg *config.Config, hook *Hook, header http.Header, body []byte, id, entry string, count int) error {
	data, err := json.Marshal(heldEvent{Hook: hook.Name, ID: id, Entry: entry, Header: header, Body: body, Count: max(count, 1),
		At: time.Now()})
	if err != nil {
		return err
	}
	return fsx.Write(filepath.Join(heldFolder(cfg), entry+".json"), data, 0o600)
}

// Held returns the number of queued events for the profile.
func (s *Service) Held(cfg *config.Config) int {
	entries, err := os.ReadDir(heldFolder(cfg))
	if err != nil {
		return 0
	}
	held := 0
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".json"+takingExt) {
			held++
		}
	}
	return held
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
	dir := heldFolder(cfg)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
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
			log.Warn().Str("path", path).Err(err).Msg("Dropping unreadable held webhook event")
			os.Remove(path)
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
	journal := journalOf(cfg)
	for _, item := range items {
		if ctx.Err() != nil || !s.host.Scheduling(cfg.Profile()) || s.paused(cfg.Profile()) {
			return
		}
		taking := item.path + takingExt
		if os.Rename(item.path, taking) != nil {
			continue
		}
		if ctx.Err() != nil || s.paused(cfg.Profile()) {
			_ = os.Rename(taking, item.path)
			return
		}
		result := s.retake(ctx, cfg, item.event)
		journal.update(ctx, item.event.Entry, func(r *Received) {
			r.Status, r.Reason, r.Code, r.Run = result.status, result.reason, result.code, result.run
		})
		if err := os.Remove(taking); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Warn().Str("path", taking).Err(err).Msg("Failed to remove replayed held webhook event")
		}
	}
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
		taken, code, _, done := s.owned(ctx, cfg, hook, payload, journalOf(cfg), event.ID)
		if done {
			return answered{code: code, status: statusReceived, reason: strs.Full(taken.Display)}
		}
		return s.takeOwned(cfg, hook, taken, eventType(event.Header, payload), event.ID, event.Entry)
	}
	return s.take(ctx, cfg, hook, event.Header, event.Body, payload, eventType(event.Header, payload), event.ID, event.Entry,
		max(event.Count, 1))
}
