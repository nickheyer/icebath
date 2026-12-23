package gateway

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	qqconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/qqbot/config"
)

// fake simulates QQ's portal, REST API, and WebSocket gateway for tests.
type fake struct {
	url string

	mu       sync.Mutex
	polls    int
	key      string
	calls    []call
	frames   chan map[string]any
	hellos   chan map[string]any
	puts     []string
	refuseMD bool
	stale    bool
}

type call struct {
	method, path string
	body         map[string]any
}

func (f *fake) made(method, suffix string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []call
	for _, one := range f.calls {
		if one.method == method && strings.HasSuffix(one.path, suffix) {
			out = append(out, one)
		}
	}
	return out
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/socket" {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		// Serialize WebSocket writes between the push loop and handshake responses.
		var writing sync.Mutex
		write := func(frame any) {
			writing.Lock()
			defer writing.Unlock()
			conn.WriteJSON(frame)
		}
		write(map[string]any{"op": opHello, "d": map[string]int{"heartbeat_interval": 45000}})
		closed := make(chan struct{})
		defer close(closed)
		go func() {
			for {
				select {
				case <-closed:
					return
				case frame := <-f.frames:
					write(frame)
				}
			}
		}()
		for {
			var got map[string]any
			if conn.ReadJSON(&got) != nil {
				return
			}
			if op := got["op"].(float64); op == opIdentify || op == opResume {
				f.hellos <- got
				write(map[string]any{"op": opDispatch, "s": 1, "t": "READY", "d": map[string]any{"session_id": "SESSION",
					"user": map[string]string{"id": "BOT", "username": "Ice"}}})
			}
		}
	}
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	json.Unmarshal(raw, &body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call{r.Method, r.URL.Path, body})
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/lite/create_bind_task":
		f.key = body["key"].(string)
		io.WriteString(w, `{"retcode":0,"data":{"task_id":"TASK"}}`)
	case r.URL.Path == "/lite/poll_bind_result":
		if f.polls++; f.polls < 2 {
			io.WriteString(w, `{"retcode":0,"data":{"status":1}}`)
			return
		}
		key, _ := base64.StdEncoding.DecodeString(f.key)
		block, _ := aes.NewCipher(key)
		gcm, _ := cipher.NewGCM(block)
		nonce := []byte("twelve bytes")
		sealed := base64.StdEncoding.EncodeToString(append(nonce, gcm.Seal(nil, nonce, []byte("SECRET"), nil)...))
		json.NewEncoder(w).Encode(map[string]any{"retcode": 0, "data": map[string]any{"status": 2, "bot_appid": "APP", "bot_encrypt_secret": sealed}})
	case r.URL.Path == "/token":
		if body["clientSecret"] != "SECRET" {
			io.WriteString(w, `{"code":100016,"message":"invalid appid or secret"}`)
			return
		}
		io.WriteString(w, `{"access_token":"TOKEN","expires_in":"7200"}`)
	case strings.HasPrefix(r.URL.Path, "/cos/"):
		f.puts = append(f.puts, r.URL.Path+" "+string(raw))
	case r.Header.Get("Authorization") != "QQBot TOKEN":
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"code":11244,"message":"token invalid"}`)
	case r.URL.Path == "/gateway":
		json.NewEncoder(w).Encode(map[string]string{"url": "ws" + strings.TrimPrefix(f.url, "http") + "/socket"})
	case strings.HasSuffix(r.URL.Path, "/upload_prepare"):
		json.NewEncoder(w).Encode(map[string]any{"upload_id": "UP", "block_size": 4, "parts": []map[string]any{
			{"part_index": 1, "presigned_url": f.url + "/cos/1"}, {"part_index": 2, "presigned_url": f.url + "/cos/2"}}})
	case strings.HasSuffix(r.URL.Path, "/files"):
		io.WriteString(w, `{"file_info":"INFO","ttl":60}`)
	case strings.HasSuffix(r.URL.Path, "/messages"):
		if f.refuseMD && body["markdown"] != nil {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"code":304003,"message":"markdown not allowed"}`)
			return
		}
		if f.stale && body["msg_id"] != nil {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"code":304027,"message":"msg_id expired"}`)
			return
		}
		io.WriteString(w, `{"id":"out`+string(rune('a'+len(f.calls)%26))+`"}`)
	default:
		io.WriteString(w, `{}`)
	}
}

func served(t *testing.T) (*fake, map[string]any) {
	t.Helper()
	api := &fake{frames: make(chan map[string]any, 8), hellos: make(chan map[string]any, 4)}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	api.url = server.URL
	return api, map[string]any{qqconfig.APIURL: server.URL, qqconfig.TokenURL: server.URL + "/token", qqconfig.PortalURL: server.URL}
}

func TestQQ(t *testing.T) {
	api, values := served(t)
	cfg := gatewaytest.Config(t, qqconfig.Register, values)
	platform := gatewaytest.Platform(t, Register)
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	b := conn.(*bot)
	// Without credentials, connect initiates QR bind and persists the resulting bot.
	if told := <-heard.Told; !strings.Contains(told, "/qqbot/openclaw/connect.html?task_id=TASK") {
		t.Errorf("unexpected QR bind prompt: %q", told)
	}
	select {
	case hello := <-api.hellos:
		identify := hello["d"].(map[string]any)
		if hello["op"] != float64(opIdentify) || identify["token"] != "QQBot TOKEN" || identify["intents"] != float64(intents) {
			t.Errorf("unexpected Identify frame: %v", hello)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for Identify after QR bind")
	}
	kept, err := os.ReadFile(filepath.Join(link.Folder(), "bot.json"))
	if err != nil || !strings.Contains(string(kept), `"client_secret": "SECRET"`) || !strings.Contains(string(kept), `"app_id": "APP"`) {
		t.Fatalf("unexpected bot.json %s, %v", kept, err)
	}

	api.frames <- map[string]any{"op": opDispatch, "s": 2, "t": "GROUP_AT_MESSAGE_CREATE", "d": map[string]any{"id": "m1", "group_openid": "GROUP",
		"content": " /status please", "timestamp": "2023-11-14T22:13:20+08:00", "author": map[string]string{"member_openid": "ADA"},
		"attachments": []map[string]any{{"content_type": "voice", "url": "//cdn.example.com/v.silk", "filename": "v.silk",
			"voice_wav_url": "https://cdn.example.com/v.wav", "asr_refer_text": "status please"},
			{"content_type": "image/png", "url": "https://cdn.example.com/p.png", "filename": "p.png", "size": 9}}}}
	got := heard.Next(t)
	if got.ID != "m1" || got.Chat.ID != "GROUP@group" || got.Chat.Kind != gateway.Group || got.Text != "/status please" || !got.Mentioned ||
		got.From.ID != "ADA" {
		t.Errorf("unexpected group message: %+v", got)
	}
	if len(got.Files) != 2 || got.Files[0].Kind != gateway.Voice || got.Files[0].URL != "https://cdn.example.com/v.wav" || got.Files[0].Name != "v.wav" ||
		got.Files[1].Kind != gateway.Image || got.Files[1].Size != 9 {
		t.Errorf("unexpected attachments: %+v", got.Files)
	}
	api.frames <- map[string]any{"op": opDispatch, "s": 3, "t": "AT_MESSAGE_CREATE", "d": map[string]any{"id": "m2", "channel_id": "CHAN", "guild_id": "GUILD",
		"content": "<@!BOT> hello", "author": map[string]any{"id": "U1", "username": "Bob"}, "member": map[string]string{"nick": "Bobby"}}}
	if channel := heard.Next(t); channel.Chat.ID != "CHAN@channel" || channel.Chat.Kind != gateway.Channel || channel.Chat.Scope != "GUILD" ||
		channel.Text != "hello" || channel.From.Name != "Bobby" {
		t.Errorf("unexpected channel message: %+v", channel)
	}
	// Message delete events in channels and guild DMs emit Withdrawn messages.
	api.frames <- map[string]any{"op": opDispatch, "t": "PUBLIC_MESSAGE_DELETE", "d": map[string]any{
		"message": map[string]any{"id": "m2", "channel_id": "CHAN", "guild_id": "GUILD"}, "op_user": map[string]any{"id": "u1"}}}
	if gone := heard.Next(t); gone.ID != "m2" || !gone.Withdrawn || gone.Chat.ID != "CHAN@channel" || gone.Chat.Kind != gateway.Channel || gone.Text != "" {
		t.Errorf("unexpected channel delete event: %+v", gone)
	}
	api.frames <- map[string]any{"op": opDispatch, "t": "DIRECT_MESSAGE_DELETE", "d": map[string]any{
		"message": map[string]any{"id": "m9", "channel_id": "DMCHAN", "guild_id": "DMGUILD"}, "op_user": map[string]any{"id": "u1"}}}
	if gone := heard.Next(t); gone.ID != "m9" || !gone.Withdrawn || gone.Chat.Kind != gateway.Direct || !strings.HasPrefix(gone.Chat.ID, "DMGUILD") {
		t.Errorf("unexpected DM delete event: %+v", gone)
	}
	if who := b.Identity(); who.ID != "BOT" || who.Name != "Ice" {
		t.Errorf("unexpected Identity: %+v", who)
	}

	// Send Markdown with buttons replying to the last inbound message.
	ctx := context.Background()
	if _, err := b.Send(ctx, got.Chat, gateway.Outgoing{Text: "**Run** it?", Buttons: [][]gateway.Button{{{Label: "Yes", Data: "ap:1:once"},
		{Label: "Docs", URL: "https://example.com"}}}}); err != nil {
		t.Fatal(err)
	}
	api.frames <- map[string]any{"op": opDispatch, "s": 4, "t": "INTERACTION_CREATE", "d": map[string]any{"id": "tap1", "group_openid": "GROUP",
		"group_member_openid": "ADA", "data": map[string]any{"resolved": map[string]string{"button_data": "ap:1:once", "button_id": "b1"}}}}
	if press := heard.Next(t); press.Press == nil || press.Press.Data != "ap:1:once" || press.Chat.ID != "GROUP@group" || press.From.ID != "ADA" {
		t.Errorf("unexpected interaction press: %+v, %+v", press, press.Press)
	}
	if err := b.Typing(ctx, gateway.Chat{ID: "ADA", Kind: gateway.Direct}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "notes.txt")
	os.WriteFile(file, []byte("abcdefg"), 0o600)
	if _, err := b.Send(ctx, got.Chat, gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Document, Name: "notes.txt", Path: file}}}); err != nil {
		t.Fatal(err)
	}
	// Reactions are only supported in guild channels with a single emoji.
	if err := b.React(ctx, got.Chat, "m1", "👀"); err == nil {
		t.Error("expected Refusal for reaction outside guild channel")
	} else if _, refused := err.(*gateway.Refusal); !refused {
		t.Errorf("expected Refusal, got %v", err)
	}
	if err := b.React(ctx, gateway.Chat{ID: "CHAN@channel", Kind: gateway.Channel}, "m1", "two words"); err == nil {
		t.Error("expected error for invalid reaction emoji")
	}
	if _, err := b.Send(ctx, gateway.Chat{ID: "CHAN@channel", Kind: gateway.Channel}, gateway.Outgoing{Files: []gateway.File{{Name: "notes.txt", Path: file}}}); err == nil {
		t.Error("expected error sending file to guild channel")
	}
	// Fall back to plain text options when Markdown is rejected, and proactive sends when msg_id is expired.
	api.mu.Lock()
	api.refuseMD, api.stale = true, true
	api.mu.Unlock()
	if _, err := b.Send(ctx, got.Chat, gateway.Outgoing{Text: "Run it?", Buttons: [][]gateway.Button{{{Label: "Yes", Data: "y"}, {Label: "No", Data: "n"}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Send(ctx, gateway.Chat{ID: "CHAN@channel", Kind: gateway.Channel}, gateway.Outgoing{Text: "hello channel"}); err != nil {
		t.Fatal(err)
	}

	group := api.made(http.MethodPost, "/v2/groups/GROUP/messages")
	first := group[0].body
	buttons := first["keyboard"].(map[string]any)["content"].(map[string]any)["rows"].([]any)[0].(map[string]any)["buttons"].([]any)
	if first["msg_type"] != float64(asMarkdown) || first["markdown"].(map[string]any)["content"] != "**Run** it?" || first["msg_id"] != "m1" ||
		first["msg_seq"] == nil || len(buttons) != 2 || buttons[0].(map[string]any)["action"].(map[string]any)["data"] != "ap:1:once" ||
		buttons[1].(map[string]any)["action"].(map[string]any)["type"] != float64(opensAddress) {
		t.Errorf("unexpected Markdown+keyboard payload: %v", first)
	}
	if media := group[1].body; media["msg_type"] != float64(asMedia) || media["media"].(map[string]any)["file_info"] != "INFO" {
		t.Errorf("unexpected media payload: %v", media)
	}
	last := group[len(group)-1].body
	if last["content"] != "Run it?\n\nAnswer with one of: Yes, No" || last["msg_type"] != float64(asText) || last["msg_id"] != nil || last["markdown"] != nil {
		t.Errorf("unexpected plain fallback payload: %v", last)
	}
	if prepared := api.made(http.MethodPost, "/v2/groups/GROUP/upload_prepare"); len(prepared) != 1 || prepared[0].body["file_size"] != float64(7) ||
		prepared[0].body["md5"] != "7ac66c0f148de9519b8bd264312c4d64" || prepared[0].body["md5_10m"] != prepared[0].body["md5"] {
		t.Errorf("unexpected upload_prepare payload: %v", prepared)
	}
	if finished := api.made(http.MethodPost, "/upload_part_finish"); len(finished) != 2 || finished[1].body["part_index"] != float64(2) ||
		finished[1].body["block_size"] != float64(3) {
		t.Errorf("unexpected upload_part_finish payloads: %v", finished)
	}
	api.mu.Lock()
	puts := strings.Join(api.puts, ",")
	api.mu.Unlock()
	if puts != "/cos/1 abcd,/cos/2 efg" {
		t.Errorf("unexpected part PUT bodies: %q", puts)
	}
	if typing := api.made(http.MethodPost, "/v2/users/ADA/messages"); len(typing) != 0 {
		t.Errorf("unexpected typing call without last message: %v", typing)
	}
	if channel := api.made(http.MethodPost, "/channels/CHAN/messages"); len(channel) != 2 || channel[1].body["content"] != "hello channel" ||
		channel[1].body["msg_seq"] != nil {
		t.Errorf("unexpected channel message payload: %v", channel)
	}
	if acked := api.made(http.MethodPut, "/interactions/tap1"); len(acked) != 1 {
		t.Error("expected interaction acknowledgment PUT")
	}

	// Reconnects send Resume with saved session_id and sequence.
	api.frames <- map[string]any{"op": opReconnect}
	select {
	case hello := <-api.hellos:
		resume := hello["d"].(map[string]any)
		if hello["op"] != float64(opResume) || resume["session_id"] != "SESSION" || resume["seq"] != float64(4) {
			t.Errorf("unexpected Resume frame: %v", hello)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for Resume after opReconnect")
	}
}

func TestQQSecretRefused(t *testing.T) {
	_, values := served(t)
	values[qqconfig.AppID], values[qqconfig.ClientSecret] = "APP", "WRONG"
	cfg := gatewaytest.Config(t, qqconfig.Register, values)
	platform := gatewaytest.Platform(t, Register)
	link, _ := gatewaytest.Link(t, cfg, platform)
	if _, err := platform.Connect(context.Background(), link); err == nil || !strings.Contains(err.Error(), "invalid appid or secret") {
		t.Errorf("expected invalid credentials error, got %v", err)
	}
}

// TestCloseCodesAndMentions verifies which WebSocket close codes end the bot connection, and how mention prefixes are stripped.
func TestCloseCodesAndMentions(t *testing.T) {
	for code, want := range map[int]string{4001: "the bot sent an unrecognized frame type", 4002: "the bot sent an invalid frame that QQ could not parse",
		4010: "the bot specified an unknown shard", 4011: "the bot is in too many guilds for one connection",
		4012: "the bot uses a QQ API version that QQ no longer supports", 4013: "the bot requested events without the required intent permissions",
		4014: "the bot requested events without the required intent permissions", 4914: "the bot is not published and may only be used in the sandbox",
		4915: "the bot is banned", 4006: "", 4009: "", 4900: "", 1000: ""} {
		if why, fatal := fatalClose(code); why != want || fatal != (want != "") {
			t.Errorf("fatalClose(%d) = %q, %t, want %q", code, why, fatal, want)
		}
	}
	if got := leading().ReplaceAllString(named().ReplaceAllString("@机器人 <@!123> hi <@u_9>there", ""), ""); got != "hi there" {
		t.Errorf("stripped group text = %q, want %q", got, "hi there")
	}
}
