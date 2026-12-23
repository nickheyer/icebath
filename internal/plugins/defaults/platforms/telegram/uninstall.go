package telegram

import (
	"context"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	telegramconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	telegramgateway "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/telegram/gateway"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type left struct{}

func registerUninstall(registry *uninstall.Registry) {
	registry.Register(left{})
}

// Leftovers returns any configured Telegram webhook so uninstall removes it when deleting profile data.
// Leaving a webhook active causes Telegram to keep posting to the old URL and blocks polling.
func (left) Leftovers(ctx context.Context, cfg *config.Config) []uninstall.Leftover {
	names, err := profile.Names(cfg)
	if err != nil {
		return nil
	}
	var out []uninstall.Leftover
	for _, name := range names {
		of := cfg.In(name)
		if strings.TrimSpace(of.GetString(telegramconfig.Token)) == "" || strings.TrimSpace(of.GetString(telegramconfig.WebhookURL)) == "" {
			continue
		}
		hook, err := telegramgateway.Webhook(ctx, of)
		switch {
		case err != nil:
			log.Warn().Err(err).Str("profile", name).Msg("Failed to check Telegram webhook for uninstall")
			// Webhook scrubs the token from all returned errors.
			out = append(out, uninstall.Leftover{Title: "Telegram webhook", Part: uninstall.Data, Profile: name,
				Kept: "The webhook was not checked. " + strs.Full(strs.Line(err.Error()))})
		case hook != "":
			out = append(out, uninstall.Leftover{Title: "Telegram webhook", Where: hook, Part: uninstall.Data, Profile: name,
				Remove: func(ctx context.Context) error { return telegramgateway.DeleteWebhook(ctx, of) }})
		}
	}
	return out
}
