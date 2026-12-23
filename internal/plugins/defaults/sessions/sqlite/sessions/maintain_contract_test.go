package sessions

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// messagesContractMarkers populates two sessions with bare marker replies alongside tool calls
// (to clear) and non-marker or prose rows (to preserve).
func messagesContractMarkers(t *testing.T) (*store, []string, []*sessionsv1.Message, []*sessionsv1.Message) {
	t.Helper()
	ctx := t.Context()
	marker := func(text string) *sessionsv1.Message {
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text, ToolCalls: messagesContractCalls(1, "m")}
	}
	hit, tool, bare, prose := marker("[terminal]"), resultMessage("call-m-0", "[terminal]"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT,
		"[terminal]"), marker("ran [terminal] for you")
	st, w := pruneOwned(t, hit, tool, bare, prose)
	other := ownedTestSession(t, st)
	padded, target, rewound := marker("  [read_file.v2-x]\n"), plainMessage(sessionsv1.Role_ROLE_USER, "u"), marker("[grep]")
	if err := st.Append(ctx, other, padded, target, rewound); err != nil {
		t.Fatal(err)
	}
	messagesContractRewindFrom(t, st, other, target.GetId())
	return st, []string{w, other}, []*sessionsv1.Message{hit, padded, rewound}, []*sessionsv1.Message{tool, bare, prose, target}
}

// messagesContractRows returns every message row across ids keyed by row ID.
func messagesContractRows(t *testing.T, st *store, ids []string) map[int64]*sessionsv1.Message {
	t.Helper()
	out := map[int64]*sessionsv1.Message{}
	for _, id := range ids {
		for _, m := range rowsAll(t, st, id) {
			out[m.GetId()] = m
		}
	}
	return out
}

// messagesContractBackups lists backup files created beside st.path during marker cleanup.
func messagesContractBackups(t *testing.T, st *store) []string {
	t.Helper()
	found, err := filepath.Glob(st.path + ".pre-clean-markers-backup-*")
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// Verify dry-run marker cleanup reports counts without modifying rows or creating backups.
func TestCleanMarkersDryRunWritesNothing(t *testing.T) {
	t.Parallel()
	st, ids, _, _ := messagesContractMarkers(t)
	before := messagesContractRows(t, st, ids)
	var lines []string
	if err := st.Maintain(t.Context(), &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_BARE_MARKERS, DryRun: true, Backup: true},
		func(line string, _ sessions.Tone) { lines = append(lines, line) }); err != nil {
		t.Fatal(err)
	}
	told := false
	for _, line := range lines {
		told = told || strings.HasPrefix(line, "Would clear the text of 3 ") && strings.Contains(line, " in 2 ")
	}
	if !told {
		t.Errorf("dry run output = %q, want 3 replies in 2 sessions", lines)
	}
	after := messagesContractRows(t, st, ids)
	for row, m := range before {
		if !proto.Equal(after[row], m) {
			t.Errorf("dry run modified row %d to %v", row, after[row])
		}
	}
	if backups := messagesContractBackups(t, st); len(backups) != 0 {
		t.Errorf("dry run created unexpected backups: %v", backups)
	}
}

// Verify marker cleanup clears only bare marker text while preserving tool calls, state,
// counts, and backup behavior.
func TestCleanMarkersClearsOnlyTheBareMarkers(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, backup := range []bool{true, false} {
		st, ids, hits, keeps := messagesContractMarkers(t)
		before := messagesContractRows(t, st, ids)
		type counts struct{ messages, calls int64 }
		counted := map[string]counts{}
		for _, id := range ids {
			messages, calls := rowsCounts(t, st, id)
			counted[id] = counts{messages, calls}
		}
		request := &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_BARE_MARKERS, Backup: backup}
		if err := st.Maintain(ctx, request, func(string, sessions.Tone) {}); err != nil {
			t.Fatal(err)
		}
		after := messagesContractRows(t, st, ids)
		for _, hit := range hits {
			was, now := before[hit.GetId()], after[hit.GetId()]
			if now.GetText() != "" || now.GetRole() != was.GetRole() || now.GetRemoved() != was.GetRemoved() || now.GetCompacted() != was.GetCompacted() ||
				len(now.GetToolCalls()) != 1 || !proto.Equal(now.GetToolCalls()[0], was.GetToolCalls()[0]) {
				t.Errorf("backup=%v: marker row %d = %v, was %v", backup, hit.GetId(), now, was)
			}
		}
		for _, keep := range keeps {
			if !proto.Equal(after[keep.GetId()], before[keep.GetId()]) {
				t.Errorf("backup=%v: non-marker row %d changed to %v", backup, keep.GetId(), after[keep.GetId()])
			}
		}
		for _, id := range ids {
			if messages, calls := rowsCounts(t, st, id); (counts{messages, calls}) != counted[id] {
				t.Errorf("backup=%v: session %s counts = (%d, %d), want %+v", backup, id, messages, calls, counted[id])
			}
		}
		backups := messagesContractBackups(t, st)
		if !backup {
			if len(backups) != 0 {
				t.Errorf("backup=false created unexpected backups: %v", backups)
			}
			continue
		}
		if len(backups) != 1 {
			t.Fatalf("unexpected backup count: %v, want 1", backups)
		}
		if info, err := os.Stat(backups[0]); err != nil || info.Size() == 0 {
			t.Errorf("backup %s is empty (%v)", backups[0], err)
		}
		var unneeded *sessions.Unneeded
		if err := st.Maintain(ctx, request, func(string, sessions.Tone) {}); !errors.As(err, &unneeded) {
			t.Errorf("second cleanup run returned %v, want Unneeded", err)
		}
	}
}
