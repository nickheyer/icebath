package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	matrixconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/matrix/config"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Mock Matrix homeserver for gateway tests.
type fake struct {
	mu       sync.Mutex
	uploaded bool
	synced   int
	joined   []string
	sent     []map[string]any
	typing   int
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("Authorization") != "Bearer TOKEN" && !strings.HasSuffix(r.URL.Path, "/versions") {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"errcode":"M_UNKNOWN_TOKEN","error":"Unknown token"}`)
		return
	}
	var body map[string]any
	json.NewDecoder(r.Body).Decode(&body)
	path := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/_matrix/client/v3"), "/_matrix/client")
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case path == "/versions":
		io.WriteString(w, `{"versions":["v1.11"]}`)
	case path == "/account/whoami":
		io.WriteString(w, `{"user_id":"@ice:example.org","device_id":"DEV1"}`)
	case path == "/keys/query":
		io.WriteString(w, `{"device_keys":{}}`)
	case path == "/keys/upload":
		f.uploaded = f.uploaded || body["device_keys"] != nil
		io.WriteString(w, `{"one_time_key_counts":{"signed_curve25519":50}}`)
	case path == "/sync":
		f.synced++
		if f.synced > 1 {
			f.mu.Unlock()
			select {
			case <-r.Context().Done():
			case <-time.After(300 * time.Millisecond):
			}
			f.mu.Lock()
			io.WriteString(w, `{"next_batch":"s2"}`)
			return
		}
		now := time.Now().UnixMilli()
		json.NewEncoder(w).Encode(map[string]any{"next_batch": "s1", "rooms": map[string]any{
			"invite": map[string]any{"!new:example.org": map[string]any{"invite_state": map[string]any{"events": []map[string]any{
				{"type": "m.room.member", "state_key": "@ice:example.org", "sender": "@ada:example.org", "content": map[string]any{"membership": "invite"}}}}}},
			"join": map[string]any{"!room:example.org": map[string]any{"timeline": map[string]any{"events": []map[string]any{
				{"type": "m.room.message", "event_id": "$old", "sender": "@ada:example.org", "origin_server_ts": now - 3600000,
					"content": map[string]any{"msgtype": "m.text", "body": "from before"}},
				{"type": "m.room.message", "event_id": "$mine", "sender": "@ice:example.org", "origin_server_ts": now,
					"content": map[string]any{"msgtype": "m.text", "body": "my own"}},
				{"type": "m.room.message", "event_id": "$m1", "sender": "@ada:example.org", "origin_server_ts": now,
					"content": map[string]any{"msgtype": "m.text", "body": "ice: what is new", "m.mentions": map[string]any{"user_ids": []string{"@ice:example.org"}},
						"m.relates_to": map[string]any{"rel_type": "m.thread", "event_id": "$root", "is_falling_back": true,
							"m.in_reply_to": map[string]any{"event_id": "$root"}}}},
				{"type": "m.room.message", "event_id": "$e1", "sender": "@ada:example.org", "origin_server_ts": now,
					"content": map[string]any{"msgtype": "m.text", "body": "* ice: what is old",
						"m.new_content": map[string]any{"msgtype": "m.text", "body": "ice: what is old", "m.mentions": map[string]any{"user_ids": []string{"@ice:example.org"}}},
						"m.relates_to":  map[string]any{"rel_type": "m.replace", "event_id": "$m1"}}},
				{"type": "m.room.redaction", "event_id": "$r1", "sender": "@ada:example.org", "origin_server_ts": now, "redacts": "$m1",
					"content": map[string]any{"redacts": "$m1"}},
			}}}}}})
	case strings.HasSuffix(path, "/event/$m1"):
		io.WriteString(w, `{"type":"m.room.message","event_id":"$m1","sender":"@ada:example.org","room_id":"!room:example.org","content":{"msgtype":"m.text",`+
			`"body":"ice: what is new","m.relates_to":{"rel_type":"m.thread","event_id":"$root","is_falling_back":true,"m.in_reply_to":{"event_id":"$root"}}}}`)
	case strings.HasSuffix(path, "/join"):
		f.joined = append(f.joined, path)
		io.WriteString(w, `{"room_id":"!new:example.org"}`)
	case strings.HasSuffix(path, "/joined_members"):
		io.WriteString(w, `{"joined":{"@ice:example.org":{},"@ada:example.org":{},"@bob:example.org":{}}}`)
	case strings.Contains(path, "/state/m.room.name"):
		io.WriteString(w, `{"name":"Lab"}`)
	case strings.Contains(path, "/state/m.room.encryption"):
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"errcode":"M_NOT_FOUND","error":"Event not found"}`)
	case strings.Contains(path, "/send/m.room.message/"):
		f.sent = append(f.sent, body)
		io.WriteString(w, `{"event_id":"$sent"}`)
	case strings.Contains(path, "/typing/"):
		f.typing++
		io.WriteString(w, `{}`)
	default:
		io.WriteString(w, `{}`)
	}
}

