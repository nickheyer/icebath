package gateway

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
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

	"github.com/gorilla/websocket"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	feishuconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/feishu/config"
)

// fake mocks the Feishu Open API and WebSocket event stream for tests.
type fake struct {
	url string

	mu       sync.Mutex
	calls    []call
	events   chan []byte
	answers  chan frame
	pinged   chan struct{}
	uploads  []string
	replies  []map[string]any
	sockets  int
	noSocket int
}

type call struct {
	method, path, query string
	body                map[string]any
}

func (f *fake) made(method, suffix string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []call
	for _, one := range f.calls {
		if one.method == method && strings.HasSuffix(one.path, suffix) {
			out = append(out, one)
		}
	}
	return out
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path == "/socket" {
		f.socket(w, r)
		return
	}
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	json.Unmarshal(raw, &body)
	f.mu.Lock()
	f.calls = append(f.calls, call{r.Method, path, r.URL.RawQuery, body})
	count := len(f.calls)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	ok := func(data string) { io.WriteString(w, `{"code":0,"msg":"ok","data":`+data+`}`) }
	switch {
	case strings.HasSuffix(path, "/tenant_access_token/internal"):
		if body["app_secret"] != "SECRET" {
			io.WriteString(w, `{"code":10014,"msg":"app secret invalid"}`)
			return
		}
		io.WriteString(w, `{"code":0,"tenant_access_token":"TOKEN","expire":7200}`)
	case path == "/callback/ws/endpoint":
		f.mu.Lock()
		refuse := f.noSocket
		f.mu.Unlock()
		if refuse != 0 {
			json.NewEncoder(w).Encode(map[string]any{"code": refuse, "msg": "refused"})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
			"URL": "ws" + strings.TrimPrefix(f.url, "http") + "/socket?device_id=d&service_id=7", "ClientConfig": map[string]any{"PingInterval": 1}}})
	case r.Header.Get("Authorization") != "Bearer TOKEN":
		io.WriteString(w, `{"code":99991663,"msg":"token invalid"}`)
	case path == "/open-apis/bot/v3/info":
		io.WriteString(w, `{"code":0,"bot":{"app_name":"Ice","open_id":"ou_bot"}}`)
	case strings.HasPrefix(path, "/open-apis/contact/v3/users/"):
		ok(`{"user":{"name":"Ada"}}`)
	case strings.HasPrefix(path, "/open-apis/im/v1/chats/"):
		ok(`{"name":"Lab"}`)
	case strings.HasSuffix(path, "/reply"), path == "/open-apis/im/v1/messages" && r.Method == http.MethodPost:
		ok(`{"message_id":"om_out` + string(rune('a'+count%26)) + `"}`)
	case path == "/open-apis/im/v1/images":
		f.mu.Lock()
		f.uploads = append(f.uploads, string(raw))
		f.mu.Unlock()
		ok(`{"image_key":"img_1"}`)
	case path == "/open-apis/im/v1/files":
		f.mu.Lock()
		f.uploads = append(f.uploads, string(raw))
		f.mu.Unlock()
		ok(`{"file_key":"file_1"}`)
	case strings.Contains(path, "/resources/"):
		io.WriteString(w, "png bytes")
	case strings.HasSuffix(path, "/reactions"):
		ok(`{"reaction_id":"r1"}`)
	case strings.HasSuffix(path, "/GONE/raw_content"):
		io.WriteString(w, `{"code":1770002,"msg":"not found"}`)
	case strings.HasSuffix(path, "/raw_content"):
		ok(`{"content":"The plan: ship in May."}`)
	case path == "/open-apis/drive/v1/metas/batch_query":
		ok(`{"metas":[{"title":"Plan","url":"https://example.feishu.cn/docx/TOKEN"}]}`)
	case strings.HasSuffix(path, "/comments/batch_query"):
		ok(`{"items":[{"is_whole":false,"quote":"ship in May"}]}`)
	case strings.HasSuffix(path, "/replies") && r.Method == http.MethodGet:
		ok(`{"items":[{"reply_id":"r1","user_id":"ou_ada","content":{"elements":[{"type":"text_run","text_run":{"text":"is May right?"}}]}},` +
			`{"reply_id":"r2","user_id":"ou_ada","content":{"elements":[{"type":"person","person":{"user_id":"ou_bot"}},{"type":"text_run","text_run":{"text":" what do you think"}}]}}]}`)
	case strings.HasSuffix(path, "/replies") && r.Method == http.MethodPost:
		f.mu.Lock()
		f.replies = append(f.replies, body)
		f.mu.Unlock()
		ok(`{"reply_id":"r3"}`)
	default:
		ok(`{}`)
	}
}

