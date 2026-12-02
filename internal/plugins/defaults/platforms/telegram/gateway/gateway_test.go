package gateway

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"mime"
	"mime/multipart"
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
	telegramconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
)

// A Bot API of the test's own: it hands out the updates given once, and keeps what the bot calls it with
type fake struct {
	t       *testing.T
	mu      sync.Mutex
	updates []map[string]any
	calls   []call
	// Answers of methods that are no plain success, by method, each used once
	refuse map[string][]string
	// What a method gives as its result in place of what the fake gives itself, by method
	results map[string]string
}

type call struct {
	method string
	params map[string]any
	// Name and bytes of a file the call carried
	file, body string
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, method, _ := strings.Cut(r.URL.Path, "/botTOKEN/")
	if strings.HasPrefix(r.URL.Path, "/file/botTOKEN/") {
		io.WriteString(w, "bytes of "+strings.TrimPrefix(r.URL.Path, "/file/botTOKEN/"))
		return
	}
	made := call{method: method, params: map[string]any{}}
	if kind, attrs, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind == "multipart/form-data" {
		form := multipart.NewReader(r.Body, attrs["boundary"])
		for {
			part, err := form.NextPart()
			if err != nil {
				break
			}
			data, _ := io.ReadAll(part)
			if part.FileName() != "" {
				made.file, made.body = part.FileName(), string(data)
			} else {
				made.params[part.FormName()] = string(data)
			}
		}
	} else {
		json.NewDecoder(r.Body).Decode(&made.params)
	}
	f.mu.Lock()
	f.calls = append(f.calls, made)
	var refusal string
	if waiting := f.refuse[method]; len(waiting) > 0 {
		refusal, f.refuse[method] = waiting[0], waiting[1:]
	}
	updates := f.updates
	if method == "getUpdates" {
		f.updates = nil
	}
	result := f.results[method]
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if refusal != "" {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, refusal)
		return
	}
	if result != "" {
		io.WriteString(w, `{"ok":true,"result":`+result+`}`)
		return
	}
	switch method {
	case "getMe":
		io.WriteString(w, `{"ok":true,"result":{"id":42,"username":"IceBot","first_name":"Ice"}}`)
	case "getUpdates":
		if len(updates) == 0 {
			select {
			case <-r.Context().Done():
			case <-time.After(200 * time.Millisecond):
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": updates})
	case "getFile":
		io.WriteString(w, `{"ok":true,"result":{"file_path":"photos/one.jpg"}}`)
	case "sendMessage", "sendPhoto", "sendDocument", "sendVoice":
		io.WriteString(w, `{"ok":true,"result":{"message_id":900,"chat":{"id":7}}}`)
	default:
		io.WriteString(w, `{"ok":true,"result":true}`)
	}
}

// Calls of the method the bot made so far
func (f *fake) of(method string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []call
	for _, made := range f.calls {
		if made.method == method {
			out = append(out, made)
		}
	}
	return out
}

func connected(t *testing.T, api *fake) (gateway.Connection, *gatewaytest.Heard, *gateway.Link) {
	t.Helper()
	return set(t, api, nil)
}

// A connection of a profile whose settings hold the values besides the token
func set(t *testing.T, api *fake, values map[string]any) (gateway.Connection, *gatewaytest.Heard, *gateway.Link) {
	t.Helper()
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	settings := map[string]any{telegramconfig.Token: "TOKEN", telegramconfig.BaseURL: server.URL}
	maps.Copy(settings, values)
	cfg := gatewaytest.Config(t, telegramconfig.Register, settings)
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil) })
	if !platform.Ready(cfg) {
		t.Fatal("a profile with a token is not ready")
	}
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn, heard, link
}

