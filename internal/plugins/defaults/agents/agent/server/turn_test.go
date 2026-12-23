package server_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// refusing is a mock transport that rejects every session reply via content_filter or a safety API error.
type refusing struct {
	failing bool
}

func (w refusing) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
		return refuser{wire: w, route: route}, nil
	}}
}

type refuser struct {
	wire  refusing
	route provider.Route
}

func (c refuser) Route() provider.Route { return c.route }

func (c refuser) Stream(_ context.Context, request *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	if request.SessionID == "" {
		return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: `{"title": "Greeting"}`}, FinishReason: "stop"}, nil
	}
	if c.wire.failing {
		return nil, &provider.APIError{Provider: c.route.Provider, Model: request.Model, Kind: provider.ErrContentFilter, Message: "flagged as unsafe"}
	}
	return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "flagged as unsafe"}, FinishReason: "content_filter"},
		nil
}

// Test credentials and phone numbers injected into simulated model replies.
var (
	replyKey   = "ghp_" + "Ab3Cd4Ef5Gh6Ij7Kl8Mn9Op0Qr1St2Uv3Wx"
	replyPhone = "+15557654321"
)

// Wire that answers with complete replies, truncated-then-continued replies ("cut"), or unknown tool calls until summary ("summed"),
// recording all assistant texts sent back in subsequent requests.
type replying struct {
	how  string
	mu   sync.Mutex
	sent []string
}

func (w *replying) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
		return replier{wire: w, route: route}, nil
	}}
}

type replier struct {
	wire  *replying
	route provider.Route
}

func (c replier) Route() provider.Route { return c.route }

func (c replier) Stream(_ context.Context, request *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	answer := func(text, finish string) (*provider.Response, error) {
		return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text}, FinishReason: finish}, nil
	}
	if request.SessionID == "" {
		return answer(`{"title": "Deploy"}`, "stop")
	}
	// Detect prior continuation and step-limit summary prompts in request messages.
	continued, summing := false, false
	c.wire.mu.Lock()
	for _, message := range request.Messages {
		switch message.GetRole() {
		case sessionsv1.Role_ROLE_ASSISTANT:
			c.wire.sent = append(c.wire.sent, message.GetText())
			continued = continued || strings.HasPrefix(message.GetText(), "The deploy key is ")
		case sessionsv1.Role_ROLE_USER:
			summing = summing || strings.Contains(message.GetText(), "maximum number of tool-calling iterations")
		}
	}
	c.wire.mu.Unlock()
	switch {
	case c.wire.how == "cut" && !continued:
		return answer("The deploy key is "+replyKey, "length")
	case c.wire.how == "cut":
		return answer(" and that is all.", "stop")
	case c.wire.how == "summed" && !summing:
		return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "c1",
			Name: "zzqq_nothing", Arguments: "{}"}}}, FinishReason: "tool_calls"}, nil
	}
	return answer("The deploy key is "+replyKey+" and the on-call phone is "+replyPhone+".", "stop")
}

