package relay

import (
	"context"
	"errors"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// Keeps the prompt of every Bot Session in step with the teammate rules of its bot, as the roster, the titles and roles of the bots, the peers
// and the settings change: a prompt kept that lacks the rules as they stand now, or holds rules its bot no longer has, is built again at
// the next reply of its Bot Session. Each Bot Session found is marked as one on the way, as one made elsewhere comes unmarked
func (r *Relay) rules(ctx context.Context) {
	names, err := r.bots.Profiles()
	if err != nil {
		log.Debug().Err(err).Msg("The profiles could not be listed to keep the prompts of their Bot Sessions in step")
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
			log.Warn().Str("profile", name).Err(err).Msg("The prompt of a Bot Session could not be built again for the roster as it stands")
			continue
		}
		log.Info().Str("profile", name).Msg("The prompt of a Bot Session is built again, as its teammates changed")
	}
}

// Whether the prompt kept for the Bot Session of the profile holds the teammate rules of its bot as they stand, and none when its bot has
// none; true for a profile with no Bot Session or none of whose prompt is kept yet, which is built with the rules as they stand at its first
// reply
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

// Has the prompt of the Bot Session of the profile built again at its next reply, with the teammate rules as they stand then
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
	if _, err := store.RefreshPrompts(ctx, chat.GetId()); err != nil {
		return err
	}
	if err := r.prompts.Refresh(ctx, cfg, chat.GetId()); err != nil && !errors.Is(err, prompt.ErrNoKeeper) {
		return err
	}
	return nil
}
