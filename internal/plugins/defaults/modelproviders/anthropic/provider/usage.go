package provider

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Where a Claude subscription's limits are read, and the domain whose addresses a Claude account's token may be sent from
const (
	usageURL = "https://api.anthropic.com/api/oauth/usage"
	domain   = "anthropic.com"
)

// accountUsage returns the usage windows for a Claude account signed in with OAuth: the session, the week and every narrower week the
// reply states, then the extra spending the account allows. An API key gets an empty reading, since icebath can't read an API key's
// limits.
func accountUsage(ctx context.Context, cfg *config.Config, route provider.Route) (*provider.AccountUsage, error) {
	token, err := route.Key(ctx)
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, nil
	}
	if base := strings.TrimSpace(route.BaseURL); base != "" && !httpx.BaseHostMatches(base, domain) {
		reading := provider.NewAccountUsage(route.Provider, "oauth_usage_api", nil, nil)
		reading.Unavailable = "Anthropic account limits are only available for a Claude account at Anthropic's own address."
		return reading, nil
	}
	if !oauthToken(token) {
		reading := provider.NewAccountUsage(route.Provider, "oauth_usage_api", nil, nil)
		reading.Unavailable = "Anthropic account limits are only available for OAuth-backed Claude accounts."
		return reading, nil
	}
	read := func(token string) (map[string]any, error) {
		headers := map[string]string{"Accept": "application/json", "Content-Type": "application/json", "anthropic-beta": "oauth-2025-04-20",
			"User-Agent": "claude-code/2.1.0"}
		maps.Copy(headers, route.ModelsKeyForm().Headers(token))
		return models.Request(ctx, cfg, "GET", usageURL, headers, nil, 15*time.Second)
	}
	payload, err := read(token)
	if models.Status(err) == 401 {
		if next, ok := replaced(ctx, route, token); ok {
			payload, err = read(next)
		}
	}
	if err != nil {
		return nil, err
	}
	var windows []provider.UsageWindow
	for _, window := range limitWindows(payload) {
		entry, _ := payload[window[0]].(map[string]any)
		used, ok := number(entry["utilization"])
		if !ok {
			continue
		}
		if used <= 1 {
			used *= 100
		}
		var resets *time.Time
		if at, ok := provider.UsageTime(entry["resets_at"]); ok {
			resets = &at
		}
		w := provider.AccountWindow(window[1], &used, resets, "")
		w.Model = !slices.Contains(credentials.AccountWindows, window[0])
		windows = append(windows, w)
	}
	var details []string
	extra, _ := payload["extra_usage"].(map[string]any)
	spent, hasSpent := extra["used_credits"].(float64)
	limit, hasLimit := extra["monthly_limit"].(float64)
	if enabled, _ := extra["is_enabled"].(bool); enabled && hasSpent && hasLimit {
		currency, _ := extra["currency"].(string)
		details = append(details, fmt.Sprintf("Extra usage: %s of %s %s", amount(spent), amount(limit), cmp.Or(strings.TrimSpace(currency), "USD")))
	}
	reading := provider.NewAccountUsage(route.Provider, "oauth_usage_api", windows, details)
	reading.Raw = payload
	return reading, nil
}

// The sign-in token the route's keeper renews the refused one into on the same account, false when there is none unlike the refused one
func replaced(ctx context.Context, route provider.Route, refused string) (string, bool) {
	if route.Keeper == nil || route.Keeper.Replace == nil {
		return "", false
	}
	next, ok := route.Keeper.Replace(ctx)
	next = strings.TrimSpace(next)
	return next, ok && next != "" && next != refused && oauthToken(next)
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

// A JSON number, or a text that holds one, as a finite number
func number(value any) (float64, bool) {
	var n float64
	switch v := value.(type) {
	case float64:
		n = v
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return 0, false
		}
		n = parsed
	default:
		return 0, false
	}
	return n, !math.IsNaN(n) && !math.IsInf(n, 0)
}

// An amount with two decimals and its digits grouped in thousands
func amount(value float64) string {
	cents := int64(math.Round(math.Abs(value) * 100))
	sign := ""
	if value < 0 && cents > 0 {
		sign = "-"
	}
	return fmt.Sprintf("%s%s.%02d", sign, strs.Thousands(cents/100), cents%100)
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
