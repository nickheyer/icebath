package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	homeconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/homeassistant/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Mock Home Assistant REST and WebSocket server for tool tests.
type house struct {
	mu       sync.Mutex
	states   []map[string]any
	called   []string
	payloads []map[string]any
	pulls    int
	// Rejects WebSocket auth when true.
	shut bool
}

func (h *house) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/websocket" {
		h.socket(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Bearer TOKEN" {
		http.Error(w, "401: Unauthorized", http.StatusUnauthorized)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	answer := func(value any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(value)
	}
	switch {
	case r.URL.Path == "/api/states":
		answer(h.states)
	case strings.HasPrefix(r.URL.Path, "/api/states/"):
		for _, one := range h.states {
			if one["entity_id"] == strings.TrimPrefix(r.URL.Path, "/api/states/") {
				answer(one)
				return
			}
		}
		http.Error(w, `{"message":"Entity not found."}`, http.StatusNotFound)
	case r.URL.Path == "/api/services":
		answer([]map[string]any{
			{"domain": "light", "services": map[string]any{"turn_on": map[string]any{"description": "Turns a light on.",
				"fields": map[string]any{"brightness": map[string]any{"description": "How bright, up to 255."}}}}},
			{"domain": "switch", "services": map[string]any{"toggle": map[string]any{"description": "Toggles a switch."}}},
		})
	case strings.HasPrefix(r.URL.Path, "/api/services/"):
		var payload map[string]any
		json.NewDecoder(r.Body).Decode(&payload)
		called := strings.TrimPrefix(r.URL.Path, "/api/services/")
		if r.URL.RawQuery != "" {
			called += "?" + r.URL.RawQuery
		}
		h.called, h.payloads = append(h.called, called), append(h.payloads, payload)
		switch called {
		case "light/turn_on":
			if payload["entity_id"] == "light.kitchen_main" {
				answer([]map[string]any{{"entity_id": "light.kitchen_main", "state": "on", "attributes": map[string]any{}}})
				return
			}
			answer([]any{})
		case "weather/get_forecasts":
			http.Error(w, `{"message":"Service call requires responses but caller did not ask for responses"}`, http.StatusBadRequest)
		case "weather/get_forecasts?return_response":
			answer(map[string]any{"changed_states": []any{}, "service_response": map[string]any{"weather.home": map[string]any{"forecast": "rain"}}})
		default:
			answer([]any{})
		}
	default:
		http.NotFound(w, r)
	}
}

// read returns the number of registry WebSocket fetches recorded.
func (h *house) read() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.pulls
}

func (h *house) socket(w http.ResponseWriter, r *http.Request) {
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	conn.WriteJSON(map[string]any{"type": "auth_required"})
	var auth map[string]any
	conn.ReadJSON(&auth)
	h.mu.Lock()
	shut := h.shut
	h.pulls++
	h.mu.Unlock()
	if auth["access_token"] != "TOKEN" || shut {
		conn.WriteJSON(map[string]any{"type": "auth_invalid", "message": "Invalid access token"})
		return
	}
	conn.WriteJSON(map[string]any{"type": "auth_ok"})
	for {
		var asked struct {
			ID   int    `json:"id"`
			Type string `json:"type"`
		}
		if conn.ReadJSON(&asked) != nil {
			return
		}
		var result any
		switch asked.Type {
		case "config/area_registry/list":
			result = []map[string]any{{"area_id": "kitchen", "name": "Kitchen"}, {"area_id": "den", "name": "Den"}}
		case "config/device_registry/list":
			result = []map[string]any{{"id": "d1", "area_id": "kitchen", "name": "Hue strip", "name_by_user": "Counter strip"},
				{"id": "d2", "area_id": "den", "name": "Plug"}}
		case "config/entity_registry/list":
			result = []map[string]any{{"entity_id": "light.kitchen_main", "area_id": "kitchen"}, {"entity_id": "light.strip", "device_id": "d1"},
				{"entity_id": "switch.fan", "device_id": "d2"}, {"entity_id": "sensor.loose"}}
		}
		// Emit an unrelated event first to verify the reader skips it.
		conn.WriteJSON(map[string]any{"id": asked.ID, "type": "event"})
		conn.WriteJSON(map[string]any{"id": asked.ID, "type": "result", "success": true, "result": result})
	}
}

