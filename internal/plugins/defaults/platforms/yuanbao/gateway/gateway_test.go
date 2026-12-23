package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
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
	yuanbaoconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/yuanbao/config"
)

// fake is a test Yuanbao HTTP and WebSocket server that handles auth, uploads, group queries, and pushed messages.
type fake struct {
	url string

	mu      sync.Mutex
	signed  []map[string]string
	bound   []fields
	sent    []sentFrame
	stored  []string
	pushes  chan []byte
	refuse  bool
	sockets int
}

type sentFrame struct {
	command string
	fields  fields
}

func (f *fake) frames(command string) []fields {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fields
	for _, one := range f.sent {
		if one.command == command {
			out = append(out, one.fields)
		}
	}
	return out
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/socket":
		f.socket(w, r)
	case r.URL.Path == "/api/v5/robotLogic/sign-token":
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.signed = append(f.signed, body)
		f.mu.Unlock()
		if body["signature"] != signature(body["nonce"], body["timestamp"], "APP", "SECRET") || r.Header.Get("X-Instance-Id") != instance {
			io.WriteString(w, `{"code":40001,"msg":"signature mismatch"}`)
			return
		}
		io.WriteString(w, `{"code":0,"data":{"token":"TOKEN","bot_id":"BOT","source":"bot","duration":3600}}`)
	case r.Header.Get("X-Token") != "" && (r.Header.Get("X-Token") != "TOKEN" || r.Header.Get("X-ID") != "BOT"):
		w.WriteHeader(http.StatusUnauthorized)
	case r.URL.Path == "/api/resource/v1/download":
		json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"url": f.url + "/files/" + r.URL.Query().Get("resourceId")}})
	case strings.HasPrefix(r.URL.Path, "/files/"):
		io.WriteString(w, "bytes of "+strings.TrimPrefix(r.URL.Path, "/files/"))
	case r.URL.Path == "/api/resource/genUploadInfo":
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"bucketName": "bucket", "region": "ap-test",
			"location": "bot/up load/" + body["fileName"], "encryptTmpSecretId": "AKID", "encryptTmpSecretKey": "SKEY", "encryptToken": "SESSION",
			"startTime": 1700000000, "expiredTime": time.Now().Unix() + 600, "resourceUrl": "https://cdn.example.com/" + body["fileName"]}})
	case strings.HasPrefix(r.URL.Path, "/cos/"):
		data, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.stored = append(f.stored, r.Method+" "+r.URL.EscapedPath()+" "+r.Header.Get("Content-Type")+" "+r.Header.Get("x-cos-security-token")+" "+
			r.Header.Get("Authorization")+" "+string(data[:min(len(data), 8)]))
		f.mu.Unlock()
	default:
		http.NotFound(w, r)
	}
}

func (f *fake) socket(w http.ResponseWriter, r *http.Request) {
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	f.mu.Lock()
	f.sockets++
	f.mu.Unlock()
	var writing sync.Mutex
	write := func(h head, data []byte) {
		writing.Lock()
		defer writing.Unlock()
		conn.WriteMessage(websocket.BinaryMessage, frame(h, data))
	}
	closed := make(chan struct{})
	defer close(closed)
	go func() {
		for {
			select {
			case <-closed:
				return
			case data := <-f.pushes:
				write(head{Type: asPush, Command: "inbound_message_push", ID: "push", Module: proxy, Ack: true}, data)
			}
		}
	}()
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		h, body, ok := unframe(data)
		if !ok {
			continue
		}
		asked, _ := parse(body)
		f.mu.Lock()
		f.sent = append(f.sent, sentFrame{command: h.Command, fields: asked})
		refuse := f.refuse
		f.mu.Unlock()
		if h.Type != asRequest {
			continue
		}
		switch h.Command {
		case cmdBind:
			f.mu.Lock()
			f.bound = append(f.bound, asked)
			f.mu.Unlock()
			write(head{Type: asResponse, Command: cmdBind, ID: h.ID}, message{}.text(3, "CONNECT"))
		case "get_group_member_list":
			write(head{Type: asResponse, Command: h.Command, ID: h.ID}, message{}.nested(3, message{}.text(1, "U-ADA").text(2, "Ada").number(3, 1)).
				nested(3, message{}.text(1, "U-BOB").text(2, "Robert").text(5, "Bob")))
		case "query_group_info":
			write(head{Type: asResponse, Command: h.Command, ID: h.ID}, message{}.nested(3, message{}.text(1, "The loft").text(2, "U-ADA").
				text(3, "Ada").number(4, 3)))
		case "send_c2c_message", "send_group_message":
			if refuse {
				write(head{Type: asResponse, Command: h.Command, ID: h.ID}, message{}.number(1, 20012).text(2, "the bot is muted"))
				continue
			}
			write(head{Type: asResponse, Command: h.Command, ID: h.ID}, nil)
		case "send_private_heartbeat", "send_group_heartbeat":
		default:
			write(head{Type: asResponse, Command: h.Command, ID: h.ID}, nil)
		}
	}
}

