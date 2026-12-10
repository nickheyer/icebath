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

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/export"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// restoredBackup reads a JSONL backup the way a restore reads it and returns every session it holds, in the order a restore imports them
func restoredBackup(t *testing.T, data []byte) []*sessionsv1.Transcript {
	t.Helper()
	backup, err := export.ReadBackup(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if len(backup.Problems) > 0 {
		t.Fatalf("the backup has the problems %v", backup.Problems)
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

// importedAt is a time inside the trust window that the sessions of these tests start at
var importedAt = timestamppb.New(time.Unix(1_700_000_000, 0))

// An import stores every session before it links any, so a child given before its parent still links to it, the link that would close a
// loop of parents is dropped, and a parent in neither the import nor the store leaves its child on its own; both are counted as detached
// (upstream _attach_import_parents, test_maintenance_contract.py)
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
		t.Fatalf("the import stored %v and detached %d, want five sessions and two detached", response.GetIds(), response.GetDetached())
	}
	parent := func(id string) string {
		got, err := st.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return got.GetParentId()
	}
	if parent("child") != "root" || parent("lost") != "" {
		t.Errorf("child links to %q and lost to %q, want root and none", parent("child"), parent("lost"))
	}
	// Of two sessions naming each other, the link of the first one given closes the loop and is dropped, and the later one links to it
	if parent("a") != "" || parent("b") != "a" {
		t.Errorf("a links to %q and b to %q, want a on its own and b linked to a", parent("a"), parent("b"))
	}
}

// An import leaves out what ties a row to where it ran: the chat route, the approvals setting, the rewind count and the last activity. It
// keeps the user, stores a cost that is no finite number as none, keeps a message's spending finite, files the session under a project
// only while the project is kept, and lifts the deletion marker of the id it restores (upstream _import_session_row,
// _import_float_or_finite and _import_project_id; ruling 3.16)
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
	given := []*sessionsv1.Transcript{{Session: &sessionsv1.Session{Id: "gone", Source: "telegram", Yolo: true, Rewinds: 3, Created: importedAt,
		Updated: timestamppb.New(time.Unix(1_700_000_500, 0)), Activity: "working on the export", LastActivityProvenance: "agent.compression",
		ProjectId: "kept", Usage: &sessionsv1.Usage{EstimatedCost: math.NaN(),
			ActualCost: math.Inf(1)}, Peer: &sessionsv1.Peer{UserId: "u", SessionKey: "agent:main:telegram:dm:1", ChatId: "1", ChatType: "dm",
			ThreadId: "t", DisplayName: "d", Origin: `{"platform": "telegram"}`}},
		Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "hi", Spent: &sessionsv1.Usage{EstimatedCost: math.NaN()}}}},
		{Session: &sessionsv1.Session{Id: "elsewhere", Source: "cli", Created: importedAt, ProjectId: "archived"}}}
	if _, err := st.Import(ctx, "default", given); err != nil {
		t.Fatal(err)
	}
	if retired, err := st.RetiredSession(ctx, "gone"); err != nil || retired {
		t.Fatalf("the restored id still reads retired (%v)", err)
	}
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var user, key, chat, origin, project, other, described, provenance sql.NullString
	var activity, latest, unmoved, estimated, actual sql.NullFloat64
	var yolo, rewinds int
	err = db.QueryRowContext(ctx, `SELECT user_id, session_key, chat_id, origin_json, project_id, (SELECT project_id FROM sessions WHERE
		id = 'elsewhere'), last_activity_at, (SELECT MAX(timestamp) FROM messages WHERE session_id = 'gone'), (SELECT last_activity_at FROM
		sessions WHERE id = 'elsewhere'), last_activity_description, last_activity_provenance, estimated_cost_usd, actual_cost_usd, yolo,
		rewind_count FROM sessions WHERE id = 'gone'`).
		Scan(&user, &key, &chat, &origin, &project, &other, &activity, &latest, &unmoved, &described, &provenance, &estimated, &actual, &yolo,
			&rewinds)
	done()
	if err != nil {
		t.Fatal(err)
	}
	if user.String != "u" || key.Valid || chat.Valid || origin.Valid || described.Valid || provenance.Valid || yolo != 0 || rewinds != 0 {
		t.Errorf("the row keeps user %q, key %v, chat %v, origin %v, activity %v from %v, yolo %d and rewinds %d", user.String, key, chat,
			origin, described, provenance, yolo, rewinds)
	}
	// The recency of an imported row is its latest message and never the activity the transcript gives, and a row without messages has none
	if !activity.Valid || activity != latest || unmoved.Valid {
		t.Errorf("the activity time reads %v with the latest message at %v, and %v without messages", activity, latest, unmoved)
	}
	if estimated.Valid || actual.Valid {
		t.Errorf("the costs that are no finite number are stored as %v and %v", estimated, actual)
	}
	if project.String != "kept" || other.Valid {
		t.Errorf("the sessions are filed under %v and %v, want kept and none", project, other)
	}
	transcripts, err := st.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Ids: []string{"gone"}}})
	if err != nil || len(transcripts) != 1 || len(transcripts[0].GetMessages()) != 1 {
		t.Fatalf("the export reads %v: %v", transcripts, err)
	}
	if spent := transcripts[0].GetMessages()[0].GetSpent().GetEstimatedCost(); spent != 0 {
		t.Errorf("the message spending reads %v, want 0", spent)
	}
}