func TestReceive(t *testing.T) {
	api := &fake{t: t, updates: []map[string]any{
		{"update_id": 10, "message": map[string]any{"message_id": 5, "date": 1700000000, "text": "@icebot what is up",
			"chat": map[string]any{"id": -100, "type": "supergroup", "title": "Team", "is_forum": true}, "message_thread_id": 9,
			"is_topic_message": true, "from": map[string]any{"id": 77, "first_name": "Ada", "last_name": "L", "username": "ada"},
			"entities":         []map[string]any{{"type": "mention", "offset": 0, "length": 7}},
			"reply_to_message": map[string]any{"message_id": 2, "chat": map[string]any{"id": -100}, "forum_topic_created": map[string]any{}}}},
		{"update_id": 11, "message": map[string]any{"message_id": 6, "date": 1700000001, "caption": "look",
			"chat": map[string]any{"id": 77, "type": "private", "first_name": "Ada"}, "from": map[string]any{"id": 77, "first_name": "Ada"},
			"photo": []map[string]any{{"file_id": "small", "file_size": 10}, {"file_id": "big", "file_size": 99}}}},
		{"update_id": 12, "message": map[string]any{"message_id": 7, "text": "mine", "chat": map[string]any{"id": 77, "type": "private"},
			"from": map[string]any{"id": 42, "is_bot": true}}},
		{"update_id": 13, "callback_query": map[string]any{"id": "cb1", "data": "ap:x:once", "from": map[string]any{"id": 77, "first_name": "Ada"},
			"message": map[string]any{"message_id": 900, "chat": map[string]any{"id": 77, "type": "private"}}}},
		{"update_id": 14, "edited_message": map[string]any{"message_id": 6, "date": 1700000001, "edit_date": 1700000009, "caption": "look again",
			"chat": map[string]any{"id": 77, "type": "private", "first_name": "Ada"}, "from": map[string]any{"id": 77, "first_name": "Ada"},
			"photo": []map[string]any{{"file_id": "big", "file_size": 99}}}},
	}}
	conn, heard, link := connected(t, api)

	first := heard.Next(t)
	if first.ID != "5" || first.Chat.ID != "-100" || first.Chat.Kind != gateway.Group || first.Chat.Thread != "9" || first.Chat.Title != "Team" {
		t.Errorf("the group message came as %+v", first)
	}
	if first.Text != "what is up" || !first.Mentioned || first.Reply != nil {
		t.Errorf("the mention came as text %q, mentioned %v, reply %v", first.Text, first.Mentioned, first.Reply)
	}
	if first.From.ID != "77" || first.From.Name != "Ada L" || len(first.From.Aliases) != 1 || first.From.Aliases[0] != "@ada" {
		t.Errorf("the sender came as %+v", first.From)
	}

	second := heard.Next(t)
	if second.Chat.Kind != gateway.Direct || !second.Mentioned || second.Text != "look" || len(second.Files) != 1 {
		t.Fatalf("the photo came as %+v", second)
	}
	if file := second.Files[0]; file.Kind != gateway.Image || file.ID != "big" || file.Size != 99 {
		t.Errorf("the photo's file came as %+v", file)
	}
	body, err := conn.(gateway.Fetcher).Fetch(context.Background(), second.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(body)
	body.Close()
	if string(data) != "bytes of photos/one.jpg" {
		t.Errorf("the photo's bytes came as %q", data)
	}

	press := heard.Next(t)
	if press.Press == nil || press.Press.Data != "ap:x:once" || press.Press.Message != "900" || press.Press.Token != "cb1" {
		t.Errorf("the press came as %+v", press.Press)
	}
	// A message its writer changed comes as it stands now, under the id it had
	if changed := heard.Next(t); changed.ID != "6" || !changed.Edited || changed.Text != "look again" || changed.Chat.ID != "77" || len(changed.Files) != 1 {
		t.Errorf("the changed message came as %+v", changed)
	}
	// The bot's own message never arrives, and the place the bot left off at is kept for the next start
	select {
	case extra := <-heard.Messages:
		t.Errorf("a message of the bot's own arrived: %+v", extra)
	default:
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, _ := os.ReadFile(filepath.Join(link.Folder(), "offset-42"))
		if string(data) == "15" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the offset kept is %q, want 14", data)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if hooks := api.of("deleteWebhook"); len(hooks) != 1 {
		t.Errorf("deleteWebhook was called %d times", len(hooks))
	}
}

func TestSend(t *testing.T) {
	api := &fake{t: t, refuse: map[string][]string{
		"sendMessage": {`{"ok":false,"error_code":400,"description":"Bad Request: can't parse entities: unsupported start tag"}`},
	}}
	conn, _, _ := connected(t, api)
	ctx := context.Background()
	place := gateway.Chat{ID: "-100", Kind: gateway.Group, Thread: "9"}

	sent, err := conn.Send(ctx, place, gateway.Outgoing{Text: "<b>hi</b> &amp; bye", Reply: "5", Silent: true,
		Buttons: [][]gateway.Button{{{Label: "Yes", Data: "y"}, {Label: "Docs", URL: "https://example.com"}}}})
	if err != nil || sent.ID() != "900" {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	posts := api.of("sendMessage")
	if len(posts) != 2 {
		t.Fatalf("sendMessage was called %d times, want the HTML try and the plain one", len(posts))
	}
	if posts[0].params["parse_mode"] != "HTML" || posts[0].params["text"] != "<b>hi</b> &amp; bye" {
		t.Errorf("the first try was %v", posts[0].params)
	}
	plain := posts[1].params
	if _, marked := plain["parse_mode"]; marked || plain["text"] != "hi & bye" {
		t.Errorf("the plain try was %v", plain)
	}
	if plain["chat_id"] != float64(-100) || plain["message_thread_id"] != float64(9) || plain["disable_notification"] != true {
		t.Errorf("the message was addressed as %v", plain)
	}
	if reply, _ := plain["reply_parameters"].(map[string]any); reply["message_id"] != float64(5) {
		t.Errorf("the message answers %v", plain["reply_parameters"])
	}
	keys, _ := json.Marshal(plain["reply_markup"])
	if string(keys) != `{"inline_keyboard":[[{"callback_data":"y","text":"Yes"},{"text":"Docs","url":"https://example.com"}]]}` {
		t.Errorf("the buttons went as %s", keys)
	}

	path := filepath.Join(t.TempDir(), "note.ogg")
	os.WriteFile(path, []byte("opus"), 0o600)
	if _, err := conn.Send(ctx, gateway.Chat{ID: "77", Thread: "1"}, gateway.Outgoing{Text: "listen", Files: []gateway.File{
		{Kind: gateway.Voice, Name: "note.ogg", Path: path}}}); err != nil {
		t.Fatal(err)
	}
	voices := api.of("sendVoice")
	if len(voices) != 1 || voices[0].file != "note.ogg" || voices[0].body != "opus" || voices[0].params["caption"] != "listen" ||
		voices[0].params["chat_id"] != "77" {
		t.Errorf("the voice message went as %+v", voices)
	}
	if _, topic := voices[0].params["message_thread_id"]; topic {
		t.Error("the first topic of a chat was named, which Telegram refuses")
	}

	if err := conn.(gateway.Editor).Edit(ctx, place, "900", gateway.Outgoing{Text: "new"}); err != nil {
		t.Fatal(err)
	}
	if edits := api.of("editMessageText"); len(edits) != 1 || edits[0].params["message_id"] != float64(900) {
		t.Errorf("the edit went as %+v", edits)
	}
	if err := conn.(gateway.Typer).Typing(ctx, place); err != nil {
		t.Fatal(err)
	}
	// A mark on something that is no message of Telegram is refused rather than dropped
	if err := conn.(gateway.Reactor).React(ctx, place, "not a number", "👀"); err == nil {
		t.Error("a mark on no message was taken")
	} else if _, refused := err.(*gateway.Refusal); !refused {
		t.Errorf("a mark on no message gave %v", err)
	}
	if err := conn.(gateway.Reactor).React(ctx, place, "5", "👀"); err != nil {
		t.Fatal(err)
	}
	if marks := api.of("setMessageReaction"); len(marks) != 1 {
		t.Errorf("the mark went as %+v", marks)
	}
	if who := conn.(gateway.Identified).Identity(); who.ID != "42" || who.Aliases[0] != "@IceBot" {
		t.Errorf("the bot is %+v", who)
	}
}

func TestRefusedForGood(t *testing.T) {
	api := &fake{t: t, refuse: map[string][]string{
		"sendMessage": {`{"ok":false,"error_code":403,"description":"Forbidden: bot was blocked by the user"}`},
	}}
	conn, _, _ := connected(t, api)
	_, err := conn.Send(context.Background(), gateway.Chat{ID: "77"}, gateway.Outgoing{Text: "hi"})
	var refused *gateway.Refusal
	if err == nil || !asRefusal(err, &refused) {
		t.Fatalf("a blocked bot's send gave %v, want a refusal for good", err)
	}
	if strings.Contains(err.Error(), "TOKEN") {
		t.Errorf("the failure names the token: %v", err)
	}
}

func asRefusal(err error, into **gateway.Refusal) bool {
	for err != nil {
		if refused, ok := err.(*gateway.Refusal); ok {
			*into = refused
			return true
		}
		unwrapper, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = unwrapper.Unwrap()
	}
	return false
}

func TestTokenRefused(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"ok":false,"error_code":401,"description":"Unauthorized"}`)
	}))
	defer server.Close()
	cfg := gatewaytest.Config(t, telegramconfig.Register, map[string]any{telegramconfig.Token: "TOKEN", telegramconfig.BaseURL: server.URL})
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil) })
	link, _ := gatewaytest.Link(t, cfg, platform)
	if _, err := platform.Connect(context.Background(), link); err == nil || !strings.Contains(err.Error(), "BotFather") {
		t.Errorf("a token Telegram does not know gave %v", err)
	}
}
