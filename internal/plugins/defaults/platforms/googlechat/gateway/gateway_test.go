package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	chatconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/googlechat/config"
)

// Mock Google Chat and Pub/Sub server for gateway tests.
type fake struct {
	key *rsa.PrivateKey

	mu       sync.Mutex
	queued   []string
	acked    []string
	grants   []url.Values
	created  []map[string]any
	paths    []string
	bearers  []string
	patched  []map[string]any
	deleted  []string
	uploaded string
	revoked  []string
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	json.Unmarshal(raw, &body)
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	path := r.URL.Path
	switch {
	case path == "/token":
		form, _ := url.ParseQuery(string(raw))
		f.grants = append(f.grants, form)
		switch form.Get("grant_type") {
		case "urn:ietf:params:oauth:grant-type:jwt-bearer":
			io.WriteString(w, `{"access_token":"APP","expires_in":3600}`)
		case "authorization_code":
			if form.Get("code") != "CODE" || form.Get("code_verifier") == "" {
				w.WriteHeader(http.StatusBadRequest)
				io.WriteString(w, `{"error":"invalid_grant","error_description":"Bad Request"}`)
				return
			}
			io.WriteString(w, `{"access_token":"ADA","expires_in":3600,"refresh_token":"REFRESH"}`)
		case "refresh_token":
			io.WriteString(w, `{"access_token":"ADA","expires_in":3600}`)
		}
	case path == "/revoke":
		form, _ := url.ParseQuery(string(raw))
		f.revoked = append(f.revoked, form.Get("token"))
	case strings.HasPrefix(path, "/service_accounts/v1/jwk/"), path == "/oauth2/v3/certs":
		json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kid": "g1",
			"n": base64.RawURLEncoding.EncodeToString(f.key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(f.key.E)).Bytes())}}})
	case bearer != "APP" && bearer != "ADA":
		w.WriteHeader(http.StatusUnauthorized)
	case path == "/v1/projects/p/subscriptions/s" && r.Method == http.MethodGet:
		io.WriteString(w, `{}`)
	case strings.HasSuffix(path, ":pull"):
		if len(f.queued) == 0 {
			f.mu.Unlock()
			select {
			case <-r.Context().Done():
			case <-time.After(200 * time.Millisecond):
			}
			f.mu.Lock()
			io.WriteString(w, `{}`)
			return
		}
		var received []map[string]any
		for i, one := range f.queued {
			received = append(received, map[string]any{"ackId": "ack" + string(rune('0'+i)), "message": map[string]any{
				"data": base64.StdEncoding.EncodeToString([]byte(one))}})
		}
		f.queued = nil
		json.NewEncoder(w).Encode(map[string]any{"receivedMessages": received})
	case strings.HasSuffix(path, ":acknowledge"):
		for _, id := range body["ackIds"].([]any) {
			f.acked = append(f.acked, id.(string))
		}
	case strings.HasSuffix(path, "/attachments:upload"):
		if bearer != "ADA" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		f.uploaded = string(raw)
		io.WriteString(w, `{"attachmentDataRef":{"resourceName":"RES","attachmentUploadToken":"UP"}}`)
	case strings.HasSuffix(path, "/messages") && r.Method == http.MethodPost:
		f.created = append(f.created, body)
		f.paths = append(f.paths, path+"?"+r.URL.RawQuery)
		f.bearers = append(f.bearers, bearer)
		io.WriteString(w, `{"name":"spaces/AAA/messages/out`+string(rune('0'+len(f.created)))+`"}`)
	case strings.Contains(path, "/messages/") && r.Method == http.MethodPatch:
		f.patched = append(f.patched, body)
	case strings.Contains(path, "/messages/") && r.Method == http.MethodDelete:
		f.deleted = append(f.deleted, path)
	case strings.HasPrefix(path, "/v1/media/"):
		io.WriteString(w, "pdf bytes")
	case path == "/v1/spaces":
		io.WriteString(w, `{"spaces":[{"name":"spaces/AAA","spaceType":"SPACE","displayName":"Lab"},{"name":"spaces/DM","spaceType":"DIRECT_MESSAGE"}]}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fake) queue(event map[string]any) {
	data, _ := json.Marshal(event)
	f.mu.Lock()
	f.queued = append(f.queued, string(data))
	f.mu.Unlock()
}

// connected starts a Google Chat app connected to the mock server.
func connected(t *testing.T, values map[string]any) (*fake, *httptest.Server, *app, *gatewaytest.Heard) {
	t.Helper()
	signing, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	api := &fake{key: signing}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	own, _ := rsa.GenerateKey(rand.Reader, 2048)
	encoded, _ := x509.MarshalPKCS8PrivateKey(own)
	account, _ := json.Marshal(map[string]string{"type": "service_account", "client_email": "ice@p.iam.gserviceaccount.com", "project_id": "p",
		"private_key_id": "k1", "token_uri": server.URL + "/token",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded}))})
	file := filepath.Join(t.TempDir(), "account.json")
	os.WriteFile(file, account, 0o600)
	settings := map[string]any{chatconfig.ServiceAccount: file, chatconfig.APIURL: server.URL, chatconfig.PubSubURL: server.URL,
		chatconfig.KeysURL: server.URL, chatconfig.AuthURL: server.URL + "/auth", chatconfig.TokenURL: server.URL + "/token"}
	for key, value := range values {
		settings[key] = value
	}
	cfg := gatewaytest.Config(t, chatconfig.Register, settings)
	platform := gatewaytest.Platform(t, Register)
	if !platform.Ready(cfg) {
		t.Fatal("expected platform to be ready with service account and subscription")
	}
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return api, server, conn.(*app), heard
}

func TestGoogleChatSubscription(t *testing.T) {
	api, _, a, heard := connected(t, map[string]any{chatconfig.Subscription: "s", chatconfig.ClientID: "CLIENT", chatconfig.ClientSecret: "SECRET"})
	ada := map[string]any{"name": "users/111", "displayName": "Ada", "email": "Ada@Example.com", "type": "HUMAN"}
	room := map[string]any{"name": "spaces/AAA", "spaceType": "SPACE", "displayName": "Lab"}
	api.queue(map[string]any{"type": "ADDED_TO_SPACE", "space": room, "user": ada})
	api.queue(map[string]any{"type": "MESSAGE", "space": room, "user": ada, "message": map[string]any{"name": "spaces/AAA/messages/m1", "sender": ada,
		"text": "@Ice what is new", "argumentText": " what is new", "createTime": "2023-11-14T22:13:20.123Z", "thread": map[string]any{"name": "spaces/AAA/threads/T1"},
		"annotations": []map[string]any{{"type": "USER_MENTION", "userMention": map[string]any{"user": map[string]any{"name": "users/999", "type": "BOT"}}}},
		"attachment": []map[string]any{{"name": "spaces/AAA/messages/m1/attachments/a1", "contentName": "plan.pdf", "contentType": "application/pdf",
			"attachmentDataRef": map[string]any{"resourceName": "RES1"}},
			{"contentName": "sheet", "source": "DRIVE_FILE", "driveDataRef": map[string]any{"driveFileId": "D1"}}}}})
	api.queue(map[string]any{"type": "MESSAGE", "space": room, "message": map[string]any{"name": "spaces/AAA/messages/m2",
		"sender": map[string]any{"name": "users/999", "type": "BOT"}, "text": "a bot wrote"}})
	got := heard.Next(t)
	if got.ID != "spaces/AAA/messages/m1" || got.Chat.ID != "spaces/AAA" || got.Chat.Thread != "spaces/AAA/threads/T1" || got.Chat.Kind != gateway.Group ||
		got.Chat.Title != "Lab" || !got.Mentioned || got.From.ID != "users/111" || got.From.Name != "Ada" || got.From.Aliases[0] != "ada@example.com" {
		t.Errorf("unexpected space message: %+v", got)
	}
	if !strings.HasPrefix(got.Text, "what is new\n\n[The user shared sheet from Google Drive") {
		t.Errorf("unexpected message text: %q", got.Text)
	}
	if len(got.Files) != 1 || got.Files[0].Name != "plan.pdf" || got.Files[0].Kind != gateway.Document {
		t.Fatalf("unexpected files: %+v", got.Files)
	}
	body, err := a.Fetch(context.Background(), got.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(body); string(data) != "pdf bytes" {
		t.Errorf("unexpected file content: %q", data)
	}

	ctx := context.Background()
	sent, err := a.Send(ctx, got.Chat, gateway.Outgoing{Text: "*Pick* one", Buttons: [][]gateway.Button{{{Label: "Yes", Data: "ap:1:once"}}}})
	if err != nil || sent.ID() != "spaces/AAA/messages/out1" {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	api.queue(map[string]any{"type": "CARD_CLICKED", "space": room, "user": ada, "message": map[string]any{"name": "spaces/AAA/messages/out1",
		"thread": map[string]any{"name": "spaces/AAA/threads/T1"}}, "action": map[string]any{"actionMethodName": "icebath",
		"parameters": []map[string]any{{"key": "icebath", "value": "ap:1:once"}}}})
	press := heard.Next(t)
	if press.Press == nil || press.Press.Data != "ap:1:once" || press.Press.Message != "spaces/AAA/messages/out1" || press.From.ID != "users/111" ||
		press.Chat.Thread != "spaces/AAA/threads/T1" {
		t.Errorf("unexpected button press: %+v, %+v", press, press.Press)
	}
	if err := a.Edit(ctx, got.Chat, "spaces/AAA/messages/out1", gateway.Outgoing{Text: "Picked."}); err != nil {
		t.Fatal(err)
	}
	if err := a.Delete(ctx, got.Chat, "spaces/AAA/messages/out1"); err != nil {
		t.Fatal(err)
	}
	chats, err := a.Chats(ctx)
	if err != nil || len(chats) != 2 || chats[0].Title != "Lab" || chats[1].Kind != gateway.Direct {
		t.Errorf("Chats = %+v, %v", chats, err)
	}

	// File uploads are rejected until a user authorizes uploads in a direct chat.
	folder := t.TempDir()
	report := filepath.Join(folder, "report.pdf")
	os.WriteFile(report, []byte("%PDF"), 0o600)
	if _, err := a.Send(ctx, got.Chat, gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Document, Name: "report.pdf", Path: report}}}); err == nil ||
		!strings.Contains(err.Error(), "/setup-files") {
		t.Errorf("expected upload error mentioning /setup-files, got %v", err)
	}
	command := gateway.Message{Chat: gateway.Chat{ID: "spaces/DM", Kind: gateway.Direct}, From: gateway.Person{ID: "users/111", Aliases: []string{"ada@example.com"}}}
	if _, handled := a.Command(ctx, gateway.Message{Text: "/new", Chat: command.Chat, From: command.From}); handled {
		t.Error("expected /new not to be handled by /setup-files handler")
	}
	command.Text = "/setup-files start"
	inSpace := command
	inSpace.Chat = got.Chat
	if reply, handled := a.Command(ctx, inSpace); !handled || !strings.Contains(reply, "direct chat") {
		t.Errorf("expected direct chat warning, got %q", reply)
	}
	reply, _ := a.Command(ctx, command)
	start := strings.Index(reply, a.authURL)
	if start < 0 {
		t.Fatalf("expected OAuth URL in reply, got %q", reply)
	}
	address, _ := url.Parse(strings.Fields(reply[start:])[0])
	asked := address.Query()
	if asked.Get("client_id") != "CLIENT" || asked.Get("redirect_uri") != "http://localhost:1" || asked.Get("code_challenge") == "" ||
		asked.Get("scope") != "https://www.googleapis.com/auth/chat.messages.create" || asked.Get("login_hint") != "ada@example.com" {
		t.Errorf("unexpected OAuth query params: %v", asked)
	}
	command.Text = "/setup-files http://localhost:1/?state=OTHER&code=CODE"
	if reply, _ := a.Command(ctx, command); !strings.Contains(reply, "earlier authorization attempt") {
		t.Errorf("expected stale state error, got %q", reply)
	}
	command.Text = "/setup-files http://localhost:1/?state=" + asked.Get("state") + "&code=CODE&scope=x"
	if reply, _ := a.Command(ctx, command); !strings.Contains(reply, "File uploads are now authorized as ada@example.com") {
		t.Fatalf("expected authorization confirmation, got %q", reply)
	}
	sent, err = a.Send(ctx, got.Chat, gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Document, Name: "report.pdf", Path: report}}})
	if err != nil {
		t.Fatal(err)
	}
	command.Text = "/setup-files revoke"
	if reply, _ := a.Command(ctx, command); reply != "Revoked file upload access for ada@example.com." {
		t.Errorf("unexpected revoke reply: %q", reply)
	}
	if _, err := os.Stat(a.userPath("ada@example.com")); err == nil {
		t.Error("expected user token file to be removed after revoke")
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		api.mu.Lock()
		acked := len(api.acked)
		api.mu.Unlock()
		if acked >= 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("acknowledged %d events, want 4", acked)
		}
		time.Sleep(20 * time.Millisecond)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	first := api.created[0]
	buttons := first["cardsV2"].([]any)[0].(map[string]any)["card"].(map[string]any)["sections"].([]any)[0].(map[string]any)["widgets"].([]any)[0].(map[string]any)["buttonList"].(map[string]any)["buttons"].([]any)
	action := buttons[0].(map[string]any)["onClick"].(map[string]any)["action"].(map[string]any)
	if first["text"] != "*Pick* one" || first["thread"].(map[string]any)["name"] != "spaces/AAA/threads/T1" || action["function"] != "icebath" ||
		action["parameters"].([]any)[0].(map[string]any)["value"] != "ap:1:once" ||
		api.paths[0] != "/v1/spaces/AAA/messages?messageReplyOption=REPLY_MESSAGE_FALLBACK_TO_NEW_THREAD" || api.bearers[0] != "APP" {
		t.Errorf("unexpected created message at %s: %v", api.paths[0], first)
	}
	if len(api.patched) != 1 || api.patched[0]["text"] != "Picked." || len(api.patched[0]["cardsV2"].([]any)) != 0 {
		t.Errorf("unexpected patch requests: %v", api.patched)
	}
	if len(api.deleted) != 1 {
		t.Errorf("unexpected delete requests: %v", api.deleted)
	}
	last := api.created[len(api.created)-1]
	if api.bearers[len(api.bearers)-1] != "ADA" || last["attachment"].([]any)[0].(map[string]any)["attachmentDataRef"].(map[string]any)["resourceName"] != "RES" {
		t.Errorf("unexpected file message %v with token %s", last, api.bearers[len(api.bearers)-1])
	}
	if !strings.Contains(api.uploaded, `{"filename":"report.pdf"}`) || !strings.Contains(api.uploaded, "%PDF") {
		t.Errorf("unexpected upload payload: %q", api.uploaded)
	}
	if len(api.revoked) != 1 || api.revoked[0] != "REFRESH" {
		t.Errorf("unexpected revoked tokens: %v", api.revoked)
	}
	if assertion := api.grants[0].Get("assertion"); wire.Peek(assertion).Text("iss") != "ice@p.iam.gserviceaccount.com" ||
		!strings.Contains(wire.Peek(assertion).Text("scope"), "chat.bot") {
		t.Errorf("unexpected JWT assertion claims: %v", wire.Peek(assertion))
	}
}

func TestGoogleChatPosts(t *testing.T) {
	api, _, a, heard := connected(t, map[string]any{chatconfig.EventsAudience: "https://bot.example.com/googlechat/events",
		chatconfig.EventsListen: "127.0.0.1:0"})
	post := func(token string, event map[string]any) int {
		data, _ := json.Marshal(event)
		request, _ := http.NewRequest(http.MethodPost, "http://"+a.address+"/googlechat/events", bytes.NewReader(data))
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	sign := func(claims wire.Claims) string {
		claims["exp"] = time.Now().Add(time.Hour).Unix()
		token, err := wire.Sign(claims, api.key, "g1")
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	ada := map[string]any{"name": "users/111", "displayName": "Ada", "email": "ada@example.com", "type": "HUMAN"}
	direct := map[string]any{"name": "spaces/DM", "spaceType": "DIRECT_MESSAGE"}
	event := map[string]any{"chat": map[string]any{"user": ada, "messagePayload": map[string]any{"space": direct,
		"message": map[string]any{"name": "spaces/DM/messages/m1", "sender": ada, "text": "hello", "thread": map[string]any{"name": "spaces/DM/threads/T"}}}}}
	audience := "https://bot.example.com/googlechat/events"
	for name, token := range map[string]string{"no token": "",
		"another app":     sign(wire.Claims{"iss": "https://accounts.google.com", "aud": "https://other.example.com", "email": chatconfig.DefaultSigner, "email_verified": true}),
		"another account": sign(wire.Claims{"iss": "https://accounts.google.com", "aud": audience, "email": "someone@example.com", "email_verified": true}),
		"another signer":  sign(wire.Claims{"iss": "https://evil.example", "aud": audience, "email": chatconfig.DefaultSigner, "email_verified": true})} {
		if status := post(token, event); status != http.StatusUnauthorized {
			t.Errorf("post with %s returned status %d, want 401", name, status)
		}
	}
	if status := post(sign(wire.Claims{"iss": "https://accounts.google.com", "aud": audience, "email": chatconfig.DefaultSigner, "email_verified": true}), event); status != http.StatusOK {
		t.Fatalf("valid Google Chat post returned status %d, want 200", status)
	}
	got := heard.Next(t)
	if got.ID != "spaces/DM/messages/m1" || got.Chat.Kind != gateway.Direct || got.Chat.Thread != "" || got.Text != "hello" || !got.Mentioned {
		t.Errorf("unexpected posted message: %+v", got)
	}
	// When audience is a project number, Google Chat signs tokens with the service account directly.
	a.audience = "1234567890"
	click := map[string]any{"chat": map[string]any{"user": ada, "buttonClickedPayload": map[string]any{"space": direct,
		"message": map[string]any{"name": "spaces/DM/messages/out1"}}}, "commonEventObject": map[string]any{"parameters": map[string]any{"icebath": "q:1:2"}}}
	if status := post(sign(wire.Claims{"iss": chatconfig.DefaultSigner, "aud": "1234567890"}), click); status != http.StatusOK {
		t.Fatalf("service-account-signed post returned status %d, want 200", status)
	}
	if press := heard.Next(t); press.Press == nil || press.Press.Data != "q:1:2" || press.Press.Message != "spaces/DM/messages/out1" {
		t.Errorf("unexpected button press: %+v", press.Press)
	}
	// Push webhook cards use the configured endpoint URL as their action function.
	if card := a.card([][]gateway.Button{{{Label: "Yes", Data: "y"}}}); !strings.Contains(mustJSON(card), `"function":"https://bot.example.com/googlechat/events"`) {
		t.Errorf("unexpected webhook card JSON: %s", mustJSON(card))
	}
}

func mustJSON(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

// TestGoogleChatDialect verifies links render as <url|text> while the other marks keep the star dialect.
func TestGoogleChatDialect(t *testing.T) {
	d := dialect()
	if got := d.Link("docs", "https://example.com"); got != "<https://example.com|docs>" {
		t.Errorf("Link(docs) = %q", got)
	}
	if got := d.Link("https://example.com", "https://example.com"); got != "https://example.com" {
		t.Errorf("Link(bare) = %q", got)
	}
	if got := d.Bold("x") + d.Italic("y") + d.Strike("z"); got != "*x*_y_~z~" {
		t.Errorf("Bold, Italic and Strike = %q", got)
	}
}
