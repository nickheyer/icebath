package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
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

// callOutside calls a Bot API method for the profile's bot without a connection: the token, the Bot API address and the proxy come from the
// profile's settings. It does nothing when the profile has no token.
func callOutside(ctx context.Context, cfg *config.Config, method string, params, out any) error {
	token := strings.TrimSpace(cfg.GetString(telegramconfig.Token))
	if token == "" {
		return nil
	}
	base, _ := addresses(cfg.GetString(telegramconfig.BaseURL), cfg.GetString(telegramconfig.FileURL), token)
	env := httpx.Env(cfg.Getenv)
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
	ctx, cancel := context.WithTimeout(ctx, webhookWait)
	defer cancel()
	var got answer
	err := wire.JSON(ctx, httpx.Client(env, 0), http.MethodPost, base+"/"+method, nil, params, &got)
	if failed, ok := errors.AsType[*wire.Error](err); ok && json.Unmarshal([]byte(failed.Body), &got) == nil && got.Description != "" {
		err = nil
	}
	if err != nil {
		return scrub(err, token)
	}
	if !got.OK {
		return errors.New("Telegram refused the request: " + got.Description)
	}
	if out != nil && len(got.Result) > 0 {
		return json.Unmarshal(got.Result, out)
	}
	return nil
}
