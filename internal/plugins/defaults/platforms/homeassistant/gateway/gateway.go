package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	hassconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/homeassistant/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// messageLimit is the maximum characters per Home Assistant notification; longer replies are split by the gateway.
const messageLimit = 4096

// Timeout for Home Assistant API requests and WebSocket handshakes.
const callLimit = 15 * time.Second

// WebSocket idle timeout and keepalive ping interval.
const (
	silence = 90 * time.Second
	pingGap = 30 * time.Second
)

// Default title for outgoing notifications.
const title = "icebath"

const hint = "Home Assistant sends entity state changes from the user's home, and your reply arrives as a notification. Keep replies to a " +
	"few plain sentences, and reply with [SILENT] when a state change needs no response. Home Assistant persistent notifications render " +
	"Markdown."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:      hassconfig.Name,
		Title:     "Home Assistant",
		About:     "State changes in your home",
		Limit:     messageLimit,
		Hint:      hint,
		Soundless: true,
		Access:    hassconfig.Shape,
		Ready: func(cfg *config.Config) bool {
			return strings.TrimSpace(cfg.GetString(hassconfig.URL)) != "" && strings.TrimSpace(cfg.GetString(hassconfig.Token)) != ""
		},
		Connect: connect,
	})
}

// home manages a Home Assistant WebSocket and notification connection.
type home struct {
	link        *gateway.Link
	base, token string
	client      *http.Client

	mu sync.Mutex
	// Last notification timestamp per entity for cooldown enforcement.
	told map[string]time.Time
	stop context.CancelFunc
	done chan struct{}
}

// WebSocket frame from Home Assistant.
type frame struct {
	ID      int    `json:"id"`
	Type    string `json:"type"`
	Success *bool  `json:"success"`
	Message string `json:"message"`
	Event   *struct {
		Data struct {
			Entity string `json:"entity_id"`
			Old    *state `json:"old_state"`
			New    *state `json:"new_state"`
		} `json:"data"`
	} `json:"event"`
}

// Entity state snapshot.
type state struct {
	State      string         `json:"state"`
	Attributes map[string]any `json:"attributes"`
}

// connect opens the WebSocket connection, authenticates, and keeps it running until closed.
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	h := &home{link: link, base: strings.TrimRight(strings.TrimSpace(link.Config.GetString(hassconfig.URL)), "/"),
		token: strings.TrimSpace(link.Config.GetString(hassconfig.Token)), client: link.Client(0), told: map[string]time.Time{},
		done: make(chan struct{})}
	conn, err := h.open(ctx)
	if err != nil {
		if fatal, ok := errors.AsType[*wire.Fatal](err); ok {
			return nil, fatal.Err
		}
		// Report the unexpanded config value if URL contains env placeholders.
		shown := strings.TrimRight(link.Written(hassconfig.URL), "/")
		if shown != h.base {
			err = httpx.Unaddressed(err)
		}
		return nil, fmt.Errorf("Unable to reach Home Assistant at %s: %w. Check Address in /settings home assistant.", shown, err)
	}
	cfg := link.Config
	if len(cfg.GetStringSlice(hassconfig.WatchDomains)) == 0 && len(cfg.GetStringSlice(hassconfig.WatchEntities)) == 0 &&
		!cfg.GetBool(hassconfig.WatchAll) {
		link.Tell("Home Assistant will not send state changes until Watched domains, Watched entities, or Watch everything is configured in " +
			"/settings home assistant.")
	}
	running, stop := context.WithCancel(link.Context())
	h.stop = stop
	go func() {
		defer close(h.done)
		first := conn
		err := wire.Keep(running, func(ctx context.Context) (*websocket.Conn, error) {
			if first != nil {
				conn := first
				first = nil
				return conn, nil
			}
			return h.open(ctx)
		}, h.listen, func(err error, wait time.Duration) {
			link.Log().Debug().Err(err).Msgf("Home Assistant WebSocket disconnected; retrying in %s", strs.Span(wait))
		})
		if err != nil {
			link.Lost(err)
		}
	}()
	return h, nil
}

