package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// hosting is a mock messaging host recording Post and Mark calls.
type hosting struct {
	on     bool
	places []gateway.Place
	asked  []string
	posted gateway.Posted
	fail   error
}

func (h *hosting) Targets(*config.Config) []runner.Target {
	if !h.on {
		return nil
	}
	return []runner.Target{{Kind: "telegram", Title: "Telegram"}}
}

func (h *hosting) Places(context.Context, string) []gateway.Place { return h.places }

func (h *hosting) Post(_ context.Context, profile, session, aim, markdown string) (gateway.Posted, error) {
	h.asked = append(h.asked, fmt.Sprintf("post %s %s %s %q", profile, session, aim, markdown))
	return h.posted, h.fail
}

func (h *hosting) Mark(_ context.Context, profile, aim, message, emoji string, off bool) (gateway.Place, string, error) {
	h.asked = append(h.asked, fmt.Sprintf("mark %s %s %q %s %v", profile, aim, message, emoji, off))
	return gateway.Place{App: "telegram", AppTitle: "Telegram", Target: aim}, strings.TrimSpace(message + " m9"), h.fail
}

func TestSendMessage(t *testing.T) {
	cfg := gatewaytest.Config(t, func(*config.Config) {}, nil)
	h := &hosting{}
	var present host = h
	r := registrant{host: func() host { return present }}
	defs := r.Tools()
	if len(defs) != 1 || defs[0].Name != "send_message" || defs[0].Schema == nil || len(defs[0].About) > 70 || strings.HasSuffix(defs[0].About, ".") {
		t.Fatalf("unexpected tool definition: %+v", defs)
	}
	def := defs[0]
	env := &tools.Env{Config: cfg}
	// Offered only when a messaging platform is configured and enabled.
	if def.Check(env) {
		t.Error("tool offered with no messaging platform")
	}
	h.on = true
	if !def.Check(env) {
		t.Error("tool not offered when messaging platform is enabled")
	}
	call := func(args map[string]any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(args)
		var decoded map[string]any
		json.Unmarshal(raw, &decoded)
		answer := def.Handler(context.Background(), &tools.Call{Name: def.Name, Args: decoded, RawArgs: string(raw), SessionID: "s1", Env: env})
		var out map[string]any
		if err := json.Unmarshal([]byte(answer), &out); err != nil {
			t.Fatalf("invalid JSON response %q", answer)
		}
		return out
	}

	// List targets.
	if none := call(map[string]any{"action": "list"}); none["count"] != float64(0) || !strings.HasPrefix(none["note"].(string), "No messaging platform is connected") {
		t.Errorf("empty list = %v", none)
	}
	h.places = []gateway.Place{
		{App: "telegram", AppTitle: "Telegram", Chat: gateway.Chat{ID: "-100", Kind: gateway.Group, Title: "Family"}, Home: true, Target: "telegram:-100"},
		{App: "telegram", AppTitle: "Telegram", Chat: gateway.Chat{ID: "-100", Thread: "7", Topic: "Trips"}, Target: "telegram:-100:7"},
	}
	listed := call(map[string]any{"action": "LIST"})
	first, second := listed["targets"].([]any)[0].(map[string]any), listed["targets"].([]any)[1].(map[string]any)
	if listed["count"] != float64(2) || first["target"] != "telegram:-100" || first["name"] != "Family" || first["type"] != "group" || first["home"] != true ||
		first["platform"] != "telegram" || second["topic"] != "Trips" || second["home"] != nil || second["name"] != nil {
		t.Errorf("listed targets = %v", listed)
	}

	// Send messages.
	h.posted = gateway.Posted{Place: h.places[0], Sent: gateway.Sent{IDs: []string{"m1", "m2"}}, Told: true}
	sent := call(map[string]any{"target": " telegram ", "message": "Dinner at **seven**\nMEDIA:/tmp/menu.png"})
	if sent["success"] != true || sent["message_id"] != "m1" || sent["target"] != "telegram:-100" || sent["mirrored"] != true ||
		sent["note"] != "Sent to telegram home channel (chat_id: -100)" || h.asked[0] != `post default s1 telegram "Dinner at **seven**\nMEDIA:/tmp/menu.png"` {
		t.Errorf("send result = %v, asked = %q", sent, h.asked)
	}
	h.posted = gateway.Posted{Place: h.places[1], Sent: gateway.Sent{IDs: []string{"m3"}}}
	if into := call(map[string]any{"action": "send", "target": "telegram:-100:7", "message": "hi"}); into["note"] != nil || into["mirrored"] != nil ||
		into["target"] != "telegram:-100:7" {
		t.Errorf("thread send result = %v", into)
	}
	// Duplicate auto-delivery targets are skipped with an explanation.
	h.posted = gateway.Posted{Place: h.places[0], Promised: true}
	if skipped := call(map[string]any{"target": "telegram", "message": "the answer"}); skipped["success"] != true || skipped["skipped"] != true ||
		skipped["reason"] != "auto_delivery_duplicate_target" || !strings.HasPrefix(skipped["note"].(string), "Skipped send_message to telegram:-100.") {
		t.Errorf("duplicate delivery result = %v", skipped)
	}
	before := len(h.asked)
	for _, args := range []map[string]any{{"message": "hi"}, {"target": "telegram"}, {"target": "telegram", "message": "  "}} {
		if got := call(args); got["error"] != "Both 'target' and 'message' are required when action='send'" {
			t.Errorf("%v gave %v", args, got)
		}
	}
	if got := call(map[string]any{"action": "forward", "target": "telegram"}); got["error"] != `Unknown action "forward". Use send, list, react or unreact.` {
		t.Errorf("unknown action gave %v", got)
	}
	if len(h.asked) != before {
		t.Errorf("invalid call reached host: %q", h.asked[before:])
	}
	h.fail = errors.New("Telegram is not connected in this icebath, so nothing can be sent there")
	if got := call(map[string]any{"target": "telegram", "message": "hi"}); got["error"] != "Send failed: Telegram is not connected in this icebath, so nothing can be sent there." {
		t.Errorf("failed send gave %v", got)
	}
	h.fail = nil

	// React and unreact on messages.
	if got := call(map[string]any{"action": "react", "target": "telegram:-100", "emoji": "👍", "message_id": "55"}); got["success"] != true ||
		got["message_id"] != "55 m9" || h.asked[len(h.asked)-1] != `mark default telegram:-100 "55" 👍 false` {
		t.Errorf("react result = %v, asked = %q", got, h.asked[len(h.asked)-1])
	}
	if got := call(map[string]any{"action": "unreact", "target": "telegram:-100"}); got["success"] != true || got["message_id"] != "m9" ||
		h.asked[len(h.asked)-1] != `mark default telegram:-100 ""  true` {
		t.Errorf("unreact result = %v, asked = %q", got, h.asked[len(h.asked)-1])
	}
	if got := call(map[string]any{"action": "react", "target": "telegram:-100"}); got["error"] != "Both 'target' and 'emoji' are required when action='react'" {
		t.Errorf("missing emoji gave %v", got)
	}
	if got := call(map[string]any{"action": "unreact"}); got["error"] != "'target' is required when action='unreact'" {
		t.Errorf("missing target gave %v", got)
	}
	h.fail = fmt.Errorf("Telegram has no marks a bot can set on a message: %w", gateway.ErrNoMarks)
	if got := call(map[string]any{"action": "react", "target": "telegram:-100", "emoji": "👍"}); got["error"] != "Telegram does not support bot message reactions." {
		t.Errorf("unsupported reaction gave %v", got)
	}
	h.fail = errors.New("no such emoji")
	if got := call(map[string]any{"action": "react", "target": "telegram:-100", "emoji": "🦄"}); got["error"] != "Reaction failed: No such emoji." {
		t.Errorf("rejected reaction gave %v", got)
	}

	// Nil host disables the tool and returns an error.
	present = nil
	if def.Check(env) {
		t.Error("tool offered without a host")
	}
	if got := call(map[string]any{"action": "list"}); !strings.HasPrefix(got["error"].(string), "No messaging platform is configured") {
		t.Errorf("nil host gave %v", got)
	}
}