// socket serves the mock Feishu WebSocket endpoint, splitting events into two frames to test fragment reassembly.
func (f *fake) socket(w http.ResponseWriter, r *http.Request) {
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	f.mu.Lock()
	f.sockets++
	f.mu.Unlock()
	// Serialize WebSocket writes so events and pongs do not interleave.
	var writing sync.Mutex
	write := func(out frame) {
		writing.Lock()
		defer writing.Unlock()
		conn.WriteMessage(websocket.BinaryMessage, out.encode())
	}
	go func() {
		id := 0
		for event := range f.events {
			id++
			name := "m" + string(rune('0'+id))
			half := len(event) / 2
			for seq, part := range [][]byte{event[:half], event[half:]} {
				write(frame{seq: uint64(id), service: 7, method: data, payload: part, headers: [][2]string{
					{"type", "event"}, {"message_id", name}, {"sum", "2"}, {"seq", string(rune('0' + seq))}}})
			}
		}
	}()
	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		got, err := decode(raw)
		if err != nil {
			continue
		}
		if got.method == control {
			select {
			case f.pinged <- struct{}{}:
			default:
			}
			write(frame{service: 7, method: control, headers: [][2]string{{"type", "pong"}}})
			continue
		}
		f.answers <- got
	}
}

func (f *fake) send(kind string, event map[string]any) {
	raw, _ := json.Marshal(map[string]any{"schema": "2.0", "header": map[string]any{"event_id": "e" + kind, "event_type": kind}, "event": event})
	f.events <- raw
}

func served(t *testing.T) *fake {
	t.Helper()
	api := &fake{events: make(chan []byte, 8), answers: make(chan frame, 8), pinged: make(chan struct{}, 1)}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	api.url = server.URL
	return api
}

func register(cfg *config.Config) {
	feishuconfig.Register(cfg)
}

func TestFrames(t *testing.T) {
	sent := frame{seq: 3, log: 9, service: 7, method: data, headers: [][2]string{{"type", "event"}, {"sum", "1"}}, encoding: "gzip", kind: "json",
		payload: []byte(`{"a":1}`), logNew: "log"}
	got, err := decode(sent.encode())
	if err != nil {
		t.Fatal(err)
	}
	if got.seq != 3 || got.log != 9 || got.service != 7 || got.method != data || got.header("type") != "event" || got.header("sum") != "1" ||
		got.encoding != "gzip" || got.kind != "json" || string(got.payload) != `{"a":1}` || got.logNew != "log" {
		t.Errorf("round-tripped frame = %+v", got)
	}
	if _, err := decode([]byte{0xff, 0xff}); err == nil {
		t.Error("expected error decoding invalid frame bytes")
	}
}

