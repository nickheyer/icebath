package gateway

import (
	"context"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	telegramconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// webhookWait limits one webhook call that runs outside a connected bot.
const webhookWait = 10 * time.Second

// Webhook returns the address Telegram posts the profile's bot messages to. It is empty when the profile has no bot token or Telegram
// has no webhook for the bot.
func Webhook(ctx context.Context, cfg *config.Config) (string, error) {
	var info struct {
		URL string `json:"url"`
	}
	if err := callOutside(ctx, cfg, "getWebhookInfo", nil, &info); err != nil {
		return "", err
	}
	return info.URL, nil
}

// DeleteWebhook makes Telegram stop posting the profile's bot messages to its webhook address. Messages waiting at Telegram stay there.
func DeleteWebhook(ctx context.Context, cfg *config.Config) error {
	return callOutside(ctx, cfg, "deleteWebhook", map[string]any{"drop_pending_updates": false}, nil)
}

// callOutside calls a Bot API method for the profile's bot without a connection. The token, the Bot API address, the proxy and the
// fallback addresses come from the profile's settings (reach), the same way the connected bot reads them. The token sits in the call
// address, so the call goes through caller and never follows a redirect, and every failure comes back without the token. callOutside
// does nothing when the profile has no token.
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
	// The call reads the answer, sits out a short flood wait and hides the token like every call of the connected bot (do)
	return (&bot{base: base, token: token, client: caller(env, ways)}).call(ctx, method, params, out)
}

// reach returns the environment for each Telegram request that the profile sends, and the ways to Telegram's own Bot API. The Telegram
// proxy setting replaces the profile proxy. The ways are nil unless base is Telegram's own Bot API and the settings list fallback
// addresses or turn on the DNS lookups. reach keeps only the fallback addresses that are public IPv4 addresses, and logs a warning that
// lists the others.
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
			Msg("The bot skips the fallback addresses that are not public IPv4 addresses")
	}
	discover := cfg.GetBool(telegramconfig.Discover)
	if !telegrams(base) || len(fallbacks) == 0 && !discover {
		return env, nil
	}
	return env, &paths{env: env, listed: fallbacks, discover: discover, limit: cfg.GetDuration(telegramconfig.DiscoverLimit), log: logger}
}
