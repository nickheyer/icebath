package provider

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	openrouterconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// accountUsage fetches the OpenRouter account credit balance and API key quota/spend.
func accountUsage(ctx context.Context, cfg *config.Config, route provider.Route) (*provider.AccountUsage, error) {
	token, err := route.Key(ctx)
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, nil
	}
	base := cmp.Or(strings.TrimRight(strings.TrimSpace(route.BaseURL), "/"), openrouterconfig.BaseURL)
	headers := route.ModelsKeyForm().Headers(token)
	headers["Accept"] = "application/json"
	read := func(path string) (map[string]any, error) {
		return models.Request(ctx, cfg, "GET", base+"/"+path, headers, nil, 10*time.Second)
	}
	credits, err := read("credits")
	if err != nil {
		return nil, err
	}
	raw := map[string]any{"credits": credits}
	key, err := read("key")
	if err == nil {
		raw["key"] = key
	}
	balance, _ := credits["data"].(map[string]any)
	quota, _ := key["data"].(map[string]any)
	total, _ := number(balance["total_credits"])
	spent, _ := number(balance["total_usage"])
	details := []string{"Credit left: " + money(max(total-spent, 0))}
	var windows []provider.UsageWindow
	limit, hasLimit := number(quota["limit"])
	left, hasLeft := number(quota["limit_remaining"])
	if hasLimit && hasLeft && limit > 0 && 0 <= left && left <= limit {
		parts := []string{money(left) + " of " + money(limit) + " left"}
		if reset, _ := quota["limit_reset"].(string); strings.TrimSpace(reset) != "" {
			parts = append(parts, "resets "+strings.TrimSpace(reset))
		}
		used := (limit - left) / limit * 100
		windows = append(windows, provider.AccountWindow("API key limit", &used, nil, strings.Join(parts, " · ")))
	}
	if usage, ok := number(quota["usage"]); ok {
		parts := []string{"Key spend: " + money(usage) + " total"}
		for _, period := range [][2]string{{"usage_daily", "today"}, {"usage_weekly", "this week"}, {"usage_monthly", "this month"}} {
			if v, ok := number(quota[period[0]]); ok && v > 0 {
				parts = append(parts, money(v)+" "+period[1])
			}
		}
		details = append(details, strings.Join(parts, " · "))
	}
	reading := provider.NewAccountUsage(route.Provider, "credits_api", windows, details)
	reading.Raw = raw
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

// money formats an amount as USD with two decimal places and thousands separators.
func money(amount float64) string {
	cents := int64(math.Round(math.Abs(amount) * 100))
	sign := ""
	if amount < 0 && cents > 0 {
		sign = "-"
	}
	return fmt.Sprintf("%s$%s.%02d", sign, strs.Thousands(cents/100), cents%100)
}
