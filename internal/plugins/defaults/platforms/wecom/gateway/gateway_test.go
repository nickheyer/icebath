package gateway

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	wecomconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/wecom/config"
)

// The one of the two apps of WeCom that goes by the name
func named(t *testing.T, name string) gateway.Platform {
	t.Helper()
	for _, platform := range gatewaytest.Platforms(t, Register) {
		if platform.Name == name {
			return platform
		}
	}
	t.Fatalf("no chat app is registered as %s", name)
	return gateway.Platform{}
}

// A WeCom of the test's own for the bot: it takes the sign-in, sends what the test queues, answers every request and keeps them
type socket struct {
	mu      sync.Mutex
	frames  chan map[string]any
	got     []frame
	refuse  map[string]int
	sockets int
	sealed  []byte
}

func (s *socket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/file" {
		w.Write(s.sealed)
		return
	}
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	closed := make(chan struct{})
	defer close(closed)
	var writing sync.Mutex
	go func() {
		for {
			select {
			case <-closed:
				return
			case out := <-s.frames:
				writing.Lock()
				conn.WriteJSON(out)
				writing.Unlock()
			}
		}
	}()
	for {
		var f frame
		if conn.ReadJSON(&f) != nil {
			return
		}
		answer := map[string]any{"headers": map[string]string{"req_id": f.Headers.Request}, "errcode": 0, "errmsg": "ok"}
		var body map[string]any
		json.Unmarshal(f.Body, &body)
		s.mu.Lock()
		if f.Command == subscribe {
			s.sockets++
			if body["secret"] != "SECRET" {
				answer["errcode"], answer["errmsg"] = 40001, "invalid secret"
			}
		} else if f.Command != ping {
			s.got = append(s.got, f)
		}
		if stream, ok := body["stream"].(map[string]any); ok {
			if code := s.refuse[stream["content"].(string)]; code != 0 {
				answer["errcode"], answer["errmsg"] = code, "stream expired"
			}
		}
		switch f.Command {
		case "aibot_upload_media_init":
			answer["body"] = map[string]string{"upload_id": "UP"}
		case "aibot_upload_media_finish":
			answer["body"] = map[string]string{"media_id": "MEDIA", "type": "image"}
		}
		s.mu.Unlock()
		writing.Lock()
		conn.WriteJSON(answer)
		writing.Unlock()
	}
}

func (s *socket) sent(command string) []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []map[string]any
	for _, f := range s.got {
		if f.Command == command {
			var body map[string]any
			json.Unmarshal(f.Body, &body)
			body["req_id"] = f.Headers.Request
			out = append(out, body)
		}
	}
	return out
}