func TestMatrix(t *testing.T) {
	api := &fake{}
	server := httptest.NewServer(api)
	t.Cleanup(server.CloseClientConnections)
	cfg := gatewaytest.Config(t, matrixconfig.Register, map[string]any{matrixconfig.Homeserver: server.URL,
		matrixconfig.UserID: "@ice:example.org", matrixconfig.AccessToken: "TOKEN", matrixconfig.AutoJoin: true})
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil) })
	if !platform.Ready(cfg) {
		t.Fatal("expected platform to be ready with homeserver, user ID, and access token")
	}
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	// Historical messages and our own messages are ignored.
	got := heard.Next(t)
	if got.ID != "$m1" || got.Chat.ID != "!room:example.org" || got.Chat.Kind != gateway.Group || got.Chat.Title != "Lab" || got.Chat.Thread != "$root" {
		t.Errorf("unexpected incoming message: %+v", got)
	}
	if got.Text != "what is new" || !got.Mentioned || got.From.ID != "@ada:example.org" || got.From.Name != "ada" || got.Reply != nil {
		t.Errorf("unexpected parsed message: text=%q from=%+v mentioned=%v reply=%v", got.Text, got.From, got.Mentioned, got.Reply)
	}
	// Edits preserve the original event ID and thread; redactions emit Withdrawn=true.
	if changed := heard.Next(t); changed.ID != "$m1" || !changed.Edited || changed.Text != "what is old" || !changed.Mentioned || changed.Chat.Thread != "$root" {
		t.Errorf("unexpected edited message: %+v", changed)
	}
	if gone := heard.Next(t); gone.ID != "$m1" || !gone.Withdrawn || gone.Chat.ID != "!room:example.org" || gone.Chat.Kind != gateway.Group || gone.Text != "" {
		t.Errorf("unexpected redacted message: %+v", gone)
	}
	sent, err := conn.Send(context.Background(), got.Chat, gateway.Outgoing{Text: "**All** quiet.\n\n```go\nx := 1\ny := 2\n```", Reply: got.ID})
	if err != nil || sent.ID() != "$sent" {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	if err := conn.(gateway.Typer).Typing(context.Background(), got.Chat); err != nil {
		t.Fatal(err)
	}
	// Invitations from unauthorized senders are not auto-joined.
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		api.mu.Lock()
		synced := api.synced
		api.mu.Unlock()
		if synced > 1 {
			break
		}
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if !api.uploaded {
		t.Error("expected device keys to be uploaded")
	}
	if len(api.joined) != 0 {
		t.Errorf("expected no rooms joined for unauthorized inviter, got %v", api.joined)
	}
	if len(api.sent) != 1 {
		t.Fatalf("expected 1 sent message, got %d", len(api.sent))
	}
	message := api.sent[0]
	if message["body"] != "All quiet.\n\nx := 1\ny := 2" || message["format"] != "org.matrix.custom.html" ||
		message["formatted_body"] != `<b>All</b> quiet.<br><br><pre><code class="language-go">x := 1&#10;y := 2</code></pre>` {
		t.Errorf("unexpected sent message payload: %v", message)
	}
	relates := message["m.relates_to"].(map[string]any)
	if relates["rel_type"] != "m.thread" || relates["event_id"] != "$root" || relates["m.in_reply_to"].(map[string]any)["event_id"] != "$m1" {
		t.Errorf("unexpected thread relation: %v", relates)
	}
	if api.typing != 1 {
		t.Errorf("expected 1 typing request, got %d", api.typing)
	}
}