// A conversation of another agent that an earlier import stored is found inside the write and named as existing: by the agent and the id
// of its session there, or by the agent and the file when it has none. The session keeps where it came from (upstream
// import_foreign_history and _find_foreign_import_on_conn)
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
		t.Fatalf("the first import stored %v: %v", first.GetIds(), err)
	}
	again, err := st.Import(ctx, "", []*sessionsv1.Transcript{foreign("/moved.jsonl", "x"), foreign("/b.jsonl", ""), foreign("/c.jsonl", "")})
	if err != nil {
		t.Fatal(err)
	}
	if len(again.GetIds()) != 1 || !slices.Equal(again.GetExisting(), first.GetIds()) {
		t.Errorf("the second import stored %v and names %v as existing, want one new session and %v", again.GetIds(), again.GetExisting(),
			first.GetIds())
	}
	got, err := st.Get(ctx, first.GetIds()[0])
	if err != nil {
		t.Fatal(err)
	}
	if held, ok := sessions.ImportedOf(&sessionsv1.Transcript{Session: got}); !ok || held.ID != "x" {
		t.Errorf("the imported session keeps the origin %q", got.GetPeer().GetOrigin())
	}
}

// A merged export gives each compression lineage a matching session is in once, as one transcript: the tip's session with every message
// root to tip and the ids of the sessions it joins, a fork its own lineage, and an export without merged names no segments. An import
// opens again a session that ended for a compression whose continuation it did not bring, while a session whose continuation came stays
// closed (upstream export_session_lineage, test_portability_parity.py; CMP1's orphan reopen)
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
		t.Fatalf("the root of a whole lineage reads the end %q (%v)", root.GetEndReason(), err)
	}
	joined, err := st.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Ids: []string{"root", "tip"}}, Merged: true})
	if err != nil || len(joined) != 1 {
		t.Fatalf("the merged export reads %v: %v", joined, err)
	}
	var texts []string
	for _, m := range joined[0].GetMessages() {
		texts = append(texts, m.GetText())
	}
	if joined[0].GetSession().GetId() != "tip" || !slices.Equal(texts, []string{"first", "second"}) ||
		!slices.Equal(joined[0].GetSegments(), []string{"root", "tip"}) {
		t.Errorf("the merged export reads %s with %q and the segments %q", joined[0].GetSession().GetId(), texts, joined[0].GetSegments())
	}
	forked, err := st.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Ids: []string{"fork"}}, Merged: true})
	if err != nil || len(forked) != 1 || !slices.Equal(forked[0].GetSegments(), []string{"fork"}) {
		t.Errorf("the merged export of the fork reads %v: %v", forked, err)
	}
	plain, err := st.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Ids: []string{"tip"}}, Lineage: true})
	if err != nil || len(plain) != 2 || plain[0].GetSegments() != nil || plain[1].GetSegments() != nil {
		t.Errorf("the lineage export reads %v: %v", plain, err)
	}
	other, _ := openTestStore(t, t.TempDir())
	if _, err := other.Import(ctx, "default", chain[:1]); err != nil {
		t.Fatal(err)
	}
	if root, err := other.Get(ctx, "root"); err != nil || root.GetEndReason() != "" || root.GetEnded() != nil {
		t.Errorf("the orphaned root reads the end %q at %v (%v), want it open", root.GetEndReason(), root.GetEnded(), err)
	}
}

