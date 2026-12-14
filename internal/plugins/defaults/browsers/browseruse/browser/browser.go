// Package browser provides Browser Use cloud browser sessions.
package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/browser"
	"github.com/nickheyer/icebath/v2/internal/config"
	buconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/browsers/browseruse/config"
)

const (
	name  = "browser-use"
	title = "Browser Use"
	base  = "https://api.browser-use.com/api/v3"
)

func Register(registry *browser.Registry) {
	registry.Register(browser.Declared{Services: []browser.Provider{{
		Name: name, Title: title, About: "Cloud browsers run by Browser Use", Section: buconfig.Key,
		Keys:      []browser.Key{{Env: buconfig.APIKeyEnv, Prompt: "Browser Use API key", URL: "https://browser-use.com", Setting: buconfig.APIKey}},
		Detect:    1,
		Available: func(cfg *config.Config) bool { return key(cfg) != "" },
		Create:    create,
		Close:     closeSession,
	}}})
}

func key(cfg *config.Config) string { return strings.TrimSpace(cfg.GetString(buconfig.APIKey)) }

func headers(apiKey string) map[string]string {
	return map[string]string{"Content-Type": "application/json", "X-Browser-Use-API-Key": apiKey}
}

// create starts a Browser Use cloud browser session.
func create(ctx context.Context, cfg *config.Config, task string) (*browser.Session, error) {
	apiKey := key(cfg)
	if apiKey == "" {
		if chosen, ok := browser.Chosen(cfg); ok && chosen == name {
			return nil, errors.New("browser is configured to use 'browser-use', but BROWSER_USE_API_KEY is not set. Choose another service " +
				"in /settings under Browser.")
		}
		return nil, errors.New("Browser Use requires BROWSER_USE_API_KEY.")
	}
	reply, err := browser.Call(ctx, cfg.Getenv, http.MethodPost, base+"/browsers", headers(apiKey), map[string]any{}, 30*time.Second)
	if err != nil {
		return nil, fmt.Errorf("%s API connection failed: %w", title, err)
	}
	if !reply.OK() {
		return nil, fmt.Errorf("Failed to create %s session: %d %s", title, reply.Status, reply.Body)
	}
	var data struct {
		ID         string `json:"id"`
		CDPURL     string `json:"cdpUrl"`
		ConnectURL string `json:"connectUrl"`
		TimeoutAt  string `json:"timeoutAt"`
	}
	if err := json.Unmarshal(reply.Body, &data); err != nil {
		return nil, fmt.Errorf("Invalid %s session response: %w", title, err)
	}
	if data.ID == "" {
		return nil, errors.New(title + " session response missing 'id'")
	}
	s := &browser.Session{ID: data.ID, Name: browser.SessionName(task), CDP: data.CDPURL, Features: map[string]bool{"browser_use": true}}
	if s.CDP == "" {
		s.CDP = data.ConnectURL
	}
	if s.CDP == "" {
		closeSession(ctx, cfg, data.ID)
		return nil, errors.New(title + " session response missing 'cdpUrl' and 'connectUrl'")
	}
	if data.TimeoutAt != "" {
		if at, err := time.Parse(time.RFC3339Nano, strings.Replace(data.TimeoutAt, "z", "Z", 1)); err == nil {
			s.Expires = at
		} else {
			log.Warn().Msg("Ignoring invalid cloud browser session expiry timestamp")
		}
	}
	log.Info().Msg("Created " + title + " session " + s.Name)
	return s, nil
}

func closeSession(ctx context.Context, cfg *config.Config, id string) bool {
	apiKey := key(cfg)
	if apiKey == "" {
		log.Warn().Msgf("Cannot close %s session %s: credentials are missing", title, id)
		return false
	}
	return browser.Release(ctx, cfg.Getenv, title, http.MethodPatch, base+"/browsers/"+id, base+"/browsers/"+id, id, headers(apiKey),
		map[string]any{"action": "stop"})
}
