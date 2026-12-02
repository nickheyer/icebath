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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	weixinconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/weixin/config"
)

// An iLink service of the test's own: it links an account once the code was asked about twice, hands out what the test queues, keeps
// the files put to it and what is sent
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
	// An account that is not linked yet asks for a code and tells the person where to scan it; once they did, what it is known by is kept
	select {
	case told := <-heard.Told:
		if !strings.Contains(told, "https://example.com/scan/CODE") {
			t.Errorf("the person was told %q", told)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the person was never told where to scan the code")
	}
	select {
	case told := <-heard.Told:
		if told != "" {
			t.Errorf("after the link the person is still told %q", told)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the link was never finished")
	}
	kept, err := os.ReadFile(filepath.Join(link.Folder(), "account.json"))
	if err != nil || !strings.Contains(string(kept), `"token": "TOKEN"`) || !strings.Contains(string(kept), "bot@im.bot") {
		t.Fatalf("the linked account is kept as %s, %v", kept, err)
	}
	if who := a.Identity(); who.ID != "bot@im.bot" {
		t.Errorf("the account says it is %+v", who)
	}

	// A picture a person sends is kept encrypted, with its key in the message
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
		t.Errorf("the message came as %+v", got)
	}
	if len(got.Files) != 1 || got.Files[0].Kind != gateway.Image {
		t.Fatalf("the picture came as %+v", got.Files)
	}
	body, err := a.Fetch(context.Background(), got.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(body); string(data) != "jpeg bytes" {
		t.Errorf("the picture's bytes came as %q", data)
	}
	if voice := heard.Next(t); voice.Chat.ID != "room@chatroom" || voice.Chat.Kind != gateway.Group || voice.Text != "call me" || len(voice.Files) != 0 {
		t.Errorf("the group's voice message came as %+v", voice)
	}

	// An answer goes out with what the person's last message carried, and again without it when the service says that ran out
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

	// Where the messages were read up to is kept once they were handed on, which the test may be ahead of
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		cursor, _ := os.ReadFile(filepath.Join(link.Folder(), "sync"))
		if string(cursor) == "c1" {
			break
		}
		if time.Now().After(deadline) {
			t.Errorf("where the messages were read up to is kept as %q", cursor)
			break
		}
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.sent) != 2 {
		t.Fatalf("%d messages were taken, want the text and the file", len(api.sent))
	}
	text := api.sent[0]
	if text["to_user_id"] != "ada@im.wechat" || text["context_token"] != "CTX" || text["message_type"] != float64(2) || text["message_state"] != float64(2) ||
		text["item_list"].([]any)[0].(map[string]any)["text_item"].(map[string]any)["text"] != "nice" {
		t.Errorf("the text went as %v", text)
	}
	header := api.headers[0]
	if header.Get("Authorization") != "Bearer TOKEN" || header.Get("AuthorizationType") != "ilink_bot_token" || header.Get("iLink-App-Id") != "bot" ||
		header.Get("X-WECHAT-UIN") == "" {
		t.Errorf("the service was called with %v", header)
	}
	shown := api.sent[1]["item_list"].([]any)[0].(map[string]any)
	item := shown["file_item"].(map[string]any)
	if api.sent[1]["context_token"] != nil || shown["type"] != float64(4) || item["file_name"] != "report.pdf" || item["len"] != "15" ||
		item["media"].(map[string]any)["encrypt_query_param"] != "WHERE" {
		t.Errorf("the file went as %v", api.sent[1])
	}
	// The file is put encrypted with the key the service was told, which the message carries written in hex
	encoded, _ := base64.StdEncoding.DecodeString(item["media"].(map[string]any)["aes_key"].(string))
	own, _ := hex.DecodeString(string(encoded))
	plain, err := blocks(own, api.stored, true)
	if err != nil || !bytes.HasPrefix(plain, []byte("%PDF-1.4 report")) || api.uploaded["aeskey"] != string(encoded) || api.uploaded["rawsize"] != float64(15) ||
		api.uploaded["filesize"] != float64(16) || api.uploaded["media_type"] != float64(3) {
		t.Errorf("the file was put as %q after %v: %v", plain, api.uploaded, err)
	}
	if len(api.typed) != 1 || api.typed[0]["typing_ticket"] != "TICKET" || api.typed[0]["ilink_user_id"] != "ada@im.wechat" {
		t.Errorf("writing was shown as %v", api.typed)
	}
	if contexts, _ := os.ReadFile(filepath.Join(link.Folder(), "contexts.json")); strings.Contains(string(contexts), "CTX") == false {
		t.Errorf("what the person's message carried is kept as %s", contexts)
	}
}

func TestWeixinKeys(t *testing.T) {
	raw := bytes.Repeat([]byte{7}, 16)
	for name, encoded := range map[string]string{"the bytes": base64.StdEncoding.EncodeToString(raw),
		"the bytes in hex": base64.StdEncoding.EncodeToString([]byte(hex.EncodeToString(raw)))} {
		if key, err := fileKey(encoded); err != nil || !bytes.Equal(key, raw) {
			t.Errorf("a key that comes as %s reads as %x, %v", name, key, err)
		}
	}
	if _, err := fileKey(base64.StdEncoding.EncodeToString([]byte("short"))); err == nil {
		t.Error("a key of no length WeChat uses was taken")
	}
	sealed := seal(raw, []byte("sixteen byte msg"))
	if len(sealed) != 32 {
		t.Errorf("a message of a whole block is sealed into %d bytes, want it padded by a block", len(sealed))
	}
}