func served(t *testing.T) (*fake, map[string]any) {
	t.Helper()
	api := &fake{pushes: make(chan []byte, 16)}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	api.url = server.URL
	before := storeAddress
	storeAddress = func(bucket string) string { return server.URL + "/cos/" + bucket }
	t.Cleanup(func() { storeAddress = before })
	return api, map[string]any{yuanbaoconfig.AppID: "APP", yuanbaoconfig.AppSecret: "SECRET", yuanbaoconfig.APIDomain: server.URL,
		yuanbaoconfig.SocketURL: "ws" + strings.TrimPrefix(server.URL, "http") + "/socket"}
}

// told encodes a binary Yuanbao incoming message push frame for tests.
func told(command, from, nick, groupCode, groupName, id, custom, owner string, body ...element) []byte {
	out := message{}.text(1, command).text(2, from).text(4, nick).text(6, groupCode).text(7, groupName).text(12, id)
	for _, part := range body {
		out = out.nested(13, part.encode())
	}
	return out.text(14, custom).text(16, owner)
}

func custom(value map[string]any) element {
	data, _ := json.Marshal(value)
	return element{Type: customPart, Content: content{Data: string(data)}}
}

func TestYuanbao(t *testing.T) {
	api, values := served(t)
	cfg := gatewaytest.Config(t, yuanbaoconfig.Register, values)
	platform := gatewaytest.Platform(t, Register)
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	b := conn.(*bot)
	if who := b.Identity(); who.ID != "BOT" || !who.Bot {
		t.Errorf("Identity() = %+v", who)
	}
	api.mu.Lock()
	bind := api.bound[0]
	api.mu.Unlock()
	auth, _ := parse(bind.bytes(2))
	device, _ := parse(bind.bytes(3))
	if bind.text(1) != "ybBot" || auth.text(1) != "BOT" || auth.text(2) != "bot" || auth.text(3) != "TOKEN" || device.text(10) != instance {
		t.Errorf("bind payload = %v, %v, %v", bind, auth, device)
	}

	// Group message arrives across two frames and merges into one message with quote context and image attachment.
	api.pushes <- told("Group.CallbackAfterSendMsg", "U-ADA", "Ada", "G1", "The loft", "m1",
		`{"quote":{"id":"m0","desc":"earlier words","sender_id":"BOT","sender_nickname":"Ice"}}`, "U-ADA",
		custom(map[string]any{"elem_type": mention, "text": "@Ice", "user_id": "BOT"}), element{Type: textPart, Content: content{Text: "／status look at"}},
		custom(map[string]any{"elem_type": mention, "text": "@Bob", "user_id": "U-BOB"}))
	api.pushes <- told("Group.CallbackAfterSendMsg", "U-ADA", "Ada", "G1", "The loft", "m1b", "", "U-ADA",
		element{Type: imagePart, Content: content{Images: []picture{{URL: "https://x.example.com/small"}, {URL: api.url + "/api/resource/v1/download?resourceId=RES1"}}}},
		element{Type: facePart, Content: content{Data: `{"name":"狗头"}`}})
	got := heard.Next(t)
	if got.ID != "m1" || got.Chat.ID != "group:G1" || got.Chat.Kind != gateway.Group || got.Chat.Title != "The loft" || got.From.ID != "U-ADA" ||
		got.From.Name != "Ada" || len(got.From.Roles) != 1 || got.From.Roles[0] != "owner" || !got.Mentioned ||
		got.Text != "/status look at @Bob \n [emoji: 狗头]" {
		t.Errorf("group message = %+v, text %q", got, got.Text)
	}
	if got.Reply == nil || got.Reply.ID != "m0" || got.Reply.Text != "earlier words" || !got.Reply.Own {
		t.Errorf("reply = %+v", got.Reply)
	}
	if len(got.Files) != 1 || got.Files[0].Kind != gateway.Image {
		t.Fatalf("message files = %+v", got.Files)
	}
	body, err := b.Fetch(context.Background(), got.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(body); string(data) != "bytes of RES1" {
		t.Errorf("fetched image = %q", data)
	}
	if acks := api.frames("inbound_message_push"); len(acks) < 2 {
		t.Errorf("ack count = %d, want at least 2", len(acks))
	}

	// Direct message in JSON push format with forwarded chat log; ignore placeholder-only and self messages.
	record1 := message{}.number(1, 1).nested(5, message{}.text(1, "Cy").text(3, "plain words").nested(4, message{}.number(1, 1).text(2, "first line")).
		nested(4, message{}.number(1, 2).nested(3, message{}.text(1, "file").text(2, api.url+"/api/resource/v1/download?resourceId=RES2").text(4, "plan.pdf").number(5, 7))))
	passed, _ := json.Marshal(map[string]any{"elem_type": record, "text": "[chat record]"})
	api.pushes <- []byte(`{"from_account":"U-CY","nick_name":"Cy","MsgKey":"m2","MsgBody":[{"MsgType":"TIMTextElem","MsgContent":{"text":"see this"}},` +
		`{"MsgType":"TIMCustomElem","MsgContent":{"data":` + string(mustJSON(string(passed))) + `,"ext_map":{"wexin_forward_msg_0":"` +
		base64.StdEncoding.EncodeToString(record1) + `"}}}]}`)
	direct := heard.Next(t)
	if direct.ID != "m2" || direct.Chat.ID != "U-CY" || direct.Chat.Kind != gateway.Direct || direct.From.Name != "Cy" || !direct.Mentioned ||
		direct.Text != "see this [Forwarded messages from another chat]\nCy: first line  [document: plan.pdf]" {
		t.Errorf("direct message = %+v, text %q", direct, direct.Text)
	}
	if len(direct.Files) != 1 || direct.Files[0].Name != "plan.pdf" || direct.Files[0].Size != 7 {
		t.Errorf("forwarded files = %+v", direct.Files)
	}
	api.pushes <- told("C2C.CallbackAfterSendMsg", "U-CY", "Cy", "", "", "m3", "", "", element{Type: textPart, Content: content{Text: "[图片]"}})
	api.pushes <- told("C2C.CallbackAfterSendMsg", "BOT", "Ice", "", "", "m4", "", "", element{Type: textPart, Content: content{Text: "my own words"}})
	// Message recall callbacks withdraw messages in group and direct chats.
	api.pushes <- message{}.text(1, "Group.CallbackAfterRecallMsg").text(2, "U-ADA").text(6, "G1").nested(17, message{}.number(1, 77).text(2, "m1")).
		nested(17, message{}.number(1, 78))
	api.pushes <- told("C2C.CallbackAfterMsgWithDraw", "U-CY", "Cy", "", "", "m2", "", "")
	for _, want := range [][2]string{{"group:G1", "m1"}, {"group:G1", "78"}, {"U-CY", "m2"}} {
		if gone := heard.Next(t); !gone.Withdrawn || gone.Chat.ID != want[0] || gone.ID != want[1] {
			t.Errorf("recalled message = %+v, want %v", gone, want)
		}
	}

	// Outgoing group message resolves member mentions and reply ID.
	ctx := context.Background()
	if err := b.Typing(ctx, got.Chat); err != nil {
		t.Fatal(err)
	}
	if sent, err := b.Send(ctx, got.Chat, gateway.Outgoing{Text: "hello @bob and @nobody, see @Ada", Reply: "m1"}); err != nil || sent.ID() == "" {
		t.Fatalf("Send = %+v, %v", sent, err)
	}
	group := api.frames("send_group_message")[0]
	var parts []string
	for _, part := range group.each(6) {
		one := decodeElement(part)
		parts = append(parts, one.Type+"="+one.Content.Text+one.Content.Data)
	}
	if group.text(2) != "G1" || group.text(3) != "BOT" || group.text(7) != "m1" || strings.Join(parts, "|") != `TIMTextElem=hello|`+
		`TIMCustomElem={"elem_type":1002,"text":"@Bob","user_id":"U-BOB"}|TIMTextElem=and @nobody, see|TIMCustomElem={"elem_type":1002,"text":"@Ada","user_id":"U-ADA"}` {
		t.Errorf("group message = %v, parts = %q", group, parts)
	}
	// Send writes the final heartbeat asynchronously without waiting for a response.
	var beats []fields
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if beats = api.frames("send_group_heartbeat"); len(beats) >= 2 {
			break
		}
	}
	if len(beats) != 2 || beats[0].number(5) != writing || beats[1].number(5) != written || beats[0].text(3) != "G1" {
		t.Errorf("heartbeats = %v", beats)
	}

	// Images upload to COS with dimensions, documents upload as files, and built-in stickers resolve by name.
	dir := t.TempDir()
	shot := filepath.Join(dir, "shot.png")
	var encoded bytes.Buffer
	png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 40, 30)))
	os.WriteFile(shot, encoded.Bytes(), 0o600)
	notes := filepath.Join(dir, "notes.txt")
	os.WriteFile(notes, []byte("seeds"), 0o600)
	if _, err := b.Send(ctx, direct.Chat, gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Image, Path: shot, Caption: "the shot"},
		{Kind: gateway.Document, Path: notes}, {Kind: gateway.Sticker, ID: "保命"}}}); err != nil {
		t.Fatal(err)
	}
	sent := api.frames("send_c2c_message")
	if len(sent) != 3 || sent[0].text(2) != "U-CY" {
		t.Fatalf("sent files = %v", sent)
	}
	shown := sent[0].each(5)
	image, caption := decodeElement(shown[0]), decodeElement(shown[1])
	if image.Type != imagePart || image.Content.Format != 3 || len(image.Content.Images) != 1 || image.Content.Images[0].Width != 40 ||
		image.Content.Images[0].Height != 30 || image.Content.Images[0].URL != "https://cdn.example.com/shot.png" || caption.Content.Text != "the shot" {
		t.Errorf("sent image = %+v with caption %+v", image, caption)
	}
	if file := decodeElement(sent[1].each(5)[0]); file.Type != filePart || file.Content.Name != "notes.txt" || file.Content.Size != 5 ||
		file.Content.UUID != "4c3712efb78a5f3b5738668a8043caf7" || file.Content.URL != "https://cdn.example.com/notes.txt" {
		t.Errorf("sent document = %+v", file)
	}
	if face := decodeElement(sent[2].each(5)[0]); face.Type != facePart || !strings.Contains(face.Content.Data, `"name":"狗头"`) ||
		!strings.Contains(face.Content.Data, `"sticker_id":"225"`) {
		t.Errorf("sent sticker = %+v", face)
	}
	api.mu.Lock()
	stored := append([]string{}, api.stored...)
	api.mu.Unlock()
	if len(stored) != 2 || !strings.HasPrefix(stored[0], "PUT /cos/bucket/bot/up%20load/shot.png image/png SESSION q-sign-algorithm=sha1&q-ak=AKID&q-sign-time=1700000000;") ||
		!strings.Contains(stored[0], "&q-header-list=content-type;host;x-cos-security-token&q-url-param-list=&q-signature=") ||
		!strings.HasSuffix(stored[1], " seeds") {
		t.Errorf("stored COS uploads = %q", stored)
	}
	if _, err := b.Send(ctx, direct.Chat, gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Sticker, ID: "no such sticker at all"}}}); err == nil {
		t.Error("Send accepted unknown sticker")
	}
	if chat, err := b.Describe(ctx, "group:G1"); err != nil || chat.Title != "The loft" || chat.Kind != gateway.Group {
		t.Errorf("Describe = %+v, %v", chat, err)
	}
	// Group queries, member lists, and scoped direct messages used by tools.
	if info, err := b.Group(ctx, "G1"); err != nil || info != (Group{Name: "The loft", Owner: "U-ADA", OwnedBy: "Ada", Members: 3}) {
		t.Errorf("Group = %+v, %v", info, err)
	}
	if listed, err := b.Members(ctx, "G1"); err != nil || len(listed) != 2 || listed[0] != (Member{ID: "U-ADA", Name: "Ada", Kind: "user"}) ||
		listed[1] != (Member{ID: "U-BOB", Name: "Bob", Kind: "unknown"}) {
		t.Errorf("Members = %+v, %v", listed, err)
	}
	before := len(api.frames("send_c2c_message"))
	if _, err := b.Send(ctx, gateway.Chat{ID: "U-BOB", Kind: gateway.Direct, Scope: "G1"}, gateway.Outgoing{Text: "a word alone"}); err != nil {
		t.Fatal(err)
	}
	if alone := api.frames("send_c2c_message"); len(alone) != before+1 || alone[before].text(2) != "U-BOB" || alone[before].text(6) != "G1" {
		t.Errorf("scoped DM = %v", alone[before:])
	}
	// Application-level refusals return *gateway.Refusal without retries.
	api.mu.Lock()
	api.refuse = true
	api.mu.Unlock()
	if _, err := b.Send(ctx, direct.Chat, gateway.Outgoing{Text: "anyone?"}); err == nil {
		t.Error("Send succeeded despite refusal")
	} else if _, refused := err.(*gateway.Refusal); !refused || !strings.Contains(err.Error(), "the bot is muted") {
		t.Errorf("refused Send err = %v", err)
	}
	select {
	case stray := <-heard.Messages:
		t.Errorf("unexpected message received: %+v", stray)
	default:
	}
}

