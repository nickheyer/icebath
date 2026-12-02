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

// What became of an event a stop of icebath held: it is kept, and runs once the stop is lifted
const statusHeld = "held"

// What the sender of an event a stop of icebath held is told, and what the list of events says of it
const heldReason = "icebath is paused, so the event is kept and runs once the stop is lifted."

// End of the file of an event being taken up, which one icebath alone takes
const takingExt = ".taking"

// One event a stop of icebath held, as it came: the webhook, the ids, the headers and the body, kept in the profile's folder
type heldEvent struct {
	Hook   string      `json:"hook"`
	ID     string      `json:"id"`
	Entry  string      `json:"entry"`
	Header http.Header `json:"header"`
	Body   []byte      `json:"body"`
	At     time.Time   `json:"at"`
}

// Hands over whether a stop of icebath holds the work of a profile: its events are then kept as they come, and run once it is lifted
func (s *Service) Pausing(held func(profile string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pausing = held
}

// Whether a stop of icebath holds the work of the profile now
func (s *Service) paused(profile string) bool {
	s.mu.Lock()
	held := s.pausing
	s.mu.Unlock()
	return held != nil && held(profile)
}

// Folder of the events of the profile a stop of icebath held
func heldFolder(cfg *config.Config) string {
	return filepath.Join(folder(cfg), "held")
}

// Keeps the event as it came while a stop of icebath holds the profile
func (s *Service) hold(cfg *config.Config, hook *Hook, header http.Header, body []byte, id, entry string) error {
	data, err := json.Marshal(heldEvent{Hook: hook.Name, ID: id, Entry: entry, Header: header, Body: body, At: time.Now()})
	if err != nil {
		return err
	}
	return fsx.Write(filepath.Join(heldFolder(cfg), entry+".json"), data, 0o600)
}

// How many events of the profile a stop of icebath holds now
func (s *Service) Held(cfg *config.Config) int {
	entries, err := os.ReadDir(heldFolder(cfg))
	if err != nil {
		return 0
	}
	held := 0
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") {
			held++
		}
	}
	return held
}

// Takes up the events a lifted stop held of the profile, of every profile this icebath runs the events of for a stop of everything, those of
// a profile another stop still holds left kept: each run as it would have as it came, oldest first, taken by one icebath alone
func (s *Service) RunHeld(ctx context.Context, profile string) {
	profiles := []string{profile}
	if profile == "" {
		profiles = s.host.Scheduled()
	}
	for _, name := range profiles {
		if name == "" || !s.host.Scheduling(name) || s.paused(name) {
			continue
		}
		s.runHeldOf(ctx, s.config.In(name))
	}
}

// Runs the events of the profile a stop held, oldest first, each told in the list of events as what became of it
func (s *Service) runHeldOf(ctx context.Context, cfg *config.Config) {
	dir := heldFolder(cfg)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Warn().Str("profile", cfg.Profile()).Err(err).Msg("The webhook events kept while icebath was paused could not be read")
		}
		return
	}
	var events []heldEvent
	var paths []string
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if !strings.HasSuffix(entry.Name(), ".json") || os.Rename(path, path+takingExt) != nil {
			continue
		}
		data, err := os.ReadFile(path + takingExt)
		var event heldEvent
		if err == nil {
			err = json.Unmarshal(data, &event)
		}
		if err != nil {
			log.Warn().Str("path", path).Err(err).Msg("A webhook event kept while icebath was paused does not read, so it is dropped")
			os.Remove(path + takingExt)
			continue
		}
		events, paths = append(events, event), append(paths, path+takingExt)
	}
	order := make([]int, len(events))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return events[a].At.Compare(events[b].At) })
	journal := journalOf(cfg)
	for _, i := range order {
		event := events[i]
		result := s.retake(ctx, cfg, event)
		journal.update(ctx, event.Entry, func(r *Received) {
			r.Status, r.Reason, r.Code, r.Run = result.status, result.reason, result.code, result.run
		})
		if err := os.Remove(paths[i]); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Warn().Str("path", paths[i]).Err(err).Msg("A webhook event taken up after a stop of icebath could not be removed")
		}
	}
}

// What becomes of an event a stop held once it is taken up: what the webhook does with it, or why it can't run now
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
		return answered{code: http.StatusForbidden, status: statusRefused, reason: "The webhook was turned off while icebath was paused."}
	case hook.Problem != "":
		return answered{code: http.StatusServiceUnavailable, status: statusFailed, reason: "The route is declared in the settings and does " +
			"not read: " + hook.Problem}
	}
	payload, ok := parseBody(event.Body)
	if !ok {
		return answered{code: http.StatusBadRequest, status: statusFailed, reason: "The event was neither JSON nor a form."}
	}
	if hook.Owner != "" {
		taken, code, _, done := s.owned(ctx, cfg, hook, payload, journalOf(cfg), event.ID)
		if done {
			return answered{code: code, status: statusReceived, reason: strs.Full(taken.Display)}
		}
		return s.takeOwned(cfg, hook, taken, eventType(event.Header, payload), event.ID, event.Entry)
	}
	return s.take(ctx, cfg, hook, event.Header, payload, eventType(event.Header, payload), event.ID, event.Entry)
}
