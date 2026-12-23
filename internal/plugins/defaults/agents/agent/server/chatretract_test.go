package server_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// gated blocks the first session reply until the test releases it so subsequent messages queue or steer.
type gated struct {
	mu      sync.Mutex
	asked   int
	release chan struct{}
	// Number of replies canceled while waiting.
	stopped int
}

func (w *gated) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
		return gate{wire: w, route: route}, nil
	}}
}

type gate struct {
	wire  *gated
	route provider.Route
}

func (c gate) Route() provider.Route { return c.route }

func (c gate) Stream(ctx context.Context, request *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	if request.SessionID == "" {
		return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: `{"title": "Greeting"}`}, FinishReason: "stop"}, nil
	}
	c.wire.mu.Lock()
	c.wire.asked++
	first := c.wire.asked == 1
	c.wire.mu.Unlock()
	if first {
		select {
		case <-c.wire.release:
		case <-ctx.Done():
			c.wire.mu.Lock()
			c.wire.stopped++
			c.wire.mu.Unlock()
			return nil, ctx.Err()
		}
	}
	return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "ok"}, FinishReason: "stop"}, nil
}

func (w *gated) requests() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.asked
}

// typed returns user message texts prefixed with their platform IDs.
func typed(t *testing.T, store sessions.Store, id string) []string {
	t.Helper()
	messages, err := store.Messages(context.Background(), id, sessions.Display)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range messages {
		if m.GetRole() == sessionsv1.Role_ROLE_USER {
			out = append(out, m.GetPlatformId()+"="+m.GetText())
		}
	}
	return out
}

const takenBack = "[Message retracted by the user.]"

func TestChatsTakeMessagesBack(t *testing.T) {
	for _, mode := range []string{agentconfig.BusyQueue, agentconfig.BusySteer} {
		t.Run(mode, func(t *testing.T) {
			agent, cfg, store, wires, id := chatting(t)
			if err := cfg.In("default").Set(agentconfig.BusyInputMode, mode); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			w := &gated{release: make(chan struct{})}
			wires.Register(w)
			chats := agent.Chats()
			if err := chats.Send(ctx, id, gateway.Said{Text: "first words", ID: "p1"}); err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(10 * time.Second); w.requests() == 0; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("first message was never sent to the model")
				}
			}
			// Messages sent while a reply is running wait, and retracting a waiting message drops it before execution.
			for _, said := range []gateway.Said{{Text: "second words, a secret", ID: "p2"}, {Text: "third words", ID: "p3"}} {
				if err := chats.Send(ctx, id, said); err != nil {
					t.Fatal(err)
				}
			}
			if err := chats.Retract(ctx, id, "p2", nil); err != nil {
				t.Fatal(err)
			}
			close(w.release)
			var got []string
			for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				got = typed(t, store, id)
				messages, _ := store.Messages(ctx, id, sessions.Model)
				if len(got) == 2 && len(messages) > 0 && messages[len(messages)-1].GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("session messages = %q", got)
				}
			}
			if got[0] != "p1=first words" || got[1] != "p3=third words" {
				t.Fatalf("after retracting waiting message, session messages = %q", got)
			}
			// Retracting an already-read message replaces its text in place and notifies session watchers.
			watching, stop := context.WithCancel(ctx)
			defer stop()
			ready := make(chan struct{})
			var once sync.Once
			changed := make(chan *sessionsv1.Message, 4)
			go agent.Watch(watching, id, "window", func(event *agentv1.WatchResponse) error {
				if event.GetState() != nil {
					once.Do(func() { close(ready) })
				}
				if message := event.GetChanged(); message != nil {
					changed <- message
				}
				return nil
			})
			// Wait for the initial Watch state before retracting.
			select {
			case <-ready:
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for initial session state")
			}
			if err := chats.Retract(ctx, id, "p1", map[string]string{"third": "3rd"}); err != nil {
				t.Fatal(err)
			}
			if got := typed(t, store, id); len(got) != 2 || got[0] != "p1="+takenBack || got[1] != "p3=3rd words" {
				t.Fatalf("after retracting read message, session messages = %q", got)
			}
			var told []string
			for len(told) < 2 {
				select {
				case message := <-changed:
					told = append(told, message.GetText())
				case <-time.After(10 * time.Second):
					t.Fatalf("watchers received only %q before timeout", told)
				}
			}
			if strings.Join(told, "|") != takenBack+"|3rd words" {
				t.Errorf("watchers received %q", told)
			}
			// Retracting an unknown message ID is a no-op.
			if err := chats.Retract(ctx, id, "p9", nil); err != nil {
				t.Fatal(err)
			}
			if got := typed(t, store, id); got[0] != "p1="+takenBack || got[1] != "p3=3rd words" {
				t.Errorf("retracting unknown message modified session: %q", got)
			}
		})
	}
}
