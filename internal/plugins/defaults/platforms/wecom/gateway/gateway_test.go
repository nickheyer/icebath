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

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	wecomconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/wecom/config"
)

// named finds the registered WeCom gateway platform matching name.
func named(t *testing.T, name string) gateway.Platform {
	t.Helper()
	for _, platform := range gatewaytest.Platforms(t, Register) {
		if platform.Name == name {
			return platform
		}
	}
	t.Fatalf("no platform registered as %s", name)
	return gateway.Platform{}
}

// socket is a test WeCom WebSocket server that handles auth, media uploads, and frame recording.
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
	// Incoming files are AES-encrypted at the media URL with the key carried in the message.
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
		t.Errorf("group message = %+v, reply = %+v", got, got.Reply)
	}
	if len(got.Files) != 1 || got.Files[0].Kind != gateway.Image {
		t.Fatalf("message files = %+v", got.Files)
	}
	body, err := b.Fetch(context.Background(), got.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(body); string(data) != "png bytes" {
		t.Errorf("fetched image = %q, want %q", data, "png bytes")
	}

	// Streaming replies update the active stream on REQ1 until Settle closes it.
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
		t.Error("Edit on settled stream succeeded unexpectedly")
	}
	// Each incoming request allows only one stream; subsequent replies and proactive messages send as complete markdown.
	second, err := b.Send(ctx, got.Chat, gateway.Outgoing{Text: "More", Reply: "m1", Growing: true})
	if err != nil || strings.HasPrefix(second.ID(), growing) {
		t.Errorf("second stream on same req_id = %v, %v", second, err)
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
		t.Fatalf("respond frames = %d, want 4: %v", len(replies), replies)
	}
	first, last := replies[0]["stream"].(map[string]any), replies[2]["stream"].(map[string]any)
	if replies[0]["req_id"] != "REQ1" || first["content"] != "Look" || first["finish"] != false || last["content"] != "Looking at it" ||
		last["finish"] != true || first["id"] != last["id"] {
		t.Errorf("streaming frames = %v", replies[:3])
	}
	if replies[3]["msgtype"] != "markdown" || replies[3]["markdown"].(map[string]any)["content"] != "More" {
		t.Errorf("non-streaming fallback frame = %v", replies[3])
	}
	pushed := api.sent(push)
	if len(pushed) != 2 || pushed[0]["chatid"] != "bob" || pushed[1]["msgtype"] != "image" || pushed[1]["image"].(map[string]any)["media_id"] != "MEDIA" {
		t.Errorf("pushed frames = %v", pushed)
	}
	if begun, pieces := api.sent("aibot_upload_media_init"), api.sent("aibot_upload_media_chunk"); len(begun) != 1 || begun[0]["total_chunks"] != float64(2) ||
		len(pieces) != 2 || pieces[1]["chunk_index"] != float64(1) {
		t.Errorf("chunked upload = %v (%d chunks)", begun, len(pieces))
	}

	// Expired stream codes (846608) return *gateway.Refusal so the host reposts the full reply.
	api.frames <- map[string]any{"cmd": callback, "headers": map[string]string{"req_id": "REQ2"}, "body": map[string]any{"msgid": "m2",
		"from": map[string]string{"userid": "ada"}, "chattype": "single", "msgtype": "voice", "voice": map[string]string{"content": "call me"}}}
	voice := heard.Next(t)
	if voice.Chat.ID != "ada" || voice.Chat.Kind != gateway.Direct || voice.Text != "call me" {
		t.Errorf("voice message = %+v", voice)
	}
	late, err := b.Send(ctx, voice.Chat, gateway.Outgoing{Text: "On it", Reply: "m2", Growing: true})
	if err != nil {
		t.Fatal(err)
	}
	api.mu.Lock()
	api.refuse["On it, calling"] = 846608
	api.mu.Unlock()
	if err := b.Edit(ctx, voice.Chat, late.ID(), gateway.Outgoing{Text: "On it, calling"}); err == nil {
		t.Error("Edit on expired stream succeeded unexpectedly")
	} else if _, ok := err.(*gateway.Refusal); !ok {
		t.Errorf("expired stream error = %v, want *gateway.Refusal", err)
	}

	// disconnected_event terminates the connection so another client does not trigger a reconnect loop.
	api.frames <- map[string]any{"cmd": happened, "headers": map[string]string{"req_id": "E1"}, "body": map[string]string{"event_type": "disconnected_event"}}
	select {
	case err := <-heard.Lost:
		if !strings.Contains(err.Error(), "Another client") {
			t.Errorf("Lost error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("connection did not close after disconnected_event")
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
		t.Errorf("Connect with wrong secret = %v", err)
	}
}

// office is a test WeCom REST API server for callback app tests.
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
		t.Fatal("expected configured WeCom callback app to be ready")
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
	// Verify WeCom's GET echostr callback validation challenge.
	word := own.close([]byte("echo-me"))
	check, err := http.Get("http://" + a.address + "/wecom/callback?" + url.Values{"timestamp": {"1"}, "nonce": {"n"}, "echostr": {word},
		"msg_signature": {own.signature("1", "n", word)}}.Encode())
	if err != nil {
		t.Fatal(err)
	}
	if back, _ := io.ReadAll(check.Body); string(back) != "echo-me" {
		t.Errorf("echostr challenge = %q, want %q", back, "echo-me")
	}
	text := "<xml><ToUserName>CORP</ToUserName><FromUserName>ada</FromUserName><CreateTime>1700000000</CreateTime><MsgType>text</MsgType>" +
		"<Content><![CDATA[ hello there ]]></Content><MsgId>m1</MsgId><AgentID>1000002</AgentID></xml>"
	other, _ := newSeal("OTHER", encodingKey, "CORP")
	if status := post(other, text); status != http.StatusForbidden {
		t.Errorf("wrong token status = %d, want 403", status)
	}
	elsewhere, _ := newSeal("WORD", encodingKey, "ELSEWHERE")
	if status := post(elsewhere, text); status != http.StatusForbidden {
		t.Errorf("wrong corp ID status = %d, want 403", status)
	}
	if status := post(own, text); status != http.StatusOK {
		t.Fatalf("valid callback status = %d, want 200", status)
	}
	got := heard.Next(t)
	if got.ID != "m1" || got.Chat.ID != "ada" || got.Chat.Kind != gateway.Direct || got.Text != "hello there" || got.From.ID != "ada" {
		t.Errorf("received message = %+v", got)
	}
	post(own, "<xml><FromUserName>ada</FromUserName><CreateTime>1700000001</CreateTime><MsgType>image</MsgType><MediaId>MID</MediaId><MsgId>m2</MsgId></xml>")
	picture := heard.Next(t)
	if len(picture.Files) != 1 || picture.Files[0].Kind != gateway.Image {
		t.Fatalf("image files = %+v", picture)
	}
	body, err := a.Fetch(context.Background(), picture.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(body); string(data) != "jpeg bytes" {
		t.Errorf("fetched image = %q, want %q", data, "jpeg bytes")
	}

	// Verify template card buttons, press events, and card acknowledgement updates.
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
		t.Fatalf("card press = %+v, %+v", press, press.Press)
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
		t.Error("unknown user send succeeded unexpectedly")
	}

	api.mu.Lock()
	if api.sent[0]["msgtype"] != "text" || api.sent[0]["touser"] != "ada" || api.sent[0]["agentid"] != float64(1000002) ||
		api.sent[0]["text"].(map[string]any)["content"] != "Run it?" {
		t.Errorf("text payload = %v", api.sent[0])
	}
	card := api.sent[1]["template_card"].(map[string]any)
	if card["card_type"] != "button_interaction" || card["task_id"] != sent.IDs[1] || len(card["button_list"].([]any)) != 1 ||
		card["button_list"].([]any)[0].(map[string]any)["key"] != "ap:1:once" {
		t.Errorf("template_card payload = %v", card)
	}
	if api.sent[2]["text"].(map[string]any)["content"] != "Docs: https://example.com" {
		t.Errorf("URL button link payload = %v", api.sent[2])
	}
	if len(api.updated) != 1 || api.updated[0]["response_code"] != "CODE" || api.updated[0]["button"].(map[string]any)["replace_name"] != "Allowed once by ada." {
		t.Errorf("update_template_card calls = %v", api.updated)
	}
	if len(api.uploads) != 1 || api.uploads[0] != "file" || api.sent[3]["file"].(map[string]any)["media_id"] != "MEDIA" {
		t.Errorf("file send payload = %v, uploads = %v", api.sent[3], api.uploads)
	}
	api.mu.Unlock()

	values[wecomconfig.CorpSecret] = "WRONG"
	link, _ = gatewaytest.Link(t, gatewaytest.Config(t, wecomconfig.Register, values), platform)
	if _, err := platform.Connect(context.Background(), link); err == nil || !strings.Contains(err.Error(), "invalid credential") {
		t.Errorf("Connect with wrong corp secret = %v", err)
	}
}