func TestFeishuSocket(t *testing.T) {
	api := served(t)
	cfg := gatewaytest.Config(t, register, map[string]any{feishuconfig.AppID: "cli_1", feishuconfig.AppSecret: "SECRET", feishuconfig.Domain: api.url})
	platform := gatewaytest.Platform(t, Register)
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	b := conn.(*bot)
	if who := b.Identity(); who.ID != "ou_bot" || who.Name != "Ice" {
		t.Errorf("unexpected bot identity: %+v", who)
	}

	api.send("im.message.receive_v1", map[string]any{"sender": map[string]any{"sender_id": map[string]any{"open_id": "ou_ada"}, "sender_type": "user"},
		"message": map[string]any{"message_id": "om_1", "chat_id": "oc_lab", "chat_type": "group", "thread_id": "omt_1", "create_time": "1700000000000",
			"message_type": "post", "mentions": []map[string]any{{"key": "@_user_1", "id": map[string]any{"open_id": "ou_bot"}, "name": "Ice"},
				{"key": "@_user_2", "id": map[string]any{"open_id": "ou_bob"}, "name": "Bob"}},
			"content": `{"title":"Plan","content":[[{"tag":"at","user_id":"@_user_1"},{"tag":"text","text":" look at ","style":[]},{"tag":"text","text":"this","style":["bold"]},` +
				`{"tag":"a","text":"link","href":"https://example.com"},{"tag":"at","user_id":"@_user_2"}],[{"tag":"img","image_key":"img_in"}]]}`}})
	got := heard.Next(t)
	if got.ID != "om_1" || got.Chat.ID != "oc_lab" || got.Chat.Kind != gateway.Group || got.Chat.Thread != "omt_1" || got.Chat.Title != "Lab" ||
		!got.Mentioned || got.From.ID != "ou_ada" || got.From.Name != "Ada" || !got.Time.Equal(time.UnixMilli(1700000000000)) {
		t.Errorf("unexpected group message: %+v", got)
	}
	if got.Text != "**Plan**\n look at **this**[link](https://example.com)@Bob" {
		t.Errorf("unexpected formatted text: %q", got.Text)
	}
	if len(got.Files) != 1 || got.Files[0].ID != "om_1|image|img_in" || got.Files[0].Kind != gateway.Image {
		t.Fatalf("unexpected message attachments: %+v", got.Files)
	}
	// Reassembled fragmented events are acknowledged once with the original headers.
	answer := <-api.answers
	if answer.header("message_id") != "m1" || answer.header("biz_rt") == "" || !strings.Contains(string(answer.payload), `"code":200`) {
		t.Errorf("unexpected event ack: %+v %s", answer.headers, answer.payload)
	}
	// Recalled messages forward as Withdrawn.
	b.event([]byte(`{"header":{"event_id":"e9","event_type":"im.message.recalled_v1"},"event":{"message_id":"om_1","chat_id":"oc_lab","recall_type":"message_owner"}}`))
	if gone := heard.Next(t); gone.ID != "om_1" || !gone.Withdrawn || gone.Chat.ID != "oc_lab" || gone.Text != "" {
		t.Errorf("unexpected recalled message: %+v", gone)
	}
	body, err := b.Fetch(context.Background(), got.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if bytes, _ := io.ReadAll(body); string(bytes) != "png bytes" {
		t.Errorf("unexpected fetched image bytes: %q", bytes)
	}
	select {
	case <-api.pinged:
	case <-time.After(5 * time.Second):
		t.Error("expected WebSocket ping according to server PingInterval")
	}

	// Thread replies target the thread. Text sends as post and buttons send as an interactive card.
	ctx := context.Background()
	sent, err := b.Send(ctx, got.Chat, gateway.Outgoing{Text: "**Sure**"})
	if err != nil || sent.ID() == "" {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	asked, err := b.Send(ctx, gateway.Chat{ID: "oc_dm", Kind: gateway.Direct}, gateway.Outgoing{Text: "Pick", Buttons: [][]gateway.Button{{
		{Label: "Yes", Data: "ap:1:once"}, {Label: "Docs", URL: "https://example.com"}}}})
	if err != nil {
		t.Fatal(err)
	}
	api.send("card.action.trigger", map[string]any{"operator": map[string]any{"open_id": "ou_ada"}, "action": map[string]any{"tag": "button",
		"value": map[string]any{"icebath": "ap:1:once"}}, "context": map[string]any{"open_message_id": asked.ID(), "open_chat_id": "oc_dm"}})
	press := heard.Next(t)
	if press.Press == nil || press.Press.Data != "ap:1:once" || press.Press.Message != asked.ID() || press.Chat.Kind != gateway.Direct {
		t.Errorf("unexpected card press: %+v, %+v", press, press.Press)
	}
	if answer := <-api.answers; !strings.Contains(string(answer.payload), `"data":"`+base64.StdEncoding.EncodeToString([]byte("{}"))) {
		t.Errorf("unexpected card action ack: %s", answer.payload)
	}
	// Reaction events map Feishu emoji types back to Unicode emoji.
	api.send("im.message.reaction.created_v1", map[string]any{"message_id": asked.ID(), "operator_type": "user", "user_id": map[string]any{"open_id": "ou_ada"},
		"reaction_type": map[string]any{"emoji_type": "THUMBSUP"}})
	if thumb := heard.Next(t); thumb.Reaction == nil || thumb.Reaction.Emoji != "👍" || thumb.Reaction.Message != asked.ID() ||
		thumb.Chat.ID != "oc_dm" {
		t.Errorf("unexpected reaction event: %+v", thumb)
	}
	<-api.answers
	if err := b.Edit(ctx, gateway.Chat{ID: "oc_dm"}, asked.ID(), gateway.Outgoing{Text: "Picked."}); err != nil {
		t.Fatal(err)
	}
	if err := b.Edit(ctx, got.Chat, sent.ID(), gateway.Outgoing{Text: "Sure."}); err != nil {
		t.Fatal(err)
	}
	if err := b.React(ctx, got.Chat, "om_1", "👀"); err != nil {
		t.Fatal(err)
	}
	if err := b.Unreact(ctx, got.Chat, "om_1", "👀"); err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	picture, voice := filepath.Join(folder, "chart.png"), filepath.Join(folder, "note.opus")
	os.WriteFile(picture, []byte("png"), 0o600)
	os.WriteFile(voice, []byte("opus"), 0o600)
	if _, err := b.Send(ctx, gateway.Chat{ID: "ou_ada", Kind: gateway.Direct}, gateway.Outgoing{Files: []gateway.File{
		{Kind: gateway.Image, Name: "chart.png", Path: picture}, {Kind: gateway.Voice, Name: "note.opus", Path: voice, Seconds: 2}}}); err != nil {
		t.Fatal(err)
	}

	replied := api.made(http.MethodPost, "/open-apis/im/v1/messages/om_1/reply")
	if len(replied) != 1 || replied[0].body["msg_type"] != "post" || replied[0].body["reply_in_thread"] != true ||
		!strings.Contains(replied[0].body["content"].(string), `"tag":"md","text":"**Sure**"`) {
		t.Errorf("unexpected thread reply request: %+v", replied)
	}
	created := api.made(http.MethodPost, "/open-apis/im/v1/messages")
	if len(created) != 3 || created[0].query != "receive_id_type=chat_id" || created[0].body["msg_type"] != "interactive" ||
		!strings.Contains(created[0].body["content"].(string), `"value":{"icebath":"ap:1:once"}`) ||
		!strings.Contains(created[0].body["content"].(string), `"default_url":"https://example.com"`) {
		t.Errorf("unexpected card send request: %+v", created)
	}
	if created[1].query != "receive_id_type=open_id" || created[1].body["msg_type"] != "image" || created[1].body["content"] != `{"image_key":"img_1"}` ||
		created[2].body["msg_type"] != "audio" || created[2].body["content"] != `{"file_key":"file_1"}` {
		t.Errorf("unexpected file send requests: %+v", created[1:])
	}
	if patched := api.made(http.MethodPatch, "/open-apis/im/v1/messages/"+asked.ID()); len(patched) != 1 ||
		!strings.Contains(patched[0].body["content"].(string), `"content":"Picked."`) {
		t.Errorf("unexpected card PATCH request: %+v", patched)
	}
	if put := api.made(http.MethodPut, "/open-apis/im/v1/messages/"+sent.ID()); len(put) != 1 || put[0].body["msg_type"] != "post" {
		t.Errorf("unexpected post PUT request: %+v", put)
	}
	if marks := api.made(http.MethodPost, "/reactions"); len(marks) != 1 || marks[0].body["reaction_type"].(map[string]any)["emoji_type"] != "GLANCE" {
		t.Errorf("unexpected reaction request: %+v", marks)
	}
	if len(api.made(http.MethodDelete, "/reactions/r1")) != 1 {
		t.Error("expected DELETE reaction request")
	}
	api.mu.Lock()
	uploads := strings.Join(api.uploads, "\n")
	api.mu.Unlock()
	if !strings.Contains(uploads, `name="image_type"`) || !strings.Contains(uploads, "opus") || !strings.Contains(uploads, `name="duration"`) {
		t.Errorf("unexpected upload payloads: %q", uploads)
	}

	// Document comment mentions include quoted text and thread history, and replies post to the comment thread.
	api.send("drive.notice.comment_add_v1", map[string]any{"comment_id": "c1", "reply_id": "r2", "is_mentioned": true, "notice_meta": map[string]any{
		"file_token": "TOKEN", "file_type": "docx", "notice_type": "add_reply", "from_user_id": map[string]any{"open_id": "ou_ada"},
		"to_user_id": map[string]any{"open_id": "ou_bot"}}})
	comment := heard.Next(t)
	if comment.Chat.ID != "doc:docx:TOKEN" || comment.Chat.Thread != "c1" || comment.ID != "reply:c1:r2" || !comment.Mentioned || comment.Chat.Title != "Plan" {
		t.Errorf("unexpected comment message: %+v", comment)
	}
	for _, want := range []string{`document "Plan" https://example.feishu.cn/docx/TOKEN`, `on this text of the document: "ship in May"`, "- Ada: is May right?",
		"The comment to answer, by Ada: what do you think"} {
		if !strings.Contains(comment.Text, want) {
			t.Errorf("comment text %q missing %q", comment.Text, want)
		}
	}
	posted, err := b.Send(ctx, comment.Chat, gateway.Outgoing{Text: "**May** is right & <fine>."})
	if err != nil || posted.ID() != "reply:c1:r3" {
		t.Fatalf("comment reply Send = %v, %v", posted, err)
	}
	if nothing, err := b.Send(ctx, comment.Chat, gateway.Outgoing{Text: "NO_REPLY"}); err != nil || nothing.ID() != "" {
		t.Errorf("NO_REPLY Send = %v, %v", nothing, err)
	}
	api.mu.Lock()
	said := api.replies
	api.mu.Unlock()
	if len(said) != 1 || !strings.Contains(mustJSON(said[0]), `"text":"May is right &amp; &lt;fine&gt;."`) {
		t.Errorf("unexpected comment reply payload: %s", mustJSON(said))
	}
	if err := b.Edit(ctx, comment.Chat, posted.ID(), gateway.Outgoing{Text: "NO_REPLY"}); err != nil ||
		len(api.made(http.MethodDelete, "/comments/c1/replies/r3")) != 1 {
		t.Errorf("editing comment reply to NO_REPLY did not delete it: %v", err)
	}

	// Comment prompt includes document identifiers and tool hints for doc/comment tools.
	if !strings.Contains(comment.Text, "file_type=docx file_token=TOKEN comment_id=c1") || !strings.Contains(comment.Text, "feishu_doc_read") {
		t.Errorf("comment prompt missing tool identifiers: %q", comment.Text)
	}
	// Document tools invoke authenticated APIs via b.Call and propagate *Refused errors.
	if data, err := b.Call(ctx, http.MethodGet, "/open-apis/docx/v1/documents/TOKEN/raw_content", nil, nil); err != nil ||
		string(data) != `{"content":"The plan: ship in May."}` {
		t.Errorf("b.Call returned %s, err=%v", data, err)
	}
	_, err = b.Call(ctx, http.MethodGet, "/open-apis/docx/v1/documents/GONE/raw_content", nil, nil)
	if refused, ok := err.(*Refused); !ok || refused.Code != 1770002 || refused.Message != "not found" {
		t.Errorf("expected *Refused 1770002, got %v", err)
	}

	// Meeting invitations arrive as a DM from the inviter.
	api.send("vc.bot.meeting_invited_v1", map[string]any{"meeting": map[string]any{"id": "m1", "topic": "Sync", "meeting_no": "123456789"},
		"inviter": map[string]any{"id": map[string]any{"open_id": "ou_ada"}, "user_name": "Ada"}})
	invite := heard.Next(t)
	if invite.Chat.ID != "ou_ada" || invite.Chat.Kind != gateway.Direct || !strings.Contains(invite.Text, "Meeting number: 123456789") ||
		!strings.Contains(invite.Text, "Topic: Sync") {
		t.Errorf("unexpected meeting invitation: %+v", invite)
	}
}

// mustJSON encodes value to JSON without HTML escaping.
func mustJSON(value any) string {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	encoder.Encode(value)
	return out.String()
}

func TestFeishuRefusals(t *testing.T) {
	api := served(t)
	platform := gatewaytest.Platform(t, Register)
	values := map[string]any{feishuconfig.AppID: "cli_1", feishuconfig.AppSecret: "WRONG", feishuconfig.Domain: api.url}
	link, _ := gatewaytest.Link(t, gatewaytest.Config(t, register, values), platform)
	if _, err := platform.Connect(context.Background(), link); err == nil || !strings.Contains(err.Error(), "app secret invalid") {
		t.Errorf("expected invalid secret error, got %v", err)
	}
	values[feishuconfig.AppSecret] = "SECRET"
	api.mu.Lock()
	api.noSocket = 1000040350
	api.mu.Unlock()
	link, _ = gatewaytest.Link(t, gatewaytest.Config(t, register, values), platform)
	if _, err := platform.Connect(context.Background(), link); err == nil || !strings.Contains(err.Error(), "connection limit") {
		t.Errorf("expected connection limit error, got %v", err)
	}
	values[feishuconfig.Connection] = feishuconfig.Webhook
	values[feishuconfig.WebhookListen] = "127.0.0.1:0"
	link, _ = gatewaytest.Link(t, gatewaytest.Config(t, register, values), platform)
	if _, err := platform.Connect(context.Background(), link); err == nil || !strings.Contains(err.Error(), "Encryption key") {
		t.Errorf("expected missing webhook verification error, got %v", err)
	}
}

func TestFeishuWebhook(t *testing.T) {
	api := served(t)
	cfg := gatewaytest.Config(t, register, map[string]any{feishuconfig.AppID: "cli_1", feishuconfig.AppSecret: "SECRET", feishuconfig.Domain: api.url,
		feishuconfig.Connection: feishuconfig.Webhook, feishuconfig.WebhookListen: "127.0.0.1:0", feishuconfig.EncryptKey: "KEY",
		feishuconfig.VerificationToken: "WORD"})
	platform := gatewaytest.Platform(t, Register)
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	b := conn.(*bot)
	seal := func(plain []byte) []byte {
		key := sha256.Sum256([]byte("KEY"))
		block, _ := aes.NewCipher(key[:])
		padding := aes.BlockSize - len(plain)%aes.BlockSize
		plain = append(plain, bytes.Repeat([]byte{byte(padding)}, padding)...)
		iv := bytes.Repeat([]byte{7}, aes.BlockSize)
		sealed := make([]byte, len(plain))
		cipher.NewCBCEncrypter(block, iv).CryptBlocks(sealed, plain)
		out, _ := json.Marshal(map[string]string{"encrypt": base64.StdEncoding.EncodeToString(append(iv, sealed...))})
		return out
	}
	post := func(body []byte, signed bool) (int, string) {
		request, _ := http.NewRequest(http.MethodPost, "http://"+b.address+"/feishu/webhook", bytes.NewReader(body))
		request.Header.Set("X-Lark-Request-Timestamp", "1700000000")
		request.Header.Set("X-Lark-Request-Nonce", "n")
		sum := sha256.Sum256([]byte("1700000000" + "n" + "KEY" + string(body)))
		signature := hex.EncodeToString(sum[:])
		if !signed {
			signature = strings.Repeat("0", 64)
		}
		request.Header.Set("X-Lark-Signature", signature)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		said, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(said)
	}
	if status, said := post(seal([]byte(`{"type":"url_verification","challenge":"abc","token":"WORD"}`)), true); status != http.StatusOK || !strings.Contains(said, `"challenge":"abc"`) {
		t.Errorf("URL verification response = %d %s", status, said)
	}
	event, _ := json.Marshal(map[string]any{"schema": "2.0", "header": map[string]any{"event_id": "e1", "event_type": "im.message.receive_v1", "token": "WORD"},
		"event": map[string]any{"sender": map[string]any{"sender_id": map[string]any{"open_id": "ou_ada"}, "sender_type": "user"},
			"message": map[string]any{"message_id": "om_2", "chat_id": "oc_dm", "chat_type": "p2p", "message_type": "text", "content": `{"text":"hello"}`}}})
	if status, _ := post(seal(event), false); status != http.StatusForbidden {
		t.Errorf("invalid signature returned %d, want 403", status)
	}
	if status, _ := post([]byte(strings.Replace(string(event), "WORD", "OTHER", 1)), true); status != http.StatusForbidden {
		t.Errorf("invalid verification token returned %d, want 403", status)
	}
	if status, _ := post(seal(event), true); status != http.StatusOK {
		t.Fatalf("valid webhook returned %d, want 200", status)
	}
	if got := heard.Next(t); got.ID != "om_2" || got.Text != "hello" || got.Chat.Kind != gateway.Direct || !got.Mentioned {
		t.Errorf("unexpected webhook message: %+v", got)
	}
	// Streaming replies use interactive cards so they can be edited past the 20-edit limit.
	sent, err := b.Send(context.Background(), gateway.Chat{ID: "oc_dm", Kind: gateway.Direct}, gateway.Outgoing{Text: "hi", Growing: true})
	if err != nil {
		t.Fatal(err)
	}
	if created := api.made(http.MethodPost, "/open-apis/im/v1/messages"); len(created) != 1 || created[0].body["msg_type"] != "interactive" {
		t.Errorf("expected interactive card for streaming reply: %+v", created)
	}
	for i := 0; i < mostEdits+2; i++ {
		if err := b.Edit(context.Background(), gateway.Chat{ID: "oc_dm"}, sent.ID(), gateway.Outgoing{Text: "hi there"}); err != nil {
			t.Fatalf("card edit %d failed: %v", i, err)
		}
	}
}

// TestFeishuTables verifies reaction names map both ways, card button styles, document upload types and the permanent error codes.
func TestFeishuTables(t *testing.T) {
	if names := emojiOf(); names["THUMBSUP"] != "\U0001F44D" || names["CheckMark"] != "✅" || len(names) != len(emojiTypes()) {
		t.Errorf("emojiOf() THUMBSUP = %q, CheckMark = %q, %d names for %d emoji", names["THUMBSUP"], names["CheckMark"], len(names),
			len(emojiTypes()))
	}
	if name, ok := emojiName("\U0001F44D"); !ok || name != "THUMBSUP" {
		t.Errorf("emojiName(thumbs up) = %q, %t", name, ok)
	}
	if made := card("hi", [][]gateway.Button{{{Label: "Go", Data: "go", Style: gateway.ButtonGo}}}); !strings.Contains(made, `"type":"primary_filled"`) {
		t.Errorf("card button = %s, want type primary_filled", made)
	}
	if kinds := documents(); kinds[".docx"] != "doc" || kinds[".pptx"] != "ppt" || kinds[".txt"] != "" {
		t.Errorf("documents() = %v", kinds)
	}
	for _, c := range []struct {
		err         error
		refused     bool
		gone        bool
		description string
	}{
		{settled(&apiError{Code: 230006}), true, false, "settled(230006)"},
		{settled(&apiError{Code: 1}), false, false, "settled(1)"},
		{settledSend(&apiError{Code: 230035}), true, true, "settledSend(230035)"},
		{settledSend(&apiError{Code: 230006}), true, false, "settledSend(230006)"},
	} {
		refusal, refused := c.err.(*gateway.Refusal)
		if refused != c.refused || refused && refusal.Gone != c.gone {
			t.Errorf("%s = %#v, want refused %t, gone %t", c.description, c.err, c.refused, c.gone)
		}
	}
}