// open dials the Home Assistant WebSocket, authenticates, and subscribes to state_changed events.
func (h *home) open(ctx context.Context) (*websocket.Conn, error) {
	conn, err := wire.Dial(ctx, h.link.Env(), "ws"+strings.TrimPrefix(h.base, "http")+"/api/websocket", nil)
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(8 << 20)
	conn.SetReadDeadline(time.Now().Add(callLimit))
	expect := func(kind string) (frame, error) {
		var got frame
		if err := conn.ReadJSON(&got); err != nil {
			return got, err
		}
		if got.Type != kind {
			return got, fmt.Errorf("unexpected Home Assistant message type %s (expected %s)", strs.Filled(got.Type, "empty"), kind)
		}
		return got, nil
	}
	fail := func(err error) (*websocket.Conn, error) {
		conn.Close()
		return nil, err
	}
	if _, err := expect("auth_required"); err != nil {
		return fail(err)
	}
	if err := conn.WriteJSON(map[string]any{"type": "auth", "access_token": h.token}); err != nil {
		return fail(err)
	}
	var signed frame
	if err := conn.ReadJSON(&signed); err != nil {
		return fail(err)
	}
	if signed.Type != "auth_ok" {
		return fail(&wire.Fatal{Err: errors.New("Home Assistant rejected the access token. Create a new long-lived access token and update " +
			"Token in /settings home assistant.")})
	}
	if err := conn.WriteJSON(map[string]any{"id": 1, "type": "subscribe_events", "event_type": "state_changed"}); err != nil {
		return fail(err)
	}
	if got, err := expect("result"); err != nil || got.Success == nil || !*got.Success {
		return fail(fmt.Errorf("Home Assistant rejected the state_changed subscription: %w", errors.Join(err, errors.New(strs.Filled(got.Message,
			"no reason provided")))))
	}
	return conn, nil
}

// listen reads state_changed events until the WebSocket closes, sending periodic pings.
func (h *home) listen(ctx context.Context, conn *websocket.Conn) error {
	var writing sync.Mutex
	asking := time.NewTicker(pingGap)
	defer asking.Stop()
	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		for id := 2; ; id++ {
			select {
			case <-stopped:
				return
			case <-ctx.Done():
				return
			case <-asking.C:
				writing.Lock()
				err := conn.WriteJSON(map[string]any{"id": id, "type": "ping"})
				writing.Unlock()
				if err != nil {
					return
				}
			}
		}
	}()
	for {
		conn.SetReadDeadline(time.Now().Add(silence))
		var got frame
		if err := conn.ReadJSON(&got); err != nil {
			return err
		}
		if got.Type == "auth_invalid" {
			return &wire.Fatal{Err: errors.New("Home Assistant revoked the access token. Create a new long-lived access token and update " +
				"Token in /settings home assistant.")}
		}
		if got.Type == "event" && got.Event != nil {
			h.changed(got.Event.Data.Entity, got.Event.Data.Old, got.Event.Data.New)
		}
	}
}

// watched reports whether state changes for entity should be forwarded to the agent.
func (h *home) watched(entity string) bool {
	cfg := h.link.Config
	domain, _, _ := strings.Cut(entity, ".")
	listed := func(key, item string) bool {
		for _, entry := range cfg.GetStringSlice(key) {
			// Env-configured lists arrive as a single comma-separated entry.
			for _, name := range strings.Split(entry, ",") {
				if strings.TrimSpace(name) == item {
					return true
				}
			}
		}
		return false
	}
	if listed(hassconfig.IgnoreEntities, entity) {
		return false
	}
	if len(cfg.GetStringSlice(hassconfig.WatchDomains)) > 0 || len(cfg.GetStringSlice(hassconfig.WatchEntities)) > 0 {
		return listed(hassconfig.WatchDomains, domain) || listed(hassconfig.WatchEntities, entity)
	}
	return cfg.GetBool(hassconfig.WatchAll)
}

// Domains with binary on/off states.
var switched = []string{"light", "switch", "fan", "input_boolean", "siren", "humidifier"}

