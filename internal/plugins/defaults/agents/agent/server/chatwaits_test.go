package server_test

import (
	"context"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

func (w *gated) stops() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stopped
}

// TestChatsMessagesThatWait verifies that messages with Waits=true queue behind an active reply even in BusyInterrupt mode.
func TestChatsMessagesThatWait(t *testing.T) {
	for _, waits := range []bool{true, false} {
		name := map[bool]string{true: "waits", false: "stops"}[waits]
		t.Run(name, func(t *testing.T) {
			agent, cfg, store, wires, id := chatting(t)
			if err := cfg.In("default").Set(agentconfig.BusyInputMode, agentconfig.BusyInterrupt); err != nil {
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
			if err := chats.Send(ctx, id, gateway.Said{Text: "something waits elsewhere", ID: "w1", Waits: waits}); err != nil {
				t.Fatal(err)
			}
			if waits {
				// Deduplicate identical waiting messages while still queuing distinct ones.
				if err := chats.Send(ctx, id, gateway.Said{Text: "something waits elsewhere", ID: "w2", Waits: true}); err != nil {
					t.Fatal(err)
				}
				if err := chats.Send(ctx, id, gateway.Said{Text: "something else waits", ID: "w3", Waits: true}); err != nil {
					t.Fatal(err)
				}
			}
			if !waits {
				// When Waits=false, BusyInterrupt stops the active reply.
				for deadline := time.Now().Add(10 * time.Second); w.stops() == 0; time.Sleep(10 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatal("non-waiting message did not interrupt the active reply")
					}
				}
				return
			}
			time.Sleep(300 * time.Millisecond)
			if w.stops() != 0 || w.requests() != 1 {
				t.Fatalf("waiting message interrupted the reply: stopped=%d, asked=%d", w.stops(), w.requests())
			}
			close(w.release)
			var got []string
			for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				got = typed(t, store, id)
				messages, _ := store.Messages(ctx, id, sessions.Model)
				if len(got) == 3 && w.requests() >= 3 && len(messages) > 0 && messages[len(messages)-1].GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("session messages = %q after %d requests", got, w.requests())
				}
			}
			if got[0] != "p1=first words" || got[1] != "w1=something waits elsewhere" || got[2] != "w3=something else waits" || w.stops() != 0 {
				t.Errorf("got messages %q with stopped=%d", got, w.stops())
			}
		})
	}
}
