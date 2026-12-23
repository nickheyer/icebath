package sessions

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// Store system prompts byte-for-byte (including trailing spaces, line endings,
// normalization forms, and invisible characters), clear on empty input, keep
// tool pins independent, and return ErrNotFound for unknown session IDs.
func TestSessionsContractPromptsKeepTheirBytes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := madeSession(t, st)
	if err := st.Own(ctx, id); err != nil {
		t.Fatal(err)
	}
	prompt := "You are a helper.  \r\n\tRome: Ro" + string(rune(0x301)) + "me vs R" + string(rune(0xf3)) + "me " + string(rune(0x200b)) + "\n\n   "
	if err := st.SetSystemPrompt(ctx, id, prompt, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := st.SystemPrompt(ctx, id); err != nil || got != prompt {
		t.Fatalf("SystemPrompt = %q, %v, want %q", got, err, prompt)
	}
	pin := json.RawMessage(`{"version":"v1","tools":[]}`)
	if err := st.PinTools(ctx, id, pin); err != nil {
		t.Fatal(err)
	}
	for _, next := range []string{"P", ""} {
		if err := st.SetSystemPrompt(ctx, id, next, nil); err != nil {
			t.Fatal(err)
		}
		if got, err := st.SystemPrompt(ctx, id); err != nil || got != next {
			t.Fatalf("SystemPrompt = %q, %v, want %q", got, err, next)
		}
		if got, err := st.PinnedTools(ctx, id); err != nil || string(got) != string(pin) {
			t.Fatalf("PinnedTools for prompt %q = %s, %v, want %s", next, got, err, pin)
		}
	}
	if err := st.SetSystemPrompt(ctx, "sessions-missing", "p", nil); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("SetSystemPrompt(missing) error = %v, want ErrNotFound", err)
	}
	if _, err := st.Get(ctx, "sessions-missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("Get(missing) error = %v, want ErrNotFound after SetSystemPrompt", err)
	}
}
