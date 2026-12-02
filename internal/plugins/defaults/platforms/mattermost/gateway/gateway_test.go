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

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	mattermostconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/mattermost/config"
)

// A Mattermost server of the test's own: its socket sends the events given once the bot signed in, and its API keeps what the bot asks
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

// Word that a post was changed or taken back, which carries the post and nothing of its channel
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
		t.Fatal("a profile with a server and a token is not ready")
	}
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if signed := <-api.signed; signed != "authentication_challenge:TOKEN" {
		t.Errorf("the bot signed in on the socket with %q", signed)
	}

	first := heard.Next(t)
	if first.ID != "p1" || first.Chat.ID != "c1" || first.Chat.Thread != "p0" || first.Chat.Kind != gateway.Channel || first.Chat.Title != "Town Square" {
		t.Errorf("the post came as %+v", first)
	}
	if first.Text != "look at this" || !first.Mentioned {
		t.Errorf("the mention came as %q, mentioned %v", first.Text, first.Mentioned)
	}
	if first.From.Name != "Ada L" || first.From.Aliases[0] != "@ada" || first.From.Aliases[1] != "ada@example.com" {
		t.Errorf("the sender came as %+v", first.From)
	}
	if len(first.Files) != 1 || first.Files[0].Kind != gateway.Image || first.Files[0].ID != "f9" {
		t.Fatalf("the file came as %+v", first.Files)
	}
	body, err := conn.(gateway.Fetcher).Fetch(context.Background(), first.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(body); string(data) != "file bytes" {
		t.Errorf("the file's bytes came as %q", data)
	}
	if direct := heard.Next(t); direct.ID != "p4" || direct.Chat.Kind != gateway.Direct || !direct.Mentioned {
		t.Errorf("the direct post came as %+v", direct)
	}
	// A post its writer changed arrives as it stands now and one taken back as one that is gone, each in the channel asked of
	for range 2 {
		switch told := heard.Next(t); {
		case told.Edited:
			if told.ID != "p9" || told.Text != "now it names you" || !told.Mentioned || told.Chat.ID != "c1" || told.Chat.Kind != gateway.Channel ||
				told.Chat.Thread != "p0" || told.Chat.Title != "Town Square" {
				t.Errorf("the changed post came as %+v", told)
			}
		case told.Withdrawn:
			if told.ID != "p4" || told.Chat.ID != "d1" || told.Chat.Kind != gateway.Direct || told.Text != "" {
				t.Errorf("the post taken back came as %+v", told)
			}
		default:
			t.Errorf("a post nobody wrote came: %+v", told)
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
		t.Errorf("the post went as %v", body)
	}
	if _, err := conn.Send(ctx, gateway.Chat{ID: "gone"}, gateway.Outgoing{Text: "x"}); err == nil {
		t.Error("a post to a channel the bot may not write in gave no failure")
	} else if _, ok := err.(*gateway.Refusal); !ok {
		t.Errorf("a post to a channel the bot may not write in gave %v, want a refusal for good", err)
	}
	// An emoji is known by the name Mattermost gives it, written out or told here, and one with no name is refused rather than dropped
	for emoji, want := range map[string]string{"👍": "+1", ":Tada:": "tada", "party_parrot": "party_parrot"} {
		if name, ok := named(emoji); !ok || name != want {
			t.Errorf("the emoji %s is named %q, %v", emoji, name, ok)
		}
	}
	if err := conn.(gateway.Reactor).React(ctx, gateway.Chat{ID: "c1"}, "p1", "🦄"); err == nil {
		t.Error("an emoji Mattermost has no name for here was taken")
	} else if _, refused := err.(*gateway.Refusal); !refused {
		t.Errorf("an emoji with no name gave %v", err)
	}
	if err := conn.(gateway.Reactor).React(ctx, gateway.Chat{ID: "c1"}, "p1", "👀"); err != nil {
		t.Fatal(err)
	}
	if mark := api.bodies["POST /reactions"]; mark["emoji_name"] != "eyes" || mark["post_id"] != "p1" || mark["user_id"] != "bot" {
		t.Errorf("the mark went as %v", mark)
	}
	if err := conn.(gateway.Editor).Edit(ctx, gateway.Chat{ID: "c1"}, "p9", gateway.Outgoing{Text: "new"}); err != nil {
		t.Fatal(err)
	}
	if edit := api.bodies["PUT /posts/p9/patch"]; edit["message"] != "new" {
		t.Errorf("the edit went as %v", edit)
	}
}
