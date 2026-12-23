// Package browser provides Browser Use cloud browser sessions.
package browser

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	buconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/browsers/browseruse/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	name         = "browser-use"
	title        = "Browser Use"
	base         = "https://api.browser-use.com/api/v3"
	fetchBase    = "https://fetch.browser-use.com"
	maxFetchTime = 120 * time.Second
)

func Register(registry *browser.Registry) {
	registry.Register(browser.Declared{Services: []browser.Provider{{
		Name: name, Title: title, About: "Cloud browsers run by Browser Use", Section: buconfig.Key,
		Keys:      []browser.Key{{Env: buconfig.APIKeyEnv, Prompt: "Browser Use API key", URL: "https://browser-use.com", Setting: buconfig.APIKey}},
		Detect:    1,
		Available: func(cfg *config.Config) bool { return key(cfg) != "" },
		Create:    create,
		Close:     closeSession,
		Fetch:     fetchPage,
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

// fetchPage retrieves target through Browser Use's cloud fetch service using the profile's API key.
func fetchPage(ctx context.Context, cfg *config.Config, target string, extra map[string]string, timeout time.Duration) (string, error) {
	apiKey := key(cfg)
	if apiKey == "" {
		return "", errors.New("Browser Use requires BROWSER_USE_API_KEY.")
	}
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	timeoutMS := min(int(timeout/time.Millisecond), int(maxFetchTime/time.Millisecond))
	if timeoutMS <= 0 {
		timeoutMS = 1000
	}
	sessionID := strings.TrimSpace(cfg.Getenv("SESSION_ID"))
	if sessionID == "" {
		sessionID = strs.Random(16)
	}
	payload := map[string]any{
		"url":              target,
		"method":           http.MethodGet,
		"timeout_ms":       timeoutMS,
		"follow_redirects": true,
		"max_redirects":    10,
		"proxy_country":    "US",
		"session_id":       sessionID,
	}
	if len(extra) > 0 {
		payload["headers"] = extra
	}
	reqHeaders := headers(apiKey)
	if token := strings.TrimSpace(cfg.Getenv("FETCH_USE_AUTH_TOKEN")); token != "" {
		reqHeaders["X-Fetch-Token"] = token
	}
	serviceURL := strings.TrimRight(cmp.Or(strings.TrimSpace(cfg.Getenv("FETCH_USE_URL")), fetchBase), "/")
	reply, err := browser.Call(ctx, cfg.Getenv, http.MethodPost, serviceURL+"/fetch", reqHeaders, payload, timeout+10*time.Second)
	if err != nil {
		return "", fmt.Errorf("%s fetch connection failed: %w", title, err)
	}
	if !reply.OK() {
		var failed struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(reply.Body, &failed) == nil && failed.Error != "" {
			return "", fmt.Errorf("%s fetch failed: %s", title, failed.Error)
		}
		return "", fmt.Errorf("%s fetch failed: HTTP %d %s", title, reply.Status, reply.Body)
	}
	var data struct {
		StatusCode int    `json:"status_code"`
		Status     string `json:"status"`
		Body       string `json:"body"`
		FinalURL   string `json:"final_url"`
		Error      string `json:"error"`
	}
	if err := json.Unmarshal(reply.Body, &data); err != nil {
		return "", fmt.Errorf("Invalid %s fetch response: %w", title, err)
	}
	if data.Error != "" {
		return "", errors.New(data.Error)
	}
	if data.FinalURL != "" {
		if refused := web.Navigation(cfg, data.FinalURL, web.Policy{Private: cfg.GetBool(browserconfig.PrivateURLs), Remote: true}); refused != nil {
			return "", errors.New(refused.Message)
		}
	}
	if data.StatusCode >= 400 {
		return "", fmt.Errorf("HTTP Error %d: %s", data.StatusCode, cmp.Or(data.Status, http.StatusText(data.StatusCode)))
	}
	return data.Body, nil
}
