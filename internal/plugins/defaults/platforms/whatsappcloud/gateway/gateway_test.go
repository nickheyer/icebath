package gateway

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	cloudconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/whatsappcloud/config"
)

// fake is a test Graph API HTTP server that records sent messages and uploads.
type fake struct {
	mu       sync.Mutex
	messages []map[string]any
	uploads  []string
	refuse   string
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("Authorization") != "Bearer TOKEN" {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":{"message":"bad token","code":190}}`)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v23.0/PHONE":
		io.WriteString(w, `{"display_phone_number":"+1 555 0100","id":"PHONE"}`)
	case r.Method == http.MethodGet && r.URL.Path == "/v23.0/MEDIA1":
		io.WriteString(w, `{"url":"http://`+r.Host+`/download/MEDIA1"}`)
	case r.URL.Path == "/download/MEDIA1":
		io.WriteString(w, "image bytes")
	case r.URL.Path == "/v23.0/PHONE/media":
		_, attrs, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		form := multipart.NewReader(r.Body, attrs["boundary"])
		for {
			part, err := form.NextPart()
			if err != nil {
				break
			}
			if data, _ := io.ReadAll(part); part.FileName() != "" {
				f.mu.Lock()
				f.uploads = append(f.uploads, part.FileName()+"|"+part.Header.Get("Content-Type")+"|"+string(data))
				f.mu.Unlock()
			}
		}
		io.WriteString(w, `{"id":"UP1"}`)
	case r.URL.Path == "/v23.0/PHONE/messages":
		var message map[string]any
		json.NewDecoder(r.Body).Decode(&message)
		f.mu.Lock()
		f.messages = append(f.messages, message)
		refuse := f.refuse
		f.mu.Unlock()
		if refuse != "" {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, refuse)
			return
		}
		io.WriteString(w, `{"messages":[{"id":"wamid.OUT"}]}`)
	default:
		http.NotFound(w, r)
	}
}

func (f *fake) sent() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.messages...)
}

func connected(t *testing.T, api *fake) (*number, *gatewaytest.Heard) {
	t.Helper()
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	cfg := gatewaytest.Config(t, cloudconfig.Register, map[string]any{cloudconfig.AccessToken: "TOKEN", cloudconfig.PhoneNumberID: "PHONE",
		cloudconfig.AppSecret: "SECRET", cloudconfig.VerifyToken: "VERIFY", cloudconfig.WebhookListen: "127.0.0.1:0",
		cloudconfig.BaseURL: server.URL})
	platform := gatewaytest.Platform(t, Register)
	if !platform.Ready(cfg) {
		t.Fatal("profile with token and phone number ID is not ready")
	}
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	return conn.(*number), heard
}

// deliver signs and sends a webhook POST request to the test listener.
func deliver(t *testing.T, n *number, body any, secret string) int {
	t.Helper()
	data, _ := json.Marshal(body)
	request, _ := http.NewRequest(http.MethodPost, "http://"+n.address+"/whatsapp/webhook", bytes.NewReader(data))
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(data)
	request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	return response.StatusCode
}

func value(messages ...map[string]any) map[string]any {
	return map[string]any{"object": "whatsapp_business_account", "entry": []map[string]any{{"changes": []map[string]any{{"field": "messages", "value": map[string]any{
		"metadata": map[string]any{"phone_number_id": "PHONE"},
		"contacts": []map[string]any{{"wa_id": "15550001", "profile": map[string]any{"name": "Ada"}}},
		"messages": messages}}}}}}
}

