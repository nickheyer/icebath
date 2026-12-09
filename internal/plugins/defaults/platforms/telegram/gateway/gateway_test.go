package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/rs/zerolog"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	telegramconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// fake is a Bot API for the test: it gives out the updates once and records every call the bot makes
type fake struct {
	t       *testing.T
	mu      sync.Mutex
	updates []map[string]any
	calls   []call
	// refuse maps a method to the refusals it answers in turn, each used once
	refuse map[string][]string
	// results maps a method to the result it gives in place of the default result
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

// of returns the calls to the method that the bot made so far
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

// set connects a profile with the token and the given setting values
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
	// An edited message arrives with its new content under its first id
	if changed := heard.Next(t); changed.ID != "6" || !changed.Edited || changed.Text != "look again" || changed.Chat.ID != "77" || len(changed.Files) != 1 {
		t.Errorf("the changed message came as %+v", changed)
	}
	// The bot's own message never arrives, and the place the bot left off at is kept for the next start
	select {
	case extra := <-heard.Messages:
		t.Errorf("the bot's own message arrived: %+v", extra)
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
		t.Error("the message named the first chat topic, which Telegram refuses")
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
	// A mark on an id that Telegram does not use for messages is refused rather than dropped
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
		t.Errorf("the failure shows the token: %v", err)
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

// connectTo connects a profile with the token to the Bot API address and returns the failure, which every caller expects
func connectTo(t *testing.T, token, address string) error {
	t.Helper()
	cfg := gatewaytest.Config(t, telegramconfig.Register, map[string]any{telegramconfig.Token: token, telegramconfig.BaseURL: address})
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil) })
	link, _ := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err == nil {
		conn.Close()
		t.Fatal("the bot connected")
	}
	return err
}

// counting starts a server that counts its requests and answers each with a Bot API success
func counting(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	heard := new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		heard.Add(1)
		io.WriteString(w, `{"ok":true,"result":{"id":42,"username":"IceBot","first_name":"Ice"}}`)
	}))
	t.Cleanup(server.Close)
	return server, heard
}

// bouncing starts a server that redirects every request with the status to the same path on the other server, so the next address
// repeats the token in its path
func bouncing(t *testing.T, status int, other *httptest.Server) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, status)
	}))
	t.Cleanup(server.Close)
	return server
}

// The bot never follows a redirect from its Bot API server: the server on the other port never hears from the bot, and the failure gives
// the redirect target by host and port without the token
func TestCallsNeverFollowARedirect(t *testing.T) {
	const token = "123456:redirect-SECRET"
	for _, status := range []int{http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		other, heard := counting(t)
		err := connectTo(t, token, bouncing(t, status, other).URL)
		if heard.Load() != 0 {
			t.Errorf("%d: the other server got %d requests", status, heard.Load())
		}
		said := err.Error()
		if strings.Contains(said, token) || strings.Contains(said, "redirect-SECRET") {
			t.Errorf("%d: the failure shows the token: %s", status, said)
		}
		if !strings.Contains(said, strings.TrimPrefix(other.URL, "http://")) || !strings.Contains(said, fmt.Sprint(status)) {
			t.Errorf("%d: the failure does not say where the call went: %s", status, said)
		}
	}
}

// The bot never follows a redirect from its file server, and the download fails with the redirect status
func TestFilesNeverFollowARedirect(t *testing.T) {
	other, heard := counting(t)
	files := bouncing(t, http.StatusFound, other)
	conn, _, _ := set(t, &fake{t: t}, map[string]any{telegramconfig.FileURL: files.URL + "/file/bot"})
	_, err := conn.(gateway.Fetcher).Fetch(context.Background(), gateway.File{ID: "big", Size: 99})
	if status, ok := errors.AsType[*gateway.StatusError](err); !ok || status.Code != http.StatusFound {
		t.Fatalf("the download gave %v, want the redirect status", err)
	}
	if heard.Load() != 0 {
		t.Errorf("the other server got %d requests", heard.Load())
	}
	if strings.Contains(err.Error(), "TOKEN") {
		t.Errorf("the failure shows the token: %v", err)
	}
}

