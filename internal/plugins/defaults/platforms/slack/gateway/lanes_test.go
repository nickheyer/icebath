package gateway

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// slotOpen reports whether slot is already open.
func slotOpen(slot <-chan struct{}) bool {
	select {
	case <-slot:
		return true
	default:
		return false
	}
}

// TestLanesKeepArrivalOrder verifies that a slash command hands over only after the command ahead of it in the same session, that a
// command finishing early never lets the one behind it pass, and that other sessions and the zero turn wait for nothing.
func TestLanesKeepArrivalOrder(t *testing.T) {
	var l lanes
	ctx := context.Background()
	first, second, third := l.take("T1\x00D1\x00"), l.take("T1\x00D1\x00"), l.take("T1\x00D1\x00")
	elsewhere := l.take("T1\x00C1\x00")
	if first.ahead != nil || second.ahead != first.slot || third.ahead != second.slot || elsewhere.ahead != nil {
		t.Fatal("turns of one session must queue behind each other, and another session must start its own lane")
	}
	// The second command ends before the first: its slot stays closed until the first hands over.
	l.release(ctx, second)
	if slotOpen(second.slot) {
		t.Fatal("a command that ended early let the command behind it pass the command ahead")
	}
	l.release(ctx, first)
	select {
	case <-third.ahead:
	case <-time.After(5 * time.Second):
		t.Fatal("the third command never got its turn after the commands ahead of it handed over")
	}
	third.wait(ctx)
	l.release(ctx, third)
	l.release(ctx, elsewhere)
	(turn{}).wait(ctx)
	l.release(ctx, turn{})
	l.mu.Lock()
	left := len(l.tails)
	l.mu.Unlock()
	if left != 0 {
		t.Errorf("lanes kept %d tails after every command handed over", left)
	}
}

// TestSlashAnchorReadsEveryPlace verifies that a slash command's thread comes from the top of the payload, from message, or from
// container, with a thread anchor preferred over a message anchor.
func TestSlashAnchorReadsEveryPlace(t *testing.T) {
	for want, fields := range map[string]map[string]any{
		"4.4": {"message": map[string]any{"thread_ts": "4.4", "message_ts": "5.5"}, "message_ts": "6.6"},
		"7.7": {"container": map[string]any{"thread_ts": "7.7"}, "message": map[string]any{"message_ts": "5.5"}},
		"5.5": {"message": map[string]any{"message_ts": "5.5"}},
		"":    {"command": "/model"},
	} {
		payload, _ := json.Marshal(fields)
		if got := anchor(payload); got != want {
			t.Errorf("anchor(%s) = %q, want %q", payload, got, want)
		}
	}
}

// TestNativeSlashKeepsSpacing verifies that a native slash command keeps its arguments exactly as typed, while /icebath still trims
// its subcommand.
func TestNativeSlashKeepsSpacing(t *testing.T) {
	a, _, _ := offline(t)
	if got := a.commanded("/model", "vendor/model-b   with  spaces ", "icebath"); got != "/model vendor/model-b   with  spaces " {
		t.Errorf("native command = %q, want its arguments as typed", got)
	}
	if got := a.commanded("/model", "   ", "icebath"); got != "/model" {
		t.Errorf("native command with blank arguments = %q, want /model", got)
	}
	if got := a.commanded("/icebath", "  new  ", "icebath"); got != "/new" {
		t.Errorf("/icebath subcommand = %q, want /new", got)
	}
}

// TestCommandInADirectThreadLeavesItUnread verifies that a command typed in a direct message thread does not use up the thread's
// catch-up, so the next message there still carries what the bot missed.
func TestCommandInADirectThreadLeavesItUnread(t *testing.T) {
	a, api, heard := offline(t)
	for _, said := range []struct{ ts, text string }{{"1700000002.000100", "/help"}, {"1700000003.000100", "hello again"}} {
		a.event(event(map[string]any{"type": "message", "user": "UADA", "channel": "D1", "channel_type": "im", "ts": said.ts,
			"thread_ts": "1700000001.000100", "text": said.text}))
		heard.Next(t)
	}
	// A read bounded by latest is a catch-up. The read of the thread's first message alone is none.
	reads := api.of("conversations.replies")
	caught := reads[:0]
	for _, read := range reads {
		if read.Get("latest") != "" {
			caught = append(caught, read)
		}
	}
	if len(caught) != 1 || caught[0].Get("latest") != "1700000003.000100" {
		t.Errorf("thread catch-up reads = %v, want one read for the message after the command", caught)
	}
}
