package sessions

import (
	"errors"
	"fmt"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A stored time outside the trust window, before the start of 1970 or past the window's end, reads as no time in every read of the rows,
// and a time inside it reads as stored. Locate reads the session and the row of a message together, and a message the store does not
// have is not found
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
					t.Errorf("view %d reads the untrusted time of row %d as %v", view, m.GetId(), m.GetTime().AsTime())
				}
			case kept.GetId():
				if m.GetTime() == nil || m.GetTime().AsTime().UnixMilli() != 1700000000500 {
					t.Errorf("view %d reads the time of row %d as %v", view, m.GetId(), m.GetTime())
				}
			}
		}
	}
	prompts, err := st.Prompts(ctx, id, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(prompts) != 2 || prompts[0].GetTime() != nil || prompts[1].GetTime() != nil {
		t.Errorf("the prompts read %v, want both without a time", prompts)
	}
	session, found, err := st.Locate(ctx, kept.GetId())
	if err != nil || session != id || found.GetText() != "kept" || found.GetTime() == nil {
		t.Errorf("Locate reads %q, %v (%v)", session, found, err)
	}
	if _, _, err := st.Locate(ctx, 999999); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("Locate of a row the store does not have gives %v, want ErrNotFound", err)
	}
}

// The tool calls of the insights report are those of the assistant messages a user sees, read through the index of the assistant rows
// with tool calls
func TestToolCallsCountTheShownAssistantCalls(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	analyticsMessages(t, st)
	calls, read, err := st.ToolCalls(t.Context(), []string{"m-cli", "m-local", "m-tg"})
	if err != nil || read != 3 || fmt.Sprint(calls) != fmt.Sprint(map[string]int64{"read_file": 1, "skill_view": 1, "terminal": 2}) {
		t.Fatalf("ToolCalls gave %v over %d sessions, %v", calls, read, err)
	}
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	ledgerPlan(t, db, assistantCallsIndex, `SELECT tool_calls FROM messages INDEXED BY `+assistantCallsIndex+` WHERE session_id IN (?)`+
		visible(sessions.Display)+` AND role = 'assistant' AND tool_calls IS NOT NULL AND tool_calls <> ''`, "m-cli")
}