func mustJSON(value any) []byte {
	data, _ := json.Marshal(value)
	return data
}

func TestYuanbaoSecretRefused(t *testing.T) {
	_, values := served(t)
	values[yuanbaoconfig.AppSecret] = "WRONG"
	cfg := gatewaytest.Config(t, yuanbaoconfig.Register, values)
	platform := gatewaytest.Platform(t, Register)
	link, _ := gatewaytest.Link(t, cfg, platform)
	if _, err := platform.Connect(context.Background(), link); err == nil || !strings.Contains(err.Error(), "signature mismatch") {
		t.Errorf("invalid secret err = %v", err)
	}
}

func TestYuanbaoSignature(t *testing.T) {
	// Verify Tencent COS signature against a known reference vector.
	got := storeSignature("put", "/bot/up%20load/shot.png", [][2]string{{"Content-Type", "image/png"}, {"Host", "store.example.com:8443"},
		{"x-cos-security-token", "SESSION token/1"}}, "AKID", "SKEY", 1557989151, 7200)
	if want := "q-sign-algorithm=sha1&q-ak=AKID&q-sign-time=1557989151;1557996351&q-key-time=1557989151;1557996351&" +
		"q-header-list=content-type;host;x-cos-security-token&q-url-param-list=&q-signature=8af21ebec7930df0d64cee0d53c62176e4ffc465"; got != want {
		t.Errorf("storeSignature = %q, want %q", got, want)
	}
	if escaped("bot/up load/图.png") != "bot/up%20load/%E5%9B%BE.png" {
		t.Errorf("escaped = %q", escaped("bot/up load/图.png"))
	}
	if stamp(time.Unix(1700000000, 0)) != "2023-11-15T06:13:20+08:00" {
		t.Errorf("stamp = %q", stamp(time.Unix(1700000000, 0)))
	}
	if got := signature("n", "t", "a", "s"); got != "15766df7b72efba75a451098ee0b43c06fa0247e2d7ab5b83e3ebc99c86dbf0b" {
		t.Errorf("signature = %q", got)
	}
}