// Stored and replayed model replies redact API keys always, and phone numbers unless RedactPhones is disabled.
func TestTheModelsRepliesAreKeptMasked(t *testing.T) {
	for _, c := range []struct {
		name, how string
		shown     bool
		// Expected substring after the redacted key.
		after string
	}{
		{"whole", "", false, " and the on-call phone is +155"},
		{"whole with phone numbers shown", "", true, " and the on-call phone is " + replyPhone + "."},
		{"cut and finished", "cut", false, " and that is all."},
		{"summed up at the step limit", "summed", false, " and the on-call phone is +155"},
	} {
		t.Run(c.name, func(t *testing.T) {
			agent, cfg, store, wires, id := chatting(t)
			settings := cfg.In("default")
			if c.shown {
				if err := settings.Set(toolsconfig.RedactPhones, false); err != nil {
					t.Fatal(err)
				}
			}
			if c.how == "summed" {
				if err := settings.Set(agentconfig.MaxTurns, 1); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			w := &replying{how: c.how}
			wires.Register(w)
			chats := agent.Chats()
			events, err := chats.Follow(ctx, id, true)
			if err != nil {
				t.Fatal(err)
			}
			ended := make(chan struct{}, 4)
			go func() {
				busy := false
				for event := range events {
					switch {
					case event.Busy:
						busy = true
					case busy && event.Idle:
						busy = false
						ended <- struct{}{}
					}
				}
			}()
			// Two turns so the second request replays the first assistant reply.
			for _, said := range []gateway.Said{{Text: "where is the deploy key?", ID: "p1"}, {Text: "and the phone?", ID: "p2"}} {
				if err := chats.Send(ctx, id, said); err != nil {
					t.Fatal(err)
				}
				select {
				case <-ended:
				case <-time.After(15 * time.Second):
					t.Fatalf("reply to %q timed out", said.Text)
				}
			}
			messages, err := store.Messages(ctx, id, sessions.Model)
			if err != nil {
				t.Fatal(err)
			}
			var replies []string
			for _, m := range messages {
				if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && m.GetText() != "" {
					replies = append(replies, m.GetText())
				}
			}
			if !slices.ContainsFunc(replies, func(text string) bool {
				return strings.HasPrefix(text, "The deploy key is ") && strings.Contains(text, c.after)
			}) {
				t.Fatalf("got replies %q", replies)
			}
			w.mu.Lock()
			sent := slices.Clone(w.sent)
			w.mu.Unlock()
			if len(sent) == 0 {
				t.Fatal("expected assistant reply to be replayed in subsequent request")
			}
			for _, text := range slices.Concat(replies, sent) {
				if strings.Contains(text, replyKey) || strings.Contains(text, replyPhone) != (c.shown && strings.Contains(text, "phone is")) {
					t.Errorf("unredacted or unexpected reply text: %q", text)
				}
			}
		})
	}
}

// Safety-filter-refused turns remove the turn from model history, keep the user message visible with the refusal notice,
// exclude refusal text from storage, and notify the chat with the provider failure reason.
func TestARefusedTurnLeavesWhatTheModelReads(t *testing.T) {
	for _, failing := range []bool{false, true} {
		name := "finish reason"
		if failing {
			name = "failed request"
		}
		t.Run(name, func(t *testing.T) {
			agent, _, store, wires, id := chatting(t)
			ctx := context.Background()
			wires.Register(refusing{failing: failing})
			chats := agent.Chats()
			events, err := chats.Follow(ctx, id, true)
			if err != nil {
				t.Fatal(err)
			}
			told := make(chan string, 1)
			go func() {
				for event := range events {
					if strings.Contains(event.Notice, "taken out of the conversation") {
						select {
						case told <- event.Notice:
						default:
						}
					}
				}
			}()
			if err := chats.Send(ctx, id, gateway.Said{Text: "the blocked ask", ID: "p1"}); err != nil {
				t.Fatal(err)
			}
			select {
			case notice := <-told:
				if !strings.Contains(notice, "safety filter") || !strings.Contains(notice, "flagged as unsafe") {
					t.Errorf("got chat notice %q", notice)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("timed out waiting for refused-turn notice")
			}
			model, err := store.Messages(ctx, id, sessions.Model)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range model {
				if m.GetRole() != sessionsv1.Role_ROLE_SYSTEM {
					t.Errorf("unexpected %s message in model view: %q", m.GetRole(), m.GetText())
				}
			}
			shown, err := store.Messages(ctx, id, sessions.Display)
			if err != nil {
				t.Fatal(err)
			}
			if len(shown) != 1 || shown[0].GetText() != "the blocked ask" || shown[0].GetPlatformId() != "p1" ||
				shown[0].GetDisplay() != sessions.RefusedKind || !strings.Contains(shown[0].GetRefused(), "safety filter") {
				t.Fatalf("got displayed messages %v", shown)
			}
			all, err := store.Messages(ctx, id, sessions.All)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range all {
				if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
					t.Errorf("unexpected stored assistant reply %q", m.GetText())
				}
			}
		})
	}
}
