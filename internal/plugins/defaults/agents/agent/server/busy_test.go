package server_test

import (
	"context"
	"strings"
	"testing"
	"time"

	agentslash "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// TestBusyQueueDecidesTheNextMessageOfARunningReply verifies that /busy queue, the agent's own command registered as compose registers
// it, sent while a reply runs, decides for the very next message of that session: it waits for the reply to end, acknowledged as
// queued, instead of redirecting the reply as the default mode does.
func TestBusyQueueDecidesTheNextMessageOfARunningReply(t *testing.T) {
	commands := slash.New()
	agent, _, _, wires, id := chattingWith(t, commands)
	agentslash.Register(&commands.Registry, agent, nil)
	wire := &gated{release: make(chan struct{})}
	wires.Register(wire)
	released := false
	release := func() {
		if !released {
			released = true
			close(wire.release)
		}
	}
	t.Cleanup(release)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := make(chan *agentv1.WatchResponse, 256)
	go agent.Watch(ctx, id, "", func(event *agentv1.WatchResponse) error {
		select {
		case events <- event:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	noted := func(what string, match func(*agentv1.Notice) bool) *agentv1.Notice {
		t.Helper()
		var others []string
		deadline := time.After(3 * time.Second)
		for {
			select {
			case event := <-events:
				if notice := event.GetNoted(); notice != nil {
					if match(notice) {
						return notice
					}
					others = append(others, notice.GetKind().String()+": "+notice.GetText())
				}
			case <-deadline:
				t.Fatalf("never noticed %s (other notices: %q)", what, others)
				return nil
			}
		}
	}
	if err := agent.Send(ctx, id, "first"); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); wire.requests() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the first message never reached the model")
		}
	}
	if err := agent.Send(ctx, id, "/busy queue"); err != nil {
		t.Fatal(err)
	}
	answer := noted("the answer of /busy queue", func(notice *agentv1.Notice) bool {
		return notice.GetCommand() == "/busy queue"
	})
	if answer.GetKind() != agentv1.NoticeKind_NOTICE_KIND_ANSWERED || !strings.Contains(answer.GetText(), "in this session") {
		t.Fatalf("/busy queue answered %s %q, want the session's new mode", answer.GetKind(), answer.GetText())
	}
	if err := agent.Send(ctx, id, "second"); err != nil {
		t.Fatal(err)
	}
	noted("the second message queued", func(notice *agentv1.Notice) bool {
		return notice.GetKind() == agentv1.NoticeKind_NOTICE_KIND_QUEUED
	})
	wire.mu.Lock()
	stopped := wire.stopped
	wire.mu.Unlock()
	if stopped != 0 {
		t.Errorf("the running reply was stopped %d times, want it left to finish", stopped)
	}
	release()
	for deadline := time.Now().Add(3 * time.Second); wire.requests() < 2; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the queued message never got a reply of its own")
		}
	}
}