func TestYuanbaoHeldAcrossReconnect(t *testing.T) {
	api, values := served(t)
	cfg := gatewaytest.Config(t, yuanbaoconfig.Register, values)
	platform := gatewaytest.Platform(t, Register)

	heard1 := make(chan gateway.Message, 8)
	ctx1, cancel1 := context.WithCancel(context.Background())
	link1 := gateway.Detached(ctx1, cfg, platform, func(m gateway.Message) { heard1 <- m }, func(error) {}, func(string) {})
	conn1, err := platform.Connect(context.Background(), link1)
	if err != nil {
		cancel1()
		t.Fatal(err)
	}
	b1 := conn1.(*bot)
	api.pushes <- told("C2C.CallbackAfterSendMsg", "U-ADA", "Ada", "", "", "m-held", "", "",
		element{Type: textPart, Content: content{Text: "buffered fragment"}})
	for deadline := time.Now().Add(5 * time.Second); !b1.Holding(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			cancel1()
			conn1.Close()
			t.Fatal("Yuanbao adapter did not buffer fragment")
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
	if got.ID != "m-held" || got.Text != "buffered fragment" || got.Chat.ID != "U-ADA" {
		t.Fatalf("redispatched message = %+v", got)
	}
	select {
	case dup := <-heard2.Messages:
		t.Fatalf("fragment received more than once: %+v", dup)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestClosesAndSeparators verifies which WebSocket close codes stop reconnecting, and the separators sticker search ignores.
func TestClosesAndSeparators(t *testing.T) {
	for code, want := range map[int]bool{4012: true, 4013: true, 4014: true, 4018: true, 4019: true, 4021: true, 4011: false, 1000: false} {
		if got := closedForGood(&websocket.CloseError{Code: code}) != nil; got != want {
			t.Errorf("closedForGood(code %d) = %t, want %t", code, got, want)
		}
	}
	if got := divides().ReplaceAllLiteralString("a-b_c·d，e。f！g？h、i/j\\k l", ""); got != "abcdefghijkl" {
		t.Errorf("separators left in %q", got)
	}
}
