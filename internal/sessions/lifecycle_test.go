package sessions

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// TestTitleRefusals verifies TitleConflict and BotChatLocked error matching, Connect codes, and unwrapping.
func TestTitleRefusals(t *testing.T) {
	taken := fmt.Errorf("rename: %w", &TitleConflict{Title: "Plans", Holder: "s-2"})
	locked := fmt.Errorf("rename: %w", &BotChatLocked{Session: "s-1"})
	for _, c := range []struct {
		err  error
		code connect.Code
	}{{taken, connect.CodeAlreadyExists}, {locked, connect.CodeFailedPrecondition}} {
		if !errors.Is(c.err, fault.ErrConflict) || !errors.Is(c.err, fault.ErrPersistence) {
			t.Errorf("%v should match ErrConflict and ErrPersistence", c.err)
		}
		if errors.Is(c.err, fault.ErrStale) || errors.Is(c.err, fault.ErrTransient) {
			t.Errorf("%v matched unrelated error kind", c.err)
		}
		if cause := fault.CauseOf(c.err); cause != fault.CauseUnknown {
			t.Errorf("CauseOf(%v) = %s, want unknown", c.err, cause)
		}
		if code := connect.CodeOf(c.err); code != c.code {
			t.Errorf("CodeOf(%v) = %v, want %v", c.err, code, c.code)
		}
	}
	conflict, ok := errors.AsType[*TitleConflict](taken)
	if !ok || conflict.Title != "Plans" || conflict.Holder != "s-2" {
		t.Fatalf("errors.AsType[*TitleConflict] = %+v, ok=%v", conflict, ok)
	}
	if want := "The session s-2 already has the title Plans. Pick another title."; conflict.Error() != want {
		t.Errorf("conflict.Error() = %q, want %q", conflict.Error(), want)
	}
	if held, ok := errors.AsType[*BotChatLocked](locked); !ok || held.Session != "s-1" {
		t.Errorf("errors.AsType[*BotChatLocked] = %+v, ok=%v", held, ok)
	}
}

// TestStoredRouteShapes verifies Route and RuntimeLock JSON keys match what ResumeRoute expects.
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
			t.Errorf("%T JSON keys = %v, want %v", c.value, keys, c.keys)
		}
	}
	if ModelLockKey == ChosenRouteKey || ModelLockKey == OverridesKey || ChosenRouteKey == OverridesKey {
		t.Error("model_config keys must be distinct")
	}
}
