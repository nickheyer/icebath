package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	signalconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/signal/config"
)

// fake simulates signal-cli's SSE stream and JSON-RPC endpoint for tests.
type fake struct {
	mu     sync.Mutex
	events []string
	calls  []map[string]any
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/v1/check":
		w.WriteHeader(http.StatusOK)
	case "/api/v1/events":
		w.Header().Set("Content-Type", "text/event-stream")
		f.mu.Lock()
		events := f.events
		f.events = nil
		f.mu.Unlock()
		for _, event := range events {
			fmt.Fprintf(w, "event:receive\ndata:%s\n\n", event)
		}
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	case "/api/v1/rpc":
		var call map[string]any
		json.NewDecoder(r.Body).Decode(&call)
		f.mu.Lock()
		f.calls = append(f.calls, call)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch call["method"] {
		case "send":
			if params := call["params"].(map[string]any); fmt.Sprint(params["recipient"]) == "[+1999]" {
				io.WriteString(w, `{"jsonrpc":"2.0","id":"1","error":{"code":-1,"message":"Unregistered user +1999"}}`)
				return
			}
			io.WriteString(w, `{"jsonrpc":"2.0","id":"1","result":{"timestamp":1700000009000}}`)
		case "getAttachment":
			io.WriteString(w, `{"jsonrpc":"2.0","id":"1","result":{"data":"aGk="}}`)
		default:
			io.WriteString(w, `{"jsonrpc":"2.0","id":"1","result":{}}`)
		}
	}
}

func (f *fake) made(method string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, call := range f.calls {
		if call["method"] == method {
			out = append(out, call["params"].(map[string]any))
		}
	}
	return out
}

func connected(t *testing.T, api *fake) (gateway.Connection, *gatewaytest.Heard) {
	t.Helper()
	server := httptest.NewServer(api)
	t.Cleanup(server.CloseClientConnections)
	cfg := gatewaytest.Config(t, signalconfig.Register, map[string]any{signalconfig.Account: "+1555", signalconfig.HTTPURL: server.URL})
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil) })
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn, heard
}