// An import moves the last message a branch copied to the new row id of that message, and stores the reactions of each message in list
// order, one for each author with the later one kept, leaving out a cleared mark; an export reads them back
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
		t.Fatalf("the export reads %v: %v", transcripts, err)
	}
	stored := transcripts[0].GetMessages()
	if fork := transcripts[0].GetSession().GetForkAfterRowId(); fork != stored[1].GetId() {
		t.Errorf("the branch point reads %d, want the new id %d of the second message", fork, stored[1].GetId())
	}
	reactions := stored[2].GetReactions()
	if len(reactions) != 1 || reactions[0].GetEmoji() != "heart" || reactions[0].GetAuthor() != "user" {
		t.Errorf("the reactions read %v, want the heart of user alone", reactions)
	}
}

// An import never stores a time outside the trust window, also one so far past it that its count of nanoseconds would wrap back into it:
// the start becomes the time of the import, the read mark none, a message and a reaction the time of the write, and an end the latest
// trusted time the session shows, so the session still reads as ended (upstream _import_session_row with coerce_epoch)
func TestImportStoresNoTimeOutsideTheWindow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t, t.TempDir())
	// 2600 is past the 2262 that a count of nanoseconds reaches, and wraps to a time inside the window when it is counted that way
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
			t.Errorf("the %s is stored at %v, want the time of the import between %v and %v", name, at, before, after)
		}
	}
	if ended != started || read.Valid {
		t.Errorf("the end is stored at %v with the start at %v, and the read mark as %v, want the start and none", ended, started, read)
	}
	if lateEnd != 1_700_000_900 {
		t.Errorf("the end before 1970 is stored at %v, want the latest message at 1700000900", lateEnd)
	}
	if got, err := st.Get(ctx, "far"); err != nil || got.GetEnded() == nil || got.GetEndReason() != "user_exit" {
		t.Errorf("the session reads the end %v for %q (%v), want it ended", got.GetEnded(), got.GetEndReason(), err)
	}
}

// An import keeps the archived, pinned and hidden flags and the mark of the idle sweep only on an archived session, restores a message
// taken out of the model context as it was, counts the live messages and their tool calls whatever the transcript says, and skips an id
// it already stores without touching it (upstream test_maintenance_contract.py: test_import_keeps_flags_and_restores_archived_messages,
// test_import_counters_rebuilt_not_trusted, test_import_skips_existing_ids_and_rejects_invalid_payloads_wholesale)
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
		t.Errorf("flags reads archived %v, auto %v, pinned %v, hidden %v, %d messages and %d tool calls, want every flag, 2 and 1",
			got.GetArchived(), got.GetAutoArchived(), got.GetPinned(), got.GetHidden(), got.GetMessages(), got.GetToolCalls())
	}
	if auto, err := st.Get(ctx, "auto"); err != nil || auto.GetAutoArchived() {
		t.Errorf("a session that is not archived keeps the mark of the idle sweep (%v)", err)
	}
	transcripts, err := st.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Ids: []string{"flags"}}})
	if err != nil || len(transcripts) != 1 || len(transcripts[0].GetMessages()) != 4 {
		t.Fatalf("the export reads %v: %v", transcripts, err)
	}
	var states []string
	for _, m := range transcripts[0].GetMessages() {
		states = append(states, fmt.Sprintf("%s %v %v", m.GetText(), m.GetCompacted(), m.GetRemoved()))
	}
	if want := []string{"live false false", "compacted true false", "rewound false true", "calling false false"}; !slices.Equal(states, want) {
		t.Errorf("the messages read %q, want %q", states, want)
	}
	again, err := st.Import(ctx, "default", []*sessionsv1.Transcript{flagged})
	if err != nil || len(again.GetIds()) != 0 || !slices.Equal(again.GetSkipped(), []string{"flags"}) {
		t.Fatalf("the second import stored %v and skipped %v (%v), want flags skipped", again.GetIds(), again.GetSkipped(), err)
	}
	if got, err := st.Get(ctx, "flags"); err != nil || got.GetMessages() != 2 {
		t.Errorf("the skipped session reads %d messages (%v), want the 2 it had", got.GetMessages(), err)
	}
}

