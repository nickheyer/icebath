package provider

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Where an OpenCode Go subscription's windows are read
const goUsageURL = "https://opencode.ai/zen/go/v1/usage"

// Windows of an OpenCode Go subscription: its rolling window, its week and its month
func goUsage(ctx context.Context, cfg *config.Config, route provider.Route) (*provider.AccountUsage, error) {
	token, err := route.Key(ctx)
	if err != nil {
		return nil, err
	}
	if token = strings.TrimSpace(token); token == "" {
		return nil, nil
	}
	headers := route.ModelsKeyForm().Headers(token)
	headers["Accept"] = "application/json"
	payload, err := models.Request(ctx, cfg, "GET", goUsageURL, headers, nil, 10*time.Second)
	if err != nil {
		return nil, err
	}
	usage, _ := payload["usage"].(map[string]any)
	var windows []provider.UsageWindow
	for _, window := range [][2]string{{"rolling", "Rolling window"}, {"weekly", "Weekly"}, {"monthly", "Monthly"}} {
		entry, _ := usage[window[0]].(map[string]any)
		used, ok := percent(entry["percent"])
		if !ok {
			continue
		}
		var resets *time.Time
		if at, ok := provider.UsageTime(entry["resetsAt"]); ok {
			resets = &at
		}
		windows = append(windows, provider.AccountWindow(window[1], &used, resets, ""))
	}
	reading := provider.NewAccountUsage(route.Provider, "go_usage_api", windows, nil)
	reading.Raw = payload
	// The subscription is sold by these windows, shown as bars
	reading.Bars = true
	return reading, nil
}

// percent returns a window's used share, given as a JSON number or as numeric text
func percent(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case string:
		used, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return used, err == nil
	}
	return 0, false
}
