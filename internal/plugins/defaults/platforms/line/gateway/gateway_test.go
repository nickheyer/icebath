package gateway

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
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

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	lineconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/line/config"
)

// A LINE of the test's own, which keeps what the account sends
type fake struct {
	mu     sync.Mutex
	bodies map[string][]map[string]any
	// Reply tokens it no longer takes
	stale map[string]bool
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer TOKEN" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var body map[string]any
	json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.bodies[r.URL.Path] = append(f.bodies[r.URL.Path], body)
	token, _ := body["replyToken"].(string)
	stale := f.stale[token]
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/v2/bot/info":
		io.WriteString(w, `{"userId":"Ubot","displayName":"Ice"}`)
	case strings.HasPrefix(r.URL.Path, "/v2/bot/profile/"), strings.Contains(r.URL.Path, "/member/"):
		io.WriteString(w, `{"displayName":"Ada"}`)
	case strings.HasSuffix(r.URL.Path, "/content"):
		io.WriteString(w, "jpeg bytes")
	case r.URL.Path == "/v2/bot/message/reply" && stale:
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"message":"Invalid reply token"}`)
	default:
		io.WriteString(w, `{"sentMessages":[{"id":"out1"}]}`)
	}
}

func (f *fake) sent(path string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies[path]
}

func TestLINE(t *testing.T) {
	api := &fake{bodies: map[string][]map[string]any{}, stale: map[string]bool{}}
	server := httptest.NewServer(api)
	defer server.Close()
	cfg := gatewaytest.Config(t, lineconfig.Register, map[string]any{lineconfig.AccessToken: "TOKEN", lineconfig.Secret: "SECRET",
		lineconfig.WebhookListen: "127.0.0.1:0", lineconfig.PublicURL: "https://bot.example.com", lineconfig.BaseURL: server.URL,
		lineconfig.DataURL: server.URL})
	platform := gatewaytest.Platform(t, Register)
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	a := conn.(*account)
	post := func(secret string, events ...map[string]any) int {
		data, _ := json.Marshal(map[string]any{"events": events})
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(data)
		request, _ := http.NewRequest(http.MethodPost, "http://"+a.address+"/line/webhook", bytes.NewReader(data))
		request.Header.Set("X-Line-Signature", base64.StdEncoding.EncodeToString(mac.Sum(nil)))
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	text := map[string]any{"type": "message", "replyToken": "r1", "timestamp": 1700000000000,
		"source": map[string]any{"type": "group", "userId": "Uada", "groupId": "Cgroup"},
		"message": map[string]any{"id": "m1", "type": "text", "text": "@Ice what now", "quotedMessageId": "m0",
			"mention": map[string]any{"mentionees": []map[string]any{{"index": 0, "length": 4, "isSelf": true}}}}}
	if status := post("WRONG", text); status != http.StatusForbidden {
		t.Errorf("a post signed with another secret was answered %d", status)
	}
	image := map[string]any{"type": "message", "replyToken": "r2", "source": map[string]any{"type": "user", "userId": "Uada"},
		"message": map[string]any{"id": "m2", "type": "image"}}
	picked := map[string]any{"type": "postback", "replyToken": "r3", "source": map[string]any{"type": "user", "userId": "Uada"},
		"postback": map[string]any{"data": "ap:x:once"}}
	if status := post("SECRET", text, image, picked); status != http.StatusOK {
		t.Fatalf("a signed post was answered %d", status)
	}
	first := heard.Next(t)
	if first.ID != "m1" || first.Chat.ID != "Cgroup" || first.Chat.Kind != gateway.Group || first.Text != "what now" || !first.Mentioned ||
		first.From.Name != "Ada" || first.Reply == nil || first.Reply.ID != "m0" {
		t.Errorf("the group message came as %+v", first)
	}
	second := heard.Next(t)
	if second.Chat.ID != "Uada" || second.Chat.Kind != gateway.Direct || len(second.Files) != 1 || second.Files[0].Kind != gateway.Image {
		t.Fatalf("the picture came as %+v", second)
	}
	body, err := a.Fetch(context.Background(), second.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(body); string(data) != "jpeg bytes" {
		t.Errorf("the picture's bytes came as %q", data)
	}
	if press := heard.Next(t); press.Press == nil || press.Press.Data != "ap:x:once" {
		t.Errorf("the picked choice came as %+v", press.Press)
	}
	// A message its writer took back is told to the host as one that is gone
	unsent := map[string]any{"type": "unsend", "timestamp": 1700000001000, "source": map[string]any{"type": "group", "userId": "Uada", "groupId": "Cgroup"},
		"unsend": map[string]any{"messageId": "m1"}}
	if status := post("SECRET", unsent); status != http.StatusOK {
		t.Fatalf("a signed post was answered %d", status)
	}
	if gone := heard.Next(t); gone.ID != "m1" || !gone.Withdrawn || gone.Chat.ID != "Cgroup" || gone.Chat.Kind != gateway.Group || gone.Text != "" {
		t.Errorf("the message taken back came as %+v", gone)
	}

	// The first answer to a chat is free, the next is pushed, and one whose token LINE no longer takes is pushed too
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "chart.png")
	os.WriteFile(path, []byte("png"), 0o600)
	sent, err := a.Send(ctx, first.Chat, gateway.Outgoing{Text: "here", Buttons: [][]gateway.Button{{{Label: "Yes", Data: "y"}}},
		Files: []gateway.File{{Kind: gateway.Image, Name: "chart.png", Path: path}, {Kind: gateway.Document, Name: "notes.pdf", Path: path}}})
	if err != nil || sent.ID() != "out1" {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	replies := api.sent("/v2/bot/message/reply")
	if len(replies) != 1 || replies[0]["replyToken"] != "r1" {
		t.Fatalf("the free answer went as %v", replies)
	}
	messages := replies[0]["messages"].([]any)
	if len(messages) != 2 {
		t.Fatalf("the answer carried %d messages, want the text and the picture", len(messages))
	}
	said := messages[0].(map[string]any)
	if !strings.HasPrefix(said["text"].(string), "here\nnotes.pdf: https://bot.example.com/line/media/") || said["quickReply"] == nil {
		t.Errorf("the text went as %v", said)
	}
	address := messages[1].(map[string]any)["originalContentUrl"].(string)
	if !strings.HasPrefix(address, "https://bot.example.com/line/media/") || !strings.HasSuffix(address, "/chart.png") {
		t.Fatalf("the picture is served at %q", address)
	}
	// The picture is served though what the reply named is gone by the time LINE fetches it, as what a reply is read aloud into is
	os.Remove(path)
	served, err := http.Get("http://" + a.address + strings.TrimPrefix(address, "https://bot.example.com"))
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(served.Body); string(data) != "png" {
		t.Errorf("the picture is served as %q", data)
	}
	served.Body.Close()
	if kept, _ := os.ReadDir(a.keeping()); len(kept) != 2 {
		t.Errorf("the account keeps %d files for the two it serves", len(kept))
	}
	if _, err := a.Send(ctx, first.Chat, gateway.Outgoing{Text: "again"}); err != nil {
		t.Fatal(err)
	}
	if pushes := api.sent("/v2/bot/message/push"); len(pushes) != 1 || pushes[0]["to"] != "Cgroup" {
		t.Errorf("the second answer went as %v", pushes)
	}
	api.mu.Lock()
	api.stale["r3"] = true
	api.mu.Unlock()
	if _, err := a.Send(ctx, second.Chat, gateway.Outgoing{Text: "late"}); err != nil {
		t.Fatal(err)
	}
	if pushes := api.sent("/v2/bot/message/push"); len(pushes) != 2 || pushes[1]["to"] != "Uada" {
		t.Errorf("an answer whose token went stale went as %v", pushes)
	}
}
