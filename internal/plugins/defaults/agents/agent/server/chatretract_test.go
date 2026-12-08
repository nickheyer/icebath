package server_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Wire whose first reply to a session waits until the test lets it go, so what is sent meanwhile has to wait
type gated struct {
	mu      sync.Mutex
	asked   int
	release chan struct{}
	// How many replies were stopped while they waited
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

// What the user's messages of the session say, each with the id its chat app knows it by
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

const takenBack = "[The user took this message back, so what it said is gone.]"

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
					t.Fatal("the first message was never sent to the model")
				}
			}
			// What is sent while the reply runs waits, and a message taken back while it waits is never read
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
					t.Fatalf("the session holds %q", got)
				}
			}
			if got[0] != "p1=first words" || got[1] != "p3=third words" {
				t.Fatalf("after a waiting message was taken back the session holds %q", got)
			}
			// One the agent read keeps its place and says it was taken back, which the windows of the session are told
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
			// The window is among those told once it was sent how the session stands
			select {
			case <-ready:
			case <-time.After(10 * time.Second):
				t.Fatal("the window never received the initial session state")
			}
			if err := chats.Retract(ctx, id, "p1", map[string]string{"third": "3rd"}); err != nil {
				t.Fatal(err)
			}
			if got := typed(t, store, id); len(got) != 2 || got[0] != "p1="+takenBack || got[1] != "p3=3rd words" {
				t.Fatalf("after a read message was taken back the session holds %q", got)
			}
			var told []string
			for len(told) < 2 {
				select {
				case message := <-changed:
					told = append(told, message.GetText())
				case <-time.After(10 * time.Second):
					t.Fatalf("the windows received only %q before the timeout", told)
				}
			}
			if strings.Join(told, "|") != takenBack+"|3rd words" {
				t.Errorf("the windows were told %q", told)
			}
			// A message nobody sent takes nothing back
			if err := chats.Retract(ctx, id, "p9", nil); err != nil {
				t.Fatal(err)
			}
			if got := typed(t, store, id); got[0] != "p1="+takenBack || got[1] != "p3=3rd words" {
				t.Errorf("a message nobody sent took something back: %q", got)
			}
		})
	}
}