func TestWeComBot(t *testing.T) {
	api := &socket{frames: make(chan map[string]any, 8), refuse: map[string]int{}}
	server := httptest.NewServer(api)
	defer server.Close()
	address := "ws" + strings.TrimPrefix(server.URL, "http")
	// A file a person sends is kept encrypted at an address, with its key in the message
	key := bytes.Repeat([]byte{9}, 32)
	plain := append([]byte("png bytes"), bytes.Repeat([]byte{23}, 23)...)
	block, _ := aes.NewCipher(key)
	api.sealed = make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, key[:16]).CryptBlocks(api.sealed, plain)

	cfg := gatewaytest.Config(t, wecomconfig.Register, map[string]any{wecomconfig.BotID: "BOT", wecomconfig.Secret: "SECRET", wecomconfig.SocketURL: address})
	platform := named(t, wecomconfig.Name)
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	b := conn.(*bot)
	api.frames <- map[string]any{"cmd": callback, "headers": map[string]string{"req_id": "REQ1"}, "body": map[string]any{"msgid": "m1", "chatid": "GROUP",
		"chattype": "group", "from": map[string]string{"userid": "ada"}, "msgtype": "mixed", "mixed": map[string]any{"msg_item": []map[string]any{
			{"msgtype": "text", "text": map[string]string{"content": "@Ice look at this"}},
			{"msgtype": "image", "image": map[string]string{"url": server.URL + "/file", "aeskey": url.QueryEscape(base64.StdEncoding.EncodeToString(key))}}}},
		"quote": map[string]any{"msgtype": "text", "text": map[string]string{"content": "the plan"}}}}
	got := heard.Next(t)
	if got.ID != "m1" || got.Chat.ID != "GROUP" || got.Chat.Kind != gateway.Group || got.Text != "look at this" || !got.Mentioned ||
		got.From.ID != "ada" || got.Reply == nil || got.Reply.Text != "the plan" {
		t.Errorf("the group's message came as %+v with reply %+v", got, got.Reply)
	}
	if len(got.Files) != 1 || got.Files[0].Kind != gateway.Image {
		t.Fatalf("the message's picture came as %+v", got.Files)
	}
	body, err := b.Fetch(context.Background(), got.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(body); string(data) != "png bytes" {
		t.Errorf("the picture's bytes came as %q", data)
	}

	// A reply that is still being written grows in the answer to the person's message, which is closed once the reply is whole
	ctx := context.Background()
	sent, err := b.Send(ctx, got.Chat, gateway.Outgoing{Text: "Look", Reply: "m1", Growing: true})
	if err != nil || !strings.HasPrefix(sent.ID(), growing+"REQ1|") {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	if err := b.Edit(ctx, got.Chat, sent.ID(), gateway.Outgoing{Text: "Looking at it"}); err != nil {
		t.Fatal(err)
	}
	if err := b.Settle(ctx, got.Chat, sent.ID()); err != nil {
		t.Fatal(err)
	}
	if err := b.Edit(ctx, got.Chat, sent.ID(), gateway.Outgoing{Text: "too late"}); err == nil {
		t.Error("a reply that was closed was changed")
	}
	// The message of a person takes one reply that grows, so the next is posted whole; and so is one that is whole from the start
	second, err := b.Send(ctx, got.Chat, gateway.Outgoing{Text: "More", Reply: "m1", Growing: true})
	if err != nil || strings.HasPrefix(second.ID(), growing) {
		t.Errorf("a second growing reply to one message = %v, %v", second, err)
	}
	if _, err := b.Send(ctx, gateway.Chat{ID: "bob", Kind: gateway.Direct}, gateway.Outgoing{Text: "hello bob"}); err != nil {
		t.Fatal(err)
	}
	picture := filepath.Join(t.TempDir(), "chart.png")
	os.WriteFile(picture, bytes.Repeat([]byte("x"), pieceSize+10), 0o600)
	if _, err := b.Send(ctx, got.Chat, gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Image, Name: "chart.png", Path: picture}}}); err != nil {
		t.Fatal(err)
	}

	replies := api.sent(respond)
	if len(replies) != 4 {
		t.Fatalf("%d answers went out, want the three of the growing reply and the one posted whole: %v", len(replies), replies)
	}
	first, last := replies[0]["stream"].(map[string]any), replies[2]["stream"].(map[string]any)
	if replies[0]["req_id"] != "REQ1" || first["content"] != "Look" || first["finish"] != false || last["content"] != "Looking at it" ||
		last["finish"] != true || first["id"] != last["id"] {
		t.Errorf("the growing reply went as %v", replies[:3])
	}
	if replies[3]["msgtype"] != "markdown" || replies[3]["markdown"].(map[string]any)["content"] != "More" {
		t.Errorf("the reply posted whole went as %v", replies[3])
	}
	pushed := api.sent(push)
	if len(pushed) != 2 || pushed[0]["chatid"] != "bob" || pushed[1]["msgtype"] != "image" || pushed[1]["image"].(map[string]any)["media_id"] != "MEDIA" {
		t.Errorf("what the bot sent of its own accord went as %v", pushed)
	}
	if begun, pieces := api.sent("aibot_upload_media_init"), api.sent("aibot_upload_media_chunk"); len(begun) != 1 || begun[0]["total_chunks"] != float64(2) ||
		len(pieces) != 2 || pieces[1]["chunk_index"] != float64(1) {
		t.Errorf("the upload went as %v in %d pieces", begun, len(pieces))
	}

	// A reply WeCom closed by itself is posted anew by the host, which the refusal tells it to
	api.frames <- map[string]any{"cmd": callback, "headers": map[string]string{"req_id": "REQ2"}, "body": map[string]any{"msgid": "m2",
		"from": map[string]string{"userid": "ada"}, "chattype": "single", "msgtype": "voice", "voice": map[string]string{"content": "call me"}}}
	voice := heard.Next(t)
	if voice.Chat.ID != "ada" || voice.Chat.Kind != gateway.Direct || voice.Text != "call me" {
		t.Errorf("the voice message came as %+v", voice)
	}
	late, err := b.Send(ctx, voice.Chat, gateway.Outgoing{Text: "On it", Reply: "m2", Growing: true})
	if err != nil {
		t.Fatal(err)
	}
	api.mu.Lock()
	api.refuse["On it, calling"] = 846608
	api.mu.Unlock()
	if err := b.Edit(ctx, voice.Chat, late.ID(), gateway.Outgoing{Text: "On it, calling"}); err == nil {
		t.Error("a reply WeCom closed was changed")
	} else if _, ok := err.(*gateway.Refusal); !ok {
		t.Errorf("a reply WeCom closed gave %v, want a refusal for good", err)
	}

	// WeCom dropping the socket for another program's ends the connection, as two would drop each other for ever
	api.frames <- map[string]any{"cmd": happened, "headers": map[string]string{"req_id": "E1"}, "body": map[string]string{"event_type": "disconnected_event"}}
	select {
	case err := <-heard.Lost:
		if !strings.Contains(err.Error(), "Another program") {
			t.Errorf("the dropped socket was told as %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the connection went on after WeCom dropped its socket for another program's")
	}
}

