package generate

import (
	"cmp"
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	falconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/fal/config"
)

// keyCheckWait bounds the live key check.
const keyCheckWait = 15 * time.Second

// keyCheckURL builds an authenticated FAL Platform API pricing request that spends no generation credit.
func keyCheckURL(cfg *config.Config) string {
	endpoint := cmp.Or(strings.TrimSpace(cfg.GetString(falconfig.Model)), strings.TrimSpace(cfg.GetString(falconfig.VideoModel)), "fal-ai/ping")
	return falconfig.Platform + "/models/pricing?" + url.Values{"endpoint_id": {endpoint}}.Encode()
}

// CheckKey asks FAL's authenticated pricing endpoint whether cfg's configured key is accepted without spending generation credit.
// It returns the HTTP status, false when no key is configured, and the error when FAL could not be reached.
func CheckKey(ctx context.Context, cfg *config.Config) (int, bool, error) {
	k := key(cfg)
	if k == "" {
		return 0, false, nil
	}
	got, err := attempt(ctx, cfg.Getenv, k, http.MethodGet, keyCheckURL(cfg), nil, keyCheckWait, map[string]string{"Accept": "application/json"})
	if err != nil {
		return 0, true, err
	}
	return got.status, true, nil
}
