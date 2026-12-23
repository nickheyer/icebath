package server

import (
	"context"
	"slices"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// made creates a titled session in dir on source through the service and returns it.
func made(t *testing.T, srv *service, request *sessionsv1.CreateRequest) *sessionsv1.Session {
	t.Helper()
	created, err := srv.Create(t.Context(), request)
	if err != nil {
		t.Fatalf("Create(%v) = %v", request, err)
	}
	return created.GetSession()
}

// TestContinueTakesTheNamedThenTheLastThenTheFolderThenTheNewest verifies the order Continue tries, the sources its folder and latest
// steps leave out, the refusal of a named task board session, and the empty answer of a profile with nothing to continue.
func TestContinueTakesTheNamedThenTheLastThenTheFolderThenTheNewest(t *testing.T) {
	srv, _, _ := sqliteService(t)
	ctx := t.Context()
	alpha, beta := t.TempDir(), t.TempDir()
	first := made(t, srv, &sessionsv1.CreateRequest{Directory: alpha, Title: "Alpha work", Source: "desktop"})
	second := made(t, srv, &sessionsv1.CreateRequest{Directory: beta, Title: "Beta work", Source: "desktop"})
	made(t, srv, &sessionsv1.CreateRequest{Directory: alpha, Title: "Nightly", Source: "cron"})
	board := made(t, srv, &sessionsv1.CreateRequest{Directory: alpha, Title: "Card task", Source: "kanban"})
	for _, check := range []struct {
		name    string
		request *sessionsv1.ContinueRequest
		want    string
		from    sessionsv1.Continued
	}{
		{"named", &sessionsv1.ContinueRequest{Named: "Alpha work", Last: second.GetId()}, first.GetId(), sessionsv1.Continued_CONTINUED_NAMED},
		{"last", &sessionsv1.ContinueRequest{Last: second.GetId(), Folder: alpha}, second.GetId(), sessionsv1.Continued_CONTINUED_LAST},
		{"gone last", &sessionsv1.ContinueRequest{Last: "20990101_000000_ffffff", Folder: alpha}, first.GetId(),
			sessionsv1.Continued_CONTINUED_FOLDER},
		{"board last", &sessionsv1.ContinueRequest{Last: board.GetId(), Folder: alpha}, first.GetId(), sessionsv1.Continued_CONTINUED_FOLDER},
	} {
		got, err := srv.Continue(ctx, check.request)
		if err != nil || got.GetSession().GetId() != check.want || got.GetFrom() != check.from {
			t.Errorf("%s: Continue = (%v from %v, %v), want %s from %v", check.name, got.GetSession().GetId(), got.GetFrom(), err, check.want,
				check.from)
		}
	}
	latest, err := srv.Continue(ctx, &sessionsv1.ContinueRequest{Folder: t.TempDir()})
	if err != nil || latest.GetFrom() != sessionsv1.Continued_CONTINUED_LATEST ||
		!slices.Contains([]string{first.GetId(), second.GetId()}, latest.GetSession().GetId()) {
		t.Errorf("Continue in an empty folder = (%v from %v, %v), want the newest session of the profile", latest.GetSession().GetId(),
			latest.GetFrom(), err)
	}
	if _, err := srv.Continue(ctx, &sessionsv1.ContinueRequest{Named: "Card task"}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("Continue of a named task board session = %v, want FailedPrecondition", err)
	}
	if _, err := srv.Continue(ctx, &sessionsv1.ContinueRequest{Named: "No such title"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Continue of a name that matches nothing = %v, want NotFound", err)
	}
	empty, _, _ := sqliteService(t)
	nothing, err := empty.Continue(ctx, &sessionsv1.ContinueRequest{Folder: alpha})
	if err != nil || nothing.GetSession() != nil || nothing.GetFrom() != sessionsv1.Continued_CONTINUED_UNSPECIFIED {
		t.Errorf("Continue in an empty profile = (%v, %v), want no session", nothing, err)
	}
}

// TestListAnswersTheSessionsOfAFolder verifies that Filter.folder lists the sessions of the folder's workspace alone.
func TestListAnswersTheSessionsOfAFolder(t *testing.T) {
	srv, _, _ := sqliteService(t)
	alpha, beta := t.TempDir(), t.TempDir()
	here := made(t, srv, &sessionsv1.CreateRequest{Directory: alpha, Title: "Here"})
	made(t, srv, &sessionsv1.CreateRequest{Directory: beta, Title: "There"})
	listed, err := srv.List(t.Context(), &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Folder: alpha, Limit: 1}})
	if err != nil || len(listed.GetSessions()) != 1 || listed.GetSessions()[0].GetId() != here.GetId() {
		t.Fatalf("List of folder %s = (%v, %v), want only %s", alpha, listed.GetSessions(), err, here.GetId())
	}
	if _, err := srv.List(t.Context(), &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Folder: alpha, WorkspaceKey: beta}}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument {
		t.Errorf("List with a folder and another workspace key = %v, want InvalidArgument", err)
	}
}

