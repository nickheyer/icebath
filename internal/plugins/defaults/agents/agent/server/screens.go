package server

import (
	"context"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/botdesktop"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

// screens propagates Bot Desktop status and lease updates to active profile runs.
type screens struct {
	agent   *Agent
	desktop *botdesktop.Registry
}

func (s screens) Changed(cfg *config.Config, event botdesktop.Event) {
	switch event.Kind {
	case botdesktop.Runtime:
	case botdesktop.Leased:
		// Lease events only carry the holder, so fetch current display status.
		host := s.desktop.Host()
		if host == nil {
			return
		}
		published, err := host.Published(context.Background(), cfg)
		if err != nil {
			log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("Failed to read Bot Desktop status for turn note")
			return
		}
		event.Running, event.Display = published["DISPLAY"] != "", published["DISPLAY"]
	default:
		return
	}
	note := botdesktop.Note(event.Running, event.Display, event.Lease.Holder)
	if note == "" {
		return
	}
	for _, r := range s.agent.held() {
		r.mu.Lock()
		if r.profile == cfg.Profile() {
			r.screen = note
		}
		r.mu.Unlock()
	}
}

// screenNote returns and clears any pending Bot Desktop status update for the next turn.
func (r *run) screenNote() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	note := r.screen
	r.screen = ""
	return note
}
