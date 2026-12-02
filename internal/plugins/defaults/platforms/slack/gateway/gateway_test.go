package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/slack-go/slack"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	slackconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/slack/config"
)

// A Slack of the test's own, which keeps the forms the app posts to each method
type fake struct {
	mu    sync.Mutex
	calls map[string][]url.Values
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method := strings.TrimPrefix(r.URL.Path, "/")
	r.ParseForm()
	f.mu.Lock()
	f.calls[method] = append(f.calls[method], r.Form)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch method {
	case "users.info":
		if r.Form.Get("user") == "UBOT2" {
			io.WriteString(w, `{"ok":true,"user":{"id":"UBOT2","name":"otherbot","is_bot":true,"profile":{"display_name":"Other"}}}`)
			return
		}
		io.WriteString(w, `{"ok":true,"user":{"id":"UADA","name":"ada","real_name":"Ada L","profile":{"display_name":"Ada","email":"ada@example.com"}}}`)
	case "conversations.info":
		if strings.HasPrefix(r.Form.Get("channel"), "D") {
			io.WriteString(w, `{"ok":true,"channel":{"id":"D1","is_im":true}}`)
			return
		}
		io.WriteString(w, `{"ok":true,"channel":{"id":"C1","name":"general","is_channel":true}}`)
	case "chat.postMessage":
		if r.Form.Get("channel") == "CGONE" {
			io.WriteString(w, `{"ok":false,"error":"channel_not_found"}`)
			return
		}
		io.WriteString(w, `{"ok":true,"channel":"C1","ts":"1700000001.000200"}`)
	default:
		io.WriteString(w, `{"ok":true,"channel":"C1","ts":"1700000001.000200"}`)
	}
}

func (f *fake) of(method string) []url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[method]
}

func offline(t *testing.T) (*app, *fake, *gatewaytest.Heard) {
	t.Helper()
	api := &fake{calls: map[string][]url.Values{}}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	cfg := gatewaytest.Config(t, slackconfig.Register, map[string]any{slackconfig.BotToken: "xoxb-1", slackconfig.AppToken: "xapp-1"})
	platform := gatewaytest.Platform(t, Register)
	if !platform.Ready(cfg) {
		t.Fatal("a profile with both tokens is not ready")
	}
	link, heard := gatewaytest.Link(t, cfg, platform)
	return &app{link: link, api: slack.New("xoxb-1", slack.OptionAPIURL(server.URL+"/")), token: "xoxb-1", user: "UBOT", bot: "BBOT",
		team: "T1", name: "icebath", people: map[string]known[gateway.Person]{}, channels: map[string]known[gateway.Chat]{},
		answers: map[string]string{}}, api, heard
}

func event(fields map[string]any) json.RawMessage {
	data, _ := json.Marshal(map[string]any{"team_id": "T1", "event": fields})
	return data
}

func TestEvent(t *testing.T) {
	a, _, heard := offline(t)
	a.event(event(map[string]any{"type": "message", "user": "UADA", "channel": "C1", "channel_type": "channel", "ts": "1700000000.000100",
		"thread_ts": "1699999999.000100", "text": "<@UBOT> see <https://example.com|the docs> &amp; ask <@UBOT2> in <#C2|random>",
		"files": []map[string]any{{"name": "a.png", "mimetype": "image/png", "size": 9, "url_private_download": "https://files/a.png"}}}))
	got := heard.Next(t)
	if got.ID != "1700000000.000100" || got.Chat.ID != "C1" || got.Chat.Kind != gateway.Channel || got.Chat.Thread != "1699999999.000100" ||
		got.Chat.Title != "#general" || got.Chat.Scope != "T1" {
		t.Errorf("the message came in %+v with id %s", got.Chat, got.ID)
	}
	if got.Text != "see the docs (https://example.com) & ask @Other in #random" || !got.Mentioned || got.Others {
		t.Errorf("the text came as %q, mentioned %v, others %v", got.Text, got.Mentioned, got.Others)
	}
	if got.From.Name != "Ada" || len(got.From.Aliases) != 2 || got.From.Aliases[1] != "ada@example.com" {
		t.Errorf("the sender came as %+v", got.From)
	}
	if len(got.Files) != 1 || got.Files[0].Kind != gateway.Image || got.Files[0].ID != "https://files/a.png" {
		t.Errorf("the file came as %+v", got.Files)
	}

	// The app's own messages, a change that carries no message and notes never arrive; a direct chat needs no name
	a.event(event(map[string]any{"type": "message", "user": "UBOT", "channel": "C1", "ts": "1.1", "text": "mine"}))
	a.event(event(map[string]any{"type": "message", "bot_id": "BBOT", "channel": "C1", "ts": "1.2", "text": "mine too"}))
	a.event(event(map[string]any{"type": "message", "subtype": "message_changed", "user": "UADA", "channel": "C1", "ts": "1.3", "text": "edit"}))
	a.event(event(map[string]any{"type": "message", "user": "UADA", "channel": "D1", "channel_type": "im", "ts": "1.4", "text": "hi"}))
	direct := heard.Next(t)
	if direct.ID != "1.4" || direct.Chat.Kind != gateway.Direct || !direct.Mentioned || direct.Chat.Thread != "" {
		t.Errorf("the direct message came as %+v", direct)
	}
}