// An import keeps a title whose source is outside the vocabulary as a user title, where upstream imports the title and leaves its source
// out, and keeps a known source as given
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
			t.Errorf("%s reads the title %q from %q (%v), want %q from %q", id, got.GetTitle(), got.GetTitleSource(), err, want[0], want[1])
		}
	}
	// A conversation of another agent whose title another session holds takes the title with the end of its own id
	// (upstream import_foreign_history)
	f := &sessions.Imported{Importer: "agent-a", Path: "/odd.jsonl", Modified: importedAt.AsTime(),
		Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "hello"}}}
	foreign := f.Transcript("Agent A", "default")
	foreign.Session.Title = "Odd source"
	imported, err := st.Import(ctx, "", []*sessionsv1.Transcript{foreign})
	if err != nil || len(imported.GetIds()) != 1 {
		t.Fatalf("the foreign import stored %v: %v", imported.GetIds(), err)
	}
	id := imported.GetIds()[0]
	if got, err := st.Get(ctx, id); err != nil || got.GetTitle() != "Odd source ("+id[max(0, len(id)-12):]+")" {
		t.Errorf("the foreign session reads the title %q (%v), want the title with the end of its id", got.GetTitle(), err)
	}
}

// An export gives the sessions in the order of their recency, the one that moved last first, and an imported session moves last at its
// latest message (upstream export_all, test_export_all_orders_by_recency_and_filters_by_source)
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
		t.Errorf("the export gives %v, want new, tg and old", ids)
	}
	if ids := exported(&sessionsv1.Filter{Source: "telegram"}); !slices.Equal(ids, []string{"tg"}) {
		t.Errorf("the export of telegram gives %v, want tg alone", ids)
	}
	if got, err := st.Get(ctx, "new"); err != nil || !got.GetUpdated().AsTime().Equal(at(100).AsTime()) {
		t.Errorf("the imported session moved last at %v (%v), want its latest message at %v", got.GetUpdated(), err, at(100))
	}
}

// A billed cost no call carried stays missing through an export, a backup and an import, so the session totals at its estimate, a billed
// 0 stays 0, and a session the user took out of every project stays out of every project while one filed by its folder stays filed by its
// folder. The record reads both states in either store (upstream _import_float_or_finite "missing stays missing" and _import_project_id;
// test_session_project_membership.py)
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
				t.Errorf("%s reads billed %v, detached %v and the estimate %v, want %v, %v and 2.5", id, got.GetUsage().GetBilled(),
					got.GetProjectDetached(), got.GetUsage().GetEstimatedCost(), w[0], w[1])
			}
		}
	}
	states(st)
	transcripts, err := st.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Ids: []string{detached, folder, billed}}})
	if err != nil || len(transcripts) != 3 {
		t.Fatalf("the export reads %v: %v", transcripts, err)
	}
	data, err := export.JSONL(transcripts)
	if err != nil {
		t.Fatal(err)
	}
	other, _ := openTestStore(t, t.TempDir())
	if imported, err := other.Import(ctx, "default", restoredBackup(t, data)); err != nil || len(imported.GetIds()) != 3 {
		t.Fatalf("the import stored %v: %v", imported.GetIds(), err)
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
			t.Errorf("%s stores the billed cost %v and the project %v, want a cost %v and an empty project %v", id, actual, project, w[0], w[1])
		}
	}
}

