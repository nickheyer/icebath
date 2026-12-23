package sessions

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Verify prompt pruning during SetSystemPrompt and Delete preserves prompts and tool lists still referenced by any session.
func TestPromptSweepKeepsPromptsAndToolListsInUse(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	gone, stays := authoritySession(t, st), authoritySession(t, st)
	fencedExec(t, st, `INSERT INTO system_prompts (hash, prompt) VALUES ('p-gone', 'a prompt'), ('p-stays', 'another prompt'),
		('t-gone', '[]'), ('t-stays', '["read"]'), ('unused', 'a prompt no session names')`)
	fencedExec(t, st, `UPDATE sessions SET system_prompt_hash = 'p-gone', tools_hash = 't-gone' WHERE id = ?`, gone)
	fencedExec(t, st, `UPDATE sessions SET system_prompt_hash = 'p-stays', tools_hash = 't-stays' WHERE id = ?`, stays)
	kept := func(what string, hashes ...string) {
		t.Helper()
		for _, hash := range hashes {
			if n := readCount(t, st, `SELECT COUNT(*) FROM system_prompts WHERE hash = ?`, hash); n != 1 {
				t.Errorf("%s: missing row %s", what, hash)
			}
		}
	}
	if err := st.Own(t.Context(), stays); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSystemPrompt(t.Context(), stays, "a third prompt", nil); err != nil {
		t.Fatalf("SetSystemPrompt while tools_hash in use: %v", err)
	}
	kept("after a prompt was stored", "p-gone", "t-gone", "t-stays")
	for _, hash := range []string{"p-stays", "unused"} {
		if n := readCount(t, st, `SELECT COUNT(*) FROM system_prompts WHERE hash = ?`, hash); n != 0 {
			t.Errorf("SetSystemPrompt retained unreferenced row %s", hash)
		}
	}
	if _, err := st.Delete(t.Context(), gone); err != nil {
		t.Fatalf("Delete while another session references tools_hash: %v", err)
	}
	kept("after the delete", "t-stays")
	if n := readCount(t, st, `SELECT COUNT(*) FROM system_prompts WHERE hash IN ('p-gone', 't-gone')`); n != 0 {
		t.Errorf("Delete retained %d rows from deleted session", n)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM system_prompts`); n != 2 {
		t.Errorf("system_prompts count = %d, want 2", n)
	}
}

// Verify Delete, DeleteChecked, DeleteIfEmpty, and Clear record hosted media candidates under each deleted session's profile root.
func TestDeletesRecordHostedDocumentsUnderTheRootOfEachProfile(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	// document constructs a digest-nested path under profile's media root.
	document := func(profile, digit, name string) string {
		return filepath.Join(st.mediaRoot(profile), strings.Repeat(digit, 64), name)
	}
	// hosted inserts a completed admission referencing paths under the profile's media root.
	hosted := func(session string, paths ...string) {
		t.Helper()
		text := "look"
		for _, path := range paths {
			text += ledgerHostedLine + path + "\n"
		}
		payload, err := json.Marshal(map[string]any{"text": text})
		if err != nil {
			t.Fatal(err)
		}
		fencedExec(t, st, `INSERT INTO admissions (admission_id, request_id, principal_id, session_id, lineage_json, payload_json, payload_digest,
			intent, status, outcome, created_at) VALUES (?, 'hosted:1', 'local:p', ?, '[]', ?, 'd', 'queue', 'terminal', 'completed', 1)`,
			"input-"+session, session, string(payload))
	}
	recorded := func() []string {
		t.Helper()
		listed, err := ledger{st}.RetiredCandidates(ctx, authority.CandidateMedia)
		if err != nil {
			t.Fatal(err)
		}
		var paths []string
		for _, candidate := range listed {
			if object, ok := candidate.Value.(*jsonx.Object); ok {
				if path, ok := object.Value("path").(string); ok {
					paths = append(paths, path)
				}
			}
		}
		slices.Sort(paths)
		return paths
	}
	var want []string
	expect := func(what string, paths ...string) {
		t.Helper()
		want = append(want, paths...)
		slices.Sort(want)
		if got := recorded(); !slices.Equal(got, want) {
			t.Fatalf("%s: media candidates = %v, want %v", what, got, want)
		}
	}

	root := authoritySession(t, st)
	child := besideSession(t, st, "work", root)
	parentDoc, childDoc := document("default", "a", "parent.pdf"), document("work", "a", "child.pdf")
	hosted(root, parentDoc)
	hosted(child, childDoc)
	if removed, err := st.Delete(ctx, root); err != nil || !sameIDs(removed, []string{root, child}) {
		t.Fatalf("Delete() = %v, %v", removed, err)
	}
	expect("delete cascading to cross-profile subagent", parentDoc, childDoc)

	checked := authoritySession(t, st)
	checkedDoc, stray := document("default", "b", "checked.pdf"), document("work", "b", "stray.pdf")
	hosted(checked, checkedDoc, stray)
	if removed, err := st.DeleteChecked(ctx, checked, sessions.DeleteCheck{}); err != nil || !slices.Equal(removed, []string{checked}) {
		t.Fatalf("DeleteChecked() = %v, %v", removed, err)
	}
	expect("checked delete ignoring foreign-profile path", checkedDoc)

	empty := besideSession(t, st, "work", "")
	emptyDoc := document("work", "c", "empty.pdf")
	hosted(empty, emptyDoc)
	if removed, err := st.DeleteIfEmpty(ctx, empty); err != nil || !slices.Equal(removed, []string{empty}) {
		t.Fatalf("DeleteIfEmpty() = %v, %v", removed, err)
	}
	expect("DeleteIfEmpty", emptyDoc)

	cleared := besideSession(t, st, "other", "")
	clearedDoc := document("other", "d", "cleared.pdf")
	hosted(cleared, clearedDoc)
	if err := st.Clear(ctx, "other"); err != nil {
		t.Fatal(err)
	}
	expect("Clear", clearedDoc)
}
