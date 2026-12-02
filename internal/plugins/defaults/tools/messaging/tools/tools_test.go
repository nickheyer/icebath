package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// A host of the test's own: the places it knows, and what it was asked to post and mark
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
		t.Fatalf("the tool is declared as %+v", defs)
	}
	def := defs[0]
	env := &tools.Env{Config: cfg}
	// The tool is offered once a chat app is turned on and set up
	if def.Check(env) {
		t.Error("the tool is offered with no chat app")
	}
	h.on = true
	if !def.Check(env) {
		t.Error("the tool is not offered with a chat app")
	}
	call := func(args map[string]any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(args)
		var decoded map[string]any
		json.Unmarshal(raw, &decoded)
		answer := def.Handler(context.Background(), &tools.Call{Name: def.Name, Args: decoded, RawArgs: string(raw), SessionID: "s1", Env: env})
		var out map[string]any
		if err := json.Unmarshal([]byte(answer), &out); err != nil {
			t.Fatalf("the tool answered %q", answer)
		}
		return out
	}

	// The places a message can go to
	if none := call(map[string]any{"action": "list"}); none["count"] != float64(0) || !strings.HasPrefix(none["note"].(string), "No chat app is connected") {
		t.Errorf("no places are listed as %v", none)
	}
	h.places = []gateway.Place{
		{App: "telegram", AppTitle: "Telegram", Chat: gateway.Chat{ID: "-100", Kind: gateway.Group, Title: "Family"}, Home: true, Target: "telegram:-100"},
		{App: "telegram", AppTitle: "Telegram", Chat: gateway.Chat{ID: "-100", Thread: "7", Topic: "Trips"}, Target: "telegram:-100:7"},
	}
	listed := call(map[string]any{"action": "LIST"})
	first, second := listed["targets"].([]any)[0].(map[string]any), listed["targets"].([]any)[1].(map[string]any)
	if listed["count"] != float64(2) || first["target"] != "telegram:-100" || first["name"] != "Family" || first["type"] != "group" || first["home"] != true ||
		first["platform"] != "telegram" || second["topic"] != "Trips" || second["home"] != nil || second["name"] != nil {
		t.Errorf("the places are listed as %v", listed)
	}

	// A message, to the place named, as the session that sent it
	h.posted = gateway.Posted{Place: h.places[0], Sent: gateway.Sent{IDs: []string{"m1", "m2"}}, Told: true}
	sent := call(map[string]any{"target": " telegram ", "message": "Dinner at **seven**\nMEDIA:/tmp/menu.png"})
	if sent["success"] != true || sent["message_id"] != "m1" || sent["target"] != "telegram:-100" || sent["mirrored"] != true ||
		sent["note"] != "Sent to telegram home channel (chat_id: -100)" || h.asked[0] != `post default s1 telegram "Dinner at **seven**\nMEDIA:/tmp/menu.png"` {
		t.Errorf("a message went as %v, asked as %q", sent, h.asked)
	}
	h.posted = gateway.Posted{Place: h.places[1], Sent: gateway.Sent{IDs: []string{"m3"}}}
	if into := call(map[string]any{"action": "send", "target": "telegram:-100:7", "message": "hi"}); into["note"] != nil || into["mirrored"] != nil ||
		into["target"] != "telegram:-100:7" {
		t.Errorf("a message into a thread went as %v", into)
	}
	// Where the answer of the run goes anyway, nothing is sent, and the agent is told why
	h.posted = gateway.Posted{Place: h.places[0], Promised: true}
	if skipped := call(map[string]any{"target": "telegram", "message": "the answer"}); skipped["success"] != true || skipped["skipped"] != true ||
		skipped["reason"] != "auto_delivery_duplicate_target" || !strings.HasPrefix(skipped["note"].(string), "Skipped send_message to telegram:-100.") {
		t.Errorf("a message to where the answer goes went as %v", skipped)
	}
	before := len(h.asked)
	for _, args := range []map[string]any{{"message": "hi"}, {"target": "telegram"}, {"target": "telegram", "message": "  "}} {
		if got := call(args); got["error"] != "Both 'target' and 'message' are required when action='send'" {
			t.Errorf("%v gave %v", args, got)
		}
	}
	if got := call(map[string]any{"action": "forward", "target": "telegram"}); got["error"] != `Unknown action "forward". Use send, list, react or unreact.` {
		t.Errorf("an action there is none of gave %v", got)
	}
	if len(h.asked) != before {
		t.Errorf("a call that lacks something reached the host: %q", h.asked[before:])
	}
	h.fail = errors.New("Telegram is not connected in this icebath, so nothing can be sent there")
	if got := call(map[string]any{"target": "telegram", "message": "hi"}); got["error"] != "Send failed: Telegram is not connected in this icebath, so nothing can be sent there." {
		t.Errorf("a message that failed gave %v", got)
	}
	h.fail = nil

	// A mark on a message, and off again
	if got := call(map[string]any{"action": "react", "target": "telegram:-100", "emoji": "👍", "message_id": "55"}); got["success"] != true ||
		got["message_id"] != "55 m9" || h.asked[len(h.asked)-1] != `mark default telegram:-100 "55" 👍 false` {
		t.Errorf("a mark went as %v, asked as %q", got, h.asked[len(h.asked)-1])
	}
	if got := call(map[string]any{"action": "unreact", "target": "telegram:-100"}); got["success"] != true || got["message_id"] != "m9" ||
		h.asked[len(h.asked)-1] != `mark default telegram:-100 ""  true` {
		t.Errorf("a mark came off as %v, asked as %q", got, h.asked[len(h.asked)-1])
	}
	if got := call(map[string]any{"action": "react", "target": "telegram:-100"}); got["error"] != "Both 'target' and 'emoji' are required when action='react'" {
		t.Errorf("a mark without an emoji gave %v", got)
	}
	if got := call(map[string]any{"action": "unreact"}); got["error"] != "'target' is required when action='unreact'" {
		t.Errorf("a mark off nothing gave %v", got)
	}
	h.fail = fmt.Errorf("Telegram has no marks a bot can set on a message: %w", gateway.ErrNoMarks)
	if got := call(map[string]any{"action": "react", "target": "telegram:-100", "emoji": "👍"}); got["error"] != "Telegram has no message reactions a bot can set." {
		t.Errorf("a mark on an app that has none gave %v", got)
	}
	h.fail = errors.New("no such emoji")
	if got := call(map[string]any{"action": "react", "target": "telegram:-100", "emoji": "🦄"}); got["error"] != "Reaction failed: No such emoji." {
		t.Errorf("a mark the app refuses gave %v", got)
	}

	// Without a host there is nowhere to send to
	present = nil
	if def.Check(env) {
		t.Error("the tool is offered without a host")
	}
	if got := call(map[string]any{"action": "list"}); !strings.HasPrefix(got["error"].(string), "No chat app runs in this icebath") {
		t.Errorf("a call without a host gave %v", got)
	}
}