// A message its writer changed arrives as it stands now, one taken back as one that is gone, and the preview of a link changes nothing
func TestChangedAndDeleted(t *testing.T) {
	a, _, heard := offline(t)
	a.event(event(map[string]any{"type": "message", "subtype": "message_changed", "channel": "C1", "channel_type": "channel", "ts": "1700000009.000100",
		"message":          map[string]any{"type": "message", "user": "UADA", "ts": "1700000000.000100", "text": "<@UBOT> now it names you", "edited": map[string]any{"user": "UADA", "ts": "1700000009.000000"}},
		"previous_message": map[string]any{"type": "message", "user": "UADA", "ts": "1700000000.000100", "text": "it named nobody"}}))
	got := heard.Next(t)
	if got.ID != "1700000000.000100" || !got.Edited || !got.Mentioned || got.Text != "now it names you" || got.Chat.ID != "C1" || got.Chat.Kind != gateway.Channel {
		t.Errorf("the changed message came as %+v", got)
	}
	a.event(event(map[string]any{"type": "message", "subtype": "message_changed", "channel": "C1", "channel_type": "channel", "ts": "1700000010.000100",
		"message": map[string]any{"type": "message", "user": "UADA", "ts": "1700000001.000100", "text": "https://example.com", "attachments": []any{map[string]any{"title": "Example"}}}}))
	a.event(event(map[string]any{"type": "message", "subtype": "message_deleted", "channel": "C1", "channel_type": "channel", "ts": "1700000011.000100",
		"deleted_ts": "1700000000.000100", "previous_message": map[string]any{"type": "message", "user": "UADA", "ts": "1700000000.000100", "text": "gone"}}))
	if gone := heard.Next(t); gone.ID != "1700000000.000100" || !gone.Withdrawn || gone.Chat.ID != "C1" || gone.Text != "" {
		t.Errorf("the message taken back came as %+v", gone)
	}
	select {
	case stray := <-heard.Messages:
		t.Errorf("the preview of a link came as a message: %+v", stray)
	default:
	}
}

func TestPressedAndSlashed(t *testing.T) {
	a, _, heard := offline(t)
	answered := make(chan map[string]any, 1)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		answered <- body
	}))
	defer hook.Close()
	press, _ := json.Marshal(map[string]any{"type": "block_actions", "response_url": hook.URL, "user": map[string]any{"id": "UADA"},
		"team": map[string]any{"id": "T1"}, "container": map[string]any{"channel_id": "C1", "message_ts": "5.5", "thread_ts": "4.4"},
		"actions": []map[string]any{{"action_id": "b0_0", "block_id": "row0", "type": "button", "value": "ap:x:once"}}})
	a.pressed(press)
	got := heard.Next(t)
	if got.Press == nil || got.Press.Data != "ap:x:once" || got.Press.Message != "5.5" || got.Chat.Thread != "4.4" {
		t.Fatalf("the press came as %+v in %+v", got.Press, got.Chat)
	}
	if err := a.Acknowledge(context.Background(), *got.Press, "Too late."); err != nil {
		t.Fatal(err)
	}
	if body := <-answered; body["text"] != "Too late." || body["response_type"] != "ephemeral" {
		t.Errorf("the press was answered with %v", body)
	}

	for typed, want := range map[string]string{"new": "/new", "": "/help"} {
		command, _ := json.Marshal(map[string]any{"command": "/icebath", "text": typed, "channel_id": "C1", "user_id": "UADA", "trigger_id": "t" + typed})
		a.slashed(command)
		if got := heard.Next(t); got.Text != want || !got.Mentioned {
			t.Errorf("/icebath %q came as %q", typed, got.Text)
		}
	}
	other, _ := json.Marshal(map[string]any{"command": "/model", "text": "fast", "channel_id": "C1", "user_id": "UADA", "trigger_id": "t9"})
	a.slashed(other)
	if got := heard.Next(t); got.Text != "/model fast" {
		t.Errorf("/model fast came as %q", got.Text)
	}
}

