package provider

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Where a Claude subscription's limits are read
const usageURL = "https://api.anthropic.com/api/oauth/usage"

// accountUsage returns the usage windows for a Claude account signed in with OAuth: the session, the week and every narrower week the
// reply states, then the extra spending the account allows. An API key gets an empty reading, since icebath can't read an API key's
// limits.
func accountUsage(ctx context.Context, cfg *config.Config, route provider.Route) (*provider.AccountUsage, error) {
	token := strings.TrimSpace(route.APIKey)
	if token == "" {
		return nil, nil
	}
	if !oauthToken(token) {
		reading := provider.NewAccountUsage(route.Provider, "oauth_usage_api", nil, nil)
		reading.Unavailable = "Anthropic account limits are only available for OAuth-backed Claude accounts."
		return reading, nil
	}
	headers := map[string]string{"Authorization": "Bearer " + token, "Accept": "application/json", "Content-Type": "application/json",
		"anthropic-beta": "oauth-2025-04-20", "User-Agent": "claude-code/2.1.0"}
	payload, err := models.Request(ctx, cfg, "GET", usageURL, headers, nil, 15*time.Second)
	if err != nil {
		return nil, err
	}
	var windows []provider.UsageWindow
	for _, window := range limitWindows(payload) {
		entry, _ := payload[window[0]].(map[string]any)
		used, ok := entry["utilization"].(float64)
		if !ok {
			continue
		}
		if used <= 1 {
			used *= 100
		}
		w := provider.AccountWindow(window[1], &used, resetTime(entry["resets_at"]), "")
		w.Model = window[0] != "five_hour" && window[0] != "seven_day"
		windows = append(windows, w)
	}
	var details []string
	extra, _ := payload["extra_usage"].(map[string]any)
	spent, hasSpent := extra["used_credits"].(float64)
	limit, hasLimit := extra["monthly_limit"].(float64)
	if enabled, _ := extra["is_enabled"].(bool); enabled && hasSpent && hasLimit {
		currency, _ := extra["currency"].(string)
		if currency == "" {
			currency = "USD"
		}
		details = append(details, fmt.Sprintf("Extra usage: %s of %s %s", strs.Number(math.Round(spent*100)/100), strs.Number(math.Round(limit*100)/100), currency))
	}
	return provider.NewAccountUsage(route.Provider, "oauth_usage_api", windows, details), nil
}

// Whether a credential is an OAuth or setup token rather than a Console API key
func oauthToken(key string) bool {
	for _, prefix := range []string{"sk-ant-api", "sk-ant-usr", "sk-ant-svc", "sk-ant-admin"} {
		if strings.HasPrefix(key, prefix) {
			return false
		}
	}
	return strings.HasPrefix(key, "sk-ant-") || strings.HasPrefix(key, "eyJ") || strings.HasPrefix(key, "cc-")
}

// resetTime returns when a window resets, from seconds since the epoch or ISO text. It returns nil when the time is not known.
func resetTime(value any) *time.Time {
	switch v := value.(type) {
	case float64:
		at := time.Unix(0, int64(v*1e9)).UTC()
		return &at
	case string:
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999", "2006-01-02T15:04:05"} {
			if at, err := time.Parse(layout, strings.TrimSpace(v)); err == nil {
				return &at
			}
		}
	}
	return nil
}

// limitWindows returns the usage windows the reply states, each as its key and its title: the session, the week, then every other week the
// reply names under a seven_day_ key, titled from the rest of the key, in the order of their keys.
func limitWindows(payload map[string]any) [][2]string {
	windows := [][2]string{{"five_hour", "Current session"}, {"seven_day", "Current week"}}
	var narrower []string
	for key := range payload {
		if rest, ok := strings.CutPrefix(key, "seven_day_"); ok && rest != "" {
			narrower = append(narrower, key)
		}
	}
	slices.Sort(narrower)
	for _, key := range narrower {
		words := strings.Fields(strings.ReplaceAll(strings.TrimPrefix(key, "seven_day_"), "_", " "))
		for i, word := range words {
			words[i] = strings.ToUpper(word[:1]) + word[1:]
		}
		windows = append(windows, [2]string{key, strings.Join(words, " ") + " week"})
	}
	return windows
}
