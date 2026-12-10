package sessions

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// The system prompt is kept byte for byte, trailing spaces, line ends, both Unicode forms of a letter and an invisible character included;
// an empty prompt clears it; the tool pin stays while the prompt changes and goes; and a prompt for an id the store does not have is not
// found and creates nothing (upstream test_system_prompt_is_byte_stable_and_none_clears, test_prompt_and_tool_pin_are_independent)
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
		t.Fatalf("the prompt reads %q, %v, want %q", got, err, prompt)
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
			t.Fatalf("the prompt reads %q, %v, want %q", got, err, next)
		}
		if got, err := st.PinnedTools(ctx, id); err != nil || string(got) != string(pin) {
			t.Fatalf("with the prompt %q the pin reads %s, %v, want %s", next, got, err, pin)
		}
	}
	if err := st.SetSystemPrompt(ctx, "sessions-missing", "p", nil); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("a prompt for an id the store does not have gave %v, want not found", err)
	}
	if _, err := st.Get(ctx, "sessions-missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("the prompt made the missing session: %v", err)
	}
}