// The client for every request with the token returns a redirect as the answer, both on its own and with the ways to Telegram's own Bot
// API
func TestCallerRefusesRedirects(t *testing.T) {
	none := httpx.Env(func(string) string { return "" })
	quiet := zerolog.Nop()
	for name, client := range map[string]*http.Client{
		"direct": caller(none, nil),
		"ways":   caller(none, &paths{env: none, listed: []string{"203.0.113.7"}, log: &quiet}),
	} {
		other, heard := counting(t)
		home := bouncing(t, http.StatusFound, other)
		resp, err := client.Get(home.URL + "/bot123456:SECRET/getFile")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusFound || heard.Load() != 0 {
			t.Errorf("%s: the client answered %d after the other server got %d requests", name, resp.StatusCode, heard.Load())
		}
	}
}

// scrub takes the token out of every failure text in each escaped form, and the failure keeps its cause
func TestScrubKeepsTheCause(t *testing.T) {
	const token = "123456:a b"
	sent := &url.Error{Op: "Post", URL: "https://api.example.test/bot123456:a%20b/getMe", Err: context.DeadlineExceeded}
	got := scrub(sent, token)
	if strings.Contains(got.Error(), "a%20b") || strings.Contains(got.Error(), token) {
		t.Errorf("the timeout shows the token: %v", got)
	}
	if timeout, ok := errors.AsType[net.Error](got); !ok || !timeout.Timeout() || !errors.Is(got, context.DeadlineExceeded) {
		t.Errorf("the timeout lost its cause: %#v", got)
	}
	answered := fmt.Errorf("wrapped: %w", &wire.Error{Status: http.StatusBadGateway, Body: "no route for token=123456%3Aa+b"})
	got = scrub(answered, token)
	if failed, ok := errors.AsType[*wire.Error](got); !ok || strings.Contains(failed.Body, "a+b") {
		t.Errorf("the service answer lost its type or kept the token: %v", got)
	}
	if got = scrub(fmt.Errorf("dial /bot%s: refused", token), token); strings.Contains(got.Error(), token) {
		t.Errorf("a plain failure shows the token: %v", got)
	}
	clean := errors.New("connection refused")
	if scrub(clean, token) != clean || scrub(sent, "") != error(sent) {
		t.Error("a failure without the token changed")
	}
}

// A Bot API address that does not answer gives a failure without the token, which still carries the failed request
func TestUnreachableFailureHidesTheToken(t *testing.T) {
	const token = "123456:unreachable-SECRET"
	closed := httptest.NewServer(http.NotFoundHandler())
	address := closed.URL
	closed.Close()
	err := connectTo(t, token, address)
	if strings.Contains(err.Error(), "unreachable-SECRET") {
		t.Errorf("the failure shows the token: %v", err)
	}
	if _, ok := errors.AsType[*url.Error](err); !ok {
		t.Errorf("the failure lost the failed request: %#v", err)
	}
}

// A refusal with a description that repeats the call address shows the secret nowhere, stays a refusal with its method and code, keeps
// the bot id and ends as a sentence
func TestRefusalHidesTheToken(t *testing.T) {
	const token = "123456:refusal-SECRET-0123456789"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/getMe") {
			io.WriteString(w, `{"ok":true,"result":{"id":42,"username":"IceBot","first_name":"Ice"}}`)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": http.StatusBadRequest,
			"description": "Bad Request: no route for " + r.URL.Path + " or " + url.QueryEscape(r.URL.Path)})
	}))
	t.Cleanup(server.Close)
	err := connectTo(t, token, server.URL)
	refused, ok := errors.AsType[*failure](err)
	if !ok || refused.Method != "deleteWebhook" || refused.Code != http.StatusBadRequest {
		t.Fatalf("the refusal lost its method or code: %#v", err)
	}
	for _, said := range []string{err.Error(), refused.Description} {
		if strings.Contains(said, "refusal-SECRET") {
			t.Errorf("the refusal shows the token: %s", said)
		}
	}
	kept := refused.Description
	if !strings.Contains(kept, "/bot123456:.../deleteWebhook") || !strings.Contains(kept, "%2Fbot123456%3A...%2F") {
		t.Errorf("the refusal lost the bot id: %s", kept)
	}
	if !strings.HasPrefix(err.Error(), "Telegram refused deleteWebhook: Bad Request") || !strings.HasSuffix(err.Error(), ".") {
		t.Errorf("the refusal reads %q", err.Error())
	}
}

