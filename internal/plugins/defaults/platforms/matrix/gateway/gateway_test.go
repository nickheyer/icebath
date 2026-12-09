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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	matrixconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/matrix/config"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// A homeserver of the test's own: it takes the device's keys, tells one sync of an invite and a message, and keeps what is sent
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
	platform := gatewaytest.Platform(t, Register)
	if !platform.Ready(cfg) {
		t.Fatal("a profile with a homeserver, an account and a token is not ready")
	}
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	// The room's history and the account's own message never arrive
	got := heard.Next(t)
	if got.ID != "$m1" || got.Chat.ID != "!room:example.org" || got.Chat.Kind != gateway.Group || got.Chat.Title != "Lab" || got.Chat.Thread != "$root" {
		t.Errorf("the message came as %+v", got)
	}
	if got.Text != "what is new" || !got.Mentioned || got.From.ID != "@ada:example.org" || got.From.Name != "ada" || got.Reply != nil {
		t.Errorf("the message read as %q from %+v, mentioned %v, reply %v", got.Text, got.From, got.Mentioned, got.Reply)
	}
	// A message its writer changed arrives as it stands now, under the id and in the thread of the one it replaces, and
	// one taken out of the room as one that is gone
	if changed := heard.Next(t); changed.ID != "$m1" || !changed.Edited || changed.Text != "what is old" || !changed.Mentioned || changed.Chat.Thread != "$root" {
		t.Errorf("the changed message came as %+v", changed)
	}
	if gone := heard.Next(t); gone.ID != "$m1" || !gone.Withdrawn || gone.Chat.ID != "!room:example.org" || gone.Chat.Kind != gateway.Group || gone.Text != "" {
		t.Errorf("the message taken back came as %+v", gone)
	}
	sent, err := conn.Send(context.Background(), got.Chat, gateway.Outgoing{Text: "**All** quiet.\n\n```go\nx := 1\ny := 2\n```", Reply: got.ID})
	if err != nil || sent.ID() != "$sent" {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	if err := conn.(gateway.Typer).Typing(context.Background(), got.Chat); err != nil {
		t.Fatal(err)
	}
	// The invitation is read after the messages of the rooms the account is in already, as the next sync shows, and is not taken up, as
	// a connection no host keeps lets nobody in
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
		t.Error("the device's keys were never published")
	}
	if len(api.joined) != 0 {
		t.Errorf("the rooms joined on the invitation of someone not let in are %v", api.joined)
	}
	if len(api.sent) != 1 {
		t.Fatalf("%d messages were sent", len(api.sent))
	}
	message := api.sent[0]
	if message["body"] != "All quiet.\n\nx := 1\ny := 2" || message["format"] != "org.matrix.custom.html" ||
		message["formatted_body"] != `<b>All</b> quiet.<br><br><pre><code class="language-go">x := 1&#10;y := 2</code></pre>` {
		t.Errorf("the message went as %v", message)
	}
	relates := message["m.relates_to"].(map[string]any)
	if relates["rel_type"] != "m.thread" || relates["event_id"] != "$root" || relates["m.in_reply_to"].(map[string]any)["event_id"] != "$m1" {
		t.Errorf("the message hangs under %v", relates)
	}
	if api.typing != 1 {
		t.Errorf("writing was shown %d times", api.typing)
	}
}

func TestMatrixTokenRefused(t *testing.T) {
	server := httptest.NewServer(&fake{})
	defer server.Close()
	cfg := gatewaytest.Config(t, matrixconfig.Register, map[string]any{matrixconfig.Homeserver: server.URL,
		matrixconfig.UserID: "@ice:example.org", matrixconfig.AccessToken: "OTHER"})
	platform := gatewaytest.Platform(t, Register)
	link, _ := gatewaytest.Link(t, cfg, platform)
	if _, err := platform.Connect(context.Background(), link); err == nil || !strings.Contains(err.Error(), "access token") {
		t.Errorf("a token the homeserver does not take gave %v", err)
	}
}

func TestMatrixAddresses(t *testing.T) {
	platform := gatewaytest.Platform(t, Register)
	for address, want := range map[string]gateway.Chat{"!room:example.org": {ID: "!room:example.org"},
		"!room:example.org:$event": {ID: "!room:example.org", Thread: "$event"}, " !room:example.org:8448 ": {ID: "!room:example.org:8448"}} {
		if got := platform.Address(address); got != want {
			t.Errorf("the address %q names %+v, want %+v", address, got, want)
		}
	}
}

// The keys of an account whose folder has a name holding ?, # or an escape are kept in matrix.db in that folder, and SQLite makes no file
// cut short at the first of those characters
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
		t.Fatalf("the keys at %s hold %d tables named marker, %v; want the one written through the account's database", path, tables, err)
	}
	if _, err := os.Lstat(filepath.Join(parent, "a")); err == nil {
		t.Fatal("SQLite made a file named as the folder cut short at #")
	}
}
