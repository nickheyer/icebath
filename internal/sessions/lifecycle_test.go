package sessions

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// The two title refusals join the error family as conflicts and carry the code a client answers with, and a wrapped refusal keeps the
// title and its holder for errors.As
func TestTitleRefusals(t *testing.T) {
	taken := fmt.Errorf("rename: %w", &TitleConflict{Title: "Plans", Holder: "s-2"})
	locked := fmt.Errorf("rename: %w", &BotChatLocked{Session: "s-1"})
	for _, c := range []struct {
		err  error
		code connect.Code
	}{{taken, connect.CodeAlreadyExists}, {locked, connect.CodeFailedPrecondition}} {
		if !errors.Is(c.err, fault.ErrConflict) || !errors.Is(c.err, fault.ErrPersistence) {
			t.Errorf("%v is not a conflict of the family", c.err)
		}
		if errors.Is(c.err, fault.ErrStale) || errors.Is(c.err, fault.ErrTransient) {
			t.Errorf("%v matches a kind outside its line", c.err)
		}
		if cause := fault.CauseOf(c.err); cause != fault.CauseUnknown {
			t.Errorf("%v has the cause %s", c.err, cause)
		}
		if code := connect.CodeOf(c.err); code != c.code {
			t.Errorf("%v answers %v, and it answers %v", c.err, code, c.code)
		}
	}
	conflict, ok := errors.AsType[*TitleConflict](taken)
	if !ok || conflict.Title != "Plans" || conflict.Holder != "s-2" {
		t.Fatalf("errors.As found %+v", conflict)
	}
	if want := "The session s-2 already has the title Plans. Pick another title."; conflict.Error() != want {
		t.Errorf("the refusal says %q, and it says %q", conflict.Error(), want)
	}
	if held, ok := errors.AsType[*BotChatLocked](locked); !ok || held.Session != "s-1" {
		t.Errorf("errors.As found %+v", held)
	}
}

// The lock and the chosen route are stored under the model settings keys with the members the gateway's resume reads, so a route
// written by one process reads the same in another
func TestStoredRouteShapes(t *testing.T) {
	for _, c := range []struct {
		value any
		keys  []string
	}{
		{Route{Model: "model-a", Provider: "vendor", BaseURL: "https://example.test/v1", Mode: "chat"},
			[]string{"api_mode", "base_url", "model", "provider"}},
		{RuntimeLock{Model: "model-a", Provider: "vendor", Options: map[string]any{"effort": "low"}, Source: "picker", Confirmed: true,
			Updated: 1}, []string{"confirmed", "model", "model_options", "provider", "route_source", "updated_at"}},
	} {
		data, err := json.Marshal(c.value)
		if err != nil {
			t.Fatal(err)
		}
		var stored map[string]json.RawMessage
		if err := json.Unmarshal(data, &stored); err != nil {
			t.Fatal(err)
		}
		if keys := slices.Sorted(maps.Keys(stored)); !slices.Equal(keys, c.keys) {
			t.Errorf("%T is stored with the members %v, and they are %v", c.value, keys, c.keys)
		}
	}
	if ModelLockKey == ChosenRouteKey || ModelLockKey == OverridesKey || ChosenRouteKey == OverridesKey {
		t.Error("two model settings keys share a name")
	}
}
