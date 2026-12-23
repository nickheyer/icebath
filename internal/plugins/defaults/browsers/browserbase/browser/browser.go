// Package browser provides Browserbase cloud browser sessions with optional stealth, proxies, and keepalive.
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
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/config"
	bbconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/browsers/browserbase/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

const title = "Browserbase"

func Register(registry *browser.Registry) {
	registry.Register(browser.Declared{Services: []browser.Provider{{
		Name: "browserbase", Title: title, About: "Cloud browsers with stealth and residential proxies", Section: bbconfig.Key,
		Keys: []browser.Key{{Env: bbconfig.APIKeyEnv, Prompt: "Browserbase API key", URL: "https://browserbase.com", Setting: bbconfig.APIKey},
			{Env: bbconfig.ProjectIDEnv, Prompt: "Browserbase project ID", Setting: bbconfig.ProjectID}},
		Detect: 2,
		Available: func(cfg *config.Config) bool {
			_, _, _, ok := account(cfg)
			return ok
		},
		Create: create,
		Close:  closeSession,
	}}})
}

// account returns the Browserbase API key, project ID, and base URL for cfg, reporting whether credentials are set.
func account(cfg *config.Config) (key, project, base string, ok bool) {
	key, project = strings.TrimSpace(cfg.GetString(bbconfig.APIKey)), strings.TrimSpace(cfg.GetString(bbconfig.ProjectID))
	base = strings.TrimRight(strings.TrimSpace(cfg.GetString(bbconfig.BaseURL)), "/")
	return key, project, base, key != "" && project != ""
}

// shownBase returns the configured base URL with ${NAME} placeholders unexpanded for errors and logs.
func shownBase(cfg *config.Config) string {
	return strings.TrimRight(strings.TrimSpace(cast.ToString(cfg.Written(bbconfig.BaseURL))), "/")
}

func headers(key string) map[string]string {
	return map[string]string{"Content-Type": "application/json", "X-BB-API-Key": key}
}

// Paid features retried without on HTTP 402, paired with warning messages.
var paid = [][2]string{
	{"keepAlive", "keepAlive may require a paid plan (402); retrying without it. Sessions may time out during long operations."},
	{"proxies", "Proxies unavailable (402); retrying without proxies. Bot detection may be less effective."},
}

// create starts a Browserbase session, retrying without paid features if the plan returns 402.
func create(ctx context.Context, cfg *config.Config, task string) (*browser.Session, error) {
	key, project, base, ok := account(cfg)
	if !ok {
		return nil, errors.New("Browserbase requires BROWSERBASE_API_KEY and BROWSERBASE_PROJECT_ID environment variables.")
	}
	proxies, stealth, keepAlive := cfg.GetBool(bbconfig.Proxies), cfg.GetBool(bbconfig.AdvancedStealth), cfg.GetBool(bbconfig.KeepAlive)
	body := map[string]any{"projectId": project}
	if keepAlive {
		body["keepAlive"] = true
	}
	if limit := int(cfg.GetDuration(bbconfig.SessionTimeout) / time.Second); limit > 0 {
		body["timeout"] = limit
	}
	if proxies {
		body["proxies"] = true
	}
	if stealth {
		body["browserSettings"] = map[string]any{"advancedStealth": true}
	}
	post := func() (*browser.Reply, error) {
		reply, err := browser.Call(ctx, cfg.Getenv, http.MethodPost, base+"/v1/sessions", headers(key), body, 30*time.Second)
		if err != nil {
			return nil, fmt.Errorf("%s API connection failed: %w", title, httpx.Said(err, base, shownBase(cfg)))
		}
		return reply, nil
	}
	reply, err := post()
	if err != nil {
		return nil, err
	}
	dropped := map[string]bool{}
	for _, feature := range paid {
		if _, asked := body[feature[0]]; reply.Status == 402 && asked {
			dropped[feature[0]] = true
			log.Warn().Msg(feature[1])
			delete(body, feature[0])
			if reply, err = post(); err != nil {
				return nil, err
			}
		}
	}
	if !reply.OK() {
		return nil, fmt.Errorf("Failed to create %s session: %d %s", title, reply.Status, reply.Body)
	}
	var data struct {
		ID         string `json:"id"`
		ConnectURL string `json:"connectUrl"`
	}
	if err := json.Unmarshal(reply.Body, &data); err != nil {
		return nil, fmt.Errorf("Invalid %s session response: %w", title, err)
	}
	if data.ID == "" || data.ConnectURL == "" {
		if data.ID != "" {
			closeSession(ctx, cfg, data.ID)
		}
		return nil, errors.New(title + " session response missing 'id' or 'connectUrl'")
	}
	_, timed := body["timeout"]
	features := map[string]bool{"basic_stealth": true, "proxies": proxies && !dropped["proxies"], "advanced_stealth": stealth,
		"keep_alive": keepAlive && !dropped["keepAlive"], "custom_timeout": timed}
	var on []string
	for _, k := range []string{"basic_stealth", "proxies", "advanced_stealth", "keep_alive", "custom_timeout"} {
		if features[k] {
			on = append(on, k)
		}
	}
	s := &browser.Session{ID: data.ID, Name: browser.SessionName(task), CDP: data.ConnectURL, Features: features}
	log.Info().Msgf("Created Browserbase session %s with features: %s", s.Name, strings.Join(on, ", "))
	return s, nil
}

func closeSession(ctx context.Context, cfg *config.Config, id string) bool {
	key, project, base, ok := account(cfg)
	if !ok {
		log.Warn().Msgf("Cannot close %s session %s: credentials are missing", title, id)
		return false
	}
	return browser.Release(ctx, cfg.Getenv, title, http.MethodPost, base+"/v1/sessions/"+id, shownBase(cfg)+"/v1/sessions/"+id, id,
		headers(key), map[string]any{"projectId": project, "status": "REQUEST_RELEASE"})
}