func TestWeComHeldAcrossReconnect(t *testing.T) {
	api := &socket{frames: make(chan map[string]any, 8), refuse: map[string]int{}}
	server := httptest.NewServer(api)
	defer server.Close()
	address := "ws" + strings.TrimPrefix(server.URL, "http")
	cfg := gatewaytest.Config(t, wecomconfig.Register, map[string]any{
		wecomconfig.BotID:     "BOT",
		wecomconfig.Secret:    "SECRET",
		wecomconfig.SocketURL: address,
		wecomconfig.TextWait:  time.Second,
	})
	platform := named(t, wecomconfig.Name)

	heard1 := make(chan gateway.Message, 8)
	ctx1, cancel1 := context.WithCancel(context.Background())
	link1 := gateway.Detached(ctx1, cfg, platform, func(m gateway.Message) { heard1 <- m }, func(error) {}, func(string) {})
	conn1, err := platform.Connect(context.Background(), link1)
	if err != nil {
		cancel1()
		t.Fatal(err)
	}
	b1 := conn1.(*bot)
	api.frames <- map[string]any{"cmd": callback, "headers": map[string]string{"req_id": "REQ-HELD"}, "body": map[string]any{
		"msgid": "m-held", "chattype": "single", "from": map[string]string{"userid": "ada"},
		"msgtype": "text", "text": map[string]string{"content": "buffered fragment"},
	}}
	for deadline := time.Now().Add(5 * time.Second); !b1.Holding(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			cancel1()
			conn1.Close()
			t.Fatal("WeCom adapter did not buffer fragment")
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
	if got.ID != "m-held" || got.Text != "buffered fragment" || got.Chat.ID != "ada" {
		t.Fatalf("redispatched message = %+v", got)
	}
	select {
	case dup := <-heard2.Messages:
		t.Fatalf("fragment received more than once: %+v", dup)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestWeComCloseWithLiveContextPersistsHeldMessages verifies that a connection closed while its link lives on, as after a lost
// socket, keeps the fragments it still buffers for the connection after it instead of handing them to a link that cannot answer.
func TestWeComCloseWithLiveContextPersistsHeldMessages(t *testing.T) {
	api := &socket{frames: make(chan map[string]any, 8), refuse: map[string]int{}}
	server := httptest.NewServer(api)
	defer server.Close()
	address := "ws" + strings.TrimPrefix(server.URL, "http")
	cfg := gatewaytest.Config(t, wecomconfig.Register, map[string]any{
		wecomconfig.BotID:     "BOT",
		wecomconfig.Secret:    "SECRET",
		wecomconfig.SocketURL: address,
		wecomconfig.TextWait:  time.Second,
	})
	platform := named(t, wecomconfig.Name)

	// The link's context stays live, as it does when the gateway closes a connection it lost.
	heard1 := make(chan gateway.Message, 8)
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	link1 := gateway.Detached(ctx1, cfg, platform, func(m gateway.Message) { heard1 <- m }, func(error) {}, func(string) {})
	conn1, err := platform.Connect(context.Background(), link1)
	if err != nil {
		t.Fatal(err)
	}
	b1 := conn1.(*bot)
	api.frames <- map[string]any{"cmd": callback, "headers": map[string]string{"req_id": "REQ-LOST"}, "body": map[string]any{
		"msgid": "m-lost", "chattype": "single", "from": map[string]string{"userid": "ada"},
		"msgtype": "text", "text": map[string]string{"content": "saved on disconnect"},
	}}
	for deadline := time.Now().Add(5 * time.Second); !b1.Holding(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			conn1.Close()
			t.Fatal("WeCom adapter did not buffer fragment")
		}
	}
	if err := conn1.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-heard1:
		t.Fatalf("closing link unexpectedly delivered %+v instead of holding", m)
	default:
	}

	link2, heard2 := gatewaytest.Link(t, cfg, platform)
	conn2, err := platform.Connect(context.Background(), link2)
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	got := heard2.Next(t)
	if got.ID != "m-lost" || got.Text != "saved on disconnect" {
		t.Fatalf("redispatched message after live-context Close = %+v", got)
	}
}
