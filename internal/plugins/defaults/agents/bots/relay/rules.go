package relay

import (
	"context"
	"errors"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// Refreshes Bot Session prompts when teammate rules no longer match the current roster, peers, or settings.
func (r *Relay) rules(ctx context.Context) {
	names, err := r.bots.Profiles()
	if err != nil {
		log.Debug().Err(err).Msg("Could not list profiles to refresh Bot Session prompts")
		return
	}
	for _, name := range names {
		if ctx.Err() != nil {
			return
		}
		ruled, err := r.Ruled(ctx, name)
		if err != nil || ruled {
			continue
		}
		if err := r.Rule(ctx, name); err != nil {
			log.Warn().Str("profile", name).Err(err).Msg("Could not rebuild Bot Session prompt for current roster")
			continue
		}
		log.Info().Str("profile", name).Msg("Rebuilt Bot Session prompt after teammate change")
	}
}

// Ruled reports whether the profile's stored Bot Session prompt matches its current teammate rules.
// Returns true if the profile has no Bot Session or no stored prompt yet.
func (r *Relay) Ruled(ctx context.Context, name string) (bool, error) {
	chat, err := r.Chat(ctx, name, false)
	if err != nil || chat == nil {
		return true, err
	}
	store, err := r.host.Store(r.config.In(name))
	if err != nil {
		return true, err
	}
	kept, err := store.SystemPrompt(ctx, chat.GetId())
	if err != nil || kept == "" {
		return true, err
	}
	want := r.bots.Rules(ctx, sessions.Settings(r.config, chat))
	if want == "" {
		return !strings.Contains(kept, roster.Heading), nil
	}
	return strings.Contains(kept, want), nil
}

// Rule marks the profile's Bot Session prompt for rebuild before its next reply.
func (r *Relay) Rule(ctx context.Context, name string) error {
	chat, err := r.Chat(ctx, name, false)
	if err != nil || chat == nil {
		return err
	}
	cfg := r.config.In(name)
	store, err := r.host.Store(cfg)
	if err != nil {
		return err
	}
	if _, _, err := store.RefreshPrompts(ctx, chat.GetId()); err != nil {
		return err
	}
	if err := r.prompts.Refresh(ctx, cfg, chat.GetId()); err != nil && !errors.Is(err, prompt.ErrNoKeeper) {
		return err
	}
	return nil
}
