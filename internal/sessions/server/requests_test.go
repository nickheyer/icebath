package server

import (
	"errors"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// restarted returns a service over the session store of srv as the server that takes the settings folder over after a restart sees it:
// a process record with a key of its own, and no answer the first service remembers.
func restarted(t *testing.T, srv *service) *service {
	t.Helper()
	self, err := running.Join(srv.config.Dir(), running.Process{Purpose: running.AsServer})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { self.Close() })
	srv.sessions.Running(self)
	return &service{config: srv.config, sessions: srv.sessions}
}

// stored returns the IDs of every session of the default profile in store.
func stored(t *testing.T, store sessions.Store) []string {
	t.Helper()
	listed, _, err := store.List(t.Context(), &sessionsv1.Filter{Profile: "default", IncludeArchived: true, IncludeHidden: true,
		IncludeChildren: true, IncludeEmpty: true})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, session := range listed {
		ids = append(ids, session.GetId())
	}
	slices.Sort(ids)
	return ids
}

// TestACreateSentAgainGetsTheSessionTheFirstMade verifies that a create sent again with the request ID of an earlier one gets the
// session that one made, from the same service and from the server that takes the settings folder over after a restart, which runs
// under another process key, and that another request ID and no request ID each make a session of their own.
func TestACreateSentAgainGetsTheSessionTheFirstMade(t *testing.T) {
	srv, _, store := sqliteService(t)
	ctx := t.Context()
	folder := t.TempDir()
	create := func(on *service, request string) string {
		t.Helper()
		// A title names one session, so each request ID asks for a title of its own.
		made, err := on.Create(ctx, &sessionsv1.CreateRequest{Directory: folder, Title: "Topic " + request, RequestId: request})
		if err != nil {
			t.Fatalf("Create with request ID %q: %v", request, err)
		}
		return made.GetSession().GetId()
	}
	first := create(srv, "open-1")
	if again := create(srv, "open-1"); again != first {
		t.Fatalf("a create sent again answered %s, want %s", again, first)
	}
	next := restarted(t, srv)
	if after := create(next, "open-1"); after != first {
		t.Fatalf("a create sent again to the server that took over answered %s, want %s", after, first)
	}
	if got := stored(t, store); !slices.Equal(got, []string{first}) {
		t.Fatalf("sessions after three creates with one request ID = %v, want only %s", got, first)
	}
	other := create(next, "open-2")
	bare := create(next, "")
	if other == first || bare == first || bare == other || len(stored(t, store)) != 3 {
		t.Fatalf("another request ID made %s and none made %s beside %s, want three sessions", other, bare, first)
	}
}

// TestADeleteSentAgainGetsTheIDsTheFirstDeleted verifies that a delete sent again with the request ID of the one that deleted a session
// gets the IDs that one deleted, from the same service and from the server that takes the settings folder over after a restart, while a
// delete of the gone session with another request ID or none is refused as not found.
func TestADeleteSentAgainGetsTheIDsTheFirstDeleted(t *testing.T) {
	srv, _, store := sqliteService(t)
	ctx := t.Context()
	made, err := srv.Create(ctx, &sessionsv1.CreateRequest{Directory: t.TempDir(), Title: "Doomed"})
	if err != nil {
		t.Fatal(err)
	}
	id := made.GetSession().GetId()
	remove := func(on *service, request string) ([]string, error) {
		deleted, err := on.Delete(ctx, &sessionsv1.DeleteRequest{Id: id, RequestId: request})
		return deleted.GetIds(), err
	}
	first, err := remove(srv, "drop-1")
	if err != nil || !slices.Equal(first, []string{id}) {
		t.Fatalf("Delete = %v, %v, want [%s]", first, err, id)
	}
	if again, err := remove(srv, "drop-1"); err != nil || !slices.Equal(again, first) {
		t.Fatalf("a delete sent again answered %v, %v, want %v", again, err, first)
	}
	next := restarted(t, srv)
	if after, err := remove(next, "drop-1"); err != nil || !slices.Equal(after, first) {
		t.Fatalf("a delete sent again to the server that took over answered %v, %v, want %v", after, err, first)
	}
	if _, err := store.Get(ctx, id); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("the deleted session reads %v, want not found", err)
	}
	for _, request := range []string{"drop-2", ""} {
		if _, err := remove(next, request); !errors.Is(err, sessions.ErrNotFound) {
			t.Errorf("a delete of the gone session with request ID %q = %v, want not found", request, err)
		}
	}
}

