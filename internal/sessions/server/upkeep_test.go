package server

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// declared is a store that answers the stats, the capabilities and the health that a test gives it. With latches set, its probe latches
// the state the way the SQLite store latches a file whose probe read met structural damage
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

// statsOf answers a Stats request through the sessions service, over the store as the storage that the settings select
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
		t.Fatalf("Stats answered %d sessions and %d messages for %q, want the store's 2 and 5 for default", response.GetSessions(),
			response.GetMessages(), response.GetProfile())
	}
	return response
}

// archiving is a store that keeps the sessions a test gives it in memory and changes them as the runtime authority does: each receipted
// change applies its command to one session and moves the session's runtime revision by one, an exact retry under the same request id
// answers its receipt and changes nothing, and a change sent with a revision the session moved past is refused with revision_conflict
type archiving struct {
	sessions.Store
	rows     map[string]*sessionsv1.Session
	receipts map[string]authority.Mutated
}

func (a *archiving) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": a} }

// Archive selects the sessions of the filter's profile that the filter names, leaving out archived ones as the store does, and archives
// them unless the run is dry
func (a *archiving) Archive(_ context.Context, filter *sessionsv1.Filter, dryRun bool) (*sessionsv1.ArchiveResponse, error) {
	out := &sessionsv1.ArchiveResponse{}
	for _, id := range filter.GetIds() {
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

func (a *archiving) Sessions(_ context.Context, ids []string) ([]*sessionsv1.Session, error) {
	var out []*sessionsv1.Session
	for _, id := range ids {
		if row := a.rows[id]; row != nil {
			out = append(out, proto.CloneOf(row))
		}
	}
	return out, nil
}

func (a *archiving) Epochs() authority.Epochs { return a }

func (a *archiving) BeginEpoch(context.Context, string) (authority.Epoch, error) { return 1, nil }

func (a *archiving) CurrentEpoch(context.Context) (authority.Epoch, bool, error) { return 1, true, nil }

func (a *archiving) Runtime() authority.Runtime { return archivingRuntime{a: a} }

// archivingRuntime is the runtime authority of an archiving store
type archivingRuntime struct {
	authority.Runtime
	a *archiving
}

func (r archivingRuntime) Mutate(_ context.Context, _ authority.Epoch, m authority.Mutation) (authority.Mutated, error) {
	key := m.Session + "\x00" + m.Request
	if stored, ok := r.a.receipts[key]; ok {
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
	out := authority.Mutated{Result: map[string]any{"session_id": m.Session, "revision": row.GetRuntimeRevision()}}
	r.a.receipts[key] = out
	return out, nil
}

// archiveService returns the sessions service over the store as the storage that the settings select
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

// An archive with a request id commits the archive of each matching session as a receipted change of its own: one session with the
// revision the client read is archived and its revision moves by one, and the same archive sent again moves no revision, answering the
// session from its receipt when the filter takes archived sessions and archiving nothing when it does not. A filter of two sessions
// archives both, one revision each, unless the archive carries a fence, which fits one session and is refused before anything changes.
// An archive of one session with a revision the session moved past is refused with revision_conflict and archives nothing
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
		t.Fatalf("the receipted archive of one session gave %v, %v, the session archived %v at revision %d", got, err,
			store.rows["one"].GetArchived(), revision("one"))
	}
	if got, err := archive([]string{"one"}, true, "archive-one", new(int64(4))); err != nil || got.GetArchived() != 1 || revision("one") != 5 {
		t.Fatalf("the same archive sent again over archived sessions gave %v, %v at revision %d, want the receipt and revision 5", got, err,
			revision("one"))
	}
	if got, err := archive([]string{"one"}, false, "archive-one", nil); err != nil || got.GetArchived() != 0 || revision("one") != 5 {
		t.Fatalf("the same archive sent again without archived sessions gave %v, %v at revision %d, want nothing archived", got, err,
			revision("one"))
	}

	_, err := archive([]string{"two", "three"}, false, "archive-two", new(int64(7)))
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "expected_revision" {
		t.Fatalf("a fenced archive of two sessions gave %v, want invalid_params on expected_revision", err)
	}
	if store.rows["two"].GetArchived() || store.rows["three"].GetArchived() || revision("two") != 7 || revision("three") != 2 {
		t.Fatal("a refused archive of two sessions changed one of them")
	}
	if got, err := archive([]string{"two", "three"}, false, "archive-two", nil); err != nil || got.GetArchived() != 2 ||
		revision("two") != 8 || revision("three") != 3 {
		t.Fatalf("the receipted archive of two sessions gave %v, %v at revisions %d and %d", got, err, revision("two"), revision("three"))
	}

	_, err = archive([]string{"four"}, false, "archive-four", new(int64(8)))
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonRevisionConflict {
		t.Fatalf("an archive with a stale revision gave %v, want revision_conflict", err)
	}
	if store.rows["four"].GetArchived() || revision("four") != 9 {
		t.Fatal("an archive with a stale revision changed the session")
	}
}

// Every capability the store declares reaches the client under its own name, each one alone, so no fact is left out or sent as another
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
				t.Fatal("Stats sent no capabilities")
			}
			got := reflect.ValueOf(sent).Elem()
			for j := range facts.NumField() {
				name := facts.Field(j).Name
				field := got.FieldByName(name)
				if !field.IsValid() || field.Kind() != reflect.Bool {
					t.Fatalf("the capabilities message has no fact %s", name)
				}
				if want := j == i; field.Bool() != want {
					t.Errorf("with only %s declared, Stats sent %s = %v", named, name, field.Bool())
				}
			}
		})
	}
}

// The health reaches the client with the probe's status and detail and the latched state. The probe runs before the state is read, so a
// probe that meets damage and latches it is never sent beside the state ok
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
				t.Fatalf("Stats sent the health %v, want %v", got, tc.want)
			}
		})
	}
}
