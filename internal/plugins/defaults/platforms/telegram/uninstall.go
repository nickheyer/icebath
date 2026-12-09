package telegram

import (
	"context"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	telegramconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	telegramgateway "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/gateway"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type left struct{}

func registerUninstall(registry *uninstall.Registry) {
	registry.Register(left{})
}

// Leftovers returns the webhook that Telegram stores for each profile's bot when the profile's settings make icebath set a webhook.
// Telegram keeps posting to that address after icebath is removed, and other programs can't poll the bot until the webhook is deleted, so
// it is deleted with the profile's data.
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
			log.Warn().Err(err).Str("profile", name).Msg("A profile's Telegram webhook could not be checked for an uninstall")
			// Webhook hides the token in every failure, and the failure says whether Telegram refused the call, the Bot API server
			// redirected it or nothing answered
			out = append(out, uninstall.Leftover{Title: "Telegram webhook", Part: uninstall.Data, Profile: name,
				Kept: "The webhook was not checked. " + strs.Full(strs.Line(err.Error()))})
		case hook != "":
			out = append(out, uninstall.Leftover{Title: "Telegram webhook", Where: hook, Part: uninstall.Data, Profile: name,
				Remove: func(ctx context.Context) error { return telegramgateway.DeleteWebhook(ctx, of) }})
		}
	}
	return out
}
