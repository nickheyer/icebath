package sessions

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// A delete, and a prompt stored for a session, sweep the stored prompts and tool lists that no session names any more, and keep each
// one that a session still names as its prompt or as the tool list of its prompt. A sweep that looked at the prompt column alone would
// try to remove a tool list still in use, which the link from sessions.tools_hash refuses, so the delete would fail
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
				t.Errorf("%s: the stored row %s is gone", what, hash)
			}
		}
	}
	if err := st.Own(t.Context(), stays); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSystemPrompt(t.Context(), stays, "a third prompt", nil); err != nil {
		t.Fatalf("storing a prompt while a tool list is in use: %v", err)
	}
	kept("after a prompt was stored", "p-gone", "t-gone", "t-stays")
	for _, hash := range []string{"p-stays", "unused"} {
		if n := readCount(t, st, `SELECT COUNT(*) FROM system_prompts WHERE hash = ?`, hash); n != 0 {
			t.Errorf("storing a prompt kept the row %s that no session names", hash)
		}
	}
	if _, err := st.Delete(t.Context(), gone); err != nil {
		t.Fatalf("deleting a session while another names a tool list: %v", err)
	}
	kept("after the delete", "t-stays")
	if n := readCount(t, st, `SELECT COUNT(*) FROM system_prompts WHERE hash IN ('p-gone', 't-gone')`); n != 0 {
		t.Errorf("the delete kept %d rows that only the deleted session named", n)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM system_prompts`); n != 2 {
		t.Errorf("the store holds %d prompt rows, want the tool list in use and the prompt stored last", n)
	}
}

// Each delete records the hosted documents that the settled inputs of a removed session name under the media root of the profile that
// session is on: a delete for the session asked for and for a subagent session of it on another profile, whose document lies under the
// root of that other profile; a delete that the store still matches; the housekeeping delete of an empty session; and the delete of a
// profile. A document under the root of another profile than the session's is no document of the session and records nothing
// (upstream retire_media with the profile's native_inputs_root)
func TestDeletesRecordHostedDocumentsUnderTheRootOfEachProfile(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	// document returns the path of a document under the media root of the profile, in the folder named by the digest
	document := func(profile, digit, name string) string {
		return filepath.Join(st.mediaRoot(profile), strings.Repeat(digit, 64), name)
	}
	// hosted stores a settled hosted input on the session whose prompt names the documents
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
			t.Fatalf("%s: the media candidates are %v, want %v", what, got, want)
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
	expect("a delete reaching a subagent on another profile", parentDoc, childDoc)

	checked := authoritySession(t, st)
	checkedDoc, stray := document("default", "b", "checked.pdf"), document("work", "b", "stray.pdf")
	hosted(checked, checkedDoc, stray)
	if removed, err := st.DeleteChecked(ctx, checked, sessions.DeleteCheck{}); err != nil || !slices.Equal(removed, []string{checked}) {
		t.Fatalf("DeleteChecked() = %v, %v", removed, err)
	}
	expect("a checked delete, which leaves the document under the root of another profile", checkedDoc)

	empty := besideSession(t, st, "work", "")
	emptyDoc := document("work", "c", "empty.pdf")
	hosted(empty, emptyDoc)
	if removed, err := st.DeleteIfEmpty(ctx, empty); err != nil || !slices.Equal(removed, []string{empty}) {
		t.Fatalf("DeleteIfEmpty() = %v, %v", removed, err)
	}
	expect("the delete of an empty session", emptyDoc)

	cleared := besideSession(t, st, "other", "")
	clearedDoc := document("other", "d", "cleared.pdf")
	hosted(cleared, clearedDoc)
	if err := st.Clear(ctx, "other"); err != nil {
		t.Fatal(err)
	}
	expect("a profile delete", clearedDoc)
}
