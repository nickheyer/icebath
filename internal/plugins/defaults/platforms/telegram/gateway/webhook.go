package gateway

import (
	"context"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	telegramconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// webhookWait bounds one-off webhook helper requests executed outside a live connection.
const webhookWait = 10 * time.Second

// Webhook returns the Telegram webhook URL registered for the profile's bot, or empty if unconfigured or unset.
func Webhook(ctx context.Context, cfg *config.Config) (string, error) {
	var info struct {
		URL string `json:"url"`
	}
	if err := callOutside(ctx, cfg, "getWebhookInfo", nil, &info); err != nil {
		return "", err
	}
	return info.URL, nil
}

// DeleteWebhook removes the bot's Telegram webhook while preserving pending updates.
func DeleteWebhook(ctx context.Context, cfg *config.Config) error {
	return callOutside(ctx, cfg, "deleteWebhook", map[string]any{"drop_pending_updates": false}, nil)
}

// callOutside invokes a Bot API method using profile configuration without creating a persistent connection.
func callOutside(ctx context.Context, cfg *config.Config, method string, params, out any) error {
	token := strings.TrimSpace(cfg.GetString(telegramconfig.Token))
	if token == "" {
		return nil
	}
	base, _ := addresses(cfg.GetString(telegramconfig.BaseURL), cfg.GetString(telegramconfig.FileURL), token)
	logger := log.With().Str("app", telegramconfig.Name).Logger()
	env, ways := reach(cfg, gateway.Env(cfg), base, &logger)
	ctx, cancel := context.WithTimeout(ctx, webhookWait)
	defer cancel()
	// Reuse bot.call so flood waits and token scrubbing match the connected bot behavior.
	return (&bot{base: base, token: token, client: caller(env, ways)}).call(ctx, method, params, out)
}

// reach constructs the proxy-aware HTTP environment and optional fallback IP router for Telegram requests.
func reach(cfg *config.Config, env httpx.Env, base string, logger *zerolog.Logger) (httpx.Env, *paths) {
	if proxy := strings.TrimSpace(cfg.GetString(telegramconfig.Proxy)); proxy != "" {
		profile := env
		env = func(name string) string {
			switch name {
			case "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy":
				return proxy
			case "NO_PROXY", "no_proxy":
				return ""
			}
			return profile(name)
		}
	}
	var listed []string
	for _, address := range cfg.GetStringSlice(telegramconfig.Fallbacks) {
		if address = strings.TrimSpace(address); address != "" {
			listed = append(listed, address)
		}
	}
	fallbacks := usable(listed)
	if len(fallbacks) < len(listed) {
		logger.Warn().Strs("listed", listed).Strs("kept", fallbacks).
			Msg("Skipping non-public IPv4 fallback addresses")
	}
	discover := cfg.GetBool(telegramconfig.Discover)
	if !telegrams(base) || len(fallbacks) == 0 && !discover {
		return env, nil
	}
	return env, &paths{env: env, listed: fallbacks, discover: discover, limit: cfg.GetDuration(telegramconfig.DiscoverLimit), log: logger}
}