func TestSend(t *testing.T) {
	a, api, _ := offline(t)
	ctx := context.Background()
	sent, err := a.Send(ctx, gateway.Chat{ID: "C1", Thread: "4.4"}, gateway.Outgoing{Text: "*hi*",
		Buttons: [][]gateway.Button{{{Label: "Yes", Data: "y"}}}})
	if err != nil || sent.ID() != "1700000001.000200" {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	posts := api.of("chat.postMessage")
	if len(posts) != 1 || posts[0].Get("channel") != "C1" || posts[0].Get("thread_ts") != "4.4" || posts[0].Get("text") != "*hi*" {
		t.Fatalf("the message went as %v", posts)
	}
	if blocks := posts[0].Get("blocks"); !strings.Contains(blocks, `"value":"y"`) || !strings.Contains(blocks, `"text":"*hi*"`) {
		t.Errorf("the buttons went as %s", blocks)
	}
	_, err = a.Send(ctx, gateway.Chat{ID: "CGONE"}, gateway.Outgoing{Text: "x"})
	if _, ok := err.(*gateway.Refusal); !ok {
		t.Errorf("a channel that is gone gave %v, want a refusal for good", err)
	}
	// An emoji is known by the name Slack gives it, written out or told here, and one with no name is refused rather than dropped
	for emoji, want := range map[string]string{"👀": "eyes", "🦄": "unicorn", ":Thumbsup:": "thumbsup", "party_parrot": "party_parrot", ":wave::skin-tone-3:": "wave::skin-tone-3"} {
		if name, ok := named(emoji); !ok || name != want {
			t.Errorf("the emoji %s is named %q, %v", emoji, name, ok)
		}
	}
	if err := a.React(ctx, gateway.Chat{ID: "C1"}, "5.5", "ツ"); err == nil {
		t.Error("an emoji Slack has no name for here was taken")
	} else if _, refused := err.(*gateway.Refusal); !refused || !strings.Contains(err.Error(), "Write its name") {
		t.Errorf("an emoji with no name gave %v", err)
	}
	if err := a.Unreact(ctx, gateway.Chat{ID: "C1"}, "5.5", "two words"); err == nil {
		t.Error("a mark of no name was said to be off")
	}
	if err := a.React(ctx, gateway.Chat{ID: "C1"}, "5.5", "👀"); err != nil {
		t.Fatal(err)
	}
	if marks := api.of("reactions.add"); len(marks) != 1 || marks[0].Get("name") != "eyes" || marks[0].Get("timestamp") != "5.5" {
		t.Errorf("the mark went as %v", marks)
	}
	if err := a.Edit(ctx, gateway.Chat{ID: "C1"}, "5.5", gateway.Outgoing{Text: "new"}); err != nil {
		t.Fatal(err)
	}
	if edits := api.of("chat.update"); len(edits) != 1 || edits[0].Get("ts") != "5.5" || edits[0].Get("text") != "new" {
		t.Errorf("the edit went as %v", edits)
	}
	thread, err := a.Thread(ctx, gateway.Chat{ID: "C1"}, "9.9", "anything")
	if err != nil || thread.Thread != "9.9" {
		t.Errorf("a thread under a message is %+v, %v", thread, err)
	}
}