func TestHomeAssistantTools(t *testing.T) {
	h := &house{states: []map[string]any{
		{"entity_id": "light.kitchen_main", "state": "off", "attributes": map[string]any{"friendly_name": "Main light", "brightness": 0},
			"last_changed": "2026-01-01T10:00:00Z", "last_updated": "2026-01-01T10:00:01Z"},
		{"entity_id": "light.strip", "state": "on", "attributes": map[string]any{"friendly_name": "Strip"}},
		{"entity_id": "switch.fan", "state": "off", "attributes": map[string]any{"friendly_name": "Den fan"}},
		{"entity_id": "sensor.loose", "state": "21.5", "attributes": map[string]any{"friendly_name": "Kitchen window thermometer"}},
		{"entity_id": "lock.front_door", "state": "locked", "attributes": map[string]any{"friendly_name": "Front door"}},
	}}
	server := httptest.NewServer(h)
	defer server.Close()
	cfg := gatewaytest.Config(t, homeconfig.Register, map[string]any{homeconfig.URL: server.URL + "/"})
	r := &registrant{registries: map[string]*layout{}}
	defs := map[string]tools.Def{}
	for _, def := range r.Tools() {
		defs[def.Name] = def
		if def.Toolset != "homeassistant" || def.Schema == nil || def.About == "" || len(def.About) > 70 || strings.HasSuffix(def.About, ".") {
			t.Errorf("%s is declared as %+v", def.Name, def)
		}
	}
	if len(defs) != 4 {
		t.Fatalf("%d tools are declared", len(defs))
	}
	env := &tools.Env{Config: cfg}
	// Tools are enabled only when an access token is configured.
	if defs["ha_get_state"].Check(env) {
		t.Error("expected tools to be disabled without a token")
	}
	if err := cfg.Set(homeconfig.Token, " TOKEN "); err != nil {
		t.Fatal(err)
	}
	if !defs["ha_get_state"].Check(env) {
		t.Error("expected tools to be enabled when a token is configured")
	}
	call := func(name string, args map[string]any) (map[string]any, string) {
		t.Helper()
		raw, _ := json.Marshal(args)
		var decoded map[string]any
		json.Unmarshal(raw, &decoded)
		answer := defs[name].Handler(context.Background(), &tools.Call{Name: name, Args: decoded, RawArgs: string(raw), Env: env})
		var out map[string]any
		if err := json.Unmarshal([]byte(answer), &out); err != nil {
			t.Fatalf("%s answered %q", name, answer)
		}
		failed, _ := out["error"].(string)
		found, _ := out["result"].(map[string]any)
		return found, failed
	}
	listed := func(args map[string]any) []string {
		t.Helper()
		found, failed := call("ha_list_entities", args)
		if failed != "" {
			t.Fatalf("listing %v failed: %s", args, failed)
		}
		var ids []string
		for _, each := range found["entities"].([]any) {
			ids = append(ids, each.(map[string]any)["entity_id"].(string))
		}
		if found["count"] != float64(len(ids)) {
			t.Errorf("listing %v returned count %v, want %d", args, found["count"], len(ids))
		}
		return ids
	}
	same := func(got []string, want ...string) bool { return strings.Join(got, " ") == strings.Join(want, " ") }

	// Bare listing returns all entities without hitting registries; domain narrows it.
	if got := listed(nil); len(got) != 5 || h.read() != 0 {
		t.Errorf("got %v after %d registry reads", got, h.read())
	}
	if got := listed(map[string]any{"domain": "light"}); !same(got, "light.kitchen_main", "light.strip") {
		t.Errorf("unexpected light entities: %v", got)
	}
	// Area queries fetch registries so entities match by device area as well as friendly name.
	kitchen, failed := call("ha_list_entities", map[string]any{"area": "kitchen"})
	if failed != "" || h.read() != 1 {
		t.Fatalf("area query failed (%q) or read registries %d times", failed, h.read())
	}
	var inKitchen []string
	for _, each := range kitchen["entities"].([]any) {
		one := each.(map[string]any)
		inKitchen = append(inKitchen, one["entity_id"].(string))
		if one["entity_id"] == "light.strip" && (one["area"] != "Kitchen" || one["device"] != "Counter strip") {
			t.Errorf("unexpected light.strip metadata: %v", one)
		}
	}
	if !same(inKitchen, "light.kitchen_main", "light.strip", "sensor.loose") {
		t.Errorf("unexpected kitchen entities: %v", inKitchen)
	}
	// Cached registry metadata populates area and device on subsequent queries.
	if all, _ := call("ha_list_entities", map[string]any{"name": "fan"}); h.read() != 1 || len(all["entities"].([]any)) != 1 ||
		all["entities"].([]any)[0].(map[string]any)["area"] != "Den" || all["entities"].([]any)[0].(map[string]any)["device"] != "Plug" {
		t.Errorf("unexpected fan query result (%v) after %d reads", all, h.read())
	}
	if got := listed(map[string]any{"name": "STRIP"}); !same(got, "light.strip") {
		t.Errorf("unexpected name filter result: %v", got)
	}
	if got := listed(map[string]any{"entity_ids": []any{"switch.fan", "lock.front_door"}, "domain": "light"}); !same(got, "switch.fan", "lock.front_door") {
		t.Errorf("unexpected entity_ids filter result: %v", got)
	}
	// Listings truncate at max or MaxEntities and include a truncation note.
	cut, _ := call("ha_list_entities", map[string]any{"max": 2})
	if cut["count"] != float64(2) || cut["truncated"] != true || !strings.Contains(cut["truncated_note"].(string), "first 2 of 5") {
		t.Errorf("unexpected truncated result: %v", cut)
	}
	if err := cfg.Set(homeconfig.MaxEntities, 3); err != nil {
		t.Fatal(err)
	}
	if capped, _ := call("ha_list_entities", nil); capped["count"] != float64(3) || capped["truncated"] != true {
		t.Errorf("unexpected profile-capped result: %v", capped)
	}
	if wide, _ := call("ha_list_entities", map[string]any{"max": "50"}); wide["count"] != float64(5) || wide["truncated"] != nil {
		t.Errorf("unexpected override result: %v", wide)
	}
	if _, failed := call("ha_list_entities", map[string]any{"max": "many"}); failed != "Invalid max value: many (expected a positive integer)" {
		t.Errorf("unexpected invalid max error: %q", failed)
	}
	cfg.Set(homeconfig.MaxEntities, 0)

	// Single entity state lookup.
	state, failed := call("ha_get_state", map[string]any{"entity_id": "light.kitchen_main"})
	if failed != "" || state["state"] != "off" || state["attributes"].(map[string]any)["brightness"] != float64(0) ||
		state["last_changed"] != "2026-01-01T10:00:00Z" {
		t.Errorf("unexpected state response: %v, %q", state, failed)
	}
	if _, failed := call("ha_get_state", map[string]any{}); failed != "Missing required parameter: entity_id" {
		t.Errorf("unexpected missing entity_id error: %q", failed)
	}
	if _, failed := call("ha_get_state", map[string]any{"entity_id": "light/../../config"}); failed != "Invalid entity_id format: light/../../config" {
		t.Errorf("unexpected malformed entity_id error: %q", failed)
	}
	if _, failed := call("ha_get_state", map[string]any{"entity_id": "light.nowhere"}); !strings.HasPrefix(failed, "Failed to get state for light.nowhere: HTTP 404") {
		t.Errorf("unexpected missing entity error: %q", failed)
	}

	// Service listing, filtered by domain or unfiltered.
	services, failed := call("ha_list_services", map[string]any{"domain": "light"})
	if failed != "" || services["count"] != float64(1) {
		t.Fatalf("unexpected services response: %v, %q", services, failed)
	}
	on := services["domains"].([]any)[0].(map[string]any)["services"].(map[string]any)["turn_on"].(map[string]any)
	if on["description"] != "Turns a light on." || on["fields"].(map[string]any)["brightness"] != "How bright, up to 255." {
		t.Errorf("unexpected turn_on service metadata: %v", on)
	}
	if all, _ := call("ha_list_services", nil); all["count"] != float64(2) {
		t.Errorf("unexpected unfiltered service count: %v", all)
	}

	// Service calls report changed entities and forward extra data fields.
	done, failed := call("ha_call_service", map[string]any{"domain": "light", "service": "turn_on", "entity_id": "light.kitchen_main",
		"data": `{"brightness": 200}`})
	if failed != "" || done["success"] != true || done["service"] != "light.turn_on" ||
		done["affected_entities"].([]any)[0].(map[string]any)["state"] != "on" {
		t.Errorf("unexpected service call result: %v, %q", done, failed)
	}
	if last := h.payloads[len(h.payloads)-1]; last["entity_id"] != "light.kitchen_main" || last["brightness"] != float64(200) {
		t.Errorf("unexpected service payload: %v", last)
	}
	// Empty affected_entities triggers diagnostics for no-op, domain mismatch, or missing entity.
	if already, _ := call("ha_call_service", map[string]any{"domain": "light", "service": "turn_on", "entity_id": "light.strip"}); already["success"] != true ||
		already["note"] != "light.strip was already in state 'on', nothing to change." || already["error"] != nil {
		t.Errorf("unexpected no-op result: %v", already)
	}
	if wrong, _ := call("ha_call_service", map[string]any{"domain": "light", "service": "turn_on", "entity_id": "switch.fan"}); wrong["success"] != false ||
		!strings.Contains(wrong["error"].(string), "is in the 'switch' domain, not 'light'") || !strings.Contains(wrong["error"].(string), "Call switch.turn_on instead") {
		t.Errorf("unexpected domain mismatch result: %v", wrong)
	}
	if gone, _ := call("ha_call_service", map[string]any{"domain": "light", "service": "turn_on", "entity_id": "light.nowhere"}); gone["success"] != false ||
		!strings.Contains(gone["error"].(string), "light.nowhere does not exist in Home Assistant") {
		t.Errorf("unexpected missing entity result: %v", gone)
	}
	// Services requiring responses are retried with ?return_response.
	forecast, failed := call("ha_call_service", map[string]any{"domain": "weather", "service": "get_forecasts", "entity_id": "weather.home",
		"data": map[string]any{"type": "daily"}})
	if failed != "" || forecast["success"] != true || forecast["service_response"].(map[string]any)["weather.home"].(map[string]any)["forecast"] != "rain" {
		t.Errorf("unexpected forecast response: %v, %q", forecast, failed)
	}
	if n := len(h.called); h.called[n-2] != "weather/get_forecasts" || h.called[n-1] != "weather/get_forecasts?return_response" {
		t.Errorf("unexpected forecast service call sequence: %v", h.called)
	}
	// Malformed inputs and blocked domains are rejected before calling Home Assistant.
	before := len(h.called)
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"domain": "light"}, "Missing required parameters: domain and service"},
		{map[string]any{"domain": "light/x", "service": "turn_on"}, `Invalid domain format: "light/x"`},
		{map[string]any{"domain": "light", "service": "turn_on?x"}, `Invalid service format: "turn_on?x"`},
		{map[string]any{"domain": "shell_command", "service": "restart"}, "Service domain 'shell_command' is blocked for security. Blocked " +
			"domains: command_line, hassio, pyscript, python_script, rest_command, shell_command"},
		{map[string]any{"domain": "hassio", "service": "host_reboot", "entity_id": "light.kitchen_main"}, "Service domain 'hassio' is blocked"},
		{map[string]any{"domain": "light", "service": "turn_on", "entity_id": "LIGHT.X"}, "Invalid entity_id format: LIGHT.X"},
		{map[string]any{"domain": "light", "service": "turn_on", "data": "{brightness"}, "Invalid JSON string in 'data' parameter: "},
		{map[string]any{"domain": "light", "service": "turn_on", "data": "[1]"}, "Invalid data parameter: expected a JSON object"},
		{map[string]any{"domain": "light", "service": "turn_on", "data": []any{"a"}}, "Invalid data parameter: expected a JSON object"},
	} {
		if _, failed := call("ha_call_service", c.args); !strings.HasPrefix(failed, c.want) {
			t.Errorf("%v gave %q, want %q", c.args, failed, c.want)
		}
	}
	if len(h.called) != before {
		t.Errorf("rejected calls reached Home Assistant: %v", h.called[before:])
	}

	// Hidden and unallowed entities are filtered from listings, state checks, and service calls.
	if err := cfg.Set(homeconfig.DenyEntities, []string{"lock.*"}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(homeconfig.AllowEntities, []string{"light.", "lock.front_door", "sensor.loose", "script.goodnight"}); err != nil {
		t.Fatal(err)
	}
	if got := listed(nil); !same(got, "light.kitchen_main", "light.strip", "sensor.loose") {
		t.Errorf("unexpected visible entities: %v", got)
	}
	if _, failed := call("ha_get_state", map[string]any{"entity_id": "lock.front_door"}); !strings.HasPrefix(failed, "lock.front_door is blocked by settings (excluded by the Hidden entities setting).") {
		t.Errorf("unexpected hidden entity error: %q", failed)
	}
	if _, failed := call("ha_get_state", map[string]any{"entity_id": "switch.fan"}); !strings.Contains(failed, "not in the Allowed entities setting") {
		t.Errorf("unexpected unallowed entity error: %q", failed)
	}
	before = len(h.called)
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"domain": "lock", "service": "unlock", "entity_id": "lock.front_door"},
			"Refused by the settings: lock.front_door is excluded by Hidden entities (pattern lock.*); lock.unlock refused."},
		{map[string]any{"domain": "switch", "service": "toggle", "entity_id": "switch.fan"},
			"Refused by the settings: switch.fan is not in Allowed entities; switch.toggle refused."},
		{map[string]any{"domain": "light", "service": "turn_off", "data": `{"area_id": "kitchen"}`},
			"Refused by the settings: light.turn_off targets by area_id, which cannot be checked"},
		{map[string]any{"domain": "light", "service": "turn_off", "data": `{"target": {"device_id": ["d1"]}}`},
			"Refused by the settings: light.turn_off targets by device_id, which cannot be checked"},
		{map[string]any{"domain": "light", "service": "turn_off", "data": `{"entity_id": "all"}`},
			"Refused by the settings: light.turn_off with entity_id 'all' would affect every entity"},
		{map[string]any{"domain": "light", "service": "turn_off"},
			"Refused by the settings: light.turn_off has no entity target and could affect every light entity"},
		{map[string]any{"domain": "scene", "service": "create", "data": `{"snapshot_entities": "light.strip, lock.x"}`},
			"Refused by the settings: lock.x is excluded by Hidden entities (pattern lock.*); scene.create refused."},
		{map[string]any{"domain": "script", "service": "open_garage"},
			"Refused by the settings: script.open_garage is not in Allowed entities; script.open_garage refused."},
	} {
		if _, failed := call("ha_call_service", c.args); !strings.HasPrefix(failed, c.want) {
			t.Errorf("%v gave %q, want %q", c.args, failed, c.want)
		}
	}
	if len(h.called) != before {
		t.Errorf("disallowed calls reached Home Assistant: %v", h.called[before:])
	}
	// Entityless domains, allowed scripts, and allowed entities still succeed.
	for _, args := range []map[string]any{
		{"domain": "notify", "service": "mobile_app", "data": `{"message": "hello"}`},
		{"domain": "script", "service": "goodnight"},
		{"domain": "light", "service": "turn_on", "data": map[string]any{"entity_id": []any{"light.kitchen_main", "light.strip"}}},
	} {
		if _, failed := call("ha_call_service", args); failed != "" {
			t.Errorf("%v failed unexpectedly: %s", args, failed)
		}
	}
	if len(h.called) != before+3 {
		t.Errorf("unexpected service call count: %v", h.called[before:])
	}
	cfg.Set(homeconfig.DenyEntities, []string{})
	cfg.Set(homeconfig.AllowEntities, []string{"*"})

	// Unauthorized requests return HTTP 401.
	if err := cfg.Set(homeconfig.Token, "WRONG"); err != nil {
		t.Fatal(err)
	}
	if _, failed := call("ha_list_entities", nil); !strings.HasPrefix(failed, "Failed to list entities: HTTP 401") {
		t.Errorf("unexpected 401 error: %q", failed)
	}
}