func TestWeComBotSecretRefused(t *testing.T) {
	api := &socket{frames: make(chan map[string]any, 1), refuse: map[string]int{}}
	server := httptest.NewServer(api)
	defer server.Close()
	cfg := gatewaytest.Config(t, wecomconfig.Register, map[string]any{wecomconfig.BotID: "BOT", wecomconfig.Secret: "WRONG",
		wecomconfig.SocketURL: "ws" + strings.TrimPrefix(server.URL, "http")})
	platform := named(t, wecomconfig.Name)
	link, _ := gatewaytest.Link(t, cfg, platform)
	if _, err := platform.Connect(context.Background(), link); err == nil || !strings.Contains(err.Error(), "invalid secret") {
		t.Errorf("a secret WeCom does not take gave %v", err)
	}
}

// A WeCom of the test's own for the organisation's app
type office struct {
	mu      sync.Mutex
	sent    []map[string]any
	updated []map[string]any
	uploads []string
}

func (o *office) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	json.Unmarshal(raw, &body)
	w.Header().Set("Content-Type", "application/json")
	o.mu.Lock()
	defer o.mu.Unlock()
	switch {
	case r.URL.Path == "/cgi-bin/gettoken":
		if r.URL.Query().Get("corpsecret") != "SECRET" {
			io.WriteString(w, `{"errcode":40001,"errmsg":"invalid credential"}`)
			return
		}
		io.WriteString(w, `{"errcode":0,"access_token":"TOKEN","expires_in":7200}`)
	case r.URL.Query().Get("access_token") != "TOKEN":
		io.WriteString(w, `{"errcode":40014,"errmsg":"invalid access_token"}`)
	case r.URL.Path == "/cgi-bin/message/send":
		o.sent = append(o.sent, body)
		if body["touser"] == "nobody" {
			io.WriteString(w, `{"errcode":0,"invaliduser":"nobody"}`)
			return
		}
		io.WriteString(w, `{"errcode":0,"msgid":"out`+string(rune('0'+len(o.sent)))+`"}`)
	case r.URL.Path == "/cgi-bin/message/update_template_card":
		o.updated = append(o.updated, body)
		io.WriteString(w, `{"errcode":0}`)
	case r.URL.Path == "/cgi-bin/media/upload":
		o.uploads = append(o.uploads, r.URL.Query().Get("type"))
		io.WriteString(w, `{"errcode":0,"media_id":"MEDIA"}`)
	case r.URL.Path == "/cgi-bin/media/get":
		w.Header().Set("Content-Type", "image/jpeg")
		io.WriteString(w, "jpeg bytes")
	}
}

