package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	bluebubblesconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/bluebubbles/config"
)

// fake simulates a BlueBubbles server and records webhook registrations and API requests.
type fake struct {
	mu     sync.Mutex
	hooks  []string
	bodies map[string]map[string]any
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Query().Get("password") != "PASS" {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"status":401,"message":"Unauthorized"}`)
		return
	}
	var body map[string]any
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		json.NewDecoder(r.Body).Decode(&body)
	}
	key := r.Method + " " + r.URL.Path
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bodies[key] = body
	switch key {
	case "GET /api/v1/server/info":
		io.WriteString(w, `{"status":200,"data":{"private_api":true}}`)
	case "GET /api/v1/webhook":
		io.WriteString(w, `{"status":200,"data":[]}`)
	case "POST /api/v1/webhook":
		f.hooks = append(f.hooks, body["url"].(string))
		io.WriteString(w, `{"status":200,"data":{"id":1}}`)
	case "POST /api/v1/message/text":
		io.WriteString(w, `{"status":200,"data":{"guid":"sent-1"}}`)
	case "GET /api/v1/attachment/att1/download":
		io.WriteString(w, "heic bytes")
	default:
		io.WriteString(w, `{"status":200,"data":{}}`)
	}
}

func TestBlueBubbles(t *testing.T) {
	api := &fake{bodies: map[string]map[string]any{}}
	mac := httptest.NewServer(api)
	defer mac.Close()
	cfg := gatewaytest.Config(t, bluebubblesconfig.Register, map[string]any{bluebubblesconfig.ServerURL: mac.URL,
		bluebubblesconfig.Password: "PASS", bluebubblesconfig.WebhookListen: "127.0.0.1:0"})
	platform := gatewaytest.Platform(t, Register)
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	s := conn.(*server)
	if len(api.hooks) != 1 || api.hooks[0] != "http://"+s.address+"/bluebubbles-webhook?password=PASS" {
		t.Fatalf("registered hooks = %v", api.hooks)
	}
	post := func(address string, event any) int {
		data, _ := json.Marshal(event)
		response, err := http.Post(address, "application/json", bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	message := map[string]any{"type": "new-message", "data": map[string]any{"guid": "m1", "text": "￼ look at this", "dateCreated": 1700000000000,
		"handle": map[string]any{"address": "+1777"}, "chats": []map[string]any{{"guid": "iMessage;+;chat9", "displayName": "Family"}},
		"attachments":          []map[string]any{{"guid": "att1", "transferName": "IMG_1.heic", "mimeType": "image/heic", "totalBytes": 10}},
		"threadOriginatorGuid": "m0"}}
	if status := post("http://"+s.address+"/bluebubbles-webhook?password=NO", message); status != http.StatusUnauthorized {
		t.Errorf("wrong password status = %d, want 401", status)
	}
	if status := post(api.hooks[0], message); status != http.StatusOK {
		t.Fatalf("valid webhook status = %d, want 200", status)
	}
	got := heard.Next(t)
	if got.ID != "m1" || got.Chat.ID != "iMessage;+;chat9" || got.Chat.Kind != gateway.Group || got.Chat.Title != "Family" || got.Text != "look at this" ||
		got.From.ID != "+1777" || got.Mentioned || got.Reply == nil || got.Reply.ID != "m0" {
		t.Errorf("inbound message = %+v", got)
	}
	if len(got.Files) != 1 || got.Files[0].Kind != gateway.Image || got.Files[0].ID != "att1" {
		t.Fatalf("attachments = %+v", got.Files)
	}
	body, err := s.Fetch(context.Background(), got.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(body); string(data) != "heic bytes" {
		t.Errorf("attachment body = %q", data)
	}
	// Outgoing messages and tapback notifications should not be forwarded as inbound messages.
	post(api.hooks[0], map[string]any{"type": "new-message", "data": map[string]any{"guid": "m2", "text": "mine", "isFromMe": true,
		"handle": map[string]any{"address": "+1777"}, "chats": []map[string]any{{"guid": "iMessage;-;+1777"}}}})
	post(api.hooks[0], map[string]any{"type": "new-message", "data": map[string]any{"guid": "m3", "text": "Loved a message", "associatedMessageGuid": "m1",
		"handle": map[string]any{"address": "+1777"}, "chats": []map[string]any{{"guid": "iMessage;-;+1777"}}}})
	post(api.hooks[0], map[string]any{"type": "new-message", "data": map[string]any{"guid": "m4", "text": "direct",
		"handle": map[string]any{"address": "+1777"}, "chats": []map[string]any{{"guid": "iMessage;-;+1777"}}}})
	if direct := heard.Next(t); direct.ID != "m4" || direct.Chat.Kind != gateway.Direct || !direct.Mentioned {
		t.Errorf("direct message = %+v", direct)
	}
	// Read-receipt updates are ignored; edits are forwarded once, and retractions resolve cached chat metadata.
	post(api.hooks[0], map[string]any{"type": "updated-message", "data": map[string]any{"guid": "m4", "text": "direct", "dateRead": 1700000005000,
		"handle": map[string]any{"address": "+1777"}, "chats": []map[string]any{{"guid": "iMessage;-;+1777"}}}})
	edit := map[string]any{"type": "updated-message", "data": map[string]any{"guid": "m4", "text": "direct, reworded", "dateEdited": 1700000006000,
		"handle": map[string]any{"address": "+1777"}, "chats": []map[string]any{{"guid": "iMessage;-;+1777"}}}}
	post(api.hooks[0], edit)
	post(api.hooks[0], edit)
	if changed := heard.Next(t); changed.ID != "m4" || !changed.Edited || changed.Text != "direct, reworded" || changed.Chat.Kind != gateway.Direct {
		t.Errorf("edited message = %+v", changed)
	}
	post(api.hooks[0], map[string]any{"type": "updated-message", "data": map[string]any{"guid": "m4", "dateEdited": 1700000006000, "dateRetracted": 1700000007000}})
	if gone := heard.Next(t); gone.ID != "m4" || !gone.Withdrawn || gone.Chat.ID != "iMessage;-;+1777" || gone.Text != "" {
		t.Errorf("retracted message = %+v", gone)
	}
	select {
	case stray := <-heard.Messages:
		t.Errorf("unexpected duplicate message: %+v", stray)
	default:
	}

	sent, err := s.Send(context.Background(), got.Chat, gateway.Outgoing{Text: "nice", Reply: "m1"})
	if err != nil || sent.ID() != "sent-1" {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	if text := api.bodies["POST /api/v1/message/text"]; text["chatGuid"] != "iMessage;+;chat9" || text["message"] != "nice" ||
		text["method"] != "private-api" || text["selectedMessageGuid"] != "m1" {
		t.Errorf("sent message body = %v", text)
	}
	// Unsupported reaction emojis must be rejected as refusals.
	if err := s.React(context.Background(), got.Chat, "m1", "🦄"); err == nil {
		t.Error("expected unsupported emoji reaction to fail")
	} else if _, refused := err.(*gateway.Refusal); !refused || !strings.Contains(err.Error(), "six tapbacks") {
		t.Errorf("unsupported emoji reaction error = %v", err)
	}
	if err := s.React(context.Background(), got.Chat, "m1", "👍"); err != nil {
		t.Fatal(err)
	}
	if mark := api.bodies["POST /api/v1/message/react"]; mark["reaction"] != "like" || mark["selectedMessageGuid"] != "m1" {
		t.Errorf("reaction body = %v", mark)
	}
	if err := s.Typing(context.Background(), got.Chat); err != nil {
		t.Fatal(err)
	}
	if _, typed := api.bodies["POST /api/v1/chat/iMessage;+;chat9/typing"]; !typed {
		t.Errorf("typing indicator request missing: %v", api.bodies)
	}
}

func TestBlueBubblesPassword(t *testing.T) {
	mac := httptest.NewServer(&fake{bodies: map[string]map[string]any{}})
	defer mac.Close()
	cfg := gatewaytest.Config(t, bluebubblesconfig.Register, map[string]any{bluebubblesconfig.ServerURL: mac.URL,
		bluebubblesconfig.Password: "WRONG", bluebubblesconfig.WebhookListen: "127.0.0.1:0"})
	platform := gatewaytest.Platform(t, Register)
	link, _ := gatewaytest.Link(t, cfg, platform)
	if _, err := platform.Connect(context.Background(), link); err == nil || !strings.Contains(err.Error(), "password") || strings.Contains(err.Error(), "WRONG") {
		t.Errorf("wrong password error = %v", err)
	}
}

// TestBlueBubblesTapbacks verifies tapback kinds map to their emoji, removals by number or "-" prefix, and paragraph splitting.
func TestBlueBubblesTapbacks(t *testing.T) {
	for _, c := range []struct {
		kind    any
		emoji   string
		removed bool
	}{
		{"love", "❤", false}, {"-like", "\U0001F44D", true}, {float64(2003), "\U0001F602", false}, {float64(3005), "❓", true},
		{"wave", "", false},
	} {
		if emoji, removed := tapped(c.kind); emoji != c.emoji || removed != c.removed {
			t.Errorf("tapped(%v) = %q, %t, want %q, %t", c.kind, emoji, removed, c.emoji, c.removed)
		}
	}
	if bubbles := paragraphs().Split("one\n\n  \ntwo", -1); len(bubbles) != 2 || bubbles[0] != "one" || bubbles[1] != "two" {
		t.Errorf("paragraphs().Split = %q, want one and two", bubbles)
	}
}
