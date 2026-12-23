package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	openaiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	openaimodels "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/openai/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const exhausted = 100.0

const signedOut = "No ChatGPT account is signed in. Sign in with a ChatGPT account to view usage."

// windowLabels returns the display label of a Codex usage window duration in seconds, or false if the duration has none.
func windowLabels(seconds int) (string, bool) {
	switch seconds {
	case 18000:
		return "Session", true
	case 604800:
		return "Weekly", true
	}
	return "", false
}

func backend(base string, cfg *config.Config) (usage, resets, consume string) {
	var getenv func(string) string
	if cfg != nil {
		getenv = cfg.Getenv
	}
	normalized := strings.TrimSuffix(openaiconfig.CodexBase(base, getenv), "/codex")
	if normalized == "" {
		normalized = strings.TrimSuffix(openaiconfig.CodexBaseURL, "/codex")
	}
	prefix := normalized + "/api/codex"
	if strings.Contains(normalized, "/backend-api") {
		prefix = normalized + "/wham"
	}
	return prefix + "/usage", prefix + "/rate-limit-reset-credits", prefix + "/rate-limit-reset-credits/consume"
}

// headers builds Codex usage request headers from the route key, preferring any explicit account ID header on the route.
func headers(route provider.Route) map[string]string {
	h := map[string]string{"Accept": "application/json", "User-Agent": "codex-cli"}
	maps.Copy(h, route.ModelsKeyForm().Headers(route.APIKey))
	maps.Copy(h, openaiconfig.AccountHeaders(route.APIKey))
	for name, value := range route.Headers {
		if strings.EqualFold(name, openaiconfig.AccountHeader) && strings.TrimSpace(value) != "" {
			h[openaiconfig.AccountHeader] = strings.TrimSpace(value)
		}
	}
	return h
}

// keyed resolves and caches the route's active key in APIKey.
func keyed(ctx context.Context, route provider.Route) (provider.Route, error) {
	key, err := route.Key(ctx)
	if err != nil {
		return route, err
	}
	route.APIKey, route.Token = key, nil
	return route, nil
}

func accountUsage(ctx context.Context, cfg *config.Config, route provider.Route) (*provider.AccountUsage, error) {
	if route.Auth != provider.AuthOAuth && !openaiconfig.IsCodexBackend(route.BaseURL) {
		return nil, nil
	}
	route, err := keyed(ctx, route)
	if err != nil {
		return nil, err
	}
	if route.APIKey == "" {
		return nil, nil
	}
	var payload map[string]any
	route, err = renewed(ctx, route, func(route provider.Route) error {
		address, _, _ := backend(route.BaseURL, cfg)
		var err error
		payload, err = models.Request(ctx, cfg, "GET", address, headers(route), nil, 15*time.Second)
		return err
	})
	if err != nil {
		return nil, err
	}
	limits, _ := payload["rate_limit"].(map[string]any)
	var windows []provider.UsageWindow
	for _, position := range [][2]string{{"primary_window", "Session"}, {"secondary_window", "Weekly"}} {
		window, _ := limits[position[0]].(map[string]any)
		used, ok := number(window["used_percent"])
		if !ok {
			continue
		}
		label := position[1]
		if seconds, ok := window["limit_window_seconds"].(float64); ok {
			if named, published := windowLabels(int(seconds)); published {
				label = named
			}
		}
		var resets *time.Time
		if at, ok := provider.UsageTime(window["reset_at"]); ok {
			resets = &at
		}
		windows = append(windows, provider.AccountWindow(label, &used, resets, ""))
	}
	var details []string
	if count := banked(payload); count > 0 {
		details = append(details, fmt.Sprintf("You have %s banked. Type /usage reset to spend one.", strs.Count(count, "reset")))
	}
	credits, _ := payload["credits"].(map[string]any)
	if has, _ := credits["has_credits"].(bool); has {
		if balance, ok := number(credits["balance"]); ok {
			details = append(details, "Credit left: "+money(balance))
		} else if unlimited, _ := credits["unlimited"].(bool); unlimited {
			details = append(details, "Credit left: Unlimited")
		}
	}
	reading := provider.NewAccountUsage(route.Provider, "usage_api", windows, details)
	if plan, _ := payload["plan_type"].(string); strings.TrimSpace(plan) != "" {
		reading.Plan = titled(plan)
	}
	reading.Identity = openaimodels.Identity(route.APIKey)
	reading.Raw = payload
	return reading, nil
}

// number parses a finite float64 from a JSON number or numeric string.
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

func banked(payload map[string]any) int {
	credits, _ := payload["rate_limit_reset_credits"].(map[string]any)
	count, _ := number(credits["available_count"])
	return int(count)
}