// An export carries every column of the session's stored row, each under its own name, the backup line writes the columns the session
// fields leave out, and an import resets them (upstream _export_row, test_maintenance_contract.py test_export_row_is_the_stored_row)
func TestExportCarriesTheStoredRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t, t.TempDir())
	id := storedSession(t, st, nil)
	storedExec(t, st, `UPDATE sessions SET compression_failure_error = 'boom', runtime_revision = 3 WHERE id = ?`, id)
	transcripts, err := st.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Ids: []string{id}}})
	if err != nil || len(transcripts) != 1 {
		t.Fatalf("the export reads %v: %v", transcripts, err)
	}
	decoded, err := jsonx.Decode([]byte(transcripts[0].GetRow()))
	row, ok := decoded.(*jsonx.Object)
	if err != nil || !ok {
		t.Fatalf("the row %q holds no object (%v)", transcripts[0].GetRow(), err)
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
		t.Errorf("the row holds the columns %v, want every column %v", row.Keys(), names)
	}
	if row.Value("id") != id || row.Value("compression_failure_error") != "boom" || row.Value("runtime_revision") != json.Number("3") ||
		row.Value("ended_at") != nil {
		t.Errorf("the row reads id %v, error %v, revision %v and end %v", row.Value("id"), row.Value("compression_failure_error"),
			row.Value("runtime_revision"), row.Value("ended_at"))
	}
	data, err := export.JSONL(transcripts)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"compression_failure_error":"boom"`) || !strings.Contains(string(data), `"runtime_revision":3`) {
		t.Errorf("the backup line leaves out the stored columns: %s", data)
	}
	other, _ := openTestStore(t, t.TempDir())
	if imported, err := other.Import(ctx, "default", restoredBackup(t, data)); err != nil || len(imported.GetIds()) != 1 {
		t.Fatalf("the import stored %v: %v", imported.GetIds(), err)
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
		t.Errorf("the imported row keeps the error %v and the revision %d, want none and 0", failure, revision)
	}
}

// checkpointWire is a transport registrant whose replies keep checkpoints under the carrier key wire, in the carrier these tests write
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

// After an import, the live replies below the newest live reply that keeps a checkpoint lose theirs and keep every other item, while the
// newest keeps its own, a reply the import kept out of the model context keeps its checkpoint as in the donor and never counts as the
// newest, and a carrier no transport sheds stays whole (upstream _portability.py _import_session_row and _prune_shadowed_checkpoints)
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
		t.Fatalf("the import stored %v: %v", imported.GetIds(), err)
	}
	wires := &transport.Registry{}
	wires.Register(checkpointWire{})
	if n := export.ShedImported(ctx, st, wires, imported.GetIds()); n != 2 {
		t.Errorf("the shed rewrote %d rows, want the 2 older live replies", n)
	}
	stored, err := st.Messages(ctx, "shed", sessions.All)
	if err != nil || len(stored) != 5 {
		t.Fatalf("the session reads %v: %v", stored, err)
	}
	var wire, other [][]string
	for _, m := range stored {
		if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
			wire, other = append(wire, carrierTypes(t, m.GetCarriers()["wire"])), append(other, carrierTypes(t, m.GetCarriers()["other"]))
		}
	}
	want := [][]string{{"reasoning"}, {"reasoning"}, {"checkpoint", "reasoning"}, {"checkpoint", "reasoning"}}
	if !slices.EqualFunc(wire, want, slices.Equal) {
		t.Errorf("the replies keep %v under wire, want %v", wire, want)
	}
	for i, types := range other {
		if !slices.Equal(types, []string{"checkpoint"}) {
			t.Errorf("reply %d keeps %v under the key no transport sheds, want it whole", i, types)
		}
	}
	if n := export.ShedImported(ctx, st, wires, imported.GetIds()); n != 0 {
		t.Errorf("a second shed rewrote %d rows", n)
	}
	if n := export.ShedImported(ctx, st, nil, imported.GetIds()); n != 0 {
		t.Errorf("a shed with no transports rewrote %d rows", n)
	}
}