// TestHomeAssistantRooms verifies area filtering falls back to attributes and respects registry failure cooldown.
func TestHomeAssistantRooms(t *testing.T) {
	h := &house{shut: true, states: []map[string]any{
		{"entity_id": "light.a", "state": "on", "attributes": map[string]any{"friendly_name": "Kitchen lamp"}},
		{"entity_id": "light.b", "state": "on", "attributes": map[string]any{"friendly_name": "Lamp", "area": "Kitchen"}},
		{"entity_id": "light.c", "state": "on", "attributes": map[string]any{"friendly_name": "Hall lamp"}},
	}}
	server := httptest.NewServer(h)
	defer server.Close()
	cfg := gatewaytest.Config(t, homeconfig.Register, map[string]any{homeconfig.URL: server.URL, homeconfig.Token: "TOKEN"})
	r := &registrant{registries: map[string]*layout{}}
	home, err := settled(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		found, err := r.list(context.Background(), home, "", "kitchen", "", nil, 0)
		if err != nil || found["count"] != 2 {
			t.Fatalf("unexpected kitchen results: %v, %v", found, err)
		}
	}
	if h.read() != 1 {
		t.Errorf("expected 1 registry attempt during cooldown, got %d", h.read())
	}
}

func TestHomeAssistantPatterns(t *testing.T) {
	for _, c := range []struct {
		id      string
		pattern string
		want    bool
	}{
		{"light.kitchen", "light.kitchen", true},
		{"light.kitchen", "light.*", true},
		{"light.kitchen", "light.", true},
		{"light.kitchen", "light", false},
		{"lightning.rod", "light.", false},
		{"lightning.rod", "light*", true},
		{"sensor.kitchen_temp", "sensor.kitchen_", true},
		{"sensor.kitchenette", "sensor.kitchen_", false},
		{"sensor.kitchen", "sensor.kitchen_*", true},
		{"sensor.temp_1", "sensor.temp_?", true},
		{"sensor.temp_12", "sensor.temp_?", false},
		{"sensor.temp_1", "sensor.temp_[12]", true},
		{"sensor.temp_3", "sensor.temp_[!12]", true},
		{"sensor.temp_3", "sensor.temp_[12]", false},
		{"switch.a+b", "switch.a+b", true},
		{"switch.aab", "switch.a+b", false},
		{"light.x", "", false},
	} {
		if got := matches(c.id, []string{c.pattern}); got != c.want {
			t.Errorf("matches(%q, %q) = %v", c.id, c.pattern, got)
		}
	}
	if _, err := based("homeassistant.local:8123"); err == nil || !strings.Contains(err.Error(), "missing an http:// or https:// scheme") {
		t.Errorf("expected missing scheme error, got %v", err)
	}
	if base, err := based(" https://ha.example.com// "); err != nil || base != "https://ha.example.com" {
		t.Errorf("based returned %q, %v", base, err)
	}
}
