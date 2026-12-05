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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	hassconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/homeassistant/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// messageLimit is the most characters icebath puts in one Home Assistant notification. The host splits a longer reply into several
// notifications.
const messageLimit = 4096

// Longest a call of Home Assistant's API, or its answer on the socket, may take
const callLimit = 15 * time.Second

// How long the socket may stay silent before it counts as fallen, and how often Home Assistant is asked whether it is there
const (
	silence = 90 * time.Second
	pingGap = 30 * time.Second
)

// Title of every notification an answer arrives as
const title = "icebath"

const hint = "Home Assistant sends you state changes from the user's home, and nobody may be reading along as you answer: each " +
	"message is an entity state change. Your answer arrives as a notification, so keep it to a few plain sentences, and stay " +
	"silent with [SILENT] when a change does not need a response. Markdown renders in Home Assistant's own notifications."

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

// A profile's connection to the user's Home Assistant
type home struct {
	link        *gateway.Link
	base, token string
	client      *http.Client

	mu sync.Mutex
	// When each entity was last told of
	told map[string]time.Time
	stop context.CancelFunc
	done chan struct{}
}

// What Home Assistant sends over its socket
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

// How a thing stands
type state struct {
	State      string         `json:"state"`
	Attributes map[string]any `json:"attributes"`
}

// Opens the socket, which says whether Home Assistant takes the token, and keeps it open until the connection ends
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	h := &home{link: link, base: strings.TrimRight(strings.TrimSpace(link.Config.GetString(hassconfig.URL)), "/"),
		token: strings.TrimSpace(link.Config.GetString(hassconfig.Token)), client: link.Client(0), told: map[string]time.Time{},
		done: make(chan struct{})}
	conn, err := h.open(ctx)
	if err != nil {
		if fatal, ok := errors.AsType[*wire.Fatal](err); ok {
			return nil, fatal.Err
		}
		// The address is said as the settings write it, what went wrong without the address it comes to
		shown := strings.TrimRight(link.Written(hassconfig.URL), "/")
		if shown != h.base {
			err = httpx.Unaddressed(err)
		}
		return nil, fmt.Errorf("Home Assistant at %s can't be reached: %w. Check Address in /settings home assistant.", shown, err)
	}
	cfg := link.Config
	if len(cfg.GetStringSlice(hassconfig.WatchDomains)) == 0 && len(cfg.GetStringSlice(hassconfig.WatchEntities)) == 0 &&
		!cfg.GetBool(hassconfig.WatchAll) {
		link.Tell("Home Assistant does not send changes to the agent until Watched kinds, Watched things or Watch everything is set in " +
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
			link.Log().Debug().Err(err).Msgf("The Home Assistant socket dropped again: %s", strs.Span(wait))
		})
		if err != nil {
			link.Lost(err)
		}
	}()
	return h, nil
}

// Opens the socket, signs in with the token and asks to be told of every change of state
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
			return got, fmt.Errorf("Home Assistant said %s where %s was due", strs.Filled(got.Type, "nothing"), kind)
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
		return fail(&wire.Fatal{Err: errors.New("Home Assistant does not take the token. Make a new long-lived access token and put it " +
			"into Token in /settings home assistant.")})
	}
	if err := conn.WriteJSON(map[string]any{"id": 1, "type": "subscribe_events", "event_type": "state_changed"}); err != nil {
		return fail(err)
	}
	if got, err := expect("result"); err != nil || got.Success == nil || !*got.Success {
		return fail(fmt.Errorf("Home Assistant refused the change subscription: %w", errors.Join(err, errors.New(strs.Filled(got.Message,
			"it did not give a reason")))))
	}
	return conn, nil
}

// Reads the changes Home Assistant tells of until the socket falls, asking it now and then whether it is there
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
			return &wire.Fatal{Err: errors.New("Home Assistant took the token away. Make a new long-lived access token and put it into " +
				"Token in /settings home assistant.")}
		}
		if got.Type == "event" && got.Event != nil {
			h.changed(got.Event.Data.Entity, got.Event.Data.Old, got.Event.Data.New)
		}
	}
}

// Whether the profile watches the entity: never one it ignores, then one of a kind or a name it watches, otherwise every one when it
// watches everything
func (h *home) watched(entity string) bool {
	cfg := h.link.Config
	domain, _, _ := strings.Cut(entity, ".")
	listed := func(key, item string) bool {
		for _, entry := range cfg.GetStringSlice(key) {
			// A list set by a variable comes as one item with commas in it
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

// Kinds of thing that are on or off
var switched = []string{"light", "switch", "fan", "input_boolean", "siren", "humidifier"}

// What a change of a thing reads as, empty for one that is no change of its state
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

// Hands a change of a watched thing to the host as a message of the one chat of the home, unless the thing was told of a moment ago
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

// The one chat every change of the home arrives in
var events = gateway.Chat{ID: hassconfig.Events, Kind: gateway.Direct, Title: "Home Assistant Events"}

// What Home Assistant knows of a chat, which is the one every change arrives in
func (h *home) Describe(_ context.Context, id string) (gateway.Chat, error) {
	if id != hassconfig.Events {
		return gateway.Chat{}, gateway.Refuse(fmt.Errorf("Home Assistant has one chat, %s, and %s is not it.", hassconfig.Events, id))
	}
	return events, nil
}

// Sends the answer through the service the profile names: a notification kept in Home Assistant, or one on a phone
func (h *home) Send(ctx context.Context, _ gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	if strings.TrimSpace(out.Text) == "" {
		return gateway.Sent{}, gateway.Refuse(errors.New("Home Assistant's notifications carry text alone."))
	}
	service := strings.TrimSpace(h.link.Config.GetString(hassconfig.NotifyService))
	domain, name, ok := strings.Cut(service, ".")
	if !ok || domain == "" || name == "" {
		return gateway.Sent{}, gateway.Refuse(fmt.Errorf("%q is not a Home Assistant service. Use a form such as notify.mobile_app_my_phone in "+
			"/settings home assistant.", service))
	}
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	err := wire.JSON(ctx, h.client, http.MethodPost, h.base+"/api/services/"+domain+"/"+name, http.Header{"Authorization": {"Bearer " + h.token}},
		map[string]any{"title": title, "message": out.Text}, nil)
	if failed, ok := errors.AsType[*wire.Error](err); ok && (failed.Status == http.StatusBadRequest || failed.Status == http.StatusNotFound) {
		return gateway.Sent{}, gateway.Refuse(fmt.Errorf("Home Assistant has no service %s to send answers through.", service))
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
