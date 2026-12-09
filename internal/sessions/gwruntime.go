package sessions

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// RuntimeRoute is the route a stored session runs on as GatewayRuntime reads it: the provider, its address and its API mode. A nil member
// is not stored and an empty one is stored empty. A route with no member set holds nothing, and a resume then runs on the settings of
// the session's profile.
type RuntimeRoute struct {
	Provider, BaseURL, Mode *string
}

// Empty reports whether the route holds nothing.
func (r RuntimeRoute) Empty() bool {
	return r.Provider == nil && r.BaseURL == nil && r.Mode == nil
}

// routeMembers are the members of a route object that a RuntimeRoute takes, in the order of its fields
var routeMembers = []string{"provider", "base_url", "api_mode"}

// bareBilling lists the billing buckets that name no provider a route can use. They are words of the billing record, not provider names
var bareBilling = []string{"auto", "custom"}

// GatewayRuntime returns the route stored in the session model settings, in this order. The route under ChosenRouteKey wins whole when
// it names a provider, keeping its empty members. Otherwise the top-level provider, address and API mode that are set, with the billing
// provider of the session filling a missing provider unless it is a bare bucket: a bare custom bucket with a billing address and no
// top-level provider reads as provider custom with that address under a top-level one. When none of that is set, the members of a route
// under ChosenRouteKey that names no provider, and else nothing. A member that is not text is not stored.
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

// ResumeRoute returns the model and the route a resumed session runs, both read from one record so they always pair. The model column
// is the billing record, which the first counted call rewrites to whatever served it, a fallback included, so the model comes from the
// record the route comes from: the model of the route under ChosenRouteKey when it names a provider, else the model the settings picked.
// The column is the model only where nothing else names one, and for a chosen route stored without its model or a confirmed RuntimeLock
// under ModelLockKey that names the column. The billing provider and address of the session served the column's model, so they fill the
// route only when the column is the model. Settings that are not a JSON object read as empty.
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

// routeOf returns the text members of the route object, an empty one kept only with keepEmpty
func routeOf(members map[string]any, keepEmpty bool) RuntimeRoute {
	var picked [3]*string
	for i, member := range routeMembers {
		if text, ok := members[member].(string); ok && (keepEmpty || text != "") {
			picked[i] = &text
		}
	}
	return RuntimeRoute{Provider: picked[0], BaseURL: picked[1], Mode: picked[2]}
}

// truthy reports whether a JSON value counts as set: true, a number other than zero, text, a list or an object that is not empty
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

// trimmed returns a JSON text value without surrounding space, and an empty string for any other value, because a model is always text
func trimmed(value any) string {
	text, _ := value.(string)
	return strings.TrimSpace(text)
}
