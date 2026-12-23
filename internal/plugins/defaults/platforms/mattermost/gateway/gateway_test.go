package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	mattermostconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/mattermost/config"
)

// Mock Mattermost REST and WebSocket server for gateway tests.
type fake struct {
	mu     sync.Mutex
	events []map[string]any
	calls  []string
	bodies map[string]map[string]any
	signed chan string
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/v4/websocket" {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var hello struct {
			Action string `json:"action"`
			Data   struct {
				Token string `json:"token"`
			} `json:"data"`
		}
		if conn.ReadJSON(&hello) != nil {
			return
		}
		f.signed <- hello.Action + ":" + hello.Data.Token
		f.mu.Lock()
		events := f.events
		f.events = nil
		f.mu.Unlock()
		for _, event := range events {
			conn.WriteJSON(event)
		}
		conn.ReadMessage()
		return
	}
	if r.Header.Get("Authorization") != "Bearer TOKEN" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	key := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api/v4")
	var body map[string]any
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		json.NewDecoder(r.Body).Decode(&body)
	}
	f.mu.Lock()
	f.calls = append(f.calls, key)
	f.bodies[key] = body
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch key {
	case "GET /users/me":
		io.WriteString(w, `{"id":"bot","username":"icebot","is_bot":true}`)
	case "GET /users/ada":
		io.WriteString(w, `{"id":"ada","username":"ada","first_name":"Ada","last_name":"L","email":"ada@example.com"}`)
	case "POST /posts":
		if body["channel_id"] == "gone" {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"message":"You do not have the appropriate permissions."}`)
			return
		}
		io.WriteString(w, `{"id":"newpost"}`)
	case "GET /channels/c1":
		io.WriteString(w, `{"id":"c1","type":"O","display_name":"Town Square","team_id":"t1"}`)
	case "GET /channels/d1":
		io.WriteString(w, `{"id":"d1","type":"D"}`)
	case "POST /files":
		io.WriteString(w, `{"file_infos":[{"id":"file1"}]}`)
	case "GET /files/f9":
		io.WriteString(w, "file bytes")
	default:
		io.WriteString(w, `{"status":"OK"}`)
	}
}

func posted(post map[string]any, kind string, mentions ...string) map[string]any {
	data, _ := json.Marshal(post)
	named, _ := json.Marshal(mentions)
	return map[string]any{"event": "posted", "data": map[string]any{"post": string(data), "channel_type": kind,
		"channel_display_name": "Town Square", "mentions": string(named)}}
}

// altered creates a Mattermost post_edited or post_deleted WebSocket event without channel metadata.
func altered(event string, post map[string]any) map[string]any {
	data, _ := json.Marshal(post)
	return map[string]any{"event": event, "data": map[string]any{"post": string(data)}}
}

func TestMattermost(t *testing.T) {
	api := &fake{bodies: map[string]map[string]any{}, signed: make(chan string, 4), events: []map[string]any{
		{"event": "hello"},
		posted(map[string]any{"id": "p1", "user_id": "ada", "channel_id": "c1", "root_id": "p0", "message": "@icebot, look at this", "create_at": 1700000000000,
			"metadata": map[string]any{"files": []map[string]any{{"id": "f9", "name": "shot.png", "mime_type": "image/png", "size": 4}}}}, "O", "bot"),
		posted(map[string]any{"id": "p2", "user_id": "bot", "channel_id": "c1", "message": "mine"}, "O"),
		posted(map[string]any{"id": "p3", "user_id": "ada", "channel_id": "c1", "message": "ada joined", "type": "system_join_channel"}, "O"),
		posted(map[string]any{"id": "p4", "user_id": "ada", "channel_id": "d1", "message": "hi"}, "D"),
		altered("post_edited", map[string]any{"id": "p9", "user_id": "ada", "channel_id": "c1", "root_id": "p0", "message": "@icebot now it names you",
			"create_at": 1700000000000, "edit_at": 1700000009000}),
		altered("post_deleted", map[string]any{"id": "p4", "user_id": "ada", "channel_id": "d1", "message": "hi"}),
	}}
	server := httptest.NewServer(api)
	t.Cleanup(server.CloseClientConnections)
	cfg := gatewaytest.Config(t, mattermostconfig.Register, map[string]any{mattermostconfig.URL: server.URL, mattermostconfig.Token: "TOKEN"})
	platform := gatewaytest.Platform(t, Register)
	if !platform.Ready(cfg) {
		t.Fatal("expected platform to be ready with server URL and bot token")
	}
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if signed := <-api.signed; signed != "authentication_challenge:TOKEN" {
		t.Errorf("unexpected WebSocket auth payload: %q", signed)
	}

	first := heard.Next(t)
	if first.ID != "p1" || first.Chat.ID != "c1" || first.Chat.Thread != "p0" || first.Chat.Kind != gateway.Channel || first.Chat.Title != "Town Square" {
		t.Errorf("unexpected channel post: %+v", first)
	}
	if first.Text != "look at this" || !first.Mentioned {
		t.Errorf("unexpected mention parsing: text=%q mentioned=%v", first.Text, first.Mentioned)
	}
	if first.From.Name != "Ada L" || first.From.Aliases[0] != "@ada" || first.From.Aliases[1] != "ada@example.com" {
		t.Errorf("unexpected sender metadata: %+v", first.From)
	}
	if len(first.Files) != 1 || first.Files[0].Kind != gateway.Image || first.Files[0].ID != "f9" {
		t.Fatalf("unexpected file attachment: %+v", first.Files)
	}
	body, err := conn.(gateway.Fetcher).Fetch(context.Background(), first.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(body); string(data) != "file bytes" {
		t.Errorf("unexpected file content: %q", data)
	}
	if direct := heard.Next(t); direct.ID != "p4" || direct.Chat.Kind != gateway.Direct || !direct.Mentioned {
		t.Errorf("unexpected direct post: %+v", direct)
	}
	// Edited and deleted events resolve their channel metadata asynchronously and arrive with Edited or Withdrawn set.
	for range 2 {
		switch told := heard.Next(t); {
		case told.Edited:
			if told.ID != "p9" || told.Text != "now it names you" || !told.Mentioned || told.Chat.ID != "c1" || told.Chat.Kind != gateway.Channel ||
				told.Chat.Thread != "p0" || told.Chat.Title != "Town Square" {
				t.Errorf("unexpected edited post: %+v", told)
			}
		case told.Withdrawn:
			if told.ID != "p4" || told.Chat.ID != "d1" || told.Chat.Kind != gateway.Direct || told.Text != "" {
				t.Errorf("unexpected deleted post: %+v", told)
			}
		default:
			t.Errorf("unexpected event: %+v", told)
		}
	}

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "a.txt")
	os.WriteFile(path, []byte("text"), 0o600)
	sent, err := conn.Send(ctx, gateway.Chat{ID: "c1", Thread: "p0"}, gateway.Outgoing{Text: "**hi**", Files: []gateway.File{{Name: "a.txt", Path: path}}})
	if err != nil || sent.ID() != "newpost" {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	if body := api.bodies["POST /posts"]; body["message"] != "**hi**" || body["root_id"] != "p0" || body["file_ids"].([]any)[0] != "file1" {
		t.Errorf("unexpected POST /posts body: %v", body)
	}
	if _, err := conn.Send(ctx, gateway.Chat{ID: "gone"}, gateway.Outgoing{Text: "x"}); err == nil {
		t.Error("expected error when posting to forbidden channel")
	} else if _, ok := err.(*gateway.Refusal); !ok {
		t.Errorf("expected gateway.Refusal for forbidden channel, got %v", err)
	}
	// Emoji map to Mattermost shortcodes; unmapped Unicode emoji return a Refusal.
	for emoji, want := range map[string]string{"👍": "+1", ":Tada:": "tada", "party_parrot": "party_parrot"} {
		if name, ok := named(emoji); !ok || name != want {
			t.Errorf("named(%s) = (%q, %v), want (%q, true)", emoji, name, ok, want)
		}
	}
	if err := conn.(gateway.Reactor).React(ctx, gateway.Chat{ID: "c1"}, "p1", "🦄"); err == nil {
		t.Error("expected error for unmapped Unicode emoji")
	} else if _, refused := err.(*gateway.Refusal); !refused {
		t.Errorf("expected gateway.Refusal for unmapped emoji, got %v", err)
	}
	if err := conn.(gateway.Reactor).React(ctx, gateway.Chat{ID: "c1"}, "p1", "👀"); err != nil {
		t.Fatal(err)
	}
	if mark := api.bodies["POST /reactions"]; mark["emoji_name"] != "eyes" || mark["post_id"] != "p1" || mark["user_id"] != "bot" {
		t.Errorf("unexpected POST /reactions body: %v", mark)
	}
	if err := conn.(gateway.Editor).Edit(ctx, gateway.Chat{ID: "c1"}, "p9", gateway.Outgoing{Text: "new"}); err != nil {
		t.Fatal(err)
	}
	if edit := api.bodies["PUT /posts/p9/patch"]; edit["message"] != "new" {
		t.Errorf("unexpected PUT /posts/p9/patch body: %v", edit)
	}
}

// TestMattermostLimitsAndTables verifies the cached post length limit, image unwrapping, reaction names, button styles and command
// triggers.
func TestMattermostLimitsAndTables(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"MaxPostSize":"16383"}`)
	}))
	t.Cleanup(server.Close)
	cfg := gatewaytest.Config(t, mattermostconfig.Register, map[string]any{mattermostconfig.URL: server.URL})
	if most := limitOf(cfg); most != safeLimit {
		t.Errorf("limitOf before the server answered = %d, want %d", most, safeLimit)
	}
	(&bot{base: server.URL, token: "TOKEN", client: server.Client()}).configured(context.Background())
	if most := limitOf(cfg); most != 16383 {
		t.Errorf("limitOf after the server answered = %d, want 16383", most)
	}
	if got := picture().ReplaceAllString("see ![chart](https://example.com/a.png) now", "$2"); got != "see https://example.com/a.png now" {
		t.Errorf("unwrapped image = %q", got)
	}
	for name, want := range map[string]string{"thumbsup": "\U0001F44D", "+1": "\U0001F44D", "eyes": "\U0001F440", "icebath_custom": ":icebath_custom:"} {
		if got := emojiOf(name); got != want {
			t.Errorf("emojiOf(%q) = %q, want %q", name, got, want)
		}
	}
	if styles := buttonStyles(); len(styles) != 3 || styles[gateway.ButtonGo] != "success" || styles[gateway.ButtonMain] != "primary" ||
		styles[gateway.ButtonStop] != "danger" {
		t.Errorf("buttonStyles() = %v, want go success, main primary, stop danger", styles)
	}
	for trigger, want := range map[string]bool{"ask": true, "a.b-c_9": true, strings.Repeat("a", 128): true, "Ask": false, "-ask": false,
		strings.Repeat("a", 129): false} {
		if got := triggerShape().MatchString(trigger); got != want {
			t.Errorf("triggerShape().MatchString(%q) = %t, want %t", trigger, got, want)
		}
	}
}