func TestMatrixTokenRefused(t *testing.T) {
	server := httptest.NewServer(&fake{})
	defer server.Close()
	cfg := gatewaytest.Config(t, matrixconfig.Register, map[string]any{matrixconfig.Homeserver: server.URL,
		matrixconfig.UserID: "@ice:example.org", matrixconfig.AccessToken: "OTHER"})
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil) })
	link, _ := gatewaytest.Link(t, cfg, platform)
	if _, err := platform.Connect(context.Background(), link); err == nil || !strings.Contains(err.Error(), "access token") {
		t.Errorf("expected invalid access token error, got %v", err)
	}
}

func TestMatrixAddresses(t *testing.T) {
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil) })
	for address, want := range map[string]gateway.Chat{"!room:example.org": {ID: "!room:example.org"},
		"!room:example.org:$event": {ID: "!room:example.org", Thread: "$event"}, " !room:example.org:8448 ": {ID: "!room:example.org:8448"}} {
		if got := platform.Address(address); got != want {
			t.Errorf("Address(%q) = %+v, want %+v", address, got, want)
		}
	}
}

// TestTheKeysAreKeptInAFolderOfAnyName verifies SQLite URI escaping for paths containing #, %, or ?.
func TestTheKeysAreKeptInAFolderOfAnyName(t *testing.T) {
	name := "a#b%20c"
	if runtime.GOOS != "windows" {
		name += "?d"
	}
	parent := t.TempDir()
	folder := filepath.Join(parent, name)
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := keyFile(folder)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE marker (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, "matrix.db")
	uri, err := sqlitex.URI(path, "mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	own, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer own.Close()
	var tables int
	if err := own.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'marker'`).Scan(&tables); err != nil ||
		tables != 1 {
		t.Fatalf("expected 1 marker table in %s, got %d (%v)", path, tables, err)
	}
	if _, err := os.Lstat(filepath.Join(parent, "a")); err == nil {
		t.Fatal("SQLite truncated the URI path at # and created a stray file")
	}
}

// TestMatrixMentionsMathAndPresence verifies mention linking outside code, LaTeX math placeholders, presence words and picker keys.
func TestMatrixMentionsMathAndPresence(t *testing.T) {
	users, everyone, linked := calls("hi @ada:example.org.", nil)
	if len(users) != 1 || users[0] != "@ada:example.org" || everyone || linked != "hi [@ada:example.org](https://matrix.to/#/@ada:example.org)." {
		t.Errorf("calls(mention) = %v, %t, %q", users, everyone, linked)
	}
	if users, _, linked := calls("`@bob:example.org` stays", nil); len(users) != 0 || linked != "`@bob:example.org` stays" {
		t.Errorf("calls(code) = %v, %q", users, linked)
	}
	text, set := maths("area $x^2$ and $$E=mc^2$$")
	if text != "area \uE0001\uE001 and \uE0000\uE001" || len(set) != 2 || set[0] != `<div data-mx-maths="E=mc^2"><code>E=mc^2</code></div>` ||
		set[1] != `<span data-mx-maths="x^2"><code>x^2</code></span>` {
		t.Errorf("maths = %q, %q", text, set)
	}
	if text, set := maths("costs $5 and $6"); text != "costs $5 and $6" || len(set) != 0 {
		t.Errorf("maths(prices) = %q, %q", text, set)
	}
	if states := presences(); len(states) != 5 || states["online"] != "online" || states["away"] != "unavailable" || states["idle"] != "unavailable" {
		t.Errorf("presences() = %v", states)
	}
	if len(choiceKey) != 12 || !slices.Equal(choiceKey[:10], pickKeys) || choiceKey[10] != "\U0001f170\ufe0f" || choiceKey[11] != "\U0001f171\ufe0f" {
		t.Errorf("choiceKey = %q, want the row keys then the two letter squares", choiceKey)
	}
}