func TestWebhook(t *testing.T) {
	n, heard := connected(t, &fake{})
	response, err := http.Get("http://" + n.address + "/whatsapp/webhook?hub.mode=subscribe&hub.verify_token=VERIFY&hub.challenge=4242")
	if err != nil {
		t.Fatal(err)
	}
	challenge, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if string(challenge) != "4242" {
		t.Errorf("challenge response = %q, want 4242", challenge)
	}
	if response, _ := http.Get("http://" + n.address + "/whatsapp/webhook?hub.mode=subscribe&hub.verify_token=NO&hub.challenge=1"); response.StatusCode != 403 {
		t.Errorf("wrong verify token status = %d, want 403", response.StatusCode)
	}
	if status := deliver(t, n, value(map[string]any{"from": "15550001", "id": "wamid.X", "type": "text", "text": map[string]any{"body": "no"}}), "WRONG"); status != 403 {
		t.Errorf("wrong signature status = %d, want 403", status)
	}
	status := deliver(t, n, value(
		map[string]any{"from": "15550001", "id": "wamid.1", "timestamp": "1700000000", "type": "text", "text": map[string]any{"body": "hello"},
			"context": map[string]any{"id": "wamid.0"}},
		map[string]any{"from": "15550001", "id": "wamid.2", "type": "image", "image": map[string]any{"id": "MEDIA1", "mime_type": "image/jpeg", "caption": "look"}},
		map[string]any{"from": "15550001", "id": "wamid.3", "type": "audio", "audio": map[string]any{"id": "A1", "mime_type": "audio/ogg", "voice": true}},
		map[string]any{"from": "15550001", "id": "wamid.4", "type": "interactive", "context": map[string]any{"id": "wamid.OUT"},
			"interactive": map[string]any{"type": "button_reply", "button_reply": map[string]any{"id": "ap:x:once", "title": "Once"}}},
	), "SECRET")
	if status != 200 {
		t.Fatalf("signed webhook status = %d, want 200", status)
	}
	first := heard.Next(t)
	if first.ID != "wamid.1" || first.Chat.ID != "15550001" || first.Chat.Kind != gateway.Direct || first.Text != "hello" || first.From.Name != "Ada" ||
		first.From.Aliases[0] != "+15550001" || first.Reply == nil || first.Reply.ID != "wamid.0" || first.Time.Unix() != 1700000000 {
		t.Errorf("text message = %+v", first)
	}
	image := heard.Next(t)
	if image.Text != "look" || len(image.Files) != 1 || image.Files[0].Kind != gateway.Image || image.Files[0].ID != "MEDIA1" {
		t.Fatalf("image message = %+v", image)
	}
	body, err := n.Fetch(context.Background(), image.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(body)
	body.Close()
	if string(data) != "image bytes" {
		t.Errorf("fetched image = %q", data)
	}
	if voice := heard.Next(t); len(voice.Files) != 1 || voice.Files[0].Kind != gateway.Voice {
		t.Errorf("voice message = %+v", voice)
	}
	if press := heard.Next(t); press.Press == nil || press.Press.Data != "ap:x:once" || press.Press.Message != "wamid.OUT" {
		t.Errorf("button press = %+v", press.Press)
	}
}

func TestSend(t *testing.T) {
	api := &fake{}
	n, heard := connected(t, api)
	ctx := context.Background()
	place := gateway.Chat{ID: "15550001", Kind: gateway.Direct}
	sent, err := n.Send(ctx, place, gateway.Outgoing{Text: "*hi*", Reply: "wamid.1"})
	if err != nil || sent.ID() != "wamid.OUT" {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	if _, err := n.Send(ctx, place, gateway.Outgoing{Text: "pick", Buttons: [][]gateway.Button{{{Label: "Once", Data: "a"}, {Label: "Deny", Data: "b"}}}}); err != nil {
		t.Fatal(err)
	}
	many := [][]gateway.Button{{{Label: "1", Data: "1"}}, {{Label: "2", Data: "2"}}, {{Label: "3", Data: "3"}}, {{Label: "4", Data: "4"}}}
	if _, err := n.Send(ctx, place, gateway.Outgoing{Text: "pick", Buttons: many}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "note.ogg")
	os.WriteFile(path, []byte("opus"), 0o600)
	if _, err := n.Send(ctx, place, gateway.Outgoing{Text: "listen", Files: []gateway.File{{Kind: gateway.Voice, Name: "note.ogg", Path: path, MIME: "audio/ogg"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Send(ctx, place, gateway.Outgoing{Text: "see", Files: []gateway.File{{Kind: gateway.Image, URL: "https://example.com/a.png"}}}); err != nil {
		t.Fatal(err)
	}
	messages := api.sent()
	if len(messages) != 6 {
		t.Fatalf("sent %d messages, want 6: %v", len(messages), messages)
	}
	if text := messages[0]; text["type"] != "text" || text["to"] != "15550001" || text["text"].(map[string]any)["body"] != "*hi*" ||
		text["context"].(map[string]any)["message_id"] != "wamid.1" {
		t.Errorf("text payload = %v", text)
	}
	if kind := messages[1]["interactive"].(map[string]any)["type"]; kind != "button" {
		t.Errorf("2-button interactive type = %v, want button", kind)
	}
	if kind := messages[2]["interactive"].(map[string]any)["type"]; kind != "list" {
		t.Errorf("4-button interactive type = %v, want list", kind)
	}
	// Voice notes do not support captions, so accompanying text is sent first.
	if messages[3]["type"] != "text" || messages[4]["type"] != "audio" || messages[4]["audio"].(map[string]any)["voice"] != true ||
		messages[4]["audio"].(map[string]any)["id"] != "UP1" {
		t.Errorf("voice payloads = %v then %v", messages[3], messages[4])
	}
	if len(api.uploads) != 1 || api.uploads[0] != "note.ogg|audio/ogg; codecs=opus|opus" {
		t.Errorf("uploads = %v", api.uploads)
	}
	if image := messages[5]["image"].(map[string]any); messages[5]["type"] != "image" || image["link"] != "https://example.com/a.png" || image["caption"] != "see" {
		t.Errorf("image payload = %v", messages[5])
	}

	// Typing marks the user's most recent message as read.
	deliver(t, n, value(map[string]any{"from": "15550001", "id": "wamid.9", "type": "text", "text": map[string]any{"body": "x"}}), "SECRET")
	heard.Next(t)
	if err := n.Typing(ctx, place); err != nil {
		t.Fatal(err)
	}
	last := api.sent()
	if typing := last[len(last)-1]; typing["status"] != "read" || typing["message_id"] != "wamid.9" {
		t.Errorf("typing payload = %v", typing)
	}

	api.mu.Lock()
	api.refuse = `{"error":{"message":"(#131047) Re-engagement message","code":131047,"error_data":{"details":"More than 24 hours have passed"}}}`
	api.mu.Unlock()
	_, err = n.Send(ctx, place, gateway.Outgoing{Text: "late"})
	if _, ok := err.(*gateway.Refusal); !ok || !strings.Contains(err.Error(), "24 hours") {
		t.Errorf("expired window err = %v", err)
	}
}

func TestTokenRefused(t *testing.T) {
	server := httptest.NewServer(&fake{})
	defer server.Close()
	cfg := gatewaytest.Config(t, cloudconfig.Register, map[string]any{cloudconfig.AccessToken: "OTHER", cloudconfig.PhoneNumberID: "PHONE",
		cloudconfig.WebhookListen: "127.0.0.1:0", cloudconfig.BaseURL: server.URL})
	platform := gatewaytest.Platform(t, Register)
	link, _ := gatewaytest.Link(t, cfg, platform)
	if _, err := platform.Connect(context.Background(), link); err == nil || !strings.Contains(err.Error(), "access token") {
		t.Errorf("invalid token err = %v", err)
	}
}

// TestRefusalCodes verifies Graph API error codes sort into unreachable recipients, other permanent refusals, and retried rate limits.
func TestRefusalCodes(t *testing.T) {
	for code, want := range map[int]struct{ refused, gone bool }{
		131026: {true, true}, 131030: {true, true}, 131021: {true, true}, 131047: {true, false}, 131049: {true, false},
		131051: {true, false}, 130472: {true, false}, 4: {false, false}, 131056: {false, false}, 1: {false, false},
	} {
		err := refused(&wire.Error{Status: http.StatusBadRequest, Body: fmt.Sprintf(`{"error":{"message":"m","code":%d}}`, code)})
		held, ok := errors.AsType[*gateway.Refusal](err)
		if ok != want.refused || ok && held.Gone != want.gone {
			t.Errorf("refused(code %d) = %#v, want refused %t and gone %t", code, err, want.refused, want.gone)
		}
	}
	for code, want := range map[int]bool{4: true, 80007: true, 130429: true, 131056: true, 2: true, 131016: true, 133004: true, 1: false,
		131047: false} {
		if got := (&refusal{Status: http.StatusBadRequest, Code: code}).passes(); got != want {
			t.Errorf("code %d passes = %t, want %t", code, got, want)
		}
	}
	if !(&refusal{Status: http.StatusTooManyRequests, Code: 1}).passes() || (&refusal{Status: http.StatusBadGateway, Code: 131026}).passes() {
		t.Error("an HTTP 429 must be retried, and a permanent code must never be retried at any status")
	}
}

// TestShapeMediaTypes verifies outgoing files keep their Cloud API media type only for accepted MIME types and sizes.
func TestShapeMediaTypes(t *testing.T) {
	for _, c := range []struct {
		file gateway.File
		kind string
		mime string
	}{
		{gateway.File{Kind: gateway.Image, Name: "a.png", Size: 1 << 20}, "image", "image/png"},
		{gateway.File{Kind: gateway.Image, Name: "a.gif", Size: 1 << 20}, "document", "image/gif"},
		{gateway.File{Kind: gateway.Image, Name: "a.jpg", Size: 6 << 20}, "document", "image/jpeg"},
		{gateway.File{Kind: gateway.Voice, Name: "a.opus", Size: 1 << 10}, "audio", "audio/ogg"},
		{gateway.File{Kind: gateway.Video, Name: "a.3gp", Size: 1 << 20}, "video", "video/3gpp"},
		{gateway.File{Kind: gateway.Sticker, Name: "a.webp", Size: 200 << 10}, "document", "image/webp"},
	} {
		how, err := shape(c.file)
		if err != nil || how.kind != c.kind || how.mime != c.mime {
			t.Errorf("shape(%s) = %+v, %v, want kind %s and MIME %s", c.file.Name, how, err, c.kind, c.mime)
		}
	}
	if _, err := shape(gateway.File{Kind: gateway.Document, Name: "a.bin", Size: 101 << 20}); err == nil {
		t.Error("a file over the 100 MB document limit was accepted")
	}
}
