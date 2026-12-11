package generate

import (
	"context"
	"net/http"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// keyCheck is FAL's model listing, a metadata request that spends no generation credit.
const keyCheck = "https://fal.ai/api/models?page=1"

// keyCheckWait bounds the live key check.
const keyCheckWait = 15 * time.Second

// CheckKey asks FAL whether cfg's configured key is accepted, with a model listing request that spends no credit and is sent with the
// same key and client as generation requests. It returns the HTTP status, false when no key is configured, and the error when FAL could
// not be reached.
func CheckKey(ctx context.Context, cfg *config.Config) (int, bool, error) {
	k := key(cfg)
	if k == "" {
		return 0, false, nil
	}
	got, err := attempt(ctx, cfg.Getenv, k, http.MethodGet, keyCheck, nil, keyCheckWait, map[string]string{"Accept": "application/json"})
	if err != nil {
		return 0, true, err
	}
	return got.status, true, nil
}
