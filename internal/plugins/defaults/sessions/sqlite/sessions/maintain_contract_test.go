package sessions

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// messagesContractMarkers stores in two sessions the replies a marker clearing clears, a bare marker beside tool calls of any state, and
// the rows it leaves: a tool result, a marker without calls and a marker inside prose. It returns the store, the two sessions, the rows to
// clear and the rows to leave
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

// messagesContractRows reads every row of the sessions by id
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

// messagesContractBackups lists the copies a marker clearing saved beside the store file
func messagesContractBackups(t *testing.T, st *store) []string {
	t.Helper()
	found, err := filepath.Glob(st.path + ".pre-clean-markers-backup-*")
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// A dry run of the marker clearing tells how many replies it would clear across every session and writes nothing, no copy of the store
// included (upstream test_purge_stale_tool_call_markers_dry_run_reports_without_writing)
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
		t.Errorf("the dry run tells %q, want the three replies in two sessions", lines)
	}
	after := messagesContractRows(t, st, ids)
	for row, m := range before {
		if !proto.Equal(after[row], m) {
			t.Errorf("the dry run changed row %d to %v", row, after[row])
		}
	}
	if backups := messagesContractBackups(t, st); len(backups) != 0 {
		t.Errorf("the dry run saved the copies %v", backups)
	}
}

// The marker clearing empties the text of the bare markers alone, of every state, and leaves their calls, their state, every other row
// and the counts as they were. With a backup it saves a copy of the store first, a second run finds nothing to clear, and without a backup
// it saves no copy (upstream test_purge_stale_tool_call_markers_blanks_only_the_matching_content and
// test_purge_stale_tool_call_markers_backup_false_takes_no_snapshot)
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
				t.Errorf("with backup %v the marker row %d reads %v, was %v", backup, hit.GetId(), now, was)
			}
		}
		for _, keep := range keeps {
			if !proto.Equal(after[keep.GetId()], before[keep.GetId()]) {
				t.Errorf("with backup %v the row %d changed to %v", backup, keep.GetId(), after[keep.GetId()])
			}
		}
		for _, id := range ids {
			if messages, calls := rowsCounts(t, st, id); (counts{messages, calls}) != counted[id] {
				t.Errorf("with backup %v the session %s counts %d and %d, was %+v", backup, id, messages, calls, counted[id])
			}
		}
		backups := messagesContractBackups(t, st)
		if !backup {
			if len(backups) != 0 {
				t.Errorf("a clearing without a backup saved the copies %v", backups)
			}
			continue
		}
		if len(backups) != 1 {
			t.Fatalf("the clearing saved the copies %v, want one", backups)
		}
		if info, err := os.Stat(backups[0]); err != nil || info.Size() == 0 {
			t.Errorf("the copy %s is empty (%v)", backups[0], err)
		}
		var unneeded *sessions.Unneeded
		if err := st.Maintain(ctx, request, func(string, sessions.Tone) {}); !errors.As(err, &unneeded) {
			t.Errorf("a second clearing answered %v, want nothing to clear", err)
		}
	}
}
