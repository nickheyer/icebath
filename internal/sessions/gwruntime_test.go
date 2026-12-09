package sessions

import (
	"encoding/json"
	"testing"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// wantRoute builds the expected route from its members, an absent member being one the map does not hold
func wantRoute(members map[string]string) RuntimeRoute {
	var route RuntimeRoute
	if v, ok := members["provider"]; ok {
		route.Provider = &v
	}
	if v, ok := members["base_url"]; ok {
		route.BaseURL = &v
	}
	if v, ok := members["api_mode"]; ok {
		route.Mode = &v
	}
	return route
}

// sameRoute reports whether two routes hold the same members, each set or not and with the same text
func sameRoute(a, b RuntimeRoute) bool {
	same := func(x, y *string) bool { return x == nil && y == nil || x != nil && y != nil && *x == *y }
	return same(a.Provider, b.Provider) && same(a.BaseURL, b.BaseURL) && same(a.Mode, b.Mode)
}

// settings parses the model settings of a case
func settings(t *testing.T, text string) map[string]any {
	t.Helper()
	if text == "" {
		return nil
	}
	var config map[string]any
	if err := json.Unmarshal([]byte(text), &config); err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	return config
}

// The stored route is read in its order: a chosen route that names a provider wins whole and keeps its empty members, then the top-level
// members that are set with the billing provider filling a missing provider unless it is a bare bucket, a bare custom bucket with its
// address reading as provider custom, then a chosen route without a provider, and else nothing. A member that is not text is not stored
func TestGatewayRuntimeOrder(t *testing.T) {
	cases := []struct {
		config, provider, address string
		want                      map[string]string
	}{
		{`{"_route":{"provider":"p-a","base_url":"https://x","api_mode":null}}`, "", "", map[string]string{"provider": "p-a",
			"base_url": "https://x"}},
		{`{"_route":{"provider":"p-a","base_url":"https://x"},"provider":"top"}`, "bill", "", map[string]string{"provider": "p-a",
			"base_url": "https://x"}},
		{`{"provider":"top","base_url":"","api_mode":"chat"}`, "", "", map[string]string{"provider": "top", "api_mode": "chat"}},
		{`{}`, " p-b ", "", map[string]string{"provider": "p-b"}},
		{`{"base_url":"https://z"}`, "p-b", "", map[string]string{"provider": "p-b", "base_url": "https://z"}},
		{`{"base_url":"https://f","api_mode":"chat"}`, "p-m", "", map[string]string{"provider": "p-m", "base_url": "https://f",
			"api_mode": "chat"}},
		{`{"base_url":"https://f","api_mode":"chat"}`, "custom", "", map[string]string{"base_url": "https://f", "api_mode": "chat"}},
		{`{"base_url":"https://f","api_mode":"chat"}`, "auto", "https://c", map[string]string{"base_url": "https://f", "api_mode": "chat"}},
		{`{"provider":"top"}`, "p-b", "", map[string]string{"provider": "top"}},
		{``, "AUTO", "", map[string]string{}},
		{``, "CUSTOM", "", map[string]string{}},
		{`{}`, "custom", " https://c ", map[string]string{"provider": "custom", "base_url": "https://c"}},
		{`{"base_url":"https://top"}`, "custom", "https://c", map[string]string{"provider": "custom", "base_url": "https://top"}},
		{`{"provider":"top"}`, "custom", "https://c", map[string]string{"provider": "top"}},
		{`{}`, "auto", "https://c", map[string]string{}},
		{`{"_route":{"base_url":"https://y"}}`, "", "", map[string]string{"base_url": "https://y"}},
		{`{"_route":{"base_url":"https://y"}}`, "p-b", "", map[string]string{"provider": "p-b"}},
		{`{"_route":{"provider":"p","base_url":"","api_mode":null}}`, "", "", map[string]string{"provider": "p", "base_url": ""}},
		{`{"provider":3,"_route":"nope"}`, "", "", map[string]string{}},
		{`{"_route":{"provider":3,"base_url":"https://y"}}`, "", "", map[string]string{"base_url": "https://y"}},
		{``, "", "", map[string]string{}},
	}
	for _, c := range cases {
		got := GatewayRuntime(settings(t, c.config), c.provider, c.address)
		if want := wantRoute(c.want); !sameRoute(got, want) {
			t.Fatalf("GatewayRuntime(%s, %q, %q) = %s, want %s", c.config, c.provider, c.address, shown(got), shown(want))
		}
		if got.Empty() != (len(c.want) == 0) {
			t.Fatalf("GatewayRuntime(%s, %q, %q) reads empty %v", c.config, c.provider, c.address, got.Empty())
		}
	}
}

// shown writes the route for a failure message
func shown(route RuntimeRoute) string {
	text := func(v *string) string {
		if v == nil {
			return "<none>"
		}
		return "\"" + *v + "\""
	}
	return "{" + text(route.Provider) + " " + text(route.BaseURL) + " " + text(route.Mode) + "}"
}

// A resumed session runs the model of the record its route comes from: the chosen route's own model over the model column that a fallback
// rewrote, else the model the settings picked, the billing provider filling the route only when it served the chosen model. A chosen
// route stored without its model and a confirmed lock that names the column take the column, an unconfirmed lock does not, and settings
// that are not a JSON object read as empty
func TestResumeRoutePairsModelAndRoute(t *testing.T) {
	cases := []struct {
		config, column, provider string
		model                    string
		want                     map[string]string
	}{
		{`{"_route":{"provider":"p-a","base_url":null,"api_mode":null,"model":"model-a"}}`, "vendor/model-b", "p-b", "model-a",
			map[string]string{"provider": "p-a"}},
		{`{"model":"model-a","provider":"p-a"}`, "vendor/model-b", "p-b", "model-a", map[string]string{"provider": "p-a"}},
		{`{"model":"model-a"}`, "vendor/model-b", "p-b", "model-a", map[string]string{}},
		{`{"model":"model-a","provider":"p-a","_route":{"provider":"p-c","api_mode":"mode-c"}}`, "model-c", "p-a", "model-c",
			map[string]string{"provider": "p-c", "api_mode": "mode-c"}},
		{`{"model":"model-a","provider":"p-a","_model_lock":{"model":"model-d","provider":"p-a","confirmed":true}}`, "model-d", "", "model-d",
			map[string]string{"provider": "p-a"}},
		{`{"model":"model-a","provider":"p-a","_model_lock":{"model":"model-d","provider":"p-a","confirmed":false}}`, "model-d", "", "model-a",
			map[string]string{"provider": "p-a"}},
		{``, "model-e", "p-b", "model-e", map[string]string{"provider": "p-b"}},
		{`{"model":"model-f"}`, "model-e", "", "model-f", map[string]string{}},
		{`not json`, "model-e", "", "model-e", map[string]string{}},
		{`[1,2]`, " model-e ", "p-b", "model-e", map[string]string{"provider": "p-b"}},
		{`{"model":3}`, "model-e", "", "model-e", map[string]string{}},
	}
	for _, c := range cases {
		session := &sessionsv1.Session{ModelConfig: c.config, Model: c.column, Provider: c.provider}
		model, route := ResumeRoute(session)
		if want := wantRoute(c.want); model != c.model || !sameRoute(route, want) {
			t.Fatalf("ResumeRoute(%s, %q, %q) = %q %s, want %q %s", c.config, c.column, c.provider, model, shown(route), c.model, shown(want))
		}
	}
	// The billing address fills a bare custom bucket only for the column's model
	session := &sessionsv1.Session{ModelConfig: `{}`, Model: "model-a", Provider: "custom", BaseUrl: "https://c"}
	if model, route := ResumeRoute(session); model != "model-a" || !sameRoute(route, wantRoute(map[string]string{"provider": "custom",
		"base_url": "https://c"})) {
		t.Fatalf("ResumeRoute of a custom bucket = %q %s", model, shown(route))
	}
	session.ModelConfig = `{"model":"model-b"}`
	if model, route := ResumeRoute(session); model != "model-b" || !route.Empty() {
		t.Fatalf("ResumeRoute of another model = %q %s", model, shown(route))
	}
}

// The records that SetModel and SetLock store, a Route under ChosenRouteKey and a RuntimeLock under ModelLockKey in their own JSON form,
// are the ones a resume reads: the chosen route's model and members, and a confirmed lock that names the column
func TestResumeRouteReadsTheStoredRecords(t *testing.T) {
	stored := func(key string, value any) string {
		data, err := json.Marshal(map[string]any{key: value})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	chosen := Route{Model: "model-a", Provider: "p-a", BaseURL: "https://x", Mode: "mode-a"}
	session := &sessionsv1.Session{ModelConfig: stored(ChosenRouteKey, chosen), Model: "vendor/model-b", Provider: "p-b"}
	if model, route := ResumeRoute(session); model != "model-a" || !sameRoute(route, wantRoute(map[string]string{"provider": "p-a",
		"base_url": "https://x", "api_mode": "mode-a"})) {
		t.Fatalf("ResumeRoute of a stored Route = %q %s", model, shown(route))
	}
	lock := RuntimeLock{Model: "model-c", Provider: "p-c", Confirmed: true, Updated: 1}
	session = &sessionsv1.Session{ModelConfig: stored(ModelLockKey, lock), Model: "model-c", Provider: "p-c"}
	if model, route := ResumeRoute(session); model != "model-c" || !sameRoute(route, wantRoute(map[string]string{"provider": "p-c"})) {
		t.Fatalf("ResumeRoute of a confirmed RuntimeLock = %q %s", model, shown(route))
	}
	lock.Confirmed = false
	session.ModelConfig = stored(ModelLockKey, lock)
	if model, _ := ResumeRoute(session); model != "model-c" {
		t.Fatalf("ResumeRoute of an unconfirmed RuntimeLock = %q, want the column", model)
	}
}
