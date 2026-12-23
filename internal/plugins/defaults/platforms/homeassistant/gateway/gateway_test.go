package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	hassconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/homeassistant/config"
)

func TestDescribe(t *testing.T) {
	on, off := &state{State: "on", Attributes: map[string]any{"friendly_name": "Front Door"}}, &state{State: "off"}
	for _, c := range []struct {
		entity   string
		old, now *state
		want     string
	}{
		{"binary_sensor.door", off, on, "[Home Assistant] Front Door: triggered (was cleared)"},
		{"light.hall", off, on, "[Home Assistant] Front Door: turned on"},
		{"sensor.temp", &state{State: "20"}, &state{State: "21", Attributes: map[string]any{"unit_of_measurement": "°C"}},
			"[Home Assistant] sensor.temp: changed from 20°C to 21°C"},
		{"lock.door", nil, &state{State: "locked"}, "[Home Assistant] lock.door (lock.door): changed from 'unknown' to 'locked'"},
		{"light.hall", on, on, ""},
		{"light.hall", on, nil, ""},
	} {
		if got := describe(c.entity, c.old, c.now); got != c.want {
			t.Errorf("describe(%s) = %q, want %q", c.entity, got, c.want)
		}
	}
}

func TestHomeAssistant(t *testing.T) {
	notified := make(chan map[string]any, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/websocket" {
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			body["path"], body["auth"] = r.URL.Path, r.Header.Get("Authorization")
			notified <- body
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		conn.WriteJSON(map[string]any{"type": "auth_required"})
		var auth map[string]any
		conn.ReadJSON(&auth)
		if auth["access_token"] != "TOKEN" {
			conn.WriteJSON(map[string]any{"type": "auth_invalid"})
			return
		}
		conn.WriteJSON(map[string]any{"type": "auth_ok"})
		var subscribe map[string]any
		conn.ReadJSON(&subscribe)
		conn.WriteJSON(map[string]any{"id": subscribe["id"], "type": "result", "success": subscribe["event_type"] == "state_changed"})
		change := func(entity, old, now string) {
			conn.WriteJSON(map[string]any{"type": "event", "event": map[string]any{"data": map[string]any{"entity_id": entity,
				"old_state": map[string]any{"state": old}, "new_state": map[string]any{"state": now}}}})
		}
		change("light.hall", "off", "on")
		change("binary_sensor.door", "off", "on")
		change("binary_sensor.door", "on", "off")
		change("binary_sensor.shed", "off", "on")
		change("alarm_control_panel.home", "disarmed", "armed_away")
		conn.ReadMessage()
	}))
	t.Cleanup(server.CloseClientConnections)
	settings := map[string]any{hassconfig.URL: server.URL, hassconfig.Token: "TOKEN", hassconfig.WatchDomains: []string{"binary_sensor"},
		hassconfig.WatchEntities: []string{"alarm_control_panel.home"}, hassconfig.IgnoreEntities: []string{"binary_sensor.shed"}}
	cfg := gatewaytest.Config(t, hassconfig.Register, settings)
	platform := gatewaytest.Platform(t, Register)
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	// light.hall is unwatched, the second door event falls within cooldown, and binary_sensor.shed is ignored.
	first := heard.Next(t)
	if first.Chat.ID != hassconfig.Events || !strings.Contains(first.Text, "binary_sensor.door: triggered") || first.From.ID != "homeassistant" {
		t.Errorf("unexpected door event: %+v", first)
	}
	if second := heard.Next(t); !strings.Contains(second.Text, "alarm state changed from 'disarmed' to 'armed_away'") {
		t.Errorf("got %q after door event, want alarm state change", second.Text)
	}
	if _, err := conn.Send(context.Background(), first.Chat, gateway.Outgoing{Text: "The door is open."}); err != nil {
		t.Fatal(err)
	}
	if sent := <-notified; sent["path"] != "/api/services/persistent_notification/create" || sent["message"] != "The door is open." ||
		sent["auth"] != "Bearer TOKEN" {
		t.Errorf("unexpected notification request: %v", sent)
	}

	settings[hassconfig.Token] = "OTHER"
	cfg = gatewaytest.Config(t, hassconfig.Register, settings)
	link, _ = gatewaytest.Link(t, cfg, platform)
	if _, err := platform.Connect(context.Background(), link); err == nil || !strings.Contains(err.Error(), "long-lived access token") {
		t.Errorf("expected invalid token error, got %v", err)
	}
}
