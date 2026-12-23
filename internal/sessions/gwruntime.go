package sessions

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// RuntimeRoute specifies the resolved provider, base URL, and API mode for a session. Empty means use profile defaults.
type RuntimeRoute struct {
	Provider, BaseURL, Mode *string
}

// Empty reports whether all route fields are unset.
func (r RuntimeRoute) Empty() bool {
	return r.Provider == nil && r.BaseURL == nil && r.Mode == nil
}

// routeMembers lists JSON route fields in RuntimeRoute field order.
var routeMembers = []string{"provider", "base_url", "api_mode"}

// bareBilling lists synthetic billing buckets that are not concrete provider names.
var bareBilling = []string{"auto", "custom"}

// GatewayRuntime resolves the stored route from session model config and billing fields in priority order:
// ChosenRouteKey with a provider, top-level config fields (backfilling non-bare billingProvider or custom+billingBaseURL), then a providerless ChosenRouteKey.
func GatewayRuntime(config map[string]any, billingProvider, billingBaseURL string) RuntimeRoute {
	chosen, _ := config[ChosenRouteKey].(map[string]any)
	if chosen != nil && truthy(chosen["provider"]) {
		return routeOf(chosen, true)
	}
	top := map[string]any{}
	for _, member := range routeMembers {
		if truthy(config[member]) {
			top[member] = config[member]
		}
	}
	provider := strings.TrimSpace(billingProvider)
	_, named := top["provider"]
	switch {
	case provider != "" && !slices.Contains(bareBilling, strings.ToLower(provider)):
		if !named {
			top["provider"] = provider
		}
	case strings.ToLower(provider) == "custom" && !named:
		if address := strings.TrimSpace(billingBaseURL); address != "" {
			if _, set := top["base_url"]; !set {
				top["base_url"] = address
			}
			top["provider"] = "custom"
		}
	}
	if len(top) > 0 {
		return routeOf(top, false)
	}
	if chosen == nil {
		return RuntimeRoute{}
	}
	return routeOf(chosen, true)
}

// ResumeRoute returns the model and RuntimeRoute for resuming session, pairing the model with the same source record as the route.
func ResumeRoute(session *sessionsv1.Session) (string, RuntimeRoute) {
	var config map[string]any
	if json.Unmarshal([]byte(session.GetModelConfig()), &config) != nil {
		config = nil
	}
	column := strings.TrimSpace(session.GetModel())
	picked := trimmed(config["model"])
	chosen, _ := config[ChosenRouteKey].(map[string]any)
	lock, _ := config[ModelLockKey].(map[string]any)
	var model string
	switch {
	case chosen != nil && truthy(chosen["provider"]):
		model = cmp.Or(trimmed(chosen["model"]), column, picked)
	case lock != nil && truthy(lock["confirmed"]) && trimmed(lock["model"]) == column:
		model = cmp.Or(column, picked)
	default:
		model = cmp.Or(picked, column)
	}
	if model != column {
		return model, GatewayRuntime(config, "", "")
	}
	return model, GatewayRuntime(config, session.GetProvider(), session.GetBaseUrl())
}

// routeOf extracts string route fields from members, preserving empty strings only when keepEmpty is true.
func routeOf(members map[string]any, keepEmpty bool) RuntimeRoute {
	var picked [3]*string
	for i, member := range routeMembers {
		if text, ok := members[member].(string); ok && (keepEmpty || text != "") {
			picked[i] = &text
		}
	}
	return RuntimeRoute{Provider: picked[0], BaseURL: picked[1], Mode: picked[2]}
}

// truthy reports whether a decoded JSON value is non-zero or non-empty.
func truthy(value any) bool {
	switch v := value.(type) {
	case bool:
		return v
	case float64:
		return v != 0
	case string:
		return v != ""
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	}
	return false
}

// trimmed returns a trimmed string value from JSON, or "" for non-string values.
func trimmed(value any) string {
	text, _ := value.(string)
	return strings.TrimSpace(text)
}
