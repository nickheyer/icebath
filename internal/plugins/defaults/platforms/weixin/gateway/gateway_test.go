package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	weixinconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/weixin/config"
)

// fake is a test iLink HTTP server that confirms QR linking on the second poll and records sent messages and uploads.
type fake struct {
	url string

	mu       sync.Mutex
	asked    int
	queued   []map[string]any
	sent     []map[string]any
	headers  []http.Header
	stored   []byte
	stale    bool
	typed    []map[string]any
	cursors  []string
	uploaded map[string]any
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	json.Unmarshal(raw, &body)
	w.Header().Set("Content-Type", "application/json")
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/")
	switch path {
	case "ilink/bot/get_bot_qrcode":
		io.WriteString(w, `{"qrcode":"CODE","qrcode_img_content":"https://example.com/scan/CODE"}`)
	case "ilink/bot/get_qrcode_status":
		f.asked++
		if f.asked < 2 {
			io.WriteString(w, `{"status":"scaned"}`)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"status": "confirmed", "ilink_bot_id": "bot@im.bot", "bot_token": "TOKEN", "baseurl": f.url,
			"ilink_user_id": "owner@im.wechat"})
	case "ilink/bot/getupdates":
		f.cursors = append(f.cursors, body["get_updates_buf"].(string))
		if r.Header.Get("Authorization") != "Bearer TOKEN" {
			io.WriteString(w, `{"ret":-14,"errmsg":"session timeout"}`)
			return
		}
		if len(f.queued) == 0 {
			f.mu.Unlock()
			select {
			case <-r.Context().Done():
			case <-time.After(150 * time.Millisecond):
			}
			f.mu.Lock()
			io.WriteString(w, `{"ret":0,"msgs":[],"get_updates_buf":"c1"}`)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"ret": 0, "msgs": f.queued, "get_updates_buf": "c1"})
		f.queued = nil
	case "ilink/bot/sendmessage":
		message := body["msg"].(map[string]any)
		f.headers = append(f.headers, r.Header.Clone())
		if f.stale && message["context_token"] != nil {
			io.WriteString(w, `{"ret":-14,"errmsg":"session timeout"}`)
			return
		}
		f.sent = append(f.sent, message)
		io.WriteString(w, `{"ret":0}`)
	case "ilink/bot/getuploadurl":
		f.uploaded = body
		io.WriteString(w, `{"ret":0,"upload_param":"SLOT"}`)
	case "cdn/upload":
		f.stored = raw
		w.Header().Set("x-encrypted-param", "WHERE")
	case "cdn/download":
		w.Write(f.stored)
	case "ilink/bot/getconfig":
		io.WriteString(w, `{"ret":0,"typing_ticket":"TICKET"}`)
	case "ilink/bot/sendtyping":
		f.typed = append(f.typed, body)
		io.WriteString(w, `{"ret":0}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestWeixin(t *testing.T) {
	api := &fake{}
	server := httptest.NewServer(api)
	defer server.Close()
	api.url = server.URL
	cfg := gatewaytest.Config(t, weixinconfig.Register, map[string]any{weixinconfig.BaseURL: server.URL, weixinconfig.CDNURL: server.URL + "/cdn"})
	platform := gatewaytest.Platform(t, Register)
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	a := conn.(*account)
	// Unlinked accounts request a QR code, notify the user, and save credentials once confirmed.
	select {
	case told := <-heard.Told:
		if !strings.Contains(told, "https://example.com/scan/CODE") {
			t.Errorf("got QR prompt %q", told)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for QR prompt")
	}
	select {
	case told := <-heard.Told:
		if told != "" {
			t.Errorf("got non-empty prompt after link: %q", told)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for link confirmation")
	}
	kept, err := os.ReadFile(filepath.Join(link.Folder(), "account.json"))
	if err != nil || !strings.Contains(string(kept), `"token": "TOKEN"`) || !strings.Contains(string(kept), "bot@im.bot") {
		t.Fatalf("saved account.json = %s, %v", kept, err)
	}
	if who := a.Identity(); who.ID != "bot@im.bot" {
		t.Errorf("Identity() = %+v", who)
	}

	// Incoming images arrive encrypted with their key in the message.
	key := bytes.Repeat([]byte{3}, 16)
	api.mu.Lock()
	api.stored = seal(key, []byte("jpeg bytes"))
	api.queued = []map[string]any{
		{"message_id": 11, "from_user_id": "bot@im.bot", "item_list": []map[string]any{{"type": 1, "text_item": map[string]string{"text": "my own"}}}},
		{"message_id": 12, "from_user_id": "ada@im.wechat", "to_user_id": "bot@im.bot", "context_token": "CTX", "item_list": []map[string]any{
			{"type": 1, "text_item": map[string]string{"text": "look at this"}, "ref_msg": map[string]any{"title": "Bob",
				"message_item": map[string]any{"type": 1, "text_item": map[string]string{"text": "the plan"}}}},
			{"type": 2, "image_item": map[string]any{"aeskey": hex.EncodeToString(key), "media": map[string]string{"encrypt_query_param": "Q", "aes_key": "ignored"}}}}},
		{"message_id": 13, "from_user_id": "bob@im.wechat", "room_id": "room@chatroom", "item_list": []map[string]any{
			{"type": 3, "voice_item": map[string]string{"text": "call me"}}}},
	}
	api.mu.Unlock()
	got := heard.Next(t)
	if got.ID != "12" || got.Chat.ID != "ada@im.wechat" || got.Chat.Kind != gateway.Direct || got.From.ID != "ada@im.wechat" ||
		got.Text != "[In answer to: Bob the plan]\nlook at this" {
		t.Errorf("direct message = %+v", got)
	}
	if len(got.Files) != 1 || got.Files[0].Kind != gateway.Image {
		t.Fatalf("image files = %+v", got.Files)
	}
	body, err := a.Fetch(context.Background(), got.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(body); string(data) != "jpeg bytes" {
		t.Errorf("fetched image = %q", data)
	}
	if voice := heard.Next(t); voice.Chat.ID != "room@chatroom" || voice.Chat.Kind != gateway.Group || voice.Text != "call me" || len(voice.Files) != 0 {
		t.Errorf("group voice message = %+v", voice)
	}

	// Replies include the user's context token and fall back to omitting it when expired.
	ctx := context.Background()
	if sent, err := a.Send(ctx, got.Chat, gateway.Outgoing{Text: "nice"}); err != nil || sent.ID() == "" {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	if err := a.Typing(ctx, got.Chat); err != nil {
		t.Fatal(err)
	}
	api.mu.Lock()
	api.stale = true
	api.mu.Unlock()
	file := filepath.Join(t.TempDir(), "report.pdf")
	os.WriteFile(file, []byte("%PDF-1.4 report"), 0o600)
	if _, err := a.Send(ctx, got.Chat, gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Document, Name: "report.pdf", Path: file}}}); err != nil {
		t.Fatal(err)
	}

	// Wait for the async poll loop to persist the sync cursor.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		cursor, _ := os.ReadFile(filepath.Join(link.Folder(), "sync"))
		if string(cursor) == "c1" {
			break
		}
		if time.Now().After(deadline) {
			t.Errorf("sync cursor = %q, want c1", cursor)
			break
		}
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.sent) != 2 {
		t.Fatalf("sent %d messages, want 2 (text and file)", len(api.sent))
	}
	text := api.sent[0]
	if text["to_user_id"] != "ada@im.wechat" || text["context_token"] != "CTX" || text["message_type"] != float64(2) || text["message_state"] != float64(2) ||
		text["item_list"].([]any)[0].(map[string]any)["text_item"].(map[string]any)["text"] != "nice" {
		t.Errorf("sent text = %v", text)
	}
	header := api.headers[0]
	if header.Get("Authorization") != "Bearer TOKEN" || header.Get("AuthorizationType") != "ilink_bot_token" || header.Get("iLink-App-Id") != "bot" ||
		header.Get("X-WECHAT-UIN") == "" {
		t.Errorf("request headers = %v", header)
	}
	shown := api.sent[1]["item_list"].([]any)[0].(map[string]any)
	item := shown["file_item"].(map[string]any)
	if api.sent[1]["context_token"] != nil || shown["type"] != float64(4) || item["file_name"] != "report.pdf" || item["len"] != "15" ||
		item["media"].(map[string]any)["encrypt_query_param"] != "WHERE" {
		t.Errorf("sent file = %v", api.sent[1])
	}
	// Uploaded files are encrypted with the hex-encoded key sent to the upload endpoint.
	encoded, _ := base64.StdEncoding.DecodeString(item["media"].(map[string]any)["aes_key"].(string))
	own, _ := hex.DecodeString(string(encoded))
	plain, err := blocks(own, api.stored, true)
	if err != nil || !bytes.HasPrefix(plain, []byte("%PDF-1.4 report")) || api.uploaded["aeskey"] != string(encoded) || api.uploaded["rawsize"] != float64(15) ||
		api.uploaded["filesize"] != float64(16) || api.uploaded["media_type"] != float64(3) {
		t.Errorf("decrypted upload = %q after %v: %v", plain, api.uploaded, err)
	}
	if len(api.typed) != 1 || api.typed[0]["typing_ticket"] != "TICKET" || api.typed[0]["ilink_user_id"] != "ada@im.wechat" {
		t.Errorf("typing requests = %v", api.typed)
	}
	if contexts, _ := os.ReadFile(filepath.Join(link.Folder(), "contexts.json")); strings.Contains(string(contexts), "CTX") == false {
		t.Errorf("contexts.json = %s, want CTX", contexts)
	}
}

func TestWeixinKeys(t *testing.T) {
	raw := bytes.Repeat([]byte{7}, 16)
	for name, encoded := range map[string]string{"raw bytes": base64.StdEncoding.EncodeToString(raw),
		"hex bytes": base64.StdEncoding.EncodeToString([]byte(hex.EncodeToString(raw)))} {
		if key, err := fileKey(encoded); err != nil || !bytes.Equal(key, raw) {
			t.Errorf("fileKey(%s) = %x, %v", name, key, err)
		}
	}
	if _, err := fileKey(base64.StdEncoding.EncodeToString([]byte("short"))); err == nil {
		t.Error("fileKey accepted invalid key length")
	}
	sealed := seal(raw, []byte("sixteen byte msg"))
	if len(sealed) != 32 {
		t.Errorf("sealed length = %d, want 32 (full-block PKCS#7 padding)", len(sealed))
	}
}

func TestWeixinHeldAcrossReconnect(t *testing.T) {
	api := &fake{}
	server := httptest.NewServer(api)
	defer server.Close()
	api.url = server.URL
	cfg := gatewaytest.Config(t, weixinconfig.Register, map[string]any{
		weixinconfig.AccountID: "bot@im.bot",
		weixinconfig.Token:     "TOKEN",
		weixinconfig.BaseURL:   server.URL,
		weixinconfig.CDNURL:    server.URL + "/cdn",
	})
	platform := gatewaytest.Platform(t, Register)

	heard1 := make(chan gateway.Message, 8)
	ctx1, cancel1 := context.WithCancel(context.Background())
	link1 := gateway.Detached(ctx1, cfg, platform, func(m gateway.Message) { heard1 <- m }, func(error) {}, func(string) {})
	conn1, err := platform.Connect(context.Background(), link1)
	if err != nil {
		cancel1()
		t.Fatal(err)
	}
	a1 := conn1.(*account)
	api.mu.Lock()
	api.queued = []map[string]any{
		{"message_id": 91, "from_user_id": "ada@im.wechat", "to_user_id": "bot@im.bot", "item_list": []map[string]any{
			{"type": 1, "text_item": map[string]string{"text": "buffered fragment"}}}},
	}
	api.mu.Unlock()
	for deadline := time.Now().Add(5 * time.Second); !a1.Holding(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			cancel1()
			conn1.Close()
			t.Fatal("WeChat adapter did not buffer fragment")
		}
	}
	cancel1()
	if err := conn1.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-heard1:
		t.Fatalf("closed link unexpectedly received %+v", m)
	default:
	}

	link2, heard2 := gatewaytest.Link(t, cfg, platform)
	conn2, err := platform.Connect(context.Background(), link2)
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	got := heard2.Next(t)
	if got.ID != "91" || got.Text != "buffered fragment" || got.Chat.ID != "ada@im.wechat" {
		t.Fatalf("redispatched message = %+v", got)
	}
	select {
	case dup := <-heard2.Messages:
		t.Fatalf("fragment received more than once: %+v", dup)
	case <-time.After(gatherFor + 100*time.Millisecond):
	}
}

// TestFormatPatterns verifies the Markdown line patterns behind rendering and splitting replies, and the WeChat file host check.
func TestFormatPatterns(t *testing.T) {
	if got := render("-# subtext\n\n\n\nnext"); got != "subtext\n\nnext" {
		t.Errorf("render with subtext and blank lines = %q", got)
	}
	if rule := strings.Repeat("--- | ", 30) + "---"; render(rule) != rule {
		t.Errorf("render wrapped a long table rule: %q", render(rule))
	}
	for _, c := range []struct {
		text  string
		apart bool
		want  []string
	}{
		{"hi there\nhow are you", false, []string{"hi there", "how are you"}},
		{"1. first\n2. second", false, []string{"1. first\n2. second"}},
		{"**Bold**\nnext", false, []string{"**Bold**\nnext"}},
		{"# Title\nline", false, []string{"# Title\nline"}},
		{"ok\n:---|:---", false, []string{"ok\n:---|:---"}},
		{"```go\ncode\n```\nafter", true, []string{"```go\ncode\n```", "after"}},
	} {
		if got := units(c.text, c.apart); !slices.Equal(got, c.want) {
			t.Errorf("units(%q, %t) = %q, want %q", c.text, c.apart, got, c.want)
		}
	}
	if _, err := (&account{}).Fetch(context.Background(), gateway.File{ID: `["","k","https://example.com/f"]`}); err == nil ||
		err.Error() != "File is stored on a non-WeChat host." {
		t.Errorf("Fetch from a non-WeChat host = %v", err)
	}
}
