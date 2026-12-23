package server

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// declared is an in-memory test store with configurable stats, capabilities, and health. When latches is true, Probe sets latched to
// simulate a SQLite store encountering structural corruption.
type declared struct {
	sessions.Store
	caps    sessions.Capabilities
	found   sessions.Probe
	latches bool
	latched bool
}

func (d *declared) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": d} }

func (d *declared) Stats(context.Context, string) (*sessionsv1.StatsResponse, error) {
	return &sessionsv1.StatsResponse{Sessions: 2, Messages: 5}, nil
}

func (d *declared) Capabilities() sessions.Capabilities { return d.caps }

func (d *declared) Health() sessions.Health { return d }

func (d *declared) State() sessions.State {
	if d.latched {
		return sessions.StateCorrupt
	}
	return sessions.StateOK
}

func (d *declared) Probe(context.Context) sessions.Probe {
	d.latched = d.latched || d.latches
	return d.found
}

// statsOf issues a Stats request through the sessions service backed by store in the default profile.
func statsOf(t *testing.T, store *declared) *sessionsv1.StatsResponse {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	host.Register(store)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	response, err := (&service{config: cfg, sessions: host}).Stats(t.Context(), &sessionsv1.StatsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if response.GetSessions() != 2 || response.GetMessages() != 5 || response.GetProfile() != "default" {
		t.Fatalf("Stats returned (%d sessions, %d messages, profile %q), want (2, 5, %q)", response.GetSessions(),
			response.GetMessages(), response.GetProfile(), "default")
	}
	return response
}

// archiving is an in-memory store simulating runtime authority receipts and optimistic revision checks. Each mutation increments
// RuntimeRevision by one, matching request IDs replay from receipts, and stale revisions return revision_conflict.
type archiving struct {
	sessions.Store
	rows     map[string]*sessionsv1.Session
	receipts map[string]authority.Mutated
	// The digest each receipt was stored under, compared on a retry as the SQLite store compares it.
	digests map[string]string
}

func (a *archiving) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": a} }

// Archive selects unarchived sessions matching filter IDs in the target profile and marks them archived unless dryRun is true.
func (a *archiving) Archive(_ context.Context, filter *sessionsv1.Filter, dryRun bool) (*sessionsv1.ArchiveResponse, error) {
	out := &sessionsv1.ArchiveResponse{}
	ids := filter.GetIds()
	if len(ids) == 0 {
		for id := range a.rows {
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		if row := a.rows[id]; row != nil && !row.GetArchived() && row.GetProfile() == filter.GetProfile() {
			out.Sessions = append(out.Sessions, proto.CloneOf(row))
		}
	}
	if !dryRun {
		for _, session := range out.GetSessions() {
			a.rows[session.GetId()].Archived = true
		}
		out.Archived = int32(len(out.GetSessions()))
	}
	return out, nil
}

func TestBlockedArchiveReplayStaysWithinNamedIDs(t *testing.T) {
	store := &archiving{rows: map[string]*sessionsv1.Session{
		"held":  {Id: "held", Profile: "default"},
		"other": {Id: "other", Profile: "default"},
	}, receipts: map[string]authority.Mutated{}}
	srv := archiveService(t, store)
	srv.sessions.Guarding(func(_ context.Context, id string) error {
		if id != "held" {
			t.Fatalf("checked unrelated session %q", id)
		}
		return sessions.ErrNotFound
	})
	got, err := srv.Archive(t.Context(), &sessionsv1.ArchiveRequest{RequestId: "retry",
		Filter: &sessionsv1.Filter{Ids: []string{"held"}, IncludeArchived: true}})
	if err != nil || got.GetOwned() != 1 || got.GetArchived() != 0 || len(store.receipts) != 0 {
		t.Fatalf("blocked replay returned %v, %v with receipts %v", got, err, store.receipts)
	}
}

func TestDryRunGuardsPruneAndArchive(t *testing.T) {
	store := &archiving{rows: map[string]*sessionsv1.Session{
		"free": {Id: "free", Profile: "default"},
		"held": {Id: "held", Profile: "default"},
	}, receipts: map[string]authority.Mutated{}}
	srv := archiveService(t, store)
	srv.sessions.Guarding(func(_ context.Context, id string) error {
		if id == "held" {
			return sessions.ErrNotFound
		}
		return nil
	})
	pruned, err := srv.Prune(t.Context(), &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{}, DryRun: true, Every: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(pruned.GetSessions()) != 1 || pruned.GetSessions()[0].GetId() != "free" ||
		pruned.GetOwned() != 1 || !slices.Equal(pruned.GetSkipped(), []string{"held"}) {
		t.Fatalf("Prune dry run = %v, want sessions=[free] owned=1 skipped=[held]", pruned)
	}
	archived, err := srv.Archive(t.Context(), &sessionsv1.ArchiveRequest{Filter: &sessionsv1.Filter{}, DryRun: true, Every: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(archived.GetSessions()) != 1 || archived.GetSessions()[0].GetId() != "free" || archived.GetOwned() != 1 {
		t.Fatalf("Archive dry run = %v, want sessions=[free] owned=1", archived)
	}
	if store.rows["free"].GetArchived() || store.rows["held"].GetArchived() {
		t.Fatal("dry run modified session archived state")
	}
}

func TestBlockedArchivedReplayCountsAsOwned(t *testing.T) {
	store := &archiving{rows: map[string]*sessionsv1.Session{
		"done": {Id: "done", Profile: "default", Archived: true},
	}, receipts: map[string]authority.Mutated{}}
	srv := archiveService(t, store)
	srv.sessions.Guarding(func(_ context.Context, id string) error {
		if id == "done" {
			return sessions.ErrNotFound
		}
		return nil
	})
	got, err := srv.Archive(t.Context(), &sessionsv1.ArchiveRequest{
		RequestId: "retry-archived",
		Filter:    &sessionsv1.Filter{Ids: []string{"done"}, IncludeArchived: true},
	})
	if err != nil || got.GetOwned() != 1 || got.GetArchived() != 0 || len(store.receipts) != 0 {
		t.Fatalf("blocked archived replay returned %v, %v with receipts %v", got, err, store.receipts)
	}
}

func (a *archiving) Sessions(_ context.Context, ids []string) ([]*sessionsv1.Session, error) {
	var out []*sessionsv1.Session
	for _, id := range ids {
		if row := a.rows[id]; row != nil {
			out = append(out, proto.CloneOf(row))
		}
	}
	return out, nil
}

func (a *archiving) Tip(_ context.Context, id string) (string, error)    { return id, nil }
func (a *archiving) Lineage(context.Context, string) ([]string, error)   { return nil, nil }
func (a *archiving) Delegates(context.Context, string) ([]string, error) { return nil, nil }
func (a *archiving) Bindings() authority.Bindings                        { return nil }
func (a *archiving) CountPrune(context.Context, *sessionsv1.Filter) (*sessionsv1.PruneCounts, error) {
	return &sessionsv1.PruneCounts{Matches: int64(len(a.rows))}, nil
}

func (a *archiving) Prune(_ context.Context, request *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error) {
	out := &sessionsv1.PruneResponse{}
	ids := request.GetFilter().GetIds()
	if len(ids) == 0 {
		for id := range a.rows {
			ids = append(ids, id)
		}
		slices.Sort(ids)
	}
	for _, id := range ids {
		if row := a.rows[id]; row != nil && row.GetProfile() == request.GetFilter().GetProfile() {
			out.Sessions = append(out.Sessions, proto.CloneOf(row))
		}
	}
	return out, nil
}

func (a *archiving) Epochs() authority.Epochs { return a }

func (a *archiving) BeginEpoch(context.Context, string) (authority.Epoch, error) { return 1, nil }

func (a *archiving) CurrentEpoch(context.Context) (authority.Epoch, bool, error) { return 1, true, nil }

func (a *archiving) Runtime() authority.Runtime { return archivingRuntime{a: a} }

// archivingRuntime implements Runtime for archiving.
type archivingRuntime struct {
	authority.Runtime
	a *archiving
}

// Mutate replays a stored receipt only for the same mutation, told by the digest of its operation, payload and fence
// (authority.MutationKey), and refuses a used request ID for any other, as the SQLite store does.
func (r archivingRuntime) Mutate(_ context.Context, _ authority.Epoch, m authority.Mutation) (authority.Mutated, error) {
	key := m.Session + "\x00" + m.Request
	_, digest, err := authority.MutationKey(m.Principal, m.Session, m.Request, m.Command.Operation(), m.Command.Payload(), m.Revision,
		m.Generation)
	if err != nil {
		return authority.Mutated{}, err
	}
	if stored, ok := r.a.receipts[key]; ok {
		if r.a.digests[key] != digest {
			return authority.Mutated{}, fault.Refuse(fault.ReasonAdmissionConflict, "receipt", "request ID was already used for a different mutation")
		}
		stored.Replayed = true
		return stored, nil
	}
	row := r.a.rows[m.Session]
	if row == nil {
		return authority.Mutated{}, fault.Refuse(fault.ReasonNotFound, "session_id", "There is no such session.")
	}
	if int64(m.Revision) != row.GetRuntimeRevision() {
		return authority.Mutated{}, fault.Refuse(fault.ReasonRevisionConflict, "expected_revision", "The session changed since it was read.")
	}
	if archive, ok := m.Command.(authority.Archive); ok {
		row.Archived = archive.Archived
	}
	row.RuntimeRevision++
	out := authority.Mutated{Result: map[string]any{"session_id": m.Session, "revision": row.GetRuntimeRevision(),
		"operation": m.Command.Operation(), "expected_revision": int64(m.Revision)}}
	r.a.receipts[key] = out
	if r.a.digests == nil {
		r.a.digests = map[string]string{}
	}
	r.a.digests[key] = digest
	return out, nil
}

// MutationReceipt returns the result stored for a request, which carries the fence its first attempt was checked against.
func (r archivingRuntime) MutationReceipt(_ context.Context, _ authority.Principal, session, request string) (map[string]any, bool, error) {
	stored, ok := r.a.receipts[session+"\x00"+request]
	return stored.Result, ok, nil
}

func (r archivingRuntime) DeleteFootprint(context.Context, string, *authority.OwnerRule) (authority.Footprint, error) {
	return authority.Footprint{}, nil
}

// archiveService creates a sessions service backed by store in the default profile.
func archiveService(t *testing.T, store *archiving) *service {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	host.Register(store)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return &service{config: cfg, sessions: host}
}

// TestArchiveWithARequestIDCommitsEachSessionAsAReceiptedChange verifies receipted per-session archiving, replay behavior with and
// without IncludeArchived, rejection of multi-target revision fences, and stale revision conflicts.
func TestArchiveWithARequestIDCommitsEachSessionAsAReceiptedChange(t *testing.T) {
	store := &archiving{rows: map[string]*sessionsv1.Session{
		"one":   {Id: "one", Profile: "default", RuntimeRevision: 4},
		"two":   {Id: "two", Profile: "default", RuntimeRevision: 7},
		"three": {Id: "three", Profile: "default", RuntimeRevision: 2},
		"four":  {Id: "four", Profile: "default", RuntimeRevision: 9},
	}, receipts: map[string]authority.Mutated{}}
	srv := archiveService(t, store)
	archive := func(ids []string, archived bool, request string, revision *int64) (*sessionsv1.ArchiveResponse, error) {
		return srv.Archive(t.Context(), &sessionsv1.ArchiveRequest{Filter: &sessionsv1.Filter{Ids: ids, IncludeArchived: archived}, RequestId: request,
			ExpectedRevision: revision})
	}
	revision := func(id string) int64 { return store.rows[id].GetRuntimeRevision() }

	if got, err := archive([]string{"one"}, false, "archive-one", new(int64(4))); err != nil || got.GetArchived() != 1 ||
		!store.rows["one"].GetArchived() || revision("one") != 5 {
		t.Fatalf("receipted Archive(one) = (%v, %v), archived=%v revision=%d", got, err,
			store.rows["one"].GetArchived(), revision("one"))
	}
	if got, err := archive([]string{"one"}, true, "archive-one", new(int64(4))); err != nil || got.GetArchived() != 1 || revision("one") != 5 {
		t.Fatalf("replayed Archive(one, includeArchived=true) = (%v, %v) revision=%d, want Archived=1 revision=5", got, err,
			revision("one"))
	}
	if got, err := archive([]string{"one"}, false, "archive-one", nil); err != nil || got.GetArchived() != 0 || revision("one") != 5 {
		t.Fatalf("replayed Archive(one, includeArchived=false) = (%v, %v) revision=%d, want Archived=0 revision=5", got, err,
			revision("one"))
	}

	_, err := archive([]string{"two", "three"}, false, "archive-two", new(int64(7)))
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "expected_revision" {
		t.Fatalf("fenced multi-target Archive = %v, want invalid_params on expected_revision", err)
	}
	if store.rows["two"].GetArchived() || store.rows["three"].GetArchived() || revision("two") != 7 || revision("three") != 2 {
		t.Fatal("refused multi-target Archive modified sessions")
	}
	if got, err := archive([]string{"two", "three"}, false, "archive-two", nil); err != nil || got.GetArchived() != 2 ||
		revision("two") != 8 || revision("three") != 3 {
		t.Fatalf("receipted Archive(two, three) = (%v, %v) revisions=(%d, %d)", got, err, revision("two"), revision("three"))
	}

	_, err = archive([]string{"four"}, false, "archive-four", new(int64(8)))
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonRevisionConflict {
		t.Fatalf("stale Archive(four) = %v, want revision_conflict", err)
	}
	if store.rows["four"].GetArchived() || revision("four") != 9 {
		t.Fatal("stale Archive(four) modified session")
	}
}

func TestReceiptedArchiveReplaysWithoutExpectedRevision(t *testing.T) {
	store := &archiving{rows: map[string]*sessionsv1.Session{
		"one": {Id: "one", Profile: "default", RuntimeRevision: 4},
	}, receipts: map[string]authority.Mutated{}}
	srv := archiveService(t, store)
	ctx := t.Context()

	first, err := srv.Archive(ctx, &sessionsv1.ArchiveRequest{
		Filter:    &sessionsv1.Filter{Ids: []string{"one"}},
		RequestId: "archive-replay",
	})
	if err != nil || first.GetArchived() != 1 || !store.rows["one"].GetArchived() || store.rows["one"].GetRuntimeRevision() != 5 {
		t.Fatalf("first Archive = (%v, %v), archived=%v revision=%d",
			first, err, store.rows["one"].GetArchived(), store.rows["one"].GetRuntimeRevision())
	}

	// Retry with include_archived and named IDs, omitting expected_revision, replays cleanly.
	again, err := srv.Archive(ctx, &sessionsv1.ArchiveRequest{
		Filter:    &sessionsv1.Filter{Ids: []string{"one"}, IncludeArchived: true},
		RequestId: "archive-replay",
	})
	if err != nil || again.GetArchived() != 1 || store.rows["one"].GetRuntimeRevision() != 5 {
		t.Fatalf("replayed Archive without expected_revision = (%v, %v) revision=%d, want Archived=1 revision=5",
			again, err, store.rows["one"].GetRuntimeRevision())
	}

	// A retry under the same request ID with a different archived value fails the digest check.
	_, err = srv.writer().mutate(ctx, store, store.rows["one"], "archive-replay", nil, nil, authority.Archive{Archived: false})
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonAdmissionConflict || refusal.Field != "receipt" {
		t.Fatalf("Archive retry with different archived flag = %v, want admission_conflict on receipt", err)
	}
	if !store.rows["one"].GetArchived() || store.rows["one"].GetRuntimeRevision() != 5 {
		t.Fatalf("conflicting retry modified session: archived=%v revision=%d",
			store.rows["one"].GetArchived(), store.rows["one"].GetRuntimeRevision())
	}
}

// TestStatsCarriesEachCapability verifies that every Capabilities field is forwarded independently in Stats responses.
func TestStatsCarriesEachCapability(t *testing.T) {
	facts := reflect.TypeFor[sessions.Capabilities]()
	for i := range facts.NumField() + 1 {
		var caps sessions.Capabilities
		named := "none"
		if i < facts.NumField() {
			named = facts.Field(i).Name
			reflect.ValueOf(&caps).Elem().Field(i).SetBool(true)
		}
		t.Run(named, func(t *testing.T) {
			sent := statsOf(t, &declared{caps: caps, found: sessions.Probe{Status: sessions.ProbeOK}}).GetCapabilities()
			if sent == nil {
				t.Fatal("Stats returned nil capabilities")
			}
			got := reflect.ValueOf(sent).Elem()
			for j := range facts.NumField() {
				name := facts.Field(j).Name
				field := got.FieldByName(name)
				if !field.IsValid() || field.Kind() != reflect.Bool {
					t.Fatalf("Capabilities message missing field %s", name)
				}
				if want := j == i; field.Bool() != want {
					t.Errorf("with %s enabled, Stats returned %s = %v", named, name, field.Bool())
				}
			}
		})
	}
}

// TestStatsCarriesHealth verifies that Stats runs Probe before reading State so newly latched corruption is included in the response.
func TestStatsCarriesHealth(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store *declared
		want  *sessionsv1.Probe
	}{
		{"healthy", &declared{found: sessions.Probe{Status: sessions.ProbeOK}},
			&sessionsv1.Probe{Status: "ok", State: "ok"}},
		{"no file yet", &declared{found: sessions.Probe{Status: sessions.ProbeOK, Detail: sessions.DetailUninitialized}},
			&sessionsv1.Probe{Status: "ok", Detail: "not initialized", State: "ok"}},
		{"unreadable", &declared{found: sessions.Probe{Status: sessions.ProbeDegraded, Detail: "SQLITE_BUSY"}},
			&sessionsv1.Probe{Status: "degraded", Detail: "SQLITE_BUSY", State: "ok"}},
		{"latched before", &declared{latched: true, found: sessions.Probe{Status: sessions.ProbeDegraded, Detail: sessions.DetailCorrupt}},
			&sessionsv1.Probe{Status: "degraded", Detail: "corrupt", State: "corrupt"}},
		{"latched by the probe", &declared{latches: true, found: sessions.Probe{Status: sessions.ProbeDegraded, Detail: sessions.DetailCorrupt}},
			&sessionsv1.Probe{Status: "degraded", Detail: "corrupt", State: "corrupt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := statsOf(t, tc.store).GetHealth()
			if got.GetStatus() != tc.want.GetStatus() || got.GetDetail() != tc.want.GetDetail() || got.GetState() != tc.want.GetState() {
				t.Fatalf("Stats health = %v, want %v", got, tc.want)
			}
		})
	}
}