// TestAnArchiveSentAgainGetsTheFirstAnswer verifies that an archive sent again with the request ID of an earlier one gets that one's
// answer without a mutation of its own, though its filter matches no unarchived session any more, while another request ID and no
// request ID each archive what their filter matches.
func TestAnArchiveSentAgainGetsTheFirstAnswer(t *testing.T) {
	store := &archiving{rows: map[string]*sessionsv1.Session{
		"one":   {Id: "one", Profile: "default", RuntimeRevision: 1},
		"two":   {Id: "two", Profile: "default", RuntimeRevision: 1},
		"three": {Id: "three", Profile: "default", RuntimeRevision: 1},
	}, receipts: map[string]authority.Mutated{}}
	srv := archiveService(t, store)
	archive := func(request string, ids ...string) *sessionsv1.ArchiveResponse {
		t.Helper()
		got, err := srv.Archive(t.Context(), &sessionsv1.ArchiveRequest{Filter: &sessionsv1.Filter{Ids: ids}, RequestId: request})
		if err != nil {
			t.Fatalf("Archive(%v) with request ID %q: %v", ids, request, err)
		}
		return got
	}
	first := archive("tidy-1", "one")
	if first.GetArchived() != 1 || !store.rows["one"].GetArchived() {
		t.Fatalf("Archive(one) = %v, want one session archived", first)
	}
	receipts := len(store.receipts)
	if again := archive("tidy-1", "one"); again.GetArchived() != 1 || len(again.GetSessions()) != 1 || len(store.receipts) != receipts {
		t.Fatalf("an archive sent again = %v with %d receipts, want the first answer and still %d receipts", again, len(store.receipts),
			receipts)
	}
	if other := archive("tidy-2", "one", "two"); other.GetArchived() != 1 || !store.rows["two"].GetArchived() {
		t.Fatalf("an archive with another request ID = %v, want two archived", other)
	}
	if bare := archive("", "three"); bare.GetArchived() != 1 || !store.rows["three"].GetArchived() {
		t.Fatalf("an archive with no request ID = %v, want three archived", bare)
	}
}

// TestAnImportSentAgainStoresNothingTwice verifies that an import of a transcript without a session ID sent again with the request ID of
// an earlier one gets the session that one stored, while another request ID and no request ID each store a session of their own.
func TestAnImportSentAgainStoresNothingTwice(t *testing.T) {
	srv, _, store := sqliteService(t)
	ctx := t.Context()
	bring := func(request string) []string {
		t.Helper()
		transcript := &sessionsv1.Transcript{Session: &sessionsv1.Session{Source: "cli", Title: "Brought in",
			Created: timestamppb.New(time.Unix(1_700_000_000, 0))}, Messages: []*sessionsv1.Message{
			{Role: sessionsv1.Role_ROLE_USER, Text: "hello"}, {Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "hi"}}}
		imported, err := srv.Import(ctx, &sessionsv1.ImportRequest{Transcripts: []*sessionsv1.Transcript{transcript}, RequestId: request})
		if err != nil || len(imported.GetIds()) != 1 {
			t.Fatalf("Import with request ID %q = %v, %v, want one session", request, imported.GetIds(), err)
		}
		return imported.GetIds()
	}
	first := bring("bring-1")
	if again := bring("bring-1"); !slices.Equal(again, first) {
		t.Fatalf("an import sent again stored %v, want %v", again, first)
	}
	if got := stored(t, store); !slices.Equal(got, first) {
		t.Fatalf("sessions after two imports with one request ID = %v, want %v", got, first)
	}
	other, bare := bring("bring-2"), bring("")
	if slices.Equal(other, first) || slices.Equal(bare, first) || slices.Equal(bare, other) || len(stored(t, store)) != 3 {
		t.Fatalf("another request ID stored %v and none stored %v beside %v, want three sessions", other, bare, first)
	}
}

// TestAPruneSentAgainGetsTheFirstAnswer verifies that a prune sent again with the request ID of an earlier one gets that one's answer
// without deleting again, while another request ID and no request ID each delete what their filter matches.
func TestAPruneSentAgainGetsTheFirstAnswer(t *testing.T) {
	store := &pruning{rows: []*sessionsv1.Session{{Id: "s-plan", Profile: "default", Title: "Plan", Source: "desktop", Messages: 3}}}
	srv := servedBy(t, store)
	prune := func(request string) *sessionsv1.PruneResponse {
		t.Helper()
		got, err := srv.Prune(t.Context(), &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{Title: "plan"}, RequestId: request})
		if err != nil {
			t.Fatalf("Prune with request ID %q: %v", request, err)
		}
		return got
	}
	first := prune("prune-1")
	if first.GetDeleted() != 1 || len(store.asked) != 1 {
		t.Fatalf("Prune = %v after %d deletes, want one session deleted once", first, len(store.asked))
	}
	if again := prune("prune-1"); !proto.Equal(again, first) || len(store.asked) != 1 {
		t.Fatalf("a prune sent again answered %v after %d deletes, want the first answer %v and one delete", again, len(store.asked), first)
	}
	prune("prune-2")
	prune("")
	if len(store.asked) != 3 {
		t.Fatalf("deletes after another request ID and none = %d, want three", len(store.asked))
	}
}