// scrub takes the secret out of a refusal and out of a path failure in place, so each keeps its type, its cause and the bot id, and it
// hides the secret in a text that repeats the secret without the bot id
func TestScrubCleansInPlace(t *testing.T) {
	const token = "123456:inplace-SECRET-0123456789"
	refused := &failure{Method: "sendMessage", Code: http.StatusTooManyRequests,
		Description: "Too Many Requests: /bot" + token + "/sendMessage", RetryAfter: 30}
	got := scrub(refused, token)
	failed, ok := errors.AsType[*failure](got)
	if !ok || failed != refused || failed.Description != "Too Many Requests: /bot123456:.../sendMessage" || failed.RetryAfter != 30 {
		t.Errorf("the refusal came back as %#v", got)
	}
	if _, waits := errors.AsType[*gateway.Later](later(got)); !waits {
		t.Errorf("the flood wait came back as %#v", later(got))
	}
	read := fmt.Errorf("wrapped: %w", &fs.PathError{Op: "read", Path: "/srv/bot-api/" + token + "/photos/file_1.jpg", Err: fs.ErrClosed})
	got = scrub(read, token)
	path, ok := errors.AsType[*fs.PathError](got)
	if !ok || !errors.Is(got, fs.ErrClosed) || path.Path != "/srv/bot-api/123456:.../photos/file_1.jpg" {
		t.Errorf("the path failure came back as %#v", got)
	}
	if strings.Contains(got.Error(), "inplace-SECRET") {
		t.Errorf("the path failure shows the token: %v", got)
	}
	// An address parser that reads the secret as a port quotes the secret without the bot id
	port := errors.New(`invalid port ":inplace-SECRET-0123456789" after host`)
	if got = scrub(port, token); strings.Contains(got.Error(), "inplace-SECRET") {
		t.Errorf("a failure that quotes only the secret shows it: %v", got)
	}
}

// A refusal text ends as a sentence: a period goes after a description without an end mark, and a blank description gives the code
// instead
func TestRefusalIsASentence(t *testing.T) {
	for _, c := range []struct {
		refused failure
		want    string
	}{
		{failure{Method: "getMe", Code: http.StatusUnauthorized, Description: "Unauthorized"}, "Telegram refused getMe: Unauthorized."},
		{failure{Method: "sendMessage", Code: http.StatusBadRequest, Description: "Bad Request: chat not found."},
			"Telegram refused sendMessage: Bad Request: chat not found."},
		{failure{Method: "getChat", Code: http.StatusBadRequest, Description: " Bad Request: chat gone? "},
			"Telegram refused getChat: Bad Request: chat gone?"},
		{failure{Method: "getFile", Code: http.StatusBadGateway, Description: " "}, "Telegram refused getFile: 502."},
	} {
		if got := c.refused.Error(); got != c.want {
			t.Errorf("%+v gave %q, want %q", c.refused, got, c.want)
		}
	}
}

