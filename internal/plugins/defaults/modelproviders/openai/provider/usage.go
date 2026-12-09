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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	openaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	openaimodels "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const exhausted = 100.0

const signedOut = "No ChatGPT account is signed in. Add your ChatGPT account to see what it may spend."

// windowLabels names the Codex usage windows by the length OpenAI publishes for each, in seconds
var windowLabels = map[int]string{18000: "Session", 604800: "Weekly"}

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

// headers returns the headers of a usage request with the route's key: the account and residency the key's claims state, where an account
// id the route's own headers name wins over the claim
func headers(route provider.Route) map[string]string {
	h := map[string]string{"Accept": "application/json", "User-Agent": "codex-cli"}
	maps.Copy(h, route.ModelsKeyForm().Headers(route.APIKey))
	maps.Copy(h, openaimodels.AccountHeaders(route.APIKey))
	for name, value := range route.Headers {
		if strings.EqualFold(name, openaimodels.AccountHeader) && strings.TrimSpace(value) != "" {
			h[openaimodels.AccountHeader] = strings.TrimSpace(value)
		}
	}
	return h
}

// keyed returns the route with the key its requests go with in APIKey, minted now for a key that a command prints
func keyed(ctx context.Context, route provider.Route) (provider.Route, error) {
	key, err := route.Key(ctx)
	if err != nil {
		return route, err
	}
	route.APIKey, route.Token = key, nil
	return route, nil
}

func accountUsage(ctx context.Context, cfg *config.Config, route provider.Route) (*provider.AccountUsage, error) {
	if route.Auth != provider.AuthOAuth && !provider.OfficialCodex(route.BaseURL) {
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
			if named, published := windowLabels[int(seconds)]; published {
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
			details = append(details, "Credit left: No limit")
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

// number reads a value a usage answer states as a number: a JSON number, or a text that holds one. false for anything else, and for a
// value that is not finite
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

// guard refuses a redemption that would be wasted: one with no banked reset, and unless forced, one while no window is used up. It
// returns the refusal, empty when the redemption may go ahead
func guard(payload map[string]any, available int, force bool) string {
	if available <= 0 {
		return "This account has no banked resets, so there is nothing to spend."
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
	note := "icebath can't tell that your usage is used up"
	if known {
		note = fmt.Sprintf("your busiest limit is only %.0f%% used", busiest)
	}
	return fmt.Sprintf("⚠ No reset was spent, because %s. A reset restores your whole 5-hour and weekly limits, so spending it now would "+
		"waste most of it.\nYou have %s banked. Type /usage reset --force to spend one anyway.", note, strs.Count(available, "reset"))
}

func resetUsage(ctx context.Context, cfg *config.Config, route provider.Route, force bool) string {
	if route.Auth != provider.AuthOAuth && !provider.OfficialCodex(route.BaseURL) {
		return signedOut
	}
	route, err := keyed(ctx, route)
	if err != nil {
		return strs.Full(err.Error())
	}
	if route.APIKey == "" {
		return signedOut
	}
	// One id for the whole redemption, so a consume sent again after a renewal is never a second redemption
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
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fmt.Sprintf("OpenAI refused the request with HTTP status %d. Resets need a ChatGPT account sign-in, so sign in with your "+
			"ChatGPT account again.", status)
	case status != 0:
		return fmt.Sprintf("OpenAI failed with HTTP status %d. Try again shortly.", status)
	}
	return "icebath could not reach OpenAI: " + strs.Sentence(err.Error())
}

// renewed runs the read with the route's key, and when OpenAI refuses that key, once more with the key of the same account renewed. It
// never moves to another account and never sets the account aside, so a read of one account's usage can't show or change another's. A
// route with no keeper, such as one read for a view, reports the refusal. It returns the route the last read went with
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