func TestReceive(t *testing.T) {
	api := &fake{events: []string{
		`{"envelope":{"sourceNumber":"+1777","sourceUuid":"u-ada","sourceName":"Ada","timestamp":1700000000000,"dataMessage":{"timestamp":1700000000000,` +
			`"message":"￼ hi ￼","groupInfo":{"groupId":"R1JQ","groupName":"Team"},"mentions":[{"start":0,"length":1,"number":"+1555"},` +
			`{"start":5,"length":1,"name":"Bob","number":"+1888"}],"attachments":[{"id":"att1","contentType":"audio/aac","filename":"v.aac","voiceNote":true}],` +
			`"quote":{"id":1699999999000,"authorNumber":"+1555","text":"earlier"}}}}`,
		`{"envelope":{"sourceNumber":"+1777","timestamp":1700000001000,"receiptMessage":{"isDelivery":true}}}`,
		`{"envelope":{"sourceNumber":"+1555","timestamp":1700000002000,"dataMessage":{"message":"my own"}}}`,
		`{"envelope":{"sourceNumber":"+1777","timestamp":1700000003000,"dataMessage":{"timestamp":1700000003000,"message":"direct"}}}`,
		`{"envelope":{"sourceNumber":"+1777","timestamp":1700000004000,"editMessage":{"targetSentTimestamp":1700000003000,` +
			`"dataMessage":{"timestamp":1700000004000,"message":"direct, reworded"}}}}`,
		`{"envelope":{"sourceNumber":"+1777","timestamp":1700000005000,"dataMessage":{"timestamp":1700000005000,` +
			`"groupInfo":{"groupId":"R1JQ"},"remoteDelete":{"timestamp":1700000000000}}}}`,
	}}
	conn, heard := connected(t, api)
	group := heard.Next(t)
	if group.ID != "1700000000000|+1777" || group.Chat.ID != "group:R1JQ" || group.Chat.Kind != gateway.Group || group.Chat.Title != "Team" {
		t.Errorf("unexpected group message: %+v", group)
	}
	if group.Text != "hi @Bob" || !group.Mentioned || group.Reply == nil || !group.Reply.Own || group.Reply.ID != "1699999999000|+1555" {
		t.Errorf("unexpected text/mention/reply: text=%q mentioned=%v reply=%+v", group.Text, group.Mentioned, group.Reply)
	}
	if group.From.ID != "+1777" || group.From.Aliases[0] != "u-ada" || len(group.Files) != 1 || group.Files[0].Kind != gateway.Voice {
		t.Errorf("unexpected sender or files: from=%+v files=%+v", group.From, group.Files)
	}
	body, err := conn.(gateway.Fetcher).Fetch(context.Background(), group.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(body); string(data) != "hi" {
		t.Errorf("unexpected fetched file bytes: %q", data)
	}
	if direct := heard.Next(t); direct.Text != "direct" || direct.Chat.ID != "+1777" || direct.Chat.Kind != gateway.Direct || !direct.Mentioned {
		t.Errorf("unexpected direct message: %+v", direct)
	}
	// Edits reuse the original message ID; remote deletes set Withdrawn.
	if changed := heard.Next(t); changed.ID != "1700000003000|+1777" || !changed.Edited || changed.Text != "direct, reworded" || changed.Chat.ID != "+1777" {
		t.Errorf("unexpected edited message: %+v", changed)
	}
	if gone := heard.Next(t); gone.ID != "1700000000000|+1777" || !gone.Withdrawn || gone.Chat.ID != "group:R1JQ" || gone.Text != "" {
		t.Errorf("unexpected deleted message: %+v", gone)
	}
}

func TestSend(t *testing.T) {
	api := &fake{}
	conn, _ := connected(t, api)
	ctx := context.Background()
	rendered := markup.Render("**bold** and `code` 😀 *it*", dialect())
	if plain, marks := ranges(rendered); plain != "bold and code 😀 it" || !reflect.DeepEqual(marks, []string{"0:4:BOLD", "9:4:MONOSPACE", "17:2:ITALIC"}) {
		t.Fatalf("unexpected ranges: plain=%q marks=%v", plain, marks)
	}
	if got := measure(rendered); got != 19 {
		t.Errorf("measure = %d, want 19", got)
	}
	sent, err := conn.Send(ctx, gateway.Chat{ID: "group:R1JQ", Kind: gateway.Group}, gateway.Outgoing{Text: rendered, Reply: "1700000000000|+1777"})
	if err != nil || sent.ID() != "1700000009000|+1555" {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	send := api.made("send")[0]
	if send["groupId"] != "R1JQ" || send["message"] != "bold and code 😀 it" || send["account"] != "+1555" ||
		send["quoteAuthor"] != "+1777" || send["quoteTimestamp"] != float64(1700000000000) || len(send["textStyle"].([]any)) != 3 {
		t.Errorf("unexpected send RPC params: %v", send)
	}
	if err := conn.(gateway.Editor).Edit(ctx, gateway.Chat{ID: "+1777"}, sent.ID(), gateway.Outgoing{Text: "new"}); err != nil {
		t.Fatal(err)
	}
	if edit := api.made("send")[1]; edit["editTimestamp"] != float64(1700000009000) || fmt.Sprint(edit["recipient"]) != "[+1777]" {
		t.Errorf("unexpected edit RPC params: %v", edit)
	}
	// Reacting to an invalid message ID returns Refusal.
	if err := conn.(gateway.Reactor).React(ctx, gateway.Chat{ID: "+1777"}, "nothing", "👀"); err == nil {
		t.Error("expected Refusal for invalid reaction target")
	} else if _, refused := err.(*gateway.Refusal); !refused {
		t.Errorf("expected Refusal, got %v", err)
	}
	if err := conn.(gateway.Reactor).React(ctx, gateway.Chat{ID: "+1777"}, "1700000000000|+1777", "👀"); err != nil {
		t.Fatal(err)
	}
	if mark := api.made("sendReaction")[0]; mark["emoji"] != "👀" || mark["targetAuthor"] != "+1777" || mark["remove"] != false {
		t.Errorf("unexpected sendReaction RPC params: %v", mark)
	}
	if err := conn.(gateway.Typer).Typing(ctx, gateway.Chat{ID: "+1777"}); err != nil || len(api.made("sendTyping")) != 1 {
		t.Errorf("unexpected Typing result: calls=%v err=%v", api.made("sendTyping"), err)
	}
	_, err = conn.Send(ctx, gateway.Chat{ID: "+1999"}, gateway.Outgoing{Text: "x"})
	if _, ok := err.(*gateway.Refusal); !ok {
		t.Errorf("expected Refusal for unregistered recipient, got %v", err)
	}
}

// TestSignalThrottling verifies rate limit errors yield the longest retry delay from the response or the error text, and that each
// account number keeps one upload budget.
func TestSignalThrottling(t *testing.T) {
	data := json.RawMessage(`{"response":{"results":[{"retryAfterSeconds":3},{"retryAfterSeconds":7}]}}`)
	if after, limited := throttling(rateLimited, "Rate limit", data); !limited || after != 7*time.Second {
		t.Errorf("throttling(results) = %v, %t, want 7s, true", after, limited)
	}
	if after, limited := throttling(0, "[429] Retry after 2.5 seconds", nil); !limited || after != 2500*time.Millisecond {
		t.Errorf("throttling(text) = %v, %t, want 2.5s, true", after, limited)
	}
	if after, limited := throttling(0, "unrelated failure", nil); limited {
		t.Errorf("throttling(unrelated) = %v, true, want false", after)
	}
	first, again, other := &account{number: "+15550000001"}, &account{number: "+15550000001"}, &account{number: "+15550000002"}
	if first.budget() != again.budget() || first.budget() == other.budget() {
		t.Error("expected one shared upload budget per account number")
	}
}