// TestPromptChangesSentAgainGetTheFirstAnswer verifies that a profile-wide prompt refresh and a profile-wide repair sent again with the
// request ID of an earlier one get that one's answer without marking or clearing again, while another request ID and no request ID each
// do it again.
func TestPromptChangesSentAgainGetTheFirstAnswer(t *testing.T) {
	store := &prompted{t: t}
	srv := promptService(t, store)
	refresh := func(request string) *sessionsv1.RefreshPromptsResponse {
		t.Helper()
		got, err := srv.RefreshPrompts(t.Context(), &sessionsv1.RefreshPromptsRequest{RequestId: request})
		if err != nil {
			t.Fatalf("RefreshPrompts with request ID %q: %v", request, err)
		}
		return got
	}
	refreshed := refresh("refresh-1")
	if again := refresh("refresh-1"); !proto.Equal(again, refreshed) || len(store.refreshed) != 1 {
		t.Fatalf("a refresh sent again answered %v after %d refreshes, want the first answer %v and one refresh", again,
			len(store.refreshed), refreshed)
	}
	refresh("refresh-2")
	refresh("")
	if len(store.refreshed) != 3 {
		t.Fatalf("refreshes after another request ID and none = %d, want three", len(store.refreshed))
	}
	repair := func(request string) *sessionsv1.RepairPromptsResponse {
		t.Helper()
		got, err := srv.RepairPrompts(t.Context(), &sessionsv1.RepairPromptsRequest{Apply: true, RequestId: request})
		if err != nil {
			t.Fatalf("RepairPrompts with request ID %q: %v", request, err)
		}
		return got
	}
	repaired := repair("repair-1")
	once := len(store.applied)
	if once == 0 {
		t.Fatalf("a profile-wide repair = %v, want damaged prompts cleared", repaired)
	}
	if again := repair("repair-1"); !proto.Equal(again, repaired) || len(store.applied) != once {
		t.Fatalf("a repair sent again answered %v after %d clears, want the first answer %v and %d clears", again, len(store.applied),
			repaired, once)
	}
	repair("repair-2")
	repair("")
	if len(store.applied) != 3*once {
		t.Fatalf("clears after another request ID and none = %d, want %d", len(store.applied), 3*once)
	}
}

// TestADiscardSentAgainGetsTheFirstAnswer verifies that a discard sent again with the request ID of an earlier one gets that one's answer
// and leaves a turn lost again lost, while another request ID and no request ID each discard it again.
func TestADiscardSentAgainGetsTheFirstAnswer(t *testing.T) {
	turn := lostTurn(t, "a", 1, "s1", 1)
	store := lostStore(turn)
	srv := lostService(t, store)
	discard := func(request string) *sessionsv1.DiscardResponse {
		t.Helper()
		got, err := srv.Discard(t.Context(), &sessionsv1.DiscardRequest{Session: "s1", Admissions: []string{"a"}, RequestId: request})
		if err != nil {
			t.Fatalf("Discard with request ID %q: %v", request, err)
		}
		return got
	}
	// lost puts the turn back among the lost ones, as another crash would.
	lost := func() { store.ledger.unknown = append(store.ledger.unknown, turn) }
	first := discard("discard-1")
	if len(store.ledger.resolved) != 1 {
		t.Fatalf("Discard = %v after %d resolutions, want the turn resolved", first, len(store.ledger.resolved))
	}
	lost()
	if again := discard("discard-1"); !proto.Equal(again, first) || len(store.ledger.resolved) != 1 {
		t.Fatalf("a discard sent again answered %v after %d resolutions, want the first answer %v and one resolution", again,
			len(store.ledger.resolved), first)
	}
	for want, request := range []string{"discard-2", ""} {
		discard(request)
		if len(store.ledger.resolved) != want+2 {
			t.Fatalf("a discard with request ID %q left %d resolutions, want %d", request, len(store.ledger.resolved), want+2)
		}
		lost()
	}
}

// TestNoticesSentAgainGetTheFirstAnswer verifies that a notice read sent again with the request ID of an earlier one gets the notices that
// one read, though another notice came since, while another request ID and no request ID each read the notices as they are now.
func TestNoticesSentAgainGetTheFirstAnswer(t *testing.T) {
	srv := servedBy(t, &pruning{})
	board := &server.Notices{}
	srv.sessions.Noticing(board)
	board.Tell("default", "The session store was repaired.")
	read := func(request string) []string {
		t.Helper()
		got, err := srv.Notices(t.Context(), &sessionsv1.NoticesRequest{RequestId: request})
		if err != nil {
			t.Fatalf("Notices with request ID %q: %v", request, err)
		}
		return got.GetNotices()
	}
	first := read("notice-1")
	if len(first) != 1 {
		t.Fatalf("Notices = %v, want the one notice", first)
	}
	board.Tell("default", "A damaged file was set aside.")
	if again := read("notice-1"); !slices.Equal(again, first) {
		t.Fatalf("a notice read sent again answered %v, want the first answer %v", again, first)
	}
	for _, request := range []string{"notice-2", ""} {
		if got := read(request); len(got) != 2 {
			t.Errorf("a notice read with request ID %q answered %v, want both notices", request, got)
		}
	}
}