func money(amount float64) string {
	cents := int64(math.Round(amount * 100))
	sign := ""
	if cents < 0 {
		sign, cents = "-", -cents
	}
	return fmt.Sprintf("%s$%s.%02d", sign, strs.Thousands(cents/100), cents%100)
}

func titled(slug string) string {
	words := strings.Fields(strings.NewReplacer("_", " ", "-", " ").Replace(strings.TrimSpace(slug)))
	for i, word := range words {
		words[i] = strings.ToUpper(word[:1]) + strings.ToLower(word[1:])
	}
	return strings.Join(words, " ")
}

// guard blocks wasteful reset redemptions when no resets are banked or no window is exhausted (unless forced).
func guard(payload map[string]any, available int, force bool) string {
	if available <= 0 {
		return "This account has no banked resets available."
	}
	limits, _ := payload["rate_limit"].(map[string]any)
	busiest, known := 0.0, false
	for _, position := range []string{"primary_window", "secondary_window"} {
		window, _ := limits[position].(map[string]any)
		if used, ok := number(window["used_percent"]); ok {
			busiest, known = max(busiest, used), true
		}
	}
	if force || known && busiest >= exhausted {
		return ""
	}
	note := "icebath cannot verify that your usage is exhausted"
	if known {
		note = fmt.Sprintf("your busiest limit is only %.0f%% used", busiest)
	}
	return fmt.Sprintf("No reset was used because %s. A reset restores both your full 5-hour and weekly limits, so using one now would "+
		"waste most of it.\nYou have %s banked. Run /usage reset --force to use one anyway.", note, strs.Count(available, "reset"))
}

func resetUsage(ctx context.Context, cfg *config.Config, route provider.Route, force bool) string {
	if route.Auth != provider.AuthOAuth && !openaiconfig.IsCodexBackend(route.BaseURL) {
		return signedOut
	}
	route, err := keyed(ctx, route)
	if err != nil {
		return strs.Full(err.Error())
	}
	if route.APIKey == "" {
		return signedOut
	}
	// Reuse a single request ID across token refreshes to keep redemption idempotent.
	request, _ := json.Marshal(map[string]string{"redeem_request_id": uuid.NewString()})
	var (
		available int
		refused   string
		body      map[string]any
	)
	route, err = renewed(ctx, route, func(route provider.Route) error {
		usage, _, consume := backend(route.BaseURL, cfg)
		sent := headers(route)
		payload, err := models.Request(ctx, cfg, "GET", usage, sent, nil, 15*time.Second)
		if err != nil {
			return err
		}
		available = banked(payload)
		if refused = guard(payload, available, force); refused != "" {
			return nil
		}
		sent["Content-Type"] = "application/json"
		body, err = models.Request(ctx, cfg, "POST", consume, sent, request, 15*time.Second)
		return err
	})
	if err != nil {
		return failure(err)
	}
	if refused != "" {
		return refused
	}
	remaining := max(0, available-1)
	switch code, _ := body["code"].(string); strings.ToLower(strings.TrimSpace(code)) {
	case "reset":
		if route.Keeper != nil && route.Keeper.Lifted != nil {
			route.Keeper.Lifted()
		}
		return fmt.Sprintf("Your usage limits are reset. You have %s banked.", strs.Count(remaining, "reset"))
	case "nothing_to_reset":
		return "OpenAI reports your limits are not exhausted, so nothing was reset and no credit was used."
	case "no_credit":
		return "OpenAI reports this account has no banked resets available."
	case "already_redeemed":
		return "OpenAI already processed this reset request, so no additional credit was used."
	}
	raw, _ := json.Marshal(body)
	return "OpenAI returned an unrecognized response: " + string(raw)
}

func failure(err error) string {
	switch status := models.Status(err); {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fmt.Sprintf("OpenAI rejected the request (HTTP %d). Resets require a ChatGPT account; sign in again.", status)
	case status != 0:
		return fmt.Sprintf("OpenAI returned HTTP %d. Try again shortly.", status)
	}
	return "icebath could not reach OpenAI: " + strs.Sentence(err.Error())
}

// renewed runs read with the route's key and retries once on HTTP 401 after refreshing the same account's token.
// It never switches accounts or disables the account on failure.
func renewed(ctx context.Context, route provider.Route, read func(route provider.Route) error) (provider.Route, error) {
	err := read(route)
	if models.Status(err) != http.StatusUnauthorized || route.Keeper == nil || route.Keeper.Replace == nil {
		return route, err
	}
	key, ok := route.Keeper.Replace(ctx)
	if !ok {
		return route, err
	}
	route.APIKey, route.Token = key, nil
	return route, read(route)
}
