// Firecrawl's cloud browsers on /v2/browser, chosen by name only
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

	"github.com/nickheyer/icebath/v2/internal/browser"
	"github.com/nickheyer/icebath/v2/internal/config"
	fcconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/browsers/firecrawl/config"
	firecrawlconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/webbackends/firecrawl/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

const title = "Firecrawl"

func Register(registry *browser.Registry) {
	registry.Register(browser.Declared{Services: []browser.Provider{{
		Name: "firecrawl", Title: title, About: "Cloud browsers that use your Firecrawl API key", Section: fcconfig.Key,
		Keys:      []browser.Key{{Env: fcconfig.APIKeyEnv, Prompt: "Firecrawl API key", URL: "https://firecrawl.dev", Setting: firecrawlconfig.APIKey}},
		Available: func(cfg *config.Config) bool { return key(cfg) != "" },
		Create:    create,
		Close:     closeSession,
	}}})
}

// The Firecrawl API key of the profile: the one Web search keeps, which FIRECRAWL_API_KEY sets over
func key(cfg *config.Config) string { return strings.TrimSpace(cfg.GetString(firecrawlconfig.APIKey)) }

func base(cfg *config.Config) string {
	return strings.TrimRight(strings.TrimSpace(cfg.GetString(firecrawlconfig.APIURL)), "/")
}

// shownBase returns the written API address with every ${NAME} kept, for errors and the log in place of the address.
// A value that counts as not set shows the address in force.
func shownBase(cfg *config.Config) string {
	if _, setting, ok := cfg.Setting(firecrawlconfig.APIURL); ok && cfg.Invalid(setting) {
		return base(cfg)
	}
	written := strings.TrimSpace(cast.ToString(cfg.Written(firecrawlconfig.APIURL)))
	if written == "" {
		return base(cfg)
	}
	return strings.TrimRight(written, "/")
}

func headers(cfg *config.Config) (map[string]string, error) {
	k := key(cfg)
	if k == "" {
		return nil, errors.New("No Firecrawl API key is set. Set it on the Firecrawl page of /web. Get a key at https://firecrawl.dev")
	}
	return map[string]string{"Content-Type": "application/json", "Authorization": "Bearer " + k}, nil
}

// Opens a browser that lives as long as the profile's Lifetime says, in the whole seconds Firecrawl takes
func create(ctx context.Context, cfg *config.Config, task string) (*browser.Session, error) {
	head, err := headers(cfg)
	if err != nil {
		return nil, err
	}
	ttl := int(cfg.GetDuration(fcconfig.TTL) / time.Second)
	reply, err := browser.Call(ctx, cfg.Getenv, http.MethodPost, base(cfg)+"/v2/browser", head, map[string]any{"ttl": ttl}, 30*time.Second)
	if err != nil {
		return nil, fmt.Errorf("%s API connection failed: %w", title, httpx.Said(err, base(cfg), shownBase(cfg)))
	}
	if !reply.OK() {
		return nil, fmt.Errorf("Failed to create %s browser session: %d %s", title, reply.Status, reply.Body)
	}
	var data struct {
		ID     string `json:"id"`
		CDPURL string `json:"cdpUrl"`
	}
	if err := json.Unmarshal(reply.Body, &data); err != nil {
		return nil, fmt.Errorf("%s answered what is no session: %w", title, err)
	}
	if data.ID == "" || data.CDPURL == "" {
		return nil, errors.New(title + " answered a session without its 'id' or 'cdpUrl'")
	}
	s := &browser.Session{ID: data.ID, Name: browser.SessionName(task), CDP: data.CDPURL, Features: map[string]bool{"firecrawl": true}}
	log.Info().Msg("Created Firecrawl browser session " + s.Name)
	return s, nil
}

func closeSession(ctx context.Context, cfg *config.Config, id string) bool {
	head, err := headers(cfg)
	if err != nil {
		log.Warn().Msgf("Cannot close %s session %s, as its credentials are missing", title, id)
		return false
	}
	return browser.Release(ctx, cfg.Getenv, title, http.MethodDelete, base(cfg)+"/v2/browser/"+id, shownBase(cfg)+"/v2/browser/"+id, id,
		head, nil)
}