// describe formats a state transition as a human-readable line, or returns "" if state did not change.
func describe(entity string, old, now *state) string {
	if now == nil {
		return ""
	}
	before := "unknown"
	if old != nil && old.State != "" {
		before = old.State
	}
	after := strs.Filled(now.State, "unknown")
	if before == after {
		return ""
	}
	attribute := func(name, missing string) string {
		if value, ok := now.Attributes[name]; ok && value != nil {
			return fmt.Sprint(value)
		}
		return missing
	}
	name := attribute("friendly_name", entity)
	triggered := func(value string) string {
		if value == "on" {
			return "triggered"
		}
		return "cleared"
	}
	switch domain, _, _ := strings.Cut(entity, "."); {
	case domain == "climate":
		return fmt.Sprintf("[Home Assistant] %s: HVAC mode changed from '%s' to '%s' (current: %s, target: %s)", name, before, after,
			attribute("current_temperature", "?"), attribute("temperature", "?"))
	case domain == "sensor":
		unit := attribute("unit_of_measurement", "")
		return fmt.Sprintf("[Home Assistant] %s: changed from %s%s to %s%s", name, before, unit, after, unit)
	case domain == "binary_sensor":
		return fmt.Sprintf("[Home Assistant] %s: %s (was %s)", name, triggered(after), triggered(before))
	case slices.Contains(switched, domain):
		turned := "off"
		if after == "on" {
			turned = "on"
		}
		return fmt.Sprintf("[Home Assistant] %s: turned %s", name, turned)
	case domain == "alarm_control_panel":
		return fmt.Sprintf("[Home Assistant] %s: alarm state changed from '%s' to '%s'", name, before, after)
	}
	return fmt.Sprintf("[Home Assistant] %s (%s): changed from '%s' to '%s'", name, entity, before, after)
}

// changed forwards a watched entity state change unless the entity is within its cooldown window.
func (h *home) changed(entity string, old, now *state) {
	if entity == "" || !h.watched(entity) {
		return
	}
	text := describe(entity, old, now)
	if text == "" {
		return
	}
	at := time.Now()
	h.mu.Lock()
	recent := at.Sub(h.told[entity]) < h.link.Config.GetDuration(hassconfig.Cooldown)
	if !recent {
		h.told[entity] = at
	}
	h.mu.Unlock()
	if recent {
		return
	}
	h.link.Receive(gateway.Message{ID: fmt.Sprintf("ha_%s_%d", entity, at.UnixNano()), Chat: events, From: gateway.Person{ID: "homeassistant",
		Name: "Home Assistant"}, Text: text, Mentioned: true, Time: at})
}

// Synthetic chat receiving all Home Assistant state change events.
var events = gateway.Chat{ID: hassconfig.Events, Kind: gateway.Direct, Title: "Home Assistant Events"}

// Describe returns metadata for the synthetic Home Assistant events chat.
func (h *home) Describe(_ context.Context, id string) (gateway.Chat, error) {
	if id != hassconfig.Events {
		return gateway.Chat{}, gateway.Refuse(fmt.Errorf("Unknown Home Assistant chat %q; only %q is supported.", id, hassconfig.Events))
	}
	return events, nil
}

// Send delivers a reply through the configured Home Assistant notify service.
func (h *home) Send(ctx context.Context, _ gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	if strings.TrimSpace(out.Text) == "" {
		return gateway.Sent{}, gateway.Refuse(errors.New("Home Assistant notifications require non-empty text."))
	}
	service := strings.TrimSpace(h.link.Config.GetString(hassconfig.NotifyService))
	domain, name, ok := strings.Cut(service, ".")
	if !ok || domain == "" || name == "" {
		return gateway.Sent{}, gateway.Refuse(fmt.Errorf("Invalid Home Assistant service %q. Use domain.service format (for example, "+
			"notify.mobile_app_my_phone) in /settings home assistant.", service))
	}
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	err := wire.JSON(ctx, h.client, http.MethodPost, h.base+"/api/services/"+domain+"/"+name, http.Header{"Authorization": {"Bearer " + h.token}},
		map[string]any{"title": title, "message": out.Text}, nil)
	if failed, ok := errors.AsType[*wire.Error](err); ok && (failed.Status == http.StatusBadRequest || failed.Status == http.StatusNotFound) {
		return gateway.Sent{}, gateway.Refuse(fmt.Errorf("Home Assistant service %s was not found.", service))
	}
	return gateway.Sent{}, err
}

func (h *home) Close() error {
	h.stop()
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
	}
	return nil
}