// living is a registrant that reports one session as running a turn for the asking window.
type living struct {
	session string
}

func (l living) Stores() map[string]sessions.Store { return nil }

func (l living) Living(context.Context, string) map[string]sessions.Live {
	return map[string]sessions.Live{l.session: {Busy: true, Holder: "window-a", Mine: true}}
}

// TestListAsATreeOrdersAndNamesTheSessions verifies that a tree listing puts each session under its parent one level deeper, names the
// parent and the relation in words, and carries what this server is doing with a session now.
func TestListAsATreeOrdersAndNamesTheSessions(t *testing.T) {
	srv, _, _ := sqliteService(t)
	dir := t.TempDir()
	parent := made(t, srv, &sessionsv1.CreateRequest{Directory: dir, Title: "Plan", Source: "desktop"})
	child := made(t, srv, &sessionsv1.CreateRequest{Directory: dir, Title: "Plan fork", Source: "desktop", ParentId: parent.GetId(),
		Relation: sessions.RelationFork})
	other := made(t, srv, &sessionsv1.CreateRequest{Directory: t.TempDir(), Title: "Other", Source: "telegram"})
	srv.sessions.Register(living{session: parent.GetId()})
	listed, err := srv.List(t.Context(), &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Tree: true}})
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(listed.GetSessions()))
	for _, session := range listed.GetSessions() {
		ids = append(ids, session.GetId())
	}
	at := slices.Index(ids, parent.GetId())
	if len(ids) != 3 || at < 0 || at+1 >= len(ids) || ids[at+1] != child.GetId() || !slices.Contains(ids, other.GetId()) {
		t.Fatalf("tree order = %v, want %s right before %s and %s listed", ids, parent.GetId(), child.GetId(), other.GetId())
	}
	top, under := listed.GetSessions()[at], listed.GetSessions()[at+1]
	if top.GetDepth() != 0 || under.GetDepth() != 1 || under.GetParentTitle() != "Plan" || under.GetRelationTitle() != "Fork of Plan" ||
		top.GetRelationTitle() != "" || top.GetSourceTitle() == "" {
		t.Errorf("tree fields: parent %+v, child %+v", top, under)
	}
	if !top.GetLive().GetBusy() || !top.GetLive().GetMine() || under.GetLive() != nil {
		t.Errorf("live state: parent %v, child %v, want the parent busy and mine and the child not running", top.GetLive(), under.GetLive())
	}
	if listed.GetArchived() {
		t.Error("the listing says archived sessions were left out of a profile with none")
	}
}

// TestResolveListsTheLineage verifies that Resolve lists the compression chain of the session it finds when asked.
func TestResolveListsTheLineage(t *testing.T) {
	store := &chained{held: map[string]*sessionsv1.Session{"seg-1": {Id: "seg-1", Profile: "default"},
		"seg-2": {Id: "seg-2", Profile: "default"}}, tips: map[string]string{"seg-1": "seg-2"},
		chains: map[string][]string{"seg-2": {"seg-1", "seg-2"}}}
	srv := chainedService(t, store)
	got, err := srv.Resolve(t.Context(), &sessionsv1.ResolveRequest{Ref: "seg-1", Tip: true, Lineage: true})
	if err != nil || !slices.Equal(got.GetLineage(), []string{"seg-1", "seg-2"}) {
		t.Fatalf("Resolve with lineage = (%v, %v), want [seg-1 seg-2]", got.GetLineage(), err)
	}
	plain, err := srv.Resolve(t.Context(), &sessionsv1.ResolveRequest{Ref: "seg-1"})
	if err != nil || len(plain.GetLineage()) != 0 {
		t.Fatalf("Resolve without lineage = (%v, %v), want no lineage", plain.GetLineage(), err)
	}
}

