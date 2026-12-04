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
	"time"

	"github.com/gorilla/websocket"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	dingconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/dingtalk/config"
)

// A DingTalk of the test's own: it signs the robot in, hands out a socket, sends what the test queues over it and keeps what is called
type fake struct {
	url string

	mu      sync.Mutex
	calls   []call
	frames  chan map[string]any
	answers chan map[string]any
	uploads []string
	sockets int
}

type call struct {
	method, path string
	body         map[string]any
}

func (f *fake) made(suffix string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []call
	for _, one := range f.calls {
		if strings.HasSuffix(one.path, suffix) {
			out = append(out, one)
		}
	}
	return out
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/socket" {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil || r.URL.Query().Get("ticket") != "TICKET" {
			return
		}
		defer conn.Close()
		// What the test queues goes out on the socket that is open, and on no socket that closed
		closed := make(chan struct{})
		defer close(closed)
		f.mu.Lock()
		f.sockets++
		f.mu.Unlock()
		go func() {
			for {
				select {
				case <-closed:
					return
				case frame := <-f.frames:
					conn.WriteJSON(frame)
				}
			}
		}()
		for {
			var answer map[string]any
			if conn.ReadJSON(&answer) != nil {
				return
			}
			f.answers <- answer
		}
	}
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	json.Unmarshal(raw, &body)
	f.mu.Lock()
	f.calls = append(f.calls, call{r.Method, r.URL.Path, body})
	count := len(f.calls)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/v1.0/oauth2/accessToken":
		if body["appSecret"] != "SECRET" {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"code":"invalidClientIdOrSecret","message":"the secret is wrong"}`)
			return
		}
		io.WriteString(w, `{"accessToken":"TOKEN","expireIn":7200}`)
	case r.URL.Path == "/v1.0/gateway/connections/open":
		json.NewEncoder(w).Encode(map[string]string{"endpoint": "ws" + strings.TrimPrefix(f.url, "http") + "/socket", "ticket": "TICKET"})
	case r.URL.Path == "/media/upload":
		f.mu.Lock()
		f.uploads = append(f.uploads, r.URL.Query().Get("type")+" "+r.URL.Query().Get("access_token")+" "+string(raw))
		f.mu.Unlock()
		io.WriteString(w, `{"errcode":0,"media_id":"@media"}`)
	case r.URL.Path == "/files/voice":
		io.WriteString(w, "amr bytes")
	case r.Header.Get("x-acs-dingtalk-access-token") != "TOKEN":
		w.WriteHeader(http.StatusUnauthorized)
	case strings.HasSuffix(r.URL.Path, "/messageFiles/download"):
		json.NewEncoder(w).Encode(map[string]string{"downloadUrl": f.url + "/files/voice"})
	case strings.HasSuffix(r.URL.Path, "/groupMessages/send"), strings.HasSuffix(r.URL.Path, "/oToMessages/batchSend"):
		if users, _ := body["userIds"].([]any); len(users) == 1 && users[0] == "nobody" {
			io.WriteString(w, `{"processQueryKey":"k","invalidStaffIdList":["nobody"]}`)
			return
		}
		io.WriteString(w, `{"processQueryKey":"key`+string(rune('a'+count%26))+`"}`)
	default:
		io.WriteString(w, `{}`)
	}
}

func (f *fake) send(kind, topic string, data any) {
	encoded, _ := json.Marshal(data)
	f.frames <- map[string]any{"specVersion": "1.0", "type": kind, "headers": map[string]string{"topic": topic, "messageId": "id-" + topic,
		"contentType": "application/json"}, "data": string(encoded)}
}

func connected(t *testing.T, values map[string]any) (*fake, gateway.Connection, *gatewaytest.Heard) {
	t.Helper()
	api := &fake{frames: make(chan map[string]any, 8), answers: make(chan map[string]any, 8)}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	api.url = server.URL
	settings := map[string]any{dingconfig.ClientID: "APP", dingconfig.ClientSecret: "SECRET", dingconfig.APIURL: server.URL, dingconfig.OAPIURL: server.URL}
	for key, value := range values {
		settings[key] = value
	}
	cfg := gatewaytest.Config(t, dingconfig.Register, settings)
	platform := gatewaytest.Platform(t, Register)
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return api, conn, heard
}

func TestDingTalk(t *testing.T) {
	api, conn, heard := connected(t, map[string]any{})
	r := conn.(*robot)
	api.send("SYSTEM", "ping", map[string]string{"opaque": "x"})
	if answer := <-api.answers; answer["code"] != float64(200) || answer["data"] != `{"opaque":"x"}` ||
		answer["headers"].(map[string]any)["messageId"] != "id-ping" {
		t.Errorf("the check of the socket was answered %v", answer)
	}
	api.send("CALLBACK", messagesTopic, map[string]any{"msgId": "m1", "msgtype": "text", "conversationId": "cidGROUP", "conversationType": "2",
		"conversationTitle": "Lab", "senderId": "$:LWCP_v1:$abc", "senderStaffId": "staff1", "senderNick": "Ada", "isInAtList": true,
		"createAt": 1700000000000, "text": map[string]string{"content": " what is new "}})
	got := heard.Next(t)
	if got.ID != "m1" || got.Chat.ID != "cidGROUP" || got.Chat.Kind != gateway.Group || got.Chat.Title != "Lab" || got.Text != "what is new" ||
		!got.Mentioned || got.From.ID != "staff1" || got.From.Name != "Ada" || got.From.Aliases[0] != "$:LWCP_v1:$abc" {
		t.Errorf("the group's message came as %+v", got)
	}
	if answer := <-api.answers; answer["data"] != `{"response":{}}` {
		t.Errorf("the message was answered %v", answer)
	}
	api.send("CALLBACK", messagesTopic, map[string]any{"msgId": "m2", "msgtype": "audio", "conversationId": "cidDM", "conversationType": "1",
		"senderStaffId": "staff1", "senderNick": "Ada", "content": map[string]any{"downloadCode": "CODE", "duration": 3000, "recognition": "call me"}})
	voice := heard.Next(t)
	if voice.Chat.Kind != gateway.Direct || !voice.Mentioned || voice.Text != "call me" || len(voice.Files) != 1 || voice.Files[0].Kind != gateway.Voice ||
		voice.Files[0].Seconds != 3 {
		t.Fatalf("the voice message came as %+v", voice)
	}
	<-api.answers
	body, err := r.Fetch(context.Background(), voice.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(body); string(data) != "amr bytes" {
		t.Errorf("the voice message's bytes came as %q", data)
	}

	// Choices go out as links that write their label into the chat, and the label coming back is the tap of the choice
	ctx := context.Background()
	asked, err := r.Send(ctx, voice.Chat, gateway.Outgoing{Text: "# Run it?\n\nIt deletes files.", Buttons: [][]gateway.Button{{{Label: "Allow once", Data: "ap:1:once"},
		{Label: "Docs", URL: "https://example.com"}}}})
	if err != nil || !strings.HasPrefix(asked.ID(), toPerson) {
		t.Fatalf("Send = %v, %v", asked, err)
	}
	api.send("CALLBACK", messagesTopic, map[string]any{"msgId": "m3", "msgtype": "text", "conversationId": "cidDM", "conversationType": "1",
		"senderStaffId": "staff1", "senderNick": "Ada", "text": map[string]string{"content": "Allow once"}})
	if press := heard.Next(t); press.Press == nil || press.Press.Data != "ap:1:once" || press.Press.Message != asked.ID() {
		t.Errorf("the tapped choice came as %+v, %+v", press, press.Press)
	}
	api.send("CALLBACK", messagesTopic, map[string]any{"msgId": "m4", "msgtype": "text", "conversationId": "cidDM", "conversationType": "1",
		"senderStaffId": "staff1", "senderNick": "Ada", "text": map[string]string{"content": "Allow once"}})
	if again := heard.Next(t); again.Press != nil || again.Text != "Allow once" {
		t.Errorf("the label of a choice already tapped came as %+v", again)
	}
	if _, err := r.Send(ctx, got.Chat, gateway.Outgoing{Text: "hello all"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Send(ctx, gateway.Chat{ID: "nobody"}, gateway.Outgoing{Text: "hi"}); err == nil {
		t.Error("a message for a staff id DingTalk does not know was sent")
	} else if _, ok := err.(*gateway.Refusal); !ok {
		t.Errorf("a message for a staff id DingTalk does not know gave %v, want a refusal for good", err)
	}
	folder := t.TempDir()
	picture, report := filepath.Join(folder, "chart.png"), filepath.Join(folder, "report.pdf")
	os.WriteFile(picture, []byte("png"), 0o600)
	os.WriteFile(report, []byte("%PDF"), 0o600)
	if _, err := r.Send(ctx, got.Chat, gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Image, Name: "chart.png", Path: picture},
		{Kind: gateway.Document, Name: "report.pdf", Path: report}}}); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(ctx, voice.Chat, asked.ID()); err != nil {
		t.Fatal(err)
	}
	if err := r.React(ctx, got.Chat, "m1", "👀"); err != nil {
		t.Fatal(err)
	}
	if _, edits := conn.(gateway.Editor); edits {
		t.Error("a robot without a card template says it can change its messages")
	}

	direct := api.made("/oToMessages/batchSend")
	var param map[string]string
	json.Unmarshal([]byte(direct[0].body["msgParam"].(string)), &param)
	if direct[0].body["msgKey"] != "sampleMarkdown" || direct[0].body["userIds"].([]any)[0] != "staff1" || param["title"] != "Run it?" ||
		!strings.Contains(param["text"], "[Allow once](dtmd://dingtalkclient/sendMessage?content=Allow%20once) | [Docs](https://example.com)") {
		t.Errorf("the question went as %v with %v", direct[0].body, param)
	}
	group := api.made("/groupMessages/send")
	if len(group) != 3 || group[0].body["openConversationId"] != "cidGROUP" || group[1].body["msgKey"] != "sampleImageMsg" ||
		group[1].body["msgParam"] != `{"photoURL":"@media"}` || group[2].body["msgKey"] != "sampleFile" ||
		group[2].body["msgParam"] != `{"fileName":"report.pdf","fileType":"pdf","mediaId":"@media"}` {
		t.Errorf("the group's messages went as %+v", group)
	}
	api.mu.Lock()
	uploads := api.uploads
	api.mu.Unlock()
	if len(uploads) != 2 || !strings.HasPrefix(uploads[0], "image TOKEN ") || !strings.HasPrefix(uploads[1], "file TOKEN ") {
		t.Errorf("the uploads went as %q", uploads)
	}
	if recalled := api.made("/otoMessages/batchRecall"); len(recalled) != 1 ||
		recalled[0].body["processQueryKeys"].([]any)[0] != strings.TrimPrefix(asked.ID(), toPerson) {
		t.Errorf("the message was taken back as %+v", recalled)
	}
	if marks := api.made("/emotion/reply"); len(marks) != 1 || marks[0].body["openMsgId"] != "m1" || marks[0].body["emotionName"] != "👀" {
		t.Errorf("the mark was set as %+v", marks)
	}
	if kept, err := os.ReadFile(r.chatsPath()); err != nil || !strings.Contains(string(kept), `"staff": "staff1"`) {
		t.Errorf("the chats are kept as %s, %v", kept, err)
	}
	// DingTalk asking for the socket to be opened again gets a new one
	api.send("SYSTEM", "disconnect", map[string]string{})
	<-api.answers
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		api.mu.Lock()
		opened := api.sockets
		api.mu.Unlock()
		if opened >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no new socket was opened after DingTalk asked for one")
		}
	}
	api.send("CALLBACK", messagesTopic, map[string]any{"msgId": "m5", "msgtype": "text", "conversationId": "cidDM", "conversationType": "1",
		"senderStaffId": "staff1", "text": map[string]string{"content": "still there?"}})
	if after := heard.Next(t); after.ID != "m5" {
		t.Errorf("after the socket was opened again came %+v", after)
	}
}

func TestDingTalkCards(t *testing.T) {
	api, conn, _ := connected(t, map[string]any{dingconfig.CardTemplate: "TEMPLATE"})
	editor, ok := conn.(gateway.Editor)
	if !ok {
		t.Fatal("a robot with a card template can't change its messages")
	}
	ctx := context.Background()
	// A message that is whole when it is posted is no card
	if whole, err := conn.Send(ctx, gateway.Chat{ID: "cidGROUP", Kind: gateway.Group}, gateway.Outgoing{Text: "All done."}); err != nil ||
		!strings.HasPrefix(whole.ID(), toGroup) {
		t.Errorf("a message that is whole = %v, %v", whole, err)
	}
	sent, err := conn.Send(ctx, gateway.Chat{ID: "cidGROUP", Kind: gateway.Group}, gateway.Outgoing{Text: "Thinking", Growing: true})
	if err != nil || !strings.HasPrefix(sent.ID(), asCard) {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	if err := editor.Edit(ctx, gateway.Chat{ID: "cidGROUP"}, sent.ID(), gateway.Outgoing{Text: "Thinking about it"}); err != nil {
		t.Fatal(err)
	}
	created, delivered, written := api.made("/v1.0/card/instances"), api.made("/card/instances/deliver"), api.made("/card/streaming")
	if len(created) != 1 || created[0].body["cardTemplateId"] != "TEMPLATE" || len(delivered) != 1 ||
		delivered[0].body["openSpaceId"] != "dtv1.card//IM_GROUP.cidGROUP" {
		t.Errorf("the card was made as %+v and put as %+v", created, delivered)
	}
	if len(written) != 2 || written[1].body["content"] != "Thinking about it" || written[1].body["isFinalize"] != false || written[1].body["isFull"] != true {
		t.Errorf("the card was written on as %+v", written)
	}
	// A card whose reply took its last form is closed, and changed as a whole from then on
	if err := conn.(gateway.Settler).Settle(ctx, gateway.Chat{ID: "cidGROUP"}, sent.ID()); err != nil {
		t.Fatal(err)
	}
	if written = api.made("/card/streaming"); len(written) != 3 || written[2].body["isFinalize"] != true || written[2].body["content"] != "Thinking about it" {
		t.Errorf("the card was closed as %+v", written)
	}
	if err := editor.Edit(ctx, gateway.Chat{ID: "cidGROUP"}, sent.ID(), gateway.Outgoing{Text: "Done."}); err != nil {
		t.Fatal(err)
	}
	var whole []call
	for _, one := range api.made("/v1.0/card/instances") {
		if one.method == http.MethodPut {
			whole = append(whole, one)
		}
	}
	if len(whole) != 1 || !strings.Contains(mustJSON(whole[0].body), `"content":"Done."`) {
		t.Errorf("the closed card was changed as %+v", whole)
	}
	if err := editor.Edit(ctx, gateway.Chat{ID: "cidGROUP"}, toGroup+"key", gateway.Outgoing{Text: "x"}); err == nil {
		t.Error("a message that is no card was changed")
	}
	// A message with choices is no card, as a card of the template has none
	if asked, err := conn.Send(ctx, gateway.Chat{ID: "cidGROUP", Kind: gateway.Group}, gateway.Outgoing{Text: "Pick", Buttons: [][]gateway.Button{{{Label: "Yes", Data: "y"}}}}); err != nil ||
		!strings.HasPrefix(asked.ID(), toGroup) {
		t.Errorf("a message with choices = %v, %v", asked, err)
	}
}

func mustJSON(value any) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func TestDingTalkSecretRefused(t *testing.T) {
	api := &fake{}
	server := httptest.NewServer(api)
	defer server.Close()
	cfg := gatewaytest.Config(t, dingconfig.Register, map[string]any{dingconfig.ClientID: "APP", dingconfig.ClientSecret: "WRONG", dingconfig.APIURL: server.URL})
	platform := gatewaytest.Platform(t, Register)
	link, _ := gatewaytest.Link(t, cfg, platform)
	if _, err := platform.Connect(context.Background(), link); err == nil || !strings.Contains(err.Error(), "the secret is wrong") {
		t.Errorf("a secret DingTalk does not take gave %v", err)
	}
}
