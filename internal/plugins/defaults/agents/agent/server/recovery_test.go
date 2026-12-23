package server_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Test reply containing an API key and phone number to verify redaction.
var (
	cutKey   = "ghp_" + strings.Repeat("Z", 36)
	cutPhone = "+15551234567"
	cutReply = "The deploy key is " + cutKey + " and the on-call phone is " + cutPhone + "."
)

// cutting stubs a stream that always hits the output limit and records replayed assistant messages.
type cutting struct {
	mu   sync.Mutex
	sent []string
}

func (w *cutting) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
		return cutter{wire: w, route: route}, nil
	}}
}

type cutter struct {
	wire  *cutting
	route provider.Route
}

func (c cutter) Route() provider.Route { return c.route }

func (c cutter) Stream(_ context.Context, request *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	if request.SessionID == "" {
		return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: `{"title": "Deploy"}`}, FinishReason: "stop"}, nil
	}
	c.wire.mu.Lock()
	for _, message := range request.Messages {
		if message.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
			c.wire.sent = append(c.wire.sent, message.GetText())
		}
	}
	c.wire.mu.Unlock()
	return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: cutReply}, FinishReason: "length"}, nil
}

// Verify truncated replies and continuation fragments redact API keys and optionally redact phone numbers.
func TestAReplyCutAtItsLengthIsKeptMasked(t *testing.T) {
	for _, shown := range []bool{false, true} {
		name := "phone numbers masked"
		if shown {
			name = "phone numbers shown"
		}
		t.Run(name, func(t *testing.T) {
			agent, cfg, store, wires, id := chatting(t)
			if shown {
				if err := cfg.In("default").Set(toolsconfig.RedactPhones, false); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			w := &cutting{}
			wires.Register(w)
			chats := agent.Chats()
			events, err := chats.Follow(ctx, id, true)
			if err != nil {
				t.Fatal(err)
			}
			ended := make(chan struct{})
			go func() {
				busy, told := false, false
				for event := range events {
					busy = busy || event.Busy
					if busy && event.Idle && !told {
						told = true
						close(ended)
					}
				}
			}()
			if err := chats.Send(ctx, id, gateway.Said{Text: "where is the deploy key?", ID: "p1"}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-ended:
			case <-time.After(15 * time.Second):
				t.Fatal("truncated reply did not finish within 15s")
			}
			messages, err := store.Messages(ctx, id, sessions.Model)
			if err != nil {
				t.Fatal(err)
			}
			var kept *sessionsv1.Message
			for _, m := range messages {
				if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
					kept = m
				}
			}
			if kept == nil {
				t.Fatalf("no assistant message found among %d messages", len(messages))
			}
			// Keys are always redacted. Phones are redacted unless RedactPhones is disabled.
			masked := func(text string) bool {
				return !strings.Contains(text, cutKey) && strings.Contains(text, cutPhone) == shown && strings.Contains(text, "The deploy key is ")
			}
			if kept.GetFinishReason() != "length" || !masked(kept.GetText()) {
				t.Errorf("stored reply = %q (finish_reason=%q), want redacted reply with finish_reason=length", kept.GetText(), kept.GetFinishReason())
			}
			w.mu.Lock()
			sent := append([]string(nil), w.sent...)
			w.mu.Unlock()
			if len(sent) == 0 {
				t.Fatal("expected replayed continuation fragments in provider requests")
			}
			for _, text := range sent {
				if !masked(text) {
					t.Errorf("unredacted continuation fragment sent to model: %q", text)
				}
			}
		})
	}
}