// searching is an in-memory store whose search answers with hits and whose sessions carry their owners.
type searching struct {
	sessions.Store
	hits  []*sessionsv1.Hit
	owned map[string]*sessionsv1.Owner
}

func (s *searching) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": s} }

func (s *searching) Search(context.Context, *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, error) {
	return s.hits, nil
}

func (s *searching) Sessions(_ context.Context, ids []string) ([]*sessionsv1.Session, error) {
	var out []*sessionsv1.Session
	for _, id := range ids {
		out = append(out, &sessionsv1.Session{Id: id, Profile: "default", Owner: s.owned[id]})
	}
	return out, nil
}

// TestSearchSaysWhoRunsEachSessionAndWhichToolWrote verifies that Search fills the owner of each hit's session and the title of the tool
// a hit is a result of.
func TestSearchSaysWhoRunsEachSessionAndWhichToolWrote(t *testing.T) {
	other := &sessionsv1.Owner{Process: "other-process", Pid: 42, Purpose: "server", Host: "box"}
	store := &searching{hits: []*sessionsv1.Hit{
		{SessionId: "held", Role: sessionsv1.Role_ROLE_TOOL, ToolName: "read_file"},
		{SessionId: "free", Role: sessionsv1.Role_ROLE_USER},
	}, owned: map[string]*sessionsv1.Owner{"held": other}}
	srv := servedBy(t, store)
	srv.tools = labelTestRegistry()
	found, err := srv.Search(t.Context(), &sessionsv1.SearchRequest{Query: "notes"})
	if err != nil {
		t.Fatal(err)
	}
	held, free := found.GetHits()[0], found.GetHits()[1]
	if held.GetOwner().GetProcess() != "other-process" || held.GetToolTitle() != "Read file" {
		t.Errorf("tool hit = owner %v, tool title %q", held.GetOwner(), held.GetToolTitle())
	}
	if free.GetOwner() != nil || free.GetToolTitle() != "" {
		t.Errorf("person's hit = owner %v, tool title %q, want neither", free.GetOwner(), free.GetToolTitle())
	}
	if author(held) != "a result of Read file" || elsewhere(held.GetOwner()) == "" || elsewhere(free.GetOwner()) != "" {
		t.Errorf("the tool hit is by %q and runs %q, the person's hit runs %q", author(held), elsewhere(held.GetOwner()),
			elsewhere(free.GetOwner()))
	}
}

// TestLivesAndUnblockedAskEveryRegistrantThatRunsSessions verifies that the session host asks the registrants that run sessions, its
// nested registries included, and joins what they answer.
func TestLivesAndUnblockedAskEveryRegistrantThatRunsSessions(t *testing.T) {
	srv := servedBy(t, &blocking{})
	nested := &sessions.Registry{}
	srv.sessions.Register(nested)
	nested.Register(living{session: "s1"})
	queues := &unqueuing{took: true}
	srv.sessions.Register(queues)
	lives := srv.sessions.Lives(t.Context(), "default")
	if live, ok := lives["s1"]; !ok || !live.Busy || live.Holder != "window-a" {
		t.Errorf("Lives = %v, want s1 busy in window-a", lives)
	}
	took, release, err := srv.sessions.Unblocked(t.Context(), "s1")
	release()
	if !took || err != nil || !slices.Equal(queues.asked, []string{"s1"}) || queues.released != 1 {
		t.Errorf("Unblocked = (%v, %v), asked %v, released %d, want true and one release", took, err, queues.asked, queues.released)
	}
}