// A file that an upload can't open or read fails the call with the file failure, which never claims that Telegram could not be
// reached, and the call never goes out
func TestUploadFailureIsTheFile(t *testing.T) {
	api := &fake{t: t}
	conn, _, _ := connected(t, api)
	broken := errors.New("the disk failed")
	for _, c := range []struct {
		name string
		open func() (io.ReadCloser, error)
		want error
	}{
		{"open", func() (io.ReadCloser, error) { return os.Open(filepath.Join(t.TempDir(), "gone.txt")) }, fs.ErrNotExist},
		{"read", func() (io.ReadCloser, error) { return io.NopCloser(iotest.ErrReader(broken)), nil }, broken},
	} {
		err := conn.(*bot).upload(context.Background(), "sendDocument", map[string]string{"chat_id": "7"},
			[]enclosure{{part: wire.Part{Field: "document", Name: "note.txt"}, open: c.open}}, nil)
		if err == nil || strings.Contains(err.Error(), "could not be reached") {
			t.Errorf("%s: the upload gave %v", c.name, err)
		}
		if _, local := errors.AsType[*unread](err); !local || !errors.Is(err, c.want) {
			t.Errorf("%s: the upload lost the file failure: %#v", c.name, err)
		}
	}
	if sent := api.of("sendDocument"); len(sent) != 0 {
		t.Errorf("the Bot API got %d uploads", len(sent))
	}
}

// A result of the wrong type fails the call with a sentence about the method, and the decoding failure stays in the chain
func TestUnreadableResult(t *testing.T) {
	api := &fake{t: t, results: map[string]string{"getChat": `"no chat"`}}
	conn, _, _ := connected(t, api)
	_, err := conn.(*bot).Describe(context.Background(), "7")
	if err == nil || !strings.HasPrefix(err.Error(), "Telegram answered getChat with a result that the bot could not read: ") {
		t.Fatalf("the result gave %v", err)
	}
	if _, decoded := errors.AsType[*json.UnmarshalTypeError](err); !decoded {
		t.Errorf("the failure lost the decoding failure: %#v", err)
	}
}

// The connected bot sends its calls through the Telegram proxy setting in place of the profile proxy, by the rule in reach
func TestConnectUsesTheTelegramProxy(t *testing.T) {
	blankTelegram(t)
	api := &fake{t: t}
	proxy := httptest.NewServer(api)
	t.Cleanup(proxy.Close)
	cfg := gatewaytest.Config(t, telegramconfig.Register, map[string]any{telegramconfig.Token: "TOKEN",
		telegramconfig.BaseURL: "http://bot-api.example.test", telegramconfig.Proxy: proxy.URL})
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil) })
	link, _ := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if me, hooks := api.of("getMe"), api.of("deleteWebhook"); len(me) != 1 || len(hooks) != 1 {
		t.Errorf("the proxy got %d getMe and %d deleteWebhook calls", len(me), len(hooks))
	}
}

// floodRefusal is the Bot API answer to a call that has to wait the seconds given
func floodRefusal(seconds int) string {
	return fmt.Sprintf(`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after %d","parameters":{"retry_after":%d}}`,
		seconds, seconds)
}

// A flood wait short enough to sit out fails the call at once with Telegram's refusal and the wait it asked for when the wait would end
// after the caller's deadline: a call with a second and a half left gets a wait of one second, which the bot sits out for two, and a call
// within the five seconds that Close gives the offline status gets the longest wait the bot sits out. Neither call waits for its
// deadline, and neither sends the call again
func TestFloodWaitPastTheDeadlineFailsAtOnce(t *testing.T) {
	api := &fake{t: t, refuse: map[string][]string{"getChat": {floodRefusal(1), floodRefusal(floodWait)}}}
	conn, _, _ := connected(t, api)
	for i, c := range []struct {
		seconds int
		within  time.Duration
	}{{1, 1500 * time.Millisecond}, {floodWait, 5 * time.Second}} {
		ctx, cancel := context.WithTimeout(context.Background(), c.within)
		err := conn.(*bot).call(ctx, "getChat", map[string]any{"chat_id": 7}, nil)
		ended := ctx.Err()
		cancel()
		refused, ok := errors.AsType[*failure](err)
		if !ok || refused.Method != "getChat" || refused.Code != http.StatusTooManyRequests || refused.RetryAfter != c.seconds {
			t.Errorf("%d: the flood wait gave %#v", c.seconds, err)
		}
		if asked := len(api.of("getChat")); ended != nil || asked != i+1 {
			t.Errorf("%d: the call ended with its context (%v) after %d requests in all", c.seconds, ended, asked)
		}
	}
}
