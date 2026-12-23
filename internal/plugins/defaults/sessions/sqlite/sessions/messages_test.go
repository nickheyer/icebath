package sessions

import (
	"errors"
	"fmt"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Verify out-of-range timestamps return nil across all views and Prompts, and Locate returns ErrNotFound for missing IDs.
func TestMessagesReadTrustedInstantsOnly(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	exec := storeExec(t, st)
	id := ownedTestSession(t, st)
	early, late, kept := plainMessage(sessionsv1.Role_ROLE_USER, "early"), plainMessage(sessionsv1.Role_ROLE_USER, "late"),
		plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "kept")
	if err := st.Append(ctx, id, early, late, kept); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE messages SET timestamp = -1 WHERE id = ?`, early.GetId())
	exec(`UPDATE messages SET timestamp = 5e9 WHERE id = ?`, late.GetId())
	exec(`UPDATE messages SET timestamp = 1700000000.5 WHERE id = ?`, kept.GetId())
	for _, view := range []sessions.View{sessions.Model, sessions.Display, sessions.All} {
		list, err := st.Messages(ctx, id, view)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range list {
			switch m.GetId() {
			case early.GetId(), late.GetId():
				if m.GetTime() != nil {
					t.Errorf("view %d: untrusted time for row %d = %v, want nil", view, m.GetId(), m.GetTime().AsTime())
				}
			case kept.GetId():
				if m.GetTime() == nil || m.GetTime().AsTime().UnixMilli() != 1700000000500 {
					t.Errorf("view %d: trusted time for row %d = %v", view, m.GetId(), m.GetTime())
				}
			}
		}
	}
	prompts, err := st.Prompts(ctx, id, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(prompts) != 2 || prompts[0].GetTime() != nil || prompts[1].GetTime() != nil {
		t.Errorf("prompts = %v, want nil times", prompts)
	}
	session, found, err := st.Locate(ctx, kept.GetId())
	if err != nil || session != id || found.GetText() != "kept" || found.GetTime() == nil {
		t.Errorf("Locate() = %q, %v (%v)", session, found, err)
	}
	if _, _, err := st.Locate(ctx, 999999); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("Locate(missing) = %v, want ErrNotFound", err)
	}
}

// Verify ToolCalls counts only Display-visible assistant tool calls via assistantCallsIndex.
func TestToolCallsCountTheShownAssistantCalls(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	analyticsMessages(t, st)
	calls, read, err := st.ToolCalls(t.Context(), []string{"m-cli", "m-local", "m-tg"})
	if err != nil || read != 3 || fmt.Sprint(calls) != fmt.Sprint(map[string]int64{"read_file": 1, "skill_view": 1, "terminal": 2}) {
		t.Fatalf("ToolCalls() = %v (%d sessions), %v", calls, read, err)
	}
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	ledgerPlan(t, db, assistantCallsIndex, `SELECT tool_calls FROM messages INDEXED BY `+assistantCallsIndex+` WHERE session_id IN (?)`+
		visible(sessions.Display)+` AND role = 'assistant' AND tool_calls IS NOT NULL AND tool_calls <> ''`, "m-cli")
}
