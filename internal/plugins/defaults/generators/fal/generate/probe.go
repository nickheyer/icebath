package generate

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	falconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/fal/config"
)

// keyCheckWait bounds the live key check.
const keyCheckWait = 15 * time.Second

// keyCheckURL builds an authenticated FAL Platform API pricing request for endpoint without spending generation credit.
func keyCheckURL(platform, endpoint string) string {
	return platform + "/models/pricing?" + url.Values{"endpoint_id": {endpoint}}.Encode()
}

// CheckKey asks FAL's authenticated pricing endpoint whether cfg's configured key is accepted without spending generation credit.
// It returns the HTTP status, false when no key is configured, and the error when FAL could not be reached.
func CheckKey(ctx context.Context, cfg *config.Config) (int, bool, error) {
	return checkKey(ctx, cfg, falconfig.Platform)
}

// checkKey resolves a pricing endpoint from cfg or FAL's model listing at platform and verifies the key against it.
func checkKey(ctx context.Context, cfg *config.Config, platform string) (int, bool, error) {
	k := key(cfg)
	if k == "" {
		return 0, false, nil
	}
	endpoint := cmp.Or(strings.TrimSpace(cfg.GetString(falconfig.Model)), strings.TrimSpace(cfg.GetString(falconfig.VideoModel)))
	if endpoint == "" {
		endpoint = imageDefaultAt(ctx, cfg, platform)
	}
	if endpoint == "" {
		return 0, true, errors.New("FAL model listing could not be read.")
	}
	got, err := attempt(ctx, cfg.Getenv, k, http.MethodGet, keyCheckURL(platform, endpoint), nil, keyCheckWait, map[string]string{"Accept": "application/json"})
	if err != nil {
		return 0, true, err
	}
	return got.status, true, nil
}
