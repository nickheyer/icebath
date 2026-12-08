package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	openaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	openaimodels "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const exhausted = 100.0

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

func headers(token string) map[string]string {
	h := map[string]string{"Authorization": "Bearer " + token, "Accept": "application/json", "User-Agent": "codex-cli"}
	maps.Copy(h, openaimodels.AccountHeaders(token))
	return h
}

func accountUsage(ctx context.Context, cfg *config.Config, route provider.Route) (*provider.AccountUsage, error) {
	if route.Auth != provider.AuthOAuth && !provider.OfficialCodex(route.BaseURL) {
		return nil, nil
	}
	token := strings.TrimSpace(route.APIKey)
	if token == "" {
		return nil, nil
	}
	route, payload, err := renewed(ctx, route, func(route provider.Route) (map[string]any, error) {
		address, _, _ := backend(route.BaseURL, cfg)
		return models.Request(ctx, cfg, "GET", address, headers(route.APIKey), nil, 15*time.Second)
	})
	if err != nil {
		return nil, err
	}
	limits, _ := payload["rate_limit"].(map[string]any)
	var windows []provider.UsageWindow
	for _, position := range [][2]string{{"primary_window", "Session"}, {"secondary_window", "Weekly"}} {
		window, _ := limits[position[0]].(map[string]any)
		used, ok := window["used_percent"].(float64)
		if !ok {
			continue
		}
		label := position[1]
		switch window["limit_window_seconds"] {
		case float64(18000):
			label = "Session"
		case float64(604800):
			label = "Weekly"
		}
		windows = append(windows, provider.AccountWindow(label, &used, resetAt(window["reset_at"]), ""))
	}
	var details []string
	if count := banked(payload); count > 0 {
		details = append(details, fmt.Sprintf("You have %s banked. Type /usage reset to spend one.", strs.Count(count, "reset")))
	}
	credits, _ := payload["credits"].(map[string]any)
	if has, _ := credits["has_credits"].(bool); has {
		if balance, ok := credits["balance"].(float64); ok {
			details = append(details, "Credit left: "+money(balance))
		} else if unlimited, _ := credits["unlimited"].(bool); unlimited {
			details = append(details, "Credit left: No limit")
		}
	}
	reading := provider.NewAccountUsage(route.Provider, "usage_api", windows, details)
	if plan, _ := payload["plan_type"].(string); strings.TrimSpace(plan) != "" {
		reading.Plan = titled(plan)
	}
	reading.Identity = openaimodels.Identity(token)
	return reading, nil
}

func banked(payload map[string]any) int {
	credits, _ := payload["rate_limit_reset_credits"].(map[string]any)
	count, _ := credits["available_count"].(float64)
	return int(count)
}

func money(amount float64) string {
	cents := int64(math.Round(amount * 100))
	return fmt.Sprintf("$%s.%02d", strs.Thousands(cents/100), cents%100)
}

func titled(slug string) string {
	words := strings.Fields(strings.NewReplacer("_", " ", "-", " ").Replace(strings.TrimSpace(slug)))
	for i, word := range words {
		words[i] = strings.ToUpper(word[:1]) + strings.ToLower(word[1:])
	}
	return strings.Join(words, " ")
}

func resetAt(value any) *time.Time {
	switch v := value.(type) {
	case float64:
		at := time.Unix(0, int64(v*1e9)).UTC()
		return &at
	case string:
		if at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(v)); err == nil {
			return &at
		}
	}
	return nil
}

func resetUsage(ctx context.Context, cfg *config.Config, route provider.Route, force bool) string {
	if route.Auth != provider.AuthOAuth && !provider.OfficialCodex(route.BaseURL) {
		return "No ChatGPT account is signed in. Add your ChatGPT account to see what it may spend."
	}
	token := strings.TrimSpace(route.APIKey)
	if token == "" {
		return "No ChatGPT account is signed in. Add your ChatGPT account to see what it may spend."
	}
	route, payload, err := renewed(ctx, route, func(route provider.Route) (map[string]any, error) {
		address, _, _ := backend(route.BaseURL, cfg)
		return models.Request(ctx, cfg, "GET", address, headers(route.APIKey), nil, 15*time.Second)
	})
	if err != nil {
		return failure(err)
	}
	token = route.APIKey
	_, _, consume := backend(route.BaseURL, cfg)
	available := banked(payload)
	if available <= 0 {
		return "This account has no banked resets, so there is nothing to spend."
	}
	limits, _ := payload["rate_limit"].(map[string]any)
	busiest, known := 0.0, false
	for _, position := range []string{"primary_window", "secondary_window"} {
		window, _ := limits[position].(map[string]any)
		if used, ok := window["used_percent"].(float64); ok {
			busiest, known = max(busiest, used), true
		}
	}
	if !force && (!known || busiest < exhausted) {
		note := "icebath can't tell that your usage is used up"
		if known {
			note = fmt.Sprintf("your busiest limit is only %.0f%% used", busiest)
		}
		return fmt.Sprintf("⚠ No reset was spent, because %s. A reset restores your whole 5-hour and weekly limits, so spending it now would "+
			"waste most of it.\nYou have %s banked. Type /usage reset --force to spend one anyway.", note, strs.Count(available, "reset"))
	}
	request, _ := json.Marshal(map[string]string{"redeem_request_id": uuid.NewString()})
	consumeHeaders := headers(token)
	consumeHeaders["Content-Type"] = "application/json"
	body, err := models.Request(ctx, cfg, "POST", consume, consumeHeaders, request, 15*time.Second)
	if err != nil {
		return failure(err)
	}
	remaining := max(0, available-1)
	switch code, _ := body["code"].(string); strings.ToLower(strings.TrimSpace(code)) {
	case "reset":
		if route.Keeper != nil && route.Keeper.Lifted != nil {
			route.Keeper.Lifted()
		}
		return fmt.Sprintf("✓ Your usage limits are reset. You have %s banked.", strs.Count(remaining, "reset"))
	case "nothing_to_reset":
		return "OpenAI says your limits are not used up, so there was nothing to reset and no reset was spent."
	case "no_credit":
		return "OpenAI says this account has no banked reset to spend."
	case "already_redeemed":
		return "OpenAI had already handled this reset, so no other reset was spent."
	}
	raw, _ := json.Marshal(body)
	return "OpenAI gave an answer icebath doesn't know: " + string(raw)
}

func failure(err error) string {
	switch status := models.Status(err); {
	case status == 401 || status == 403:
		return fmt.Sprintf("OpenAI refused the request with HTTP status %d. Resets need a ChatGPT account sign-in, so sign in with your "+
			"ChatGPT account again.", status)
	case status != 0:
		return fmt.Sprintf("OpenAI failed with HTTP status %d. Try again shortly.", status)
	}
	return "icebath could not reach OpenAI: " + strs.Sentence(err.Error())
}

func renewed(ctx context.Context, route provider.Route, call func(route provider.Route) (map[string]any, error)) (provider.Route, map[string]any, error) {
	payload, err := call(route)
	if status := models.Status(err); status != 401 || route.Keeper == nil {
		return route, payload, err
	}
	next, ok := route.Keeper.Recover(ctx, &provider.APIError{Provider: route.Provider, Model: route.Model, StatusCode: 401, Kind: provider.ErrAuth, Err: err})
	if !ok {
		return route, payload, err
	}
	payload, err = call(next)
	return next, payload, err
}
