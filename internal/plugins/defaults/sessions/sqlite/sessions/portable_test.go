package sessions

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/export"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// restoredBackup reads a JSONL backup and returns its transcripts in restore order.
func restoredBackup(t *testing.T, data []byte) []*sessionsv1.Transcript {
	t.Helper()
	backup, err := export.ReadBackup(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if len(backup.Problems) > 0 {
		t.Fatalf("backup reported problems: %v", backup.Problems)
	}
	var out []*sessionsv1.Transcript
	if err := backup.Batches(backup.Sessions(), func(batch []*sessionsv1.Transcript) error {
		out = append(out, batch...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// importedAt is a valid baseline timestamp within the store's trusted range.
var importedAt = timestamppb.New(time.Unix(1_700_000_000, 0))

// Verifies that Import inserts all sessions before attaching parents, drops cycle-closing links, and counts missing or cyclic parents as detached.
func TestImportLinksParentsOnceEverySessionIsStored(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t, t.TempDir())
	session := func(id, parent, relation string) *sessionsv1.Transcript {
		return &sessionsv1.Transcript{Session: &sessionsv1.Session{Id: id, Source: "cli", ParentId: parent, Relation: relation, Created: importedAt}}
	}
	response, err := st.Import(ctx, "default", []*sessionsv1.Transcript{session("child", "root", sessions.RelationBranch), session("root", "", ""),
		session("a", "b", sessions.RelationFork), session("b", "a", sessions.RelationFork), session("lost", "missing", sessions.RelationBranch)})
	if err != nil {
		t.Fatal(err)
	}
	if len(response.GetIds()) != 5 || response.GetDetached() != 2 {
		t.Fatalf("import stored %v and detached %d, want 5 sessions and 2 detached", response.GetIds(), response.GetDetached())
	}
	parent := func(id string) string {
		got, err := st.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return got.GetParentId()
	}
	if parent("child") != "root" || parent("lost") != "" {
		t.Errorf("child parent is %q and lost parent is %q, want root and empty", parent("child"), parent("lost"))
	}
	// For mutually referencing sessions, the first link is dropped as a cycle while the second links to the first.
	if parent("a") != "" || parent("b") != "a" {
		t.Errorf("a parent is %q and b parent is %q, want empty and a", parent("a"), parent("b"))
	}
}

// Verifies that Import clears live routing/activity fields, filters non-finite costs, validates project IDs, and lifts retirement markers.
func TestImportResetsTheRouteAndLiftsTheMarker(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t, t.TempDir())
	st.registry.Filing(func(project string) bool { return project == "kept" })
	if err := st.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES ('gone', ?, 0)`, now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	given := []*sessionsv1.Transcript{{Session: &sessionsv1.Session{Id: "gone", Source: "telegram", ApprovalMode: approvalsconfig.Off, Rewinds: 3,
		Created: importedAt, Updated: timestamppb.New(time.Unix(1_700_000_500, 0)), Activity: "working on the export",
		LastActivityProvenance: "agent.compression", ProjectId: "kept", Usage: &sessionsv1.Usage{EstimatedCost: math.NaN(),
			ActualCost: math.Inf(1)}, Peer: &sessionsv1.Peer{UserId: "u", SessionKey: "agent:main:telegram:dm:1", ChatId: "1", ChatType: "dm",
			ThreadId: "t", DisplayName: "d", Origin: `{"platform": "telegram"}`}},
		Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "hi", Spent: &sessionsv1.Usage{EstimatedCost: math.NaN()}}}},
		{Session: &sessionsv1.Session{Id: "elsewhere", Source: "cli", Created: importedAt, ProjectId: "archived"}}}
	if _, err := st.Import(ctx, "default", given); err != nil {
		t.Fatal(err)
	}
	if retired, err := st.RetiredSession(ctx, "gone"); err != nil || retired {
		t.Fatalf("restored session still marked retired (%v)", err)
	}
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var user, key, chat, origin, project, other, described, provenance sql.NullString
	var activity, latest, unmoved, estimated, actual sql.NullFloat64
	var rewinds int
	var mode string
	err = db.QueryRowContext(ctx, `SELECT user_id, session_key, chat_id, origin_json, project_id, (SELECT project_id FROM sessions WHERE
		id = 'elsewhere'), last_activity_at, (SELECT MAX(timestamp) FROM messages WHERE session_id = 'gone'), (SELECT last_activity_at FROM
		sessions WHERE id = 'elsewhere'), last_activity_description, last_activity_provenance, estimated_cost_usd, actual_cost_usd,
		approval_mode, rewind_count FROM sessions WHERE id = 'gone'`).
		Scan(&user, &key, &chat, &origin, &project, &other, &activity, &latest, &unmoved, &described, &provenance, &estimated, &actual, &mode,
			&rewinds)
	done()
	if err != nil {
		t.Fatal(err)
	}
	if user.String != "u" || key.Valid || chat.Valid || origin.Valid || described.Valid || provenance.Valid || mode != "" || rewinds != 0 {
		t.Errorf("row has user %q, key %v, chat %v, origin %v, activity %v from %v, approval mode %q, rewinds %d", user.String, key, chat,
			origin, described, provenance, mode, rewinds)
	}
	// Imported last_activity_at reflects the latest message timestamp, or NULL when there are no messages.
	if !activity.Valid || activity != latest || unmoved.Valid {
		t.Errorf("last_activity_at is %v (latest msg %v), empty session has %v", activity, latest, unmoved)
	}
	if estimated.Valid || actual.Valid {
		t.Errorf("non-finite costs stored as %v and %v, want NULL", estimated, actual)
	}
	if project.String != "kept" || other.Valid {
		t.Errorf("project_id stored as %v and %v, want kept and NULL", project, other)
	}
	transcripts, err := st.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Ids: []string{"gone"}}})
	if err != nil || len(transcripts) != 1 || len(transcripts[0].GetMessages()) != 1 {
		t.Fatalf("export returned %v: %v", transcripts, err)
	}
	if spent := transcripts[0].GetMessages()[0].GetSpent().GetEstimatedCost(); spent != 0 {
		t.Errorf("message estimated cost is %v, want 0", spent)
	}
}

// Verifies that previously imported foreign sessions are detected by origin ID or path and reported in Existing.
func TestImportFindsAConversationImportedBefore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t, t.TempDir())
	foreign := func(path, id string) *sessionsv1.Transcript {
		f := &sessions.Imported{Importer: "agent-a", Path: path, ID: id, Modified: importedAt.AsTime(),
			Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "hello"}}}
		return f.Transcript("Agent A", "default")
	}
	first, err := st.Import(ctx, "", []*sessionsv1.Transcript{foreign("/a.jsonl", "x"), foreign("/b.jsonl", "")})
	if err != nil || len(first.GetIds()) != 2 {
		t.Fatalf("first import stored %v: %v", first.GetIds(), err)
	}
	again, err := st.Import(ctx, "", []*sessionsv1.Transcript{foreign("/moved.jsonl", "x"), foreign("/b.jsonl", ""), foreign("/c.jsonl", "")})
	if err != nil {
		t.Fatal(err)
	}
	if len(again.GetIds()) != 1 || !slices.Equal(again.GetExisting(), first.GetIds()) {
		t.Errorf("second import stored %v with existing %v, want 1 new session and %v", again.GetIds(), again.GetExisting(),
			first.GetIds())
	}
	got, err := st.Get(ctx, first.GetIds()[0])
	if err != nil {
		t.Fatal(err)
	}
	if held, ok := sessions.ImportedOf(&sessionsv1.Transcript{Session: got}); !ok || held.ID != "x" {
		t.Errorf("imported session has origin %q", got.GetPeer().GetOrigin())
	}
}

// Verifies that merged exports collapse compression chains while keeping forks separate, and Import reopens orphaned compression roots.
func TestImportReopensAnOrphanAndExportMergesALineage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	chain := []*sessionsv1.Transcript{
		{Session: &sessionsv1.Session{Id: "root", Source: "cli", Created: importedAt, Ended: importedAt, EndReason: sessions.EndCompression},
			Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "first"}}},
		{Session: &sessionsv1.Session{Id: "tip", Source: "cli", Created: importedAt, ParentId: "root", Relation: sessions.RelationContinuation},
			Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "second"}}},
		{Session: &sessionsv1.Session{Id: "fork", Source: "cli", Created: importedAt, ParentId: "tip", Relation: sessions.RelationFork},
			Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "aside"}}},
	}
	st, _ := openTestStore(t, t.TempDir())
	if _, err := st.Import(ctx, "default", chain); err != nil {
		t.Fatal(err)
	}
	if root, err := st.Get(ctx, "root"); err != nil || root.GetEndReason() != sessions.EndCompression {
		t.Fatalf("root session has end reason %q (%v)", root.GetEndReason(), err)
	}
	joined, err := st.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Ids: []string{"root", "tip"}}, Merged: true})
	if err != nil || len(joined) != 1 {
		t.Fatalf("merged export returned %v: %v", joined, err)
	}
	var texts []string
	for _, m := range joined[0].GetMessages() {
		texts = append(texts, m.GetText())
	}
	if joined[0].GetSession().GetId() != "tip" || !slices.Equal(texts, []string{"first", "second"}) ||
		!slices.Equal(joined[0].GetSegments(), []string{"root", "tip"}) {
		t.Errorf("merged export returned %s with %q and segments %q", joined[0].GetSession().GetId(), texts, joined[0].GetSegments())
	}
	forked, err := st.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Ids: []string{"fork"}}, Merged: true})
	if err != nil || len(forked) != 1 || !slices.Equal(forked[0].GetSegments(), []string{"fork"}) {
		t.Errorf("merged export of fork returned %v: %v", forked, err)
	}
	plain, err := st.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Ids: []string{"tip"}}, Lineage: true})
	if err != nil || len(plain) != 2 || plain[0].GetSegments() != nil || plain[1].GetSegments() != nil {
		t.Errorf("lineage export returned %v: %v", plain, err)
	}
	other, _ := openTestStore(t, t.TempDir())
	if _, err := other.Import(ctx, "default", chain[:1]); err != nil {
		t.Fatal(err)
	}
	if root, err := other.Get(ctx, "root"); err != nil || root.GetEndReason() != "" || root.GetEnded() != nil {
		t.Errorf("orphaned root has end reason %q at %v (%v), want open", root.GetEndReason(), root.GetEnded(), err)
	}
}

// Verifies that Import remaps ForkAfterRowId to new row IDs and preserves the latest non-empty reaction per author.
func TestImportKeepsTheBranchPointAndTheReactions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t, t.TempDir())
	given := &sessionsv1.Transcript{Session: &sessionsv1.Session{Id: "branched", Source: "cli", Created: importedAt, ForkAfterRowId: 41},
		Messages: []*sessionsv1.Message{{Id: 40, Role: sessionsv1.Role_ROLE_USER, Text: "copied"}, {Id: 41, Role: sessionsv1.Role_ROLE_ASSISTANT,
			Text: "copied too"}, {Id: 90, Role: sessionsv1.Role_ROLE_USER, Text: "new", Reactions: []*sessionsv1.Reaction{
			{Emoji: "+1", Author: "user", At: importedAt}, {Emoji: " ", Author: "agent"}, {Emoji: "heart", Author: "user", At: importedAt}}}}}
	if _, err := st.Import(ctx, "default", []*sessionsv1.Transcript{given}); err != nil {
		t.Fatal(err)
	}
	transcripts, err := st.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Ids: []string{"branched"}}})
	if err != nil || len(transcripts) != 1 || len(transcripts[0].GetMessages()) != 3 {
		t.Fatalf("export returned %v: %v", transcripts, err)
	}
	stored := transcripts[0].GetMessages()
	if fork := transcripts[0].GetSession().GetForkAfterRowId(); fork != stored[1].GetId() {
		t.Errorf("branch point is %d, want remapped ID %d", fork, stored[1].GetId())
	}
	reactions := stored[2].GetReactions()
	if len(reactions) != 1 || reactions[0].GetEmoji() != "heart" || reactions[0].GetAuthor() != "user" {
		t.Errorf("reactions are %v, want only heart by user", reactions)
	}
}

// Verifies that Import coerces out-of-window timestamps (including values beyond year 2262) into the trusted range.
func TestImportStoresNoTimeOutsideTheWindow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t, t.TempDir())
	// Year 2600 overflows 64-bit nanoseconds (max 2262), verifying whole-second validation.
	far := timestamppb.New(time.Date(2600, time.March, 1, 0, 0, 0, 0, time.UTC))
	before := now()
	given := []*sessionsv1.Transcript{
		{Session: &sessionsv1.Session{Id: "far", Source: "cli", Created: far, Ended: far, EndReason: "user_exit", Read: far},
			Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "hi", Time: far, Reactions: []*sessionsv1.Reaction{
				{Emoji: "+1", Author: "user", At: far}}}}},
		{Session: &sessionsv1.Session{Id: "late", Source: "cli", Created: importedAt, Ended: timestamppb.New(time.Unix(-5, 0)),
			EndReason: "user_exit"}, Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "hi",
			Time: timestamppb.New(time.Unix(1_700_000_900, 0))}}},
	}
	if _, err := st.Import(ctx, "default", given); err != nil {
		t.Fatal(err)
	}
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	var started, ended, message, reacted, lateEnd float64
	var read sql.NullFloat64
	if err := db.QueryRowContext(ctx, `SELECT started_at, ended_at, last_read_at, (SELECT timestamp FROM messages WHERE session_id = 'far'),
		(SELECT at FROM message_reactions WHERE session_id = 'far'), (SELECT ended_at FROM sessions WHERE id = 'late') FROM sessions
		WHERE id = 'far'`).Scan(&started, &ended, &read, &message, &reacted, &lateEnd); err != nil {
		t.Fatal(err)
	}
	after := now()
	for name, at := range map[string]float64{"start": started, "message": message, "reaction": reacted} {
		if at < before || at > after {
			t.Errorf("%s stored at %v, want import timestamp between %v and %v", name, at, before, after)
		}
	}
	if ended != started || read.Valid {
		t.Errorf("ended_at is %v (start %v) and last_read_at is %v, want start and NULL", ended, started, read)
	}
	if lateEnd != 1_700_000_900 {
		t.Errorf("pre-1970 ended_at stored as %v, want latest message timestamp 1700000900", lateEnd)
	}
	if got, err := st.Get(ctx, "far"); err != nil || got.GetEnded() == nil || got.GetEndReason() != "user_exit" {
		t.Errorf("session has ended=%v, reason=%q (%v), want ended", got.GetEnded(), got.GetEndReason(), err)
	}
}

// Verifies that Import preserves session flags, clears auto_archived when unarchived, rebuilds counters, and skips existing IDs.
func TestImportKeepsTheFlagsAndSkipsAStoredID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t, t.TempDir())
	flagged := &sessionsv1.Transcript{Session: &sessionsv1.Session{Id: "flags", Source: "cli", Created: importedAt, Archived: true,
		AutoArchived: true, Pinned: true, Hidden: true, Messages: 999, ToolCalls: 999}, Messages: []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: "live"},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "compacted", Compacted: true},
		{Role: sessionsv1.Role_ROLE_USER, Text: "rewound", Removed: true},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "calling", ToolCalls: []*sessionsv1.ToolCall{{Id: "c1", Name: "f", Arguments: "{}"}}},
	}}
	unarchived := &sessionsv1.Transcript{Session: &sessionsv1.Session{Id: "auto", Source: "cli", Created: importedAt, AutoArchived: true}}
	if _, err := st.Import(ctx, "default", []*sessionsv1.Transcript{flagged, unarchived}); err != nil {
		t.Fatal(err)
	}
	got, err := st.Get(ctx, "flags")
	if err != nil {
		t.Fatal(err)
	}
	if !got.GetArchived() || !got.GetAutoArchived() || !got.GetPinned() || !got.GetHidden() || got.GetMessages() != 2 || got.GetToolCalls() != 1 {
		t.Errorf("flags has archived=%v auto=%v pinned=%v hidden=%v messages=%d tool_calls=%d, want all flags, 2, and 1",
			got.GetArchived(), got.GetAutoArchived(), got.GetPinned(), got.GetHidden(), got.GetMessages(), got.GetToolCalls())
	}
	if auto, err := st.Get(ctx, "auto"); err != nil || auto.GetAutoArchived() {
		t.Errorf("unarchived session retained auto_archived (%v)", err)
	}
	transcripts, err := st.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Ids: []string{"flags"}}})
	if err != nil || len(transcripts) != 1 || len(transcripts[0].GetMessages()) != 4 {
		t.Fatalf("export returned %v: %v", transcripts, err)
	}
	var states []string
	for _, m := range transcripts[0].GetMessages() {
		states = append(states, fmt.Sprintf("%s %v %v", m.GetText(), m.GetCompacted(), m.GetRemoved()))
	}
	if want := []string{"live false false", "compacted true false", "rewound false true", "calling false false"}; !slices.Equal(states, want) {
		t.Errorf("messages state = %q, want %q", states, want)
	}
	again, err := st.Import(ctx, "default", []*sessionsv1.Transcript{flagged})
	if err != nil || len(again.GetIds()) != 0 || !slices.Equal(again.GetSkipped(), []string{"flags"}) {
		t.Fatalf("duplicate import stored %v and skipped %v (%v), want flags skipped", again.GetIds(), again.GetSkipped(), err)
	}
	if got, err := st.Get(ctx, "flags"); err != nil || got.GetMessages() != 2 {
		t.Errorf("skipped session has %d messages (%v), want 2", got.GetMessages(), err)
	}
}

// Verifies that Import normalizes unknown title sources to user and disambiguates foreign title conflicts with an ID suffix.
func TestImportKeepsATitleOfAnUnknownSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t, t.TempDir())
	if _, err := st.Import(ctx, "default", []*sessionsv1.Transcript{
		{Session: &sessionsv1.Session{Id: "odd", Source: "cli", Created: importedAt, Title: "Odd source", TitleSource: "robot"}},
		{Session: &sessionsv1.Session{Id: "derived", Source: "cli", Created: importedAt, Title: "Derived one", TitleSource: sessions.TitleDerived}},
	}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string][2]string{"odd": {"Odd source", sessions.TitleUser}, "derived": {"Derived one", sessions.TitleDerived}} {
		got, err := st.Get(ctx, id)
		if err != nil || got.GetTitle() != want[0] || got.GetTitleSource() != want[1] {
			t.Errorf("%s has title %q from %q (%v), want %q from %q", id, got.GetTitle(), got.GetTitleSource(), err, want[0], want[1])
		}
	}
	// Foreign title collisions append an ID suffix before trying numbered lineage titles.
	f := &sessions.Imported{Importer: "agent-a", Path: "/odd.jsonl", Modified: importedAt.AsTime(),
		Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "hello"}}}
	foreign := f.Transcript("Agent A", "default")
	foreign.Session.Title = "Odd source"
	imported, err := st.Import(ctx, "", []*sessionsv1.Transcript{foreign})
	if err != nil || len(imported.GetIds()) != 1 {
		t.Fatalf("foreign import stored %v: %v", imported.GetIds(), err)
	}
	id := imported.GetIds()[0]
	if got, err := st.Get(ctx, id); err != nil || got.GetTitle() != "Odd source ("+id[max(0, len(id)-12):]+")" {
		t.Errorf("foreign session has title %q (%v), want title with ID suffix", got.GetTitle(), err)
	}
}

// Verifies that Export orders results by descending recency and updates imported session activity to the latest message time.
func TestExportOrdersByRecency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t, t.TempDir())
	at := func(offset int64) *timestamppb.Timestamp { return timestamppb.New(time.Unix(1_700_000_000+offset, 0)) }
	session := func(id, source string, offset int64) *sessionsv1.Transcript {
		return &sessionsv1.Transcript{Session: &sessionsv1.Session{Id: id, Source: source, Created: importedAt},
			Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: id, Time: at(offset)}}}
	}
	if _, err := st.Import(ctx, "default", []*sessionsv1.Transcript{session("old", "cli", 0), session("new", "cli", 100),
		session("tg", "telegram", 50)}); err != nil {
		t.Fatal(err)
	}
	exported := func(filter *sessionsv1.Filter) []string {
		transcripts, err := st.Export(ctx, &sessionsv1.ExportRequest{Filter: filter})
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, transcript := range transcripts {
			ids = append(ids, transcript.GetSession().GetId())
		}
		return ids
	}
	if ids := exported(&sessionsv1.Filter{}); !slices.Equal(ids, []string{"new", "tg", "old"}) {
		t.Errorf("export returned %v, want [new tg old]", ids)
	}
	if ids := exported(&sessionsv1.Filter{Source: "telegram"}); !slices.Equal(ids, []string{"tg"}) {
		t.Errorf("telegram export returned %v, want [tg]", ids)
	}
	if got, err := st.Get(ctx, "new"); err != nil || !got.GetUpdated().AsTime().Equal(at(100).AsTime()) {
		t.Errorf("imported session updated at %v (%v), want latest message at %v", got.GetUpdated(), err, at(100))
	}
}

// Verifies that missing billed costs and explicit project detachments round-trip across export, backup, and import.
func TestImportKeepsAMissingCostAndADetach(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t, t.TempDir())
	detached, folder, billed := storedSession(t, st, nil), storedSession(t, st, nil), storedSession(t, st, nil)
	storedExec(t, st, `UPDATE sessions SET estimated_cost_usd = 2.5`)
	storedExec(t, st, `UPDATE sessions SET project_id = '' WHERE id = ?`, detached)
	storedExec(t, st, `UPDATE sessions SET actual_cost_usd = 0 WHERE id = ?`, billed)
	want := map[string][2]bool{detached: {false, true}, folder: {false, false}, billed: {true, false}}
	states := func(st *store) {
		t.Helper()
		for id, w := range want {
			got, err := st.Get(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if got.GetUsage().GetBilled() != w[0] || got.GetProjectDetached() != w[1] || got.GetUsage().GetEstimatedCost() != 2.5 {
				t.Errorf("%s has billed=%v detached=%v estimate=%v, want %v %v 2.5", id, got.GetUsage().GetBilled(),
					got.GetProjectDetached(), got.GetUsage().GetEstimatedCost(), w[0], w[1])
			}
		}
	}
	states(st)
	transcripts, err := st.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Ids: []string{detached, folder, billed}}})
	if err != nil || len(transcripts) != 3 {
		t.Fatalf("export returned %v: %v", transcripts, err)
	}
	data, err := export.JSONL(transcripts)
	if err != nil {
		t.Fatal(err)
	}
	other, _ := openTestStore(t, t.TempDir())
	if imported, err := other.Import(ctx, "default", restoredBackup(t, data)); err != nil || len(imported.GetIds()) != 3 {
		t.Fatalf("import stored %v: %v", imported.GetIds(), err)
	}
	states(other)
	db, done, err := other.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	for id, w := range want {
		var actual sql.NullFloat64
		var project sql.NullString
		if err := db.QueryRowContext(ctx, `SELECT actual_cost_usd, project_id FROM sessions WHERE id = ?`, id).Scan(&actual, &project); err != nil {
			t.Fatal(err)
		}
		if actual.Valid != w[0] || actual.Valid && actual.Float64 != 0 || project.Valid != w[1] || project.String != "" {
			t.Errorf("%s stored actual_cost_usd=%v project_id=%v, want valid=%v and detached=%v", id, actual, project, w[0], w[1])
		}
	}
}

// Verifies that Export includes every stored row column in Row and Import resets internal runtime columns.
func TestExportCarriesTheStoredRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t, t.TempDir())
	id := storedSession(t, st, nil)
	storedExec(t, st, `UPDATE sessions SET compression_failure_error = 'boom', runtime_revision = 3 WHERE id = ?`, id)
	transcripts, err := st.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Ids: []string{id}}})
	if err != nil || len(transcripts) != 1 {
		t.Fatalf("export returned %v: %v", transcripts, err)
	}
	decoded, err := jsonx.Decode([]byte(transcripts[0].GetRow()))
	row, ok := decoded.(*jsonx.Object)
	if err != nil || !ok {
		t.Fatalf("row %q is not a JSON object (%v)", transcripts[0].GetRow(), err)
	}
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	listed, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info('sessions') ORDER BY cid`)
	if err != nil {
		done()
		t.Fatal(err)
	}
	names, err := collect(listed)
	done()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(row.Keys(), names) {
		t.Errorf("row keys = %v, want %v", row.Keys(), names)
	}
	if row.Value("id") != id || row.Value("compression_failure_error") != "boom" || row.Value("runtime_revision") != json.Number("3") ||
		row.Value("ended_at") != nil {
		t.Errorf("row has id=%v error=%v revision=%v ended_at=%v", row.Value("id"), row.Value("compression_failure_error"),
			row.Value("runtime_revision"), row.Value("ended_at"))
	}
	data, err := export.JSONL(transcripts)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"compression_failure_error":"boom"`) || !strings.Contains(string(data), `"runtime_revision":3`) {
		t.Errorf("backup line omitted stored columns: %s", data)
	}
	other, _ := openTestStore(t, t.TempDir())
	if imported, err := other.Import(ctx, "default", restoredBackup(t, data)); err != nil || len(imported.GetIds()) != 1 {
		t.Fatalf("import stored %v: %v", imported.GetIds(), err)
	}
	read, finished, err := other.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer finished()
	var failure sql.NullString
	var revision int64
	if err := read.QueryRowContext(ctx, `SELECT compression_failure_error, runtime_revision FROM sessions WHERE id = ?`, id).
		Scan(&failure, &revision); err != nil {
		t.Fatal(err)
	}
	if failure.Valid || revision != 0 {
		t.Errorf("imported row retained error=%v and revision=%d, want NULL and 0", failure, revision)
	}
}

// checkpointWire is a test transport storing checkpoints under carrier key "wire".
type checkpointWire struct{}

func (checkpointWire) Factories() map[provider.APIMode]provider.Factory { return nil }

func (checkpointWire) Checkpointed(key string, carrier []byte) bool {
	_, held := shedCheckpoints(carrier)
	return key == "wire" && held
}

func (checkpointWire) Shed(key string, _, carrier []byte) ([]byte, bool) {
	if key != "wire" {
		return carrier, false
	}
	return shedCheckpoints(carrier)
}

// Verifies that ShedImported strips shadowed checkpoints from older active replies while keeping compacted and unowned carriers intact.
func TestShedImportedDropsTheCheckpointsANewerReplyShadows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t, t.TempDir())
	reply := func(compacted bool) *sessionsv1.Message {
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "reply", Compacted: compacted, Carriers: map[string][]byte{
			"wire": carrierOf(t, "checkpoint", "reasoning"), "other": carrierOf(t, "checkpoint")}}
	}
	given := &sessionsv1.Transcript{Session: &sessionsv1.Session{Id: "shed", Source: "cli", Created: importedAt},
		Messages: []*sessionsv1.Message{reply(false), {Role: sessionsv1.Role_ROLE_USER, Text: "more"}, reply(false), reply(false), reply(true)}}
	imported, err := st.Import(ctx, "default", []*sessionsv1.Transcript{given})
	if err != nil || len(imported.GetIds()) != 1 {
		t.Fatalf("import stored %v: %v", imported.GetIds(), err)
	}
	wires := &transport.Registry{}
	wires.Register(checkpointWire{})
	if n := export.ShedImported(ctx, st, wires, imported.GetIds()); n != 2 {
		t.Errorf("ShedImported rewrote %d rows, want 2", n)
	}
	stored, err := st.Messages(ctx, "shed", sessions.All)
	if err != nil || len(stored) != 5 {
		t.Fatalf("Messages returned %v: %v", stored, err)
	}
	var wire, other [][]string
	for _, m := range stored {
		if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
			wire, other = append(wire, carrierTypes(t, m.GetCarriers()["wire"])), append(other, carrierTypes(t, m.GetCarriers()["other"]))
		}
	}
	want := [][]string{{"reasoning"}, {"reasoning"}, {"checkpoint", "reasoning"}, {"checkpoint", "reasoning"}}
	if !slices.EqualFunc(wire, want, slices.Equal) {
		t.Errorf("wire carriers = %v, want %v", wire, want)
	}
	for i, types := range other {
		if !slices.Equal(types, []string{"checkpoint"}) {
			t.Errorf("reply %d unowned carrier = %v, want [checkpoint]", i, types)
		}
	}
	if n := export.ShedImported(ctx, st, wires, imported.GetIds()); n != 0 {
		t.Errorf("second ShedImported rewrote %d rows, want 0", n)
	}
	if n := export.ShedImported(ctx, st, nil, imported.GetIds()); n != 0 {
		t.Errorf("ShedImported with nil registry rewrote %d rows, want 0", n)
	}
}