func TestWeComApp(t *testing.T) {
	api := &office{}
	server := httptest.NewServer(api)
	defer server.Close()
	encodingKey := strings.TrimRight(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{5}, 32)), "=")
	values := map[string]any{wecomconfig.CorpID: "CORP", wecomconfig.CorpSecret: "SECRET", wecomconfig.AgentID: "1000002", wecomconfig.Token: "WORD",
		wecomconfig.AESKey: encodingKey, wecomconfig.Listen: "127.0.0.1:0", wecomconfig.APIURL: server.URL}
	cfg := gatewaytest.Config(t, wecomconfig.Register, values)
	platform := named(t, wecomconfig.CallbackName)
	if !platform.Ready(cfg) {
		t.Fatal("a profile with an app and what its posts are sealed with is not ready")
	}
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	a := conn.(*app)
	own, _ := newSeal("WORD", encodingKey, "CORP")
	post := func(sealed *seal, message string) int {
		encrypted := sealed.close([]byte(message))
		query := url.Values{"timestamp": {"1700000000"}, "nonce": {"n"}, "msg_signature": {sealed.signature("1700000000", "n", encrypted)}}
		response, err := http.Post("http://"+a.address+"/wecom/callback?"+query.Encode(), "text/xml",
			strings.NewReader("<xml><ToUserName>CORP</ToUserName><Encrypt><![CDATA["+encrypted+"]]></Encrypt></xml>"))
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	// WeCom checks the address by asking for a word back that only the app can decrypt
	word := own.close([]byte("echo-me"))
	check, err := http.Get("http://" + a.address + "/wecom/callback?" + url.Values{"timestamp": {"1"}, "nonce": {"n"}, "echostr": {word},
		"msg_signature": {own.signature("1", "n", word)}}.Encode())
	if err != nil {
		t.Fatal(err)
	}
	if back, _ := io.ReadAll(check.Body); string(back) != "echo-me" {
		t.Errorf("WeCom's check of the address was answered %q", back)
	}
	text := "<xml><ToUserName>CORP</ToUserName><FromUserName>ada</FromUserName><CreateTime>1700000000</CreateTime><MsgType>text</MsgType>" +
		"<Content><![CDATA[ hello there ]]></Content><MsgId>m1</MsgId><AgentID>1000002</AgentID></xml>"
	other, _ := newSeal("OTHER", encodingKey, "CORP")
	if status := post(other, text); status != http.StatusForbidden {
		t.Errorf("a post signed with another token was answered %d", status)
	}
	elsewhere, _ := newSeal("WORD", encodingKey, "ELSEWHERE")
	if status := post(elsewhere, text); status != http.StatusForbidden {
		t.Errorf("a post meant for another organisation was answered %d", status)
	}
	if status := post(own, text); status != http.StatusOK {
		t.Fatalf("a post of WeCom's was answered %d", status)
	}
	got := heard.Next(t)
	if got.ID != "m1" || got.Chat.ID != "ada" || got.Chat.Kind != gateway.Direct || got.Text != "hello there" || got.From.ID != "ada" {
		t.Errorf("the message came as %+v", got)
	}
	post(own, "<xml><FromUserName>ada</FromUserName><CreateTime>1700000001</CreateTime><MsgType>image</MsgType><MediaId>MID</MediaId><MsgId>m2</MsgId></xml>")
	picture := heard.Next(t)
	if len(picture.Files) != 1 || picture.Files[0].Kind != gateway.Image {
		t.Fatalf("the picture came as %+v", picture)
	}
	body, err := a.Fetch(context.Background(), picture.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(body); string(data) != "jpeg bytes" {
		t.Errorf("the picture's bytes came as %q", data)
	}

	// Choices go out as a card of buttons, a tap comes back as a press, and what became of it is said on the card
	ctx := context.Background()
	sent, err := a.Send(ctx, got.Chat, gateway.Outgoing{Text: "Run it?", Buttons: [][]gateway.Button{{{Label: "Allow once", Data: "ap:1:once"},
		{Label: "Docs", URL: "https://example.com"}}}})
	if err != nil || len(sent.IDs) != 3 {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	post(own, "<xml><FromUserName>ada</FromUserName><CreateTime>1700000002</CreateTime><MsgType>event</MsgType><Event>template_card_event</Event>"+
		"<EventKey>ap:1:once</EventKey><TaskId>"+sent.IDs[1]+"</TaskId><ResponseCode>CODE</ResponseCode></xml>")
	press := heard.Next(t)
	if press.Press == nil || press.Press.Data != "ap:1:once" || press.Press.Message != sent.IDs[1] {
		t.Fatalf("the tapped choice came as %+v, %+v", press, press.Press)
	}
	if err := a.Acknowledge(ctx, *press.Press, ""); err != nil {
		t.Fatal(err)
	}
	if err := a.Acknowledge(ctx, *press.Press, "Allowed once by ada."); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "report.pdf")
	os.WriteFile(file, []byte("%PDF"), 0o600)
	if _, err := a.Send(ctx, got.Chat, gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Document, Name: "report.pdf", Path: file}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Send(ctx, gateway.Chat{ID: "nobody"}, gateway.Outgoing{Text: "hi"}); err == nil {
		t.Error("a message for a user id WeCom does not know was sent")
	}

	api.mu.Lock()
	if api.sent[0]["msgtype"] != "text" || api.sent[0]["touser"] != "ada" || api.sent[0]["agentid"] != float64(1000002) ||
		api.sent[0]["text"].(map[string]any)["content"] != "Run it?" {
		t.Errorf("the text went as %v", api.sent[0])
	}
	card := api.sent[1]["template_card"].(map[string]any)
	if card["card_type"] != "button_interaction" || card["task_id"] != sent.IDs[1] || len(card["button_list"].([]any)) != 1 ||
		card["button_list"].([]any)[0].(map[string]any)["key"] != "ap:1:once" {
		t.Errorf("the choices went as %v", card)
	}
	if api.sent[2]["text"].(map[string]any)["content"] != "Docs: https://example.com" {
		t.Errorf("the choice that opens an address went as %v", api.sent[2])
	}
	if len(api.updated) != 1 || api.updated[0]["response_code"] != "CODE" || api.updated[0]["button"].(map[string]any)["replace_name"] != "Allowed once by ada." {
		t.Errorf("the card was closed as %v", api.updated)
	}
	if len(api.uploads) != 1 || api.uploads[0] != "file" || api.sent[3]["file"].(map[string]any)["media_id"] != "MEDIA" {
		t.Errorf("the file went as %v after the uploads %v", api.sent[3], api.uploads)
	}
	api.mu.Unlock()

	values[wecomconfig.CorpSecret] = "WRONG"
	link, _ = gatewaytest.Link(t, gatewaytest.Config(t, wecomconfig.Register, values), platform)
	if _, err := platform.Connect(context.Background(), link); err == nil || !strings.Contains(err.Error(), "invalid credential") {
		t.Errorf("a secret WeCom does not take gave %v", err)
	}
}
