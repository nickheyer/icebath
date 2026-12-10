package sessions

import (
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// subagentT0 is the clock of the subagent tests in seconds, and subagentOwner the process key that writes their records
const (
	subagentT0    = 1_700_000_000
	subagentOwner = "4242-owner"
)

// subagentLimits are the resumable settings the subagent tests apply: two days, and up to 32 pins
var subagentLimits = authority.SubagentLimits{TTL: 48 * time.Hour, Max: 32}

// subagentAt returns the test clock moved by offset seconds
func subagentAt(offset float64) time.Time { return fromSeconds(subagentT0 + offset) }

// subagentFixture is a store of its own with the default profile, whose profiles exist until gone names them
type subagentFixture struct {
	t     *testing.T
	st    *store
	facet subagents
	gone  map[string]bool
}

// newSubagentFixture opens a store in a new settings folder and hands its host the profile test of the fixture
func newSubagentFixture(t *testing.T) *subagentFixture {
	t.Helper()
	dir := t.TempDir()
	cfg := config.New(dir)
	host := sessions.New(cfg, nil)
	self, err := running.Join(dir, running.Process{Purpose: running.AsServer})
	if err != nil {
		t.Fatal(err)
	}
	host.Running(self)
	sqliteconfig.Register(cfg)
	Register(&host.Registry, cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	opened, err := host.Of(cfg)
	if err != nil {
		t.Fatal(err)
	}
	f := &subagentFixture{t: t, st: opened.(*store), gone: map[string]bool{}}
	f.facet = subagents{f.st}
	host.Profiling(func(profile string) bool { return !f.gone[profile] })
	t.Cleanup(func() {
		self.Close()
		cfg.Close()
	})
	return f
}

// subagentWriteOf returns a pinned whole row write in state, held by subagentOwner, whose document is goal g and the pairs given
func subagentWriteOf(state authority.SubagentState, pairs ...any) authority.SubagentWrite {
	return authority.SubagentWrite{State: state, Pinned: true, Owner: subagentOwner, Document: jsonx.NewObject(append([]any{"goal", "g"}, pairs...)...)}
}

// seed writes the row of the default profile as the record expected now, stamped at offset, and returns it as stored
func (f *subagentFixture) seed(id string, write authority.SubagentWrite, offset float64) *authority.Subagent {
	f.t.Helper()
	wrote, err := f.facet.PutSubagent(f.t.Context(), "default", id, write, f.get(id), nil, subagentAt(offset))
	if err != nil || !wrote {
		f.t.Fatalf("PutSubagent(%s) = %v, %v", id, wrote, err)
	}
	return f.get(id)
}

// get returns the record of the default profile with the id
func (f *subagentFixture) get(id string) *authority.Subagent {
	f.t.Helper()
	row, err := f.facet.Subagent(f.t.Context(), "default", id)
	if err != nil {
		f.t.Fatal(err)
	}
	return row
}

// value fails the test unless the document of the record holds want at key, nil meaning the key is not there
func (f *subagentFixture) value(id, key string, want any) {
	f.t.Helper()
	got, ok := f.get(id).Document.Get(key)
	if want == nil && ok || want != nil && !jsonx.Equal(got, want) {
		f.t.Fatalf("the record %s holds %v at %s, want %v", id, got, key, want)
	}
}

// state fails the test unless the record is in want
func (f *subagentFixture) state(id string, want authority.SubagentState) {
	f.t.Helper()
	if row := f.get(id); row == nil || row.State != want {
		f.t.Fatalf("the record %s is %v, want %s", id, row, want)
	}
}

// session creates a session of the profile and returns its id
func (f *subagentFixture) session(profile string) string {
	f.t.Helper()
	made, err := f.st.Create(f.t.Context(), &sessionsv1.Session{Profile: profile, Source: "app"})
	if err != nil {
		f.t.Fatal(err)
	}
	return made.GetId()
}

// unit adds the ledger row of a background unit of the profile, dispatched at the test clock and updated offset seconds after it
func (f *subagentFixture) unit(id, profile, parent, sessionKey string, offset float64) {
	f.t.Helper()
	fencedExec(f.t, f.st, `INSERT INTO async_delegations (delegation_id, profile, origin_session, origin_ui_session_id, parent_session_id,
		origin_session_id, state, dispatched_at, updated_at, task_json) VALUES (?, ?, ?, 'ui', NULLIF(?, ''), 'os', 'running', ?, ?, '{"goal":"g"}')`,
		id, profile, sessionKey, parent, subagentT0, subagentT0+offset)
}

// autoClaimed seeds a promised resumable record whose parent is a new open session, claims it automatically and returns it
func (f *subagentFixture) autoClaimed(id string) (*authority.Subagent, string) {
	f.t.Helper()
	parent := f.session("default")
	f.seed(id, subagentWriteOf(authority.SubagentResumable, "auto_promised", true, "auto_attempts", 0), 0)
	claim, err := f.facet.ClaimAutoResume(f.t.Context(), "default", id, 0, parent, subagentOwner, subagentAt(1))
	if err != nil || claim.Record == nil {
		f.t.Fatalf("ClaimAutoResume = %+v, %v", claim, err)
	}
	return f.get(id), parent
}

// subagentRefused fails the test unless err is a refusal for reason on field
func subagentRefused(t *testing.T, err error, reason, field string) {
	t.Helper()
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != reason || refusal.Field != field {
		t.Fatalf("got %v, want %s for %s", err, reason, field)
	}
}

// A put inserts the typed columns and a document without the run-only keys, stamps both times, and applies only while the stored row equals
// the expected one. An update keeps the created time
func TestSubagentPutInsertsThenUpdatesUnderCompareAndSwap(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	if f.get("sa-1") != nil {
		t.Fatal("a new store holds a record")
	}
	write := subagentWriteOf(authority.SubagentRunning, "cwd", "/a", "auto_claim", "p", "auto_cancel", jsonx.NewObject("state", "stopped"),
		"state", "stopped", "stop_cause", "x", "extra", 1)
	first := f.seed("sa-1", write, 0)
	if first.State != authority.SubagentRunning || !first.Pinned || first.Owner != subagentOwner || first.StopCause != "" ||
		!first.Created.Equal(subagentAt(0)) || !first.Updated.Equal(subagentAt(0)) || !first.Expires.IsZero() {
		t.Fatalf("the inserted record is %+v", first)
	}
	for _, key := range []string{"auto_claim", "auto_cancel", "state", "stop_cause"} {
		f.value("sa-1", key, nil)
	}
	f.value("sa-1", "cwd", "/a")
	f.value("sa-1", "extra", 1)
	if wrote, err := f.facet.PutSubagent(ctx, "default", "sa-1", subagentWriteOf(authority.SubagentStopped), nil, nil, subagentAt(1)); err != nil || wrote {
		t.Fatalf("a put that expected no row wrote over one: %v, %v", wrote, err)
	}
	stopped := subagentWriteOf(authority.SubagentStopped)
	stopped.StopCause, stopped.Expires = "interrupted", subagentAt(100)
	if wrote, err := f.facet.PutSubagent(ctx, "default", "sa-1", stopped, first, nil, subagentAt(2)); err != nil || !wrote {
		t.Fatalf("the put on the current row = %v, %v", wrote, err)
	}
	if wrote, err := f.facet.PutSubagent(ctx, "default", "sa-1", subagentWriteOf(authority.SubagentCompleted), first, nil, subagentAt(3)); err != nil || wrote {
		t.Fatalf("a put on a stale row wrote: %v, %v", wrote, err)
	}
	row := f.get("sa-1")
	if row.State != authority.SubagentStopped || row.StopCause != "interrupted" || !row.Created.Equal(subagentAt(0)) ||
		!row.Updated.Equal(subagentAt(2)) || !row.Expires.Equal(subagentAt(100)) {
		t.Fatalf("the updated record is %+v", row)
	}
	f.value("sa-1", "extra", nil)
}

// Limits given with a put apply in the same write
func TestSubagentPutAppliesLimitsInTheSameWrite(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	old := subagentWriteOf(authority.SubagentResumable)
	old.Expires = subagentAt(10)
	f.seed("old", old, 0)
	fresh := subagentWriteOf(authority.SubagentResumable)
	fresh.Expires = subagentAt(1000)
	limits := subagentLimits
	if wrote, err := f.facet.PutSubagent(t.Context(), "default", "new", fresh, nil, &limits, subagentAt(20)); err != nil || !wrote {
		t.Fatal(wrote, err)
	}
	if row := f.get("old"); row.State != authority.SubagentExpired || row.Pinned {
		t.Fatalf("the record past its TTL is %s, pinned %v", row.State, row.Pinned)
	}
}

// In flight is running or claimed, and continuable is resumable by unit_id, else delegation_id, oldest created first
func TestSubagentInflightAndContinuable(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	f.seed("run", subagentWriteOf(authority.SubagentRunning), 1)
	f.seed("clm", subagentWriteOf(authority.SubagentClaimed), 0)
	f.seed("r2", subagentWriteOf(authority.SubagentResumable, "unit_id", "u-1"), 2)
	f.seed("r1", subagentWriteOf(authority.SubagentResumable, "delegation_id", "u-1"), 1)
	f.seed("r3", subagentWriteOf(authority.SubagentResumable, "unit_id", "u-2", "delegation_id", "u-1"), 3)
	f.seed("st", subagentWriteOf(authority.SubagentStopped, "unit_id", "u-1"), 0)
	inflight, err := f.facet.InflightSubagents(t.Context(), "default")
	if err != nil || len(inflight) != 2 || inflight[0].ID != "clm" || inflight[1].ID != "run" {
		t.Fatalf("InflightSubagents = %v, %v", inflight, err)
	}
	if ids, err := f.facet.ContinuableSubagents(t.Context(), "default", "u-1"); err != nil || !slices.Equal(ids, []string{"r1", "r2"}) {
		t.Fatalf("ContinuableSubagents = %v, %v", ids, err)
	}
}

// The pinned read keeps pinned records in the live states that have not expired, newest first, capped, and none for a cap below one
func TestSubagentPinnedReadFiltersOrdersAndCaps(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	f.seed("a", subagentWriteOf(authority.SubagentResumable), 1)
	f.seed("b", subagentWriteOf(authority.SubagentRunning), 3)
	later := subagentWriteOf(authority.SubagentSuperseded)
	later.Expires = subagentAt(100)
	f.seed("c", later, 2)
	sooner := subagentWriteOf(authority.SubagentResumable)
	sooner.Expires = subagentAt(50)
	f.seed("gone", sooner, 4)
	unpinned := subagentWriteOf(authority.SubagentResumable)
	unpinned.Pinned = false
	f.seed("unpinned", unpinned, 5)
	f.seed("done", subagentWriteOf(authority.SubagentCompleted), 6)
	for limit, want := range map[int][]string{10: {"b", "c", "a"}, 2: {"b", "c"}, 0: nil} {
		pinned, err := f.facet.PinnedSubagents(t.Context(), "default", limit, subagentAt(60))
		var ids []string
		for _, row := range pinned {
			ids = append(ids, row.ID)
		}
		if err != nil || !slices.Equal(ids, want) {
			t.Fatalf("PinnedSubagents(%d) = %v, %v, want %v", limit, ids, err, want)
		}
	}
}

// Candidates are resumable records and owed expired ones, oldest updated first, and owedOnly keeps the owed. Waiting records are owed
// resumable records that have not expired
func TestSubagentOwedReads(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	f.seed("owed", subagentWriteOf(authority.SubagentResumable, "auto_promised", true), 2)
	f.seed("given-up", subagentWriteOf(authority.SubagentResumable, "auto_promised", true, "auto_gave_up", "x"), 1)
	f.seed("plain", subagentWriteOf(authority.SubagentResumable), 3)
	f.seed("exp-owed", subagentWriteOf(authority.SubagentExpired, "auto_promised", true), 0)
	f.seed("exp", subagentWriteOf(authority.SubagentExpired), 4)
	late := subagentWriteOf(authority.SubagentResumable, "auto_promised", true)
	late.Expires = subagentAt(10)
	f.seed("late", late, 5)
	if !f.get("owed").Owed() || f.get("given-up").Owed() {
		t.Fatal("Owed does not follow the promise and the give-up")
	}
	ids := func(rows []*authority.Subagent, err error) []string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, row := range rows {
			out = append(out, row.ID)
		}
		return out
	}
	if got := ids(f.facet.AutoResumeCandidates(ctx, "default", false)); !slices.Equal(got, []string{"exp-owed", "given-up", "owed", "plain", "late"}) {
		t.Fatalf("AutoResumeCandidates = %v", got)
	}
	if got := ids(f.facet.AutoResumeCandidates(ctx, "default", true)); !slices.Equal(got, []string{"exp-owed", "owed", "late"}) {
		t.Fatalf("AutoResumeCandidates(owed only) = %v", got)
	}
	if owed, err := f.facet.HasOwedSubagents(ctx, "default"); err != nil || !owed {
		t.Fatalf("HasOwedSubagents = %v, %v", owed, err)
	}
	if got := ids(f.facet.WaitingSubagents(ctx, "default", subagentAt(20))); !slices.Equal(got, []string{"owed"}) {
		t.Fatalf("WaitingSubagents = %v", got)
	}
}

// The pinned read and the owed probe only read: a database file that is not there answers no records and false and is not created, and a
// database without the table answers no records and true
func TestSubagentProbesNeverCreateTheFile(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	path, err := f.st.file()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the database file is there before any use: %v", err)
	}
	if owed, err := f.facet.HasOwedSubagents(ctx, "default"); err != nil || owed {
		t.Fatalf("HasOwedSubagents on no file = %v, %v", owed, err)
	}
	if pinned, err := f.facet.PinnedSubagents(ctx, "default", 5, time.Time{}); err != nil || len(pinned) != 0 {
		t.Fatalf("PinnedSubagents on no file = %v, %v", pinned, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a probe created the database file: %v", err)
	}
	if probe := f.st.Health().Probe(ctx); probe != (sessions.Probe{Status: sessions.ProbeOK, Detail: sessions.DetailUninitialized}) {
		t.Fatalf("after the probes the store probes %+v, want it not initialized", probe)
	}
	other, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = other.ExecContext(ctx, `CREATE TABLE unrelated (a INTEGER)`)
	other.Close()
	if err != nil {
		t.Fatal(err)
	}
	if owed, err := f.facet.HasOwedSubagents(ctx, "default"); err != nil || !owed {
		t.Fatalf("HasOwedSubagents on a file without the table = %v, %v, want true for the writing pass to decide", owed, err)
	}
	if pinned, err := f.facet.PinnedSubagents(ctx, "default", 5, time.Time{}); err != nil || len(pinned) != 0 {
		t.Fatalf("PinnedSubagents on a file without the table = %v, %v", pinned, err)
	}
}

// The connection of the pinned read and the owed probe counts as an open connection of this process to the database while it reads, as
// upstream's connect_tracked registers it, so a raw read of the file's bytes, whose close would drop the connection's locks, is refused
// meanwhile, and the count ends with the connection
func TestSubagentProbeCountsItsConnection(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	f.seed("sa-1", subagentWriteOf(authority.SubagentResumable), 0)
	path, err := f.st.file()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.Close(); err != nil {
		t.Fatal(err)
	}
	if !f.st.rawSafe(path) {
		t.Fatal("a raw read is refused while no connection has the file open")
	}
	found, err := f.st.subagentProbe(ctx, time.Second, func(db *sql.DB) error {
		if f.st.rawSafe(path) {
			t.Error("a raw read is allowed while the probe's connection reads the file")
		}
		var n int
		return db.QueryRowContext(ctx, `SELECT COUNT(*) FROM resumable_subagents`).Scan(&n)
	})
	if err != nil || !found {
		t.Fatalf("subagentProbe = %v, %v", found, err)
	}
	if !f.st.rawSafe(path) {
		t.Fatal("the probe's connection still counts after it closed")
	}
}

// The live tip of the compression chain decides: an open tip wants its child, an ended tip supersedes it with its end reason, and a parent
// that is not a session of the profile no longer exists
func TestSubagentParentSupersededFollowsTheCompressionTip(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	superseded := func(parent, want string) {
		t.Helper()
		if got, err := f.facet.ParentSuperseded(ctx, "default", parent); err != nil || got != want {
			t.Fatalf("ParentSuperseded(%q) = %q, %v, want %q", parent, got, err, want)
		}
	}
	root := f.session("default")
	superseded(root, "")
	if err := f.st.Own(ctx, root); err != nil {
		t.Fatal(err)
	}
	revision, err := strconv.ParseInt(fencedText(t, f.st, `SELECT transcript_revision FROM sessions WHERE id = ?`, root), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	tip, err := f.st.Continue(ctx, root, revision, &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("s")})
	if err != nil {
		t.Fatal(err)
	}
	superseded(root, "")
	if err := f.st.End(ctx, tip.GetId(), sessions.EndNewSession); err != nil {
		t.Fatal(err)
	}
	superseded(root, "its parent session ended (new_session)")
	superseded(tip.GetId(), "its parent session ended (new_session)")
	superseded("nobody", authority.ParentGone)
	superseded("", authority.ParentGone)
	superseded(f.session("other"), authority.ParentGone)
}

// The route of a unit reads its columns, its decoded task and result, and its times, only within the profile
func TestSubagentDelegationRoute(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	if route, err := f.facet.DelegationRoute(ctx, "default", "u-1"); err != nil || route != nil {
		t.Fatalf("DelegationRoute of no unit = %v, %v", route, err)
	}
	f.unit("u-1", "default", "p-1", "sk", 5)
	route, err := f.facet.DelegationRoute(ctx, "default", "u-1")
	if err != nil || route == nil || route.ID != "u-1" || route.SessionKey != "sk" || route.UISession != "ui" || route.Parent != "p-1" ||
		route.OriginSession != "os" || !jsonx.Equal(route.Task, jsonx.NewObject("goal", "g")) || route.Result != nil ||
		!route.Dispatched.Equal(subagentAt(0)) || !route.Updated.Equal(subagentAt(5)) {
		t.Fatalf("DelegationRoute = %+v, %v", route, err)
	}
	if route, err := f.facet.DelegationRoute(ctx, "other", "u-1"); err != nil || route != nil {
		t.Fatalf("another profile reads the route: %v, %v", route, err)
	}
}

// A checkpoint moves a running row only, and the shutdown mark takes the running rows of its owner in the profiles that exist, leaving the
// updated time
func TestSubagentCheckpointAndShutdown(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	f.seed("run", subagentWriteOf(authority.SubagentRunning, "cwd", "/a"), 0)
	f.seed("res", subagentWriteOf(authority.SubagentResumable, "cwd", "/a"), 0)
	if changed, err := f.facet.CheckpointSubagent(ctx, "default", "run", "/b", jsonx.NewObject("/repo", []any{"/repo"}), subagentAt(5)); err != nil || !changed {
		t.Fatal(changed, err)
	}
	f.value("run", "cwd", "/b")
	f.value("run", "repo_baselines", jsonx.NewObject("/repo", []any{"/repo"}))
	if !f.get("run").Updated.Equal(subagentAt(5)) {
		t.Fatal("the checkpoint did not stamp the updated time")
	}
	if changed, err := f.facet.CheckpointSubagent(ctx, "default", "res", "/b", nil, subagentAt(5)); err != nil || changed {
		t.Fatal(changed, err)
	}
	f.value("res", "cwd", "/a")
	other := subagentWriteOf(authority.SubagentRunning)
	other.Owner = "99-other"
	f.seed("other", other, 0)
	fencedExec(t, f.st, `INSERT INTO resumable_subagents (subagent_id, profile, state, owner, record_json, created_at, updated_at)
		VALUES ('removed', 'removed', 'running', ?, '{}', 1, 1)`, subagentOwner)
	f.gone["removed"] = true
	if marked, err := f.facet.MarkShutdown(ctx, subagentOwner); err != nil || marked != 1 {
		t.Fatalf("MarkShutdown = %d, %v", marked, err)
	}
	if row := f.get("run"); row.StopCause != authority.StopShutdown || !row.Updated.Equal(subagentAt(5)) {
		t.Fatalf("the marked record is %+v", row)
	}
	if f.get("other").StopCause != "" || f.get("res").StopCause != "" {
		t.Fatal("the mark reached a record of another owner or state")
	}
	if cause := fencedText(t, f.st, `SELECT stop_cause FROM resumable_subagents WHERE subagent_id = 'removed'`); cause != "" {
		t.Fatalf("the record of a removed profile was marked %q", cause)
	}
}

// The TTL expires only finished records, old expired records go unless owed, and pins past the cap drop with the newest kept
func TestSubagentLimitsExpireDeleteAndCap(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	at := subagentLimits.Horizon().Seconds() + 100
	expiring := subagentWriteOf(authority.SubagentStopped)
	expiring.Expires = subagentAt(at - 1)
	f.seed("expiring", expiring, at-50)
	running := subagentWriteOf(authority.SubagentRunning)
	running.Expires = subagentAt(at - 1)
	f.seed("running", running, at-50)
	f.seed("old-exp", subagentWriteOf(authority.SubagentExpired), 0)
	f.seed("old-owed", subagentWriteOf(authority.SubagentExpired, "auto_promised", true), 0)
	for i := range 3 {
		f.seed("pin-"+strconv.Itoa(i), subagentWriteOf(authority.SubagentResumable), at-10+float64(i))
	}
	row, err := f.facet.ApplySubagentLimits(t.Context(), "default", authority.SubagentLimits{TTL: subagentLimits.TTL, Max: 2}, "pin-0", subagentAt(at))
	if err != nil {
		t.Fatal(err)
	}
	if got := f.get("expiring"); got.State != authority.SubagentExpired || got.Pinned {
		t.Fatalf("the finished record past its TTL is %s, pinned %v", got.State, got.Pinned)
	}
	f.state("running", authority.SubagentRunning)
	if f.get("old-exp") != nil || f.get("old-owed") == nil {
		t.Fatal("the limits deleted an owed expired record or kept one that is not owed")
	}
	for i, want := range []bool{false, true, true} {
		if pinned := f.get("pin-" + strconv.Itoa(i)).Pinned; pinned != want {
			t.Fatalf("pin-%d is pinned %v, want %v", i, pinned, want)
		}
	}
	if !row.Equal(f.get("pin-0")) {
		t.Fatalf("ApplySubagentLimits returned %+v", row)
	}
	if row, err := f.facet.ApplySubagentLimits(t.Context(), "default", subagentLimits, "", subagentAt(at)); err != nil || row != nil {
		t.Fatalf("ApplySubagentLimits without an id = %v, %v", row, err)
	}
}

// The own continue claims an expected state once and clears the debt, and its hand-back returns the claim with its promise, or takes a
// cancel recorded meanwhile
func TestSubagentClaimAndHandBack(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	f.seed("sa-1", subagentWriteOf(authority.SubagentResumable, "auto_promised", true), 0)
	if claimed, err := f.facet.ClaimSubagent(ctx, "default", "sa-1", authority.SubagentStopped, "7-claimer", subagentAt(1)); err != nil || claimed {
		t.Fatal(claimed, err)
	}
	if claimed, err := f.facet.ClaimSubagent(ctx, "default", "sa-1", authority.SubagentResumable, "7-claimer", subagentAt(1)); err != nil || !claimed {
		t.Fatal(claimed, err)
	}
	if row := f.get("sa-1"); row.State != authority.SubagentClaimed || row.Owner != "7-claimer" || !row.Updated.Equal(subagentAt(1)) {
		t.Fatalf("the claimed record is %+v", row)
	}
	f.value("sa-1", "auto_promised", false)
	if claimed, err := f.facet.ClaimSubagent(ctx, "default", "sa-1", authority.SubagentResumable, "9-late", subagentAt(2)); err != nil || claimed {
		t.Fatal(claimed, err)
	}
	promised := true
	if err := f.facet.HandBackSubagent(ctx, "default", "sa-1", authority.SubagentResumable, &promised, "1-stranger"); err != nil {
		t.Fatal(err)
	}
	f.state("sa-1", authority.SubagentClaimed)
	if err := f.facet.HandBackSubagent(ctx, "default", "sa-1", authority.SubagentResumable, &promised, "7-claimer"); err != nil {
		t.Fatal(err)
	}
	f.state("sa-1", authority.SubagentResumable)
	f.value("sa-1", "auto_promised", true)
	if !f.get("sa-1").Updated.Equal(subagentAt(1)) {
		t.Fatal("the hand-back moved the updated time")
	}
	if claimed, err := f.facet.ClaimSubagent(ctx, "default", "sa-1", authority.SubagentResumable, "7-claimer", subagentAt(3)); err != nil || !claimed {
		t.Fatal(claimed, err)
	}
	if done, err := f.facet.CancelManualClaim(ctx, "default", "sa-1", authority.SubagentStopped, "dismissed by its parent", subagentAt(4)); err != nil || !done {
		t.Fatal(done, err)
	}
	if err := f.facet.HandBackSubagent(ctx, "default", "sa-1", authority.SubagentResumable, &promised, ""); err != nil {
		t.Fatal(err)
	}
	if row := f.get("sa-1"); row.State != authority.SubagentStopped || row.Pinned {
		t.Fatalf("the hand-back after a cancel is %s, pinned %v", row.State, row.Pinned)
	}
	f.value("sa-1", "auto_note", "dismissed by its parent")
	f.value("sa-1", "auto_promised", false)
	f.value("sa-1", "auto_cancel", nil)
	f.value("sa-1", "auto_claim", nil)
}

// A note moves a row from its states, a cancel state clears the debt and unpin applies with a state, the unstarted claim arm reaches an
// automatic claim, an expired cancel needs an owed expired row, and a manual cancel skips an automatic claim
func TestSubagentNotesAndCancels(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	resumable := []authority.SubagentState{authority.SubagentResumable}
	f.seed("a", subagentWriteOf(authority.SubagentResumable, "auto_promised", true), 0)
	f.seed("b", subagentWriteOf(authority.SubagentStopped), 0)
	if done, err := f.facet.NoteSubagent(ctx, "default", "a", authority.SubagentNote{Note: "later", From: resumable}, subagentAt(1)); err != nil || !done {
		t.Fatal(done, err)
	}
	f.state("a", authority.SubagentResumable)
	f.value("a", "auto_note", "later")
	f.value("a", "auto_promised", true)
	if done, err := f.facet.NoteSubagent(ctx, "default", "b", authority.SubagentNote{Note: "x", From: resumable}, subagentAt(1)); err != nil || done {
		t.Fatal(done, err)
	}
	gone := authority.SubagentNote{Note: "gone", State: authority.SubagentSuperseded, Unpin: true, From: resumable}
	if done, err := f.facet.NoteSubagent(ctx, "default", "a", gone, subagentAt(2)); err != nil || !done {
		t.Fatal(done, err)
	}
	if row := f.get("a"); row.State != authority.SubagentSuperseded || row.Pinned || !row.Updated.Equal(subagentAt(2)) {
		t.Fatalf("the noted record is %+v", row)
	}
	f.value("a", "auto_promised", false)

	f.autoClaimed("auto")
	stop := authority.SubagentNote{Note: "n", State: authority.SubagentSuperseded}
	if done, err := f.facet.NoteSubagent(ctx, "default", "auto", stop, subagentAt(2)); err != nil || done {
		t.Fatal(done, err)
	}
	if done, err := f.facet.CancelManualClaim(ctx, "default", "auto", authority.SubagentSuperseded, "n", subagentAt(2)); err != nil || done {
		t.Fatal("a manual cancel reached an automatic claim", done, err)
	}
	stop.UnstartedClaim = true
	if done, err := f.facet.NoteSubagent(ctx, "default", "auto", stop, subagentAt(2)); err != nil || !done {
		t.Fatal(done, err)
	}
	f.state("auto", authority.SubagentSuperseded)
	f.value("auto", "auto_claim", nil)

	f.seed("owed", subagentWriteOf(authority.SubagentExpired, "auto_promised", true), 0)
	f.seed("free", subagentWriteOf(authority.SubagentExpired), 0)
	if done, err := f.facet.CancelExpiredSubagent(ctx, "default", "free", "n", subagentAt(1)); err != nil || done {
		t.Fatal(done, err)
	}
	if done, err := f.facet.CancelExpiredSubagent(ctx, "default", "owed", "n", subagentAt(1)); err != nil || !done {
		t.Fatal(done, err)
	}
	f.value("owed", "auto_promised", false)
	f.value("owed", "auto_note", "n")
}

// The automatic claim refuses a moved or ineligible row, supersedes for a parent that moved on, and otherwise claims the row and spends the
// attempt before the run
func TestSubagentClaimAutoResume(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	parent := f.session("default")
	f.seed("sa-1", subagentWriteOf(authority.SubagentResumable, "auto_promised", true, "auto_attempts", 1), 0)
	if claim, err := f.facet.ClaimAutoResume(ctx, "default", "sa-1", 0, parent, subagentOwner, subagentAt(1)); err != nil || claim.Record != nil ||
		claim.Superseded != "" {
		t.Fatalf("a claim with another count = %+v, %v", claim, err)
	}
	claim, err := f.facet.ClaimAutoResume(ctx, "default", "sa-1", 1, parent, "7-claimer", subagentAt(1))
	row := f.get("sa-1")
	if err != nil || !claim.Record.Equal(row) || row.State != authority.SubagentClaimed || row.Owner != "7-claimer" || !row.Updated.Equal(subagentAt(1)) {
		t.Fatalf("ClaimAutoResume = %+v, %v; the row is %+v", claim, err, row)
	}
	f.value("sa-1", "auto_attempts", 2)
	f.value("sa-1", "auto_last_at", float64(subagentT0+1))
	f.value("sa-1", "auto_claim", parent)
	for i, pairs := range [][]any{{"auto_promised", false}, {"auto_promised", true, "auto_off", "x"},
		{"auto_promised", true, "auto_attempts", authority.AutoResumeMax}} {
		id := "ineligible-" + strconv.Itoa(i)
		f.seed(id, subagentWriteOf(authority.SubagentResumable, pairs...), 0)
		attempts := 0
		if i == 2 {
			attempts = authority.AutoResumeMax
		}
		if claim, err := f.facet.ClaimAutoResume(ctx, "default", id, attempts, parent, "7-claimer", subagentAt(1)); err != nil || claim.Record != nil ||
			claim.Superseded != "" {
			t.Fatalf("an ineligible claim %d = %+v, %v", i, claim, err)
		}
		f.state(id, authority.SubagentResumable)
	}
	f.seed("orphan", subagentWriteOf(authority.SubagentResumable, "auto_promised", true), 0)
	claim, err = f.facet.ClaimAutoResume(ctx, "default", "orphan", 0, "gone-parent", "7-claimer", subagentAt(1))
	if err != nil || claim.Record != nil || claim.Superseded != authority.ParentGone {
		t.Fatalf("a claim for a parent that no longer exists = %+v, %v", claim, err)
	}
	f.state("orphan", authority.SubagentSuperseded)
	f.value("orphan", "auto_note", authority.ParentGone)
	f.value("orphan", "auto_promised", false)
}

// The confirm and the run start give the parent its last word: a claim that stands is confirmed and written, a parent that ended cancels
// it and gets its attempt back, and a stopped, foreign or missing row answers its reason
func TestSubagentAutoStart(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	claimed, parent := f.autoClaimed("sa-1")
	if text, err := f.facet.ConfirmAutoStart(ctx, "default", "sa-1"); err != nil || text != "" {
		t.Fatalf("ConfirmAutoStart = %q, %v", text, err)
	}
	run := subagentWriteOf(authority.SubagentRunning, "auto_attempts", 1, "cwd", "/w")
	if start, err := f.facet.StartAutoResumedRun(ctx, "default", "sa-1", run, claimed, subagentOwner, subagentAt(2)); err != nil || !start.Written ||
		start.Cancelled != "" {
		t.Fatalf("StartAutoResumedRun = %+v, %v", start, err)
	}
	f.state("sa-1", authority.SubagentRunning)
	f.value("sa-1", "cwd", "/w")
	f.value("sa-1", "auto_claim", nil)

	claimed, parent = f.autoClaimed("sa-2")
	if err := f.st.End(ctx, parent, sessions.EndNewSession); err != nil {
		t.Fatal(err)
	}
	start, err := f.facet.StartAutoResumedRun(ctx, "default", "sa-2", run, claimed, subagentOwner, subagentAt(2))
	if want := authority.AutoResumeCancel("its parent session ended (new_session)"); err != nil || start.Written || start.Cancelled != want {
		t.Fatalf("StartAutoResumedRun after the parent ended = %+v, %v", start, err)
	}
	f.state("sa-2", authority.SubagentSuperseded)
	f.value("sa-2", "auto_attempts", 0)
	if text, err := f.facet.ConfirmAutoStart(ctx, "default", "sa-2"); err != nil || text != authority.AutoResumeCancelled {
		t.Fatalf("ConfirmAutoStart on a superseded row = %q, %v", text, err)
	}

	claimed, _ = f.autoClaimed("sa-3")
	moved := authority.AutoResumeCancel(authority.RecordMoved(authority.SubagentClaimed))
	if start, err := f.facet.StartAutoResumedRun(ctx, "default", "sa-3", run, claimed, "1-stranger", subagentAt(2)); err != nil || start.Cancelled != moved {
		t.Fatalf("StartAutoResumedRun of another owner = %+v, %v", start, err)
	}
	if !f.get("sa-3").Equal(claimed) {
		t.Fatal("the start of another owner wrote the row")
	}
	stop := authority.SubagentNote{Note: "dismissed by its parent", State: authority.SubagentStopped, UnstartedClaim: true}
	if done, err := f.facet.NoteSubagent(ctx, "default", "sa-3", stop, subagentAt(3)); err != nil || !done {
		t.Fatal(done, err)
	}
	start, err = f.facet.StartAutoResumedRun(ctx, "default", "sa-3", run, claimed, subagentOwner, subagentAt(4))
	if err != nil || start.Cancelled != authority.AutoResumeCancel("dismissed by its parent") {
		t.Fatalf("StartAutoResumedRun of a stopped row = %+v, %v", start, err)
	}
	f.value("sa-3", "auto_attempts", 0)
	missing := authority.AutoResumeCancel(authority.RecordMoved(""))
	if start, err := f.facet.StartAutoResumedRun(ctx, "default", "none", run, claimed, subagentOwner, time.Time{}); err != nil || start.Cancelled != missing {
		t.Fatalf("StartAutoResumedRun of no row = %+v, %v", start, err)
	}
	if text, err := f.facet.ConfirmAutoStart(ctx, "default", "none"); err != nil || text != authority.AutoResumeCancelled {
		t.Fatalf("ConfirmAutoStart of no row = %q, %v", text, err)
	}

	_, parent = f.autoClaimed("sa-4")
	if err := f.st.End(ctx, parent, sessions.EndNewSession); err != nil {
		t.Fatal(err)
	}
	if text, err := f.facet.ConfirmAutoStart(ctx, "default", "sa-4"); err != nil || text != authority.AutoResumeCancel("its parent session ended (new_session)") {
		t.Fatalf("ConfirmAutoStart after the parent ended = %q, %v", text, err)
	}
	f.state("sa-4", authority.SubagentSuperseded)
}

// A refused continue returns the claim of its owner to resumable with the fields of its kind and leaves the updated time, and leaves the
// state of a claim another owner holds
func TestSubagentSettleAutoRefusal(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	note := "automatic continue refused: busy"
	for kind, want := range map[authority.AutoRefusal][]any{
		authority.AutoRefusalCancelled: {"auto_attempts", 0, "auto_note", nil},
		authority.AutoRefusalTransient: {"auto_attempts", 0, "auto_note", note},
		authority.AutoRefusalPermanent: {"auto_attempts", 1, "auto_off", note, "auto_note", note},
	} {
		id := string(kind)
		f.autoClaimed(id)
		if err := f.facet.SettleAutoRefusal(ctx, "default", id, kind, 0, note, subagentOwner); err != nil {
			t.Fatal(err)
		}
		if row := f.get(id); row.State != authority.SubagentResumable || !row.Updated.Equal(subagentAt(1)) {
			t.Fatalf("the %s refusal left %+v", kind, row)
		}
		f.value(id, "auto_claim", nil)
		for i := 0; i < len(want); i += 2 {
			f.value(id, want[i].(string), want[i+1])
		}
	}
	f.autoClaimed("foreign")
	if err := f.facet.SettleAutoRefusal(ctx, "default", "foreign", authority.AutoRefusalCancelled, 0, "n", "1-stranger"); err != nil {
		t.Fatal(err)
	}
	f.state("foreign", authority.SubagentClaimed)
}

// A give-up marks the owed record and records its one failed completion on its own pending ledger row, marks only without a route, writes
// nothing for a route that moved, and finds nothing owed the second time
func TestSubagentGiveUp(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	f.unit("u-1", "default", "p-1", "sk", 0)
	f.seed("sa-1", subagentWriteOf(authority.SubagentResumable, "auto_promised", true, "unit_id", "u-1"), 0)
	completion := func(unit, id string) *authority.GaveUpCompletion {
		t.Helper()
		route, err := f.facet.DelegationRoute(ctx, "default", unit)
		if err != nil || route == nil {
			t.Fatal(route, err)
		}
		event := jsonx.NewObject("type", "async_delegation", "delegation_id", unit+":auto:"+id, "session_key", "sk", "origin_ui_session_id", "ui",
			"parent_session_id", "p-1", "origin_session_id", "os", "goal", "g", "status", "failed", "dispatched_at", float64(subagentT0),
			"completed_at", float64(subagentT0+9))
		return &authority.GaveUpCompletion{Unit: unit, UnitUpdated: route.Updated, Event: event, Result: jsonx.NewObject("status", "failed"),
			Owner: "5-giver"}
	}
	given := completion("u-1", "sa-1")
	if outcome, err := f.facet.GiveUpAutoResume(ctx, "default", "sa-1", "gave up: x", given, subagentAt(10)); err != nil ||
		outcome != authority.GiveUpRecorded {
		t.Fatalf("GiveUpAutoResume = %q, %v", outcome, err)
	}
	for _, key := range []string{"auto_gave_up", "auto_off", "auto_note"} {
		f.value("sa-1", key, "gave up: x")
	}
	if f.get("sa-1").Owed() {
		t.Fatal("the record is still owed after its give-up")
	}
	row := fencedText(t, f.st, `SELECT state || '|' || delivery_state || '|' || delivery_attempts || '|' || origin_session || '|' || completed_at || '|'
		|| profile || '|' || owner || '|' || json_extract(task_json, '$.goal') || '|' || (json_extract(task_json, '$.role') IS NULL)
		FROM async_delegations WHERE delegation_id = 'u-1:auto:sa-1'`)
	if want := "failed|pending|0|sk|" + strconv.Itoa(subagentT0+9) + ".0|default|5-giver|g|1"; row != want {
		t.Fatalf("the failed completion row is %q, want %q", row, want)
	}
	if outcome, err := f.facet.GiveUpAutoResume(ctx, "default", "sa-1", "again", given, subagentAt(11)); err != nil || outcome != authority.GiveUpNotOwed {
		t.Fatalf("a second give-up = %q, %v", outcome, err)
	}

	f.seed("sa-2", subagentWriteOf(authority.SubagentExpired, "auto_promised", true), 0)
	if outcome, err := f.facet.GiveUpAutoResume(ctx, "default", "sa-2", "r", nil, subagentAt(1)); err != nil || outcome != authority.GiveUpNoRoute {
		t.Fatalf("a give-up without a route = %q, %v", outcome, err)
	}
	f.value("sa-2", "auto_gave_up", "r")

	f.unit("u-2", "default", "p-1", "sk", 0)
	f.seed("sa-3", subagentWriteOf(authority.SubagentResumable, "auto_promised", true, "unit_id", "u-2"), 0)
	moved := completion("u-2", "sa-3")
	fencedExec(t, f.st, `UPDATE async_delegations SET updated_at = updated_at + 1 WHERE delegation_id = 'u-2'`)
	if outcome, err := f.facet.GiveUpAutoResume(ctx, "default", "sa-3", "r", moved, subagentAt(1)); err != nil || outcome != authority.GiveUpRouteMoved {
		t.Fatalf("a give-up on a moved route = %q, %v", outcome, err)
	}
	if !f.get("sa-3").Owed() {
		t.Fatal("a give-up on a moved route marked the record")
	}
	if count := fencedText(t, f.st, `SELECT COUNT(*) FROM async_delegations WHERE delegation_id = 'u-2:auto:sa-3'`); count != "0" {
		t.Fatal("a give-up on a moved route recorded its completion")
	}
	bad := completion("u-2", "sa-3")
	bad.Owner = ""
	if _, err := f.facet.GiveUpAutoResume(ctx, "default", "sa-3", "r", bad, subagentAt(1)); err == nil {
		t.Fatal("a completion without an owner was taken")
	} else {
		subagentRefused(t, err, fault.ReasonInvalidParams, "owner")
	}

	// A ledger row of the profile with the id of the completion stays as it is, the completion already recorded, never replaced
	f.unit("u-3", "default", "p-1", "sk", 0)
	f.seed("sa-4", subagentWriteOf(authority.SubagentResumable, "auto_promised", true, "unit_id", "u-3"), 0)
	recorded := completion("u-3", "sa-4")
	f.unit("u-3:auto:sa-4", "default", "", "sk-earlier", 0)
	if outcome, err := f.facet.GiveUpAutoResume(ctx, "default", "sa-4", "r", recorded, subagentAt(1)); err != nil ||
		outcome != authority.GiveUpRecorded {
		t.Fatalf("a give-up whose completion row is there = %q, %v", outcome, err)
	}
	kept := fencedText(t, f.st, `SELECT state || '|' || origin_session FROM async_delegations WHERE delegation_id = 'u-3:auto:sa-4'`)
	if kept != "running|sk-earlier" {
		t.Fatalf("the give-up replaced the row of its id with %q", kept)
	}
	// An id that a ledger row of another profile holds can't take the completion of this profile, so the give-up is refused and writes
	// nothing: the record stays owed and the other profile's row stays its own
	f.unit("u-4", "default", "p-1", "sk", 0)
	f.seed("sa-5", subagentWriteOf(authority.SubagentResumable, "auto_promised", true, "unit_id", "u-4"), 0)
	taken := completion("u-4", "sa-5")
	f.unit("u-4:auto:sa-5", "other", "", "sk-other", 0)
	_, err := f.facet.GiveUpAutoResume(ctx, "default", "sa-5", "r", taken, subagentAt(1))
	subagentRefused(t, err, fault.ReasonAdmissionConflict, "delegation_id")
	if !f.get("sa-5").Owed() {
		t.Fatal("a refused give-up marked the record")
	}
	f.value("sa-5", "auto_gave_up", nil)
	held := fencedText(t, f.st, `SELECT profile || '|' || origin_session FROM async_delegations WHERE delegation_id = 'u-4:auto:sa-5'`)
	if held != "other|sk-other" {
		t.Fatalf("the row of the other profile is %q", held)
	}
}

// A supersede takes every claim and owed expired row of the units its scope selects, and the resumable rows, only the owed ones when
// promisedOnly, and nothing for an empty scope
func TestSubagentSupersede(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	f.unit("u-1", "default", "p-1", "sk-1", 0)
	f.unit("u-2", "default", "p-2", "sk-2", 0)
	f.seed("res", subagentWriteOf(authority.SubagentResumable, "unit_id", "u-1"), 0)
	f.seed("owed", subagentWriteOf(authority.SubagentResumable, "unit_id", "u-1", "auto_promised", true), 0)
	f.seed("exp", subagentWriteOf(authority.SubagentExpired, "unit_id", "u-1", "auto_promised", true), 0)
	f.seed("other", subagentWriteOf(authority.SubagentResumable, "unit_id", "u-2"), 0)
	f.seed("manual", subagentWriteOf(authority.SubagentResumable, "unit_id", "u-1"), 0)
	if claimed, err := f.facet.ClaimSubagent(ctx, "default", "manual", authority.SubagentResumable, "1-claimer", subagentAt(0)); err != nil || !claimed {
		t.Fatal(claimed, err)
	}
	if n, err := f.facet.SupersedeSubagents(ctx, "default", "n", authority.SupersedeScope{}, false); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if n, err := f.facet.SupersedeSubagents(ctx, "default", "n", authority.SupersedeScope{SessionKey: "sk-1"}, true); err != nil || n != 3 {
		t.Fatalf("SupersedeSubagents(promised only) = %d, %v", n, err)
	}
	f.state("res", authority.SubagentResumable)
	f.state("owed", authority.SubagentSuperseded)
	f.state("exp", authority.SubagentExpired)
	f.value("exp", "auto_promised", false)
	f.value("manual", "auto_cancel", jsonx.NewObject("state", "superseded", "note", "n"))
	if n, err := f.facet.SupersedeSubagents(ctx, "default", "n", authority.SupersedeScope{Parent: "p-1"}, false); err != nil || n != 2 {
		t.Fatalf("SupersedeSubagents(parent) = %d, %v", n, err)
	}
	f.state("res", authority.SubagentSuperseded)
	f.state("other", authority.SubagentResumable)
}

// A dismissal applies only to the row it expects: it stops and unpins a waiting row, cancels the debt of an expired one, and records the
// cancel on the own continue of the parent
func TestSubagentDismiss(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	expected := f.seed("res", subagentWriteOf(authority.SubagentResumable, "auto_promised", true), 0)
	resumable := []authority.SubagentState{authority.SubagentResumable}
	if done, err := f.facet.NoteSubagent(ctx, "default", "res", authority.SubagentNote{Note: "moved", From: resumable}, subagentAt(1)); err != nil || !done {
		t.Fatal(done, err)
	}
	if answer, err := f.facet.DismissSubagent(ctx, "default", expected, "dismissed by its parent", subagentAt(2)); err != nil || answer != "" {
		t.Fatalf("a dismissal of a moved row = %q, %v", answer, err)
	}
	if answer, err := f.facet.DismissSubagent(ctx, "default", f.get("res"), "dismissed by its parent", subagentAt(2)); err != nil ||
		answer != authority.Dismissed {
		t.Fatalf("DismissSubagent = %q, %v", answer, err)
	}
	if row := f.get("res"); row.State != authority.SubagentStopped || row.Pinned {
		t.Fatalf("the dismissed row is %+v", row)
	}
	f.value("res", "auto_promised", false)
	f.seed("exp", subagentWriteOf(authority.SubagentExpired, "auto_promised", true), 0)
	if answer, err := f.facet.DismissSubagent(ctx, "default", f.get("exp"), "d", subagentAt(3)); err != nil || answer != authority.Dismissed {
		t.Fatalf("DismissSubagent of an owed expired row = %q, %v", answer, err)
	}
	f.value("exp", "auto_promised", false)
	f.seed("man", subagentWriteOf(authority.SubagentResumable), 0)
	if claimed, err := f.facet.ClaimSubagent(ctx, "default", "man", authority.SubagentResumable, "1-claimer", subagentAt(0)); err != nil || !claimed {
		t.Fatal(claimed, err)
	}
	if answer, err := f.facet.DismissSubagent(ctx, "default", f.get("man"), "d", subagentAt(3)); err != nil || answer != authority.DismissRecorded {
		t.Fatalf("DismissSubagent of a manual claim = %q, %v", answer, err)
	}
	f.value("man", "auto_cancel", jsonx.NewObject("state", "stopped", "note", "d"))
}

// The boot recovery finishes a record still held by its dead owner in the transaction of the delegation recovery and leaves one another
// owner holds, and the ledger prune keeps the unit row an owed child of the profile waits on
func TestSubagentRecoveryAndWaitingUnits(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	f.seed("dead", subagentWriteOf(authority.SubagentRunning, "unit_id", "u-1"), 0)
	moved := subagentWriteOf(authority.SubagentRunning)
	moved.Owner = "77-alive"
	f.seed("moved", moved, 0)
	finished := subagentWriteOf(authority.SubagentResumable, "unit_id", "u-1", "outcome", "unknown", "auto_promised", true)
	finished.Expires = subagentAt(1e9)
	plan := []authority.SubagentRecovery{{ID: "dead", Owner: subagentOwner, Write: finished}, {ID: "moved", Owner: subagentOwner, Write: finished},
		{ID: "missing", Owner: subagentOwner, Write: finished}}
	limits := subagentLimits
	if err := f.st.write(ctx, func(tx *sql.Tx) error {
		return f.st.recoverSubagents(ctx, tx, "default", plan, &limits, subagentT0+5)
	}); err != nil {
		t.Fatal(err)
	}
	dead := f.get("dead")
	if dead.State != authority.SubagentResumable || !dead.Created.Equal(subagentAt(0)) || !dead.Updated.Equal(subagentAt(5)) {
		t.Fatalf("the recovered record is %+v", dead)
	}
	f.value("dead", "outcome", "unknown")
	f.state("moved", authority.SubagentRunning)
	if f.get("missing") != nil {
		t.Fatal("the recovery made a record that was not there")
	}
	if ids, err := f.facet.ContinuableSubagents(ctx, "default", "u-1"); err != nil || !slices.Equal(ids, []string{"dead"}) {
		t.Fatalf("ContinuableSubagents after the recovery = %v, %v", ids, err)
	}
	// A running record that no process holds is gone with its owner, as upstream's record with no owner pid is: a recovery with no owner
	// finishes it, and takes no record that a process holds
	ownerless := subagentWriteOf(authority.SubagentRunning, "unit_id", "u-1")
	ownerless.Owner = ""
	f.seed("ownerless", ownerless, 0)
	unowned := []authority.SubagentRecovery{{ID: "ownerless", Write: finished}, {ID: "moved", Write: finished}}
	if err := f.st.write(ctx, func(tx *sql.Tx) error {
		return f.st.recoverSubagents(ctx, tx, "default", unowned, nil, subagentT0+6)
	}); err != nil {
		t.Fatalf("the recovery of a record no process holds = %v", err)
	}
	f.state("ownerless", authority.SubagentResumable)
	f.value("ownerless", "outcome", "unknown")
	f.state("moved", authority.SubagentRunning)
	bad := append(plan, authority.SubagentRecovery{ID: "dead", Owner: "\xff", Write: finished})
	err := f.st.write(ctx, func(tx *sql.Tx) error { return f.st.recoverSubagents(ctx, tx, "default", bad, nil, subagentT0+7) })
	subagentRefused(t, err, fault.ReasonInvalidParams, "owner")

	f.unit("u-1", "default", "", "sk", 0)
	f.unit("u-2", "default", "", "sk", 0)
	fencedExec(t, f.st, `INSERT INTO resumable_subagents (subagent_id, profile, state, record_json, created_at, updated_at)
		VALUES ('elsewhere', 'other', 'resumable', '{"unit_id":"u-2","auto_promised":true}', 1, 1)`)
	fencedExec(t, f.st, `DELETE FROM async_delegations WHERE profile = ?`+keepWaitingUnits, "default", "default")
	if kept := fencedText(t, f.st, `SELECT group_concat(delegation_id) FROM async_delegations`); kept != "u-1" {
		t.Fatalf("the prune kept %q, want the unit an owed child of the profile waits on", kept)
	}
}

// A profile that no longer exists gets nothing written and reads no rows, and the profiles of one store never see each other's records
func TestSubagentProfilesStayApart(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	f.gone["removed"] = true
	if wrote, err := f.facet.PutSubagent(ctx, "removed", "sa", subagentWriteOf(authority.SubagentRunning), nil, nil, time.Time{}); err != nil || wrote {
		t.Fatalf("a put for a removed profile = %v, %v", wrote, err)
	}
	if count := fencedText(t, f.st, `SELECT COUNT(*) FROM resumable_subagents`); count != "0" {
		t.Fatalf("a removed profile got %s records", count)
	}
	fencedExec(t, f.st, `INSERT INTO resumable_subagents (subagent_id, profile, state, owner, record_json, created_at, updated_at)
		VALUES ('left', 'removed', 'claimed', ?, '{"auto_promised":true,"auto_claim":"p"}', 1, 1)`, subagentOwner)
	if changed, err := f.facet.CheckpointSubagent(ctx, "removed", "left", "/w", nil, time.Time{}); err != nil || changed {
		t.Fatal(changed, err)
	}
	if n, err := f.facet.SupersedeSubagents(ctx, "removed", "n", authority.SupersedeScope{SessionKey: "sk"}, false); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if row, err := f.facet.Subagent(ctx, "removed", "left"); err != nil || row != nil {
		t.Fatal(row, err)
	}
	if owed, err := f.facet.HasOwedSubagents(ctx, "removed"); err != nil || owed {
		t.Fatal(owed, err)
	}
	if pinned, err := f.facet.PinnedSubagents(ctx, "removed", 5, time.Time{}); err != nil || pinned != nil {
		t.Fatal(pinned, err)
	}
	if text, err := f.facet.ConfirmAutoStart(ctx, "removed", "left"); err != nil || text != authority.AutoResumeCancelled {
		t.Fatal(text, err)
	}
	if outcome, err := f.facet.GiveUpAutoResume(ctx, "removed", "left", "r", nil, time.Time{}); err != nil || outcome != authority.GiveUpNotOwed {
		t.Fatal(outcome, err)
	}
	if start, err := f.facet.StartAutoResumedRun(ctx, "removed", "left", subagentWriteOf(authority.SubagentRunning), nil, subagentOwner,
		time.Time{}); err != nil || start != (authority.AutoStart{}) {
		t.Fatal(start, err)
	}
	if state := fencedText(t, f.st, `SELECT state FROM resumable_subagents WHERE subagent_id = 'left'`); state != "claimed" {
		t.Fatalf("a verb for a removed profile moved its row to %s", state)
	}

	f.seed("mine", subagentWriteOf(authority.SubagentResumable, "auto_promised", true), 0)
	if row, err := f.facet.Subagent(ctx, "elsewhere", "mine"); err != nil || row != nil {
		t.Fatalf("another profile reads the record: %v, %v", row, err)
	}
	if owed, err := f.facet.HasOwedSubagents(ctx, "elsewhere"); err != nil || owed {
		t.Fatalf("another profile is owed the record: %v, %v", owed, err)
	}
	_, err := f.facet.PutSubagent(ctx, "elsewhere", "mine", subagentWriteOf(authority.SubagentRunning), nil, nil, time.Time{})
	subagentRefused(t, err, fault.ReasonAdmissionConflict, "subagent_id")
	f.state("mine", authority.SubagentResumable)

	if err := f.st.write(ctx, func(tx *sql.Tx) error { return moveSubagents(ctx, tx, "default", "renamed") }); err != nil {
		t.Fatal(err)
	}
	if f.get("mine") != nil {
		t.Fatal("the move left the record under the old name")
	}
	if row, err := f.facet.Subagent(ctx, "renamed", "mine"); err != nil || row == nil || row.Profile != "renamed" {
		t.Fatalf("the moved record reads %v, %v", row, err)
	}
	if err := f.st.write(ctx, func(tx *sql.Tx) error { return clearSubagents(ctx, tx, "renamed") }); err != nil {
		t.Fatal(err)
	}
	if count := fencedText(t, f.st, `SELECT COUNT(*) FROM resumable_subagents WHERE profile = 'renamed'`); count != "0" {
		t.Fatalf("the clear left %s records", count)
	}
}

// Every verb refuses a text that is no identity, a state or kind outside its vocabulary and a missing expectation before it opens a
// transaction
func TestSubagentRefusesBadInput(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	long := strings.Repeat("x", authority.IdentityMax+1)
	_, err := f.facet.Subagent(ctx, "", "sa")
	subagentRefused(t, err, fault.ReasonInvalidParams, "profile")
	_, err = f.facet.Subagent(ctx, "default", long)
	subagentRefused(t, err, fault.ReasonInvalidParams, "subagent_id")
	_, err = f.facet.ContinuableSubagents(ctx, "default", "")
	subagentRefused(t, err, fault.ReasonInvalidParams, "unit_id")
	_, err = f.facet.DelegationRoute(ctx, "default", "\xff")
	subagentRefused(t, err, fault.ReasonInvalidParams, "delegation_id")
	_, err = f.facet.PutSubagent(ctx, "default", "sa", authority.SubagentWrite{State: "lost"}, nil, nil, time.Time{})
	subagentRefused(t, err, fault.ReasonInvalidParams, "state")
	_, err = f.facet.ClaimSubagent(ctx, "default", "sa", authority.SubagentResumable, "", time.Time{})
	subagentRefused(t, err, fault.ReasonInvalidParams, "owner")
	_, err = f.facet.ClaimSubagent(ctx, "default", "sa", "lost", subagentOwner, time.Time{})
	subagentRefused(t, err, fault.ReasonInvalidParams, "expected_state")
	_, err = f.facet.CancelManualClaim(ctx, "default", "sa", authority.SubagentResumable, "n", time.Time{})
	subagentRefused(t, err, fault.ReasonInvalidParams, "state")
	_, err = f.facet.NoteSubagent(ctx, "default", "sa", authority.SubagentNote{From: []authority.SubagentState{"lost"}}, time.Time{})
	subagentRefused(t, err, fault.ReasonInvalidParams, "from_states")
	err = f.facet.SettleAutoRefusal(ctx, "default", "sa", "lost", 0, "n", subagentOwner)
	subagentRefused(t, err, fault.ReasonInvalidParams, "kind")
	_, err = f.facet.DismissSubagent(ctx, "default", nil, "n", time.Time{})
	subagentRefused(t, err, fault.ReasonInvalidParams, "subagent_id")
	_, err = f.facet.MarkShutdown(ctx, "")
	subagentRefused(t, err, fault.ReasonInvalidParams, "owner")
	if count := fencedText(t, f.st, `SELECT COUNT(*) FROM resumable_subagents`); count != "0" {
		t.Fatal("a refused verb wrote a record")
	}
}

// A write whose try ran and rolled back, and whose next try finds the profile gone, reports that nothing ran, so a verb answers what a
// write that changed nothing answers and never the answer of the try that rolled back
func TestSubagentWriteAnswersNothingForAProfileGoneOnRetry(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	tries := 0
	ran, err := f.st.subagentWrite(ctx, "leaving", func(tx *sql.Tx) error {
		tries++
		if _, err := tx.ExecContext(ctx, `INSERT INTO resumable_subagents (subagent_id, profile, state, record_json, created_at, updated_at)
			VALUES ('half', 'leaving', 'running', '{}', 1, 1)`); err != nil {
			return err
		}
		// The profile goes while this try is under way, and the try meets an error that the write tries again
		f.gone["leaving"] = true
		return errors.New("no more rows available")
	})
	if err != nil || ran || tries != 1 {
		t.Fatalf("subagentWrite = %v, %v after %d tries, want that nothing ran after 1 try", ran, err, tries)
	}
	if count := fencedText(t, f.st, `SELECT COUNT(*) FROM resumable_subagents WHERE profile = 'leaving'`); count != "0" {
		t.Fatalf("the try that rolled back left %s records", count)
	}
	if ran, err := f.st.subagentWrite(ctx, "default", func(*sql.Tx) error { return nil }); err != nil || !ran {
		t.Fatalf("subagentWrite for a profile that exists = %v, %v", ran, err)
	}
}

// The walk to the tip trusts only a time a session could have been active at, as upstream's window of coerce_epoch does: of two ended
// continuations of one parent the tip is the one active later, and a last activity or a newest message past the window, or a text, counts
// as none, so a value a damaged page left never makes a continuation the tip
func TestSubagentChainSkipsUntrustedTimes(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	root, kept, skewed := f.session("default"), f.session("default"), f.session("default")
	if err := f.st.Own(ctx, skewed); err != nil {
		t.Fatal(err)
	}
	if err := f.st.Append(ctx, skewed, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, f.st, `UPDATE sessions SET ended_at = ?, end_reason = ? WHERE id = ?`, subagentT0, sessions.EndCompression, root)
	ended := `UPDATE sessions SET parent_session_id = ?, relation = ?, started_at = ?, last_activity_at = ?, ended_at = ?, end_reason = ?
		WHERE id = ?`
	fencedExec(t, f.st, ended, root, sessions.RelationContinuation, subagentT0+1, subagentT0+100, subagentT0+300, sessions.EndNewSession, kept)
	fencedExec(t, f.st, ended, root, sessions.RelationContinuation, subagentT0+2, nil, subagentT0+300, sessions.EndReset, skewed)
	tip := func(activity, message any, reason string) {
		t.Helper()
		fencedExec(t, f.st, `UPDATE sessions SET last_activity_at = ? WHERE id = ?`, activity, skewed)
		fencedExec(t, f.st, `UPDATE messages SET timestamp = ? WHERE session_id = ?`, message, skewed)
		note, err := f.facet.ParentSuperseded(ctx, "default", root)
		if want := authority.ParentSupersededNote(reason, true); err != nil || note != want {
			t.Fatalf("with the last activity %v and the newest message at %v the tip says %q, %v, want %q", activity, message, note, err, want)
		}
	}
	// A trusted newest message after the other continuation's last activity makes the skewed continuation the tip
	tip(nil, subagentT0+200, sessions.EndReset)
	// A newest message past the window counts as none, so the start is all the skewed continuation has
	tip(nil, 5e246, sessions.EndNewSession)
	// A last activity past the window, or a text, counts as none, and the trusted newest message is older than the other's activity
	tip(5e246, subagentT0+5, sessions.EndNewSession)
	tip("later", subagentT0+5, sessions.EndNewSession)
	// A trusted last activity still counts beside a newest message past the window
	tip(subagentT0+150, 5e246, sessions.EndReset)
}

// The records live in the table the design declares, with the profile and owner columns in place of upstream's two owner columns and its
// two indexes. A store whose table is gone answers a read with the store's error for it and gets the table back when it opens again
// (upstream test_a_fresh_store_has_mains_resumable_subagents_table and test_a_store_without_the_table_gains_it_on_open)
func TestSubagentTableIsDeclaredAndComesBackOnOpen(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	f.seed("sa-1", subagentWriteOf(authority.SubagentResumable), 0)
	tableAsDeclared := func() {
		t.Helper()
		columns := subagentSchemaRows(t, f.st, `SELECT name || ' ' || type || ' ' || "notnull" || ' ' || COALESCE(dflt_value, '-') || ' ' || pk
			FROM pragma_table_info('resumable_subagents') ORDER BY cid`)
		want := []string{"subagent_id TEXT 0 - 1", "profile TEXT 1 - 0", "state TEXT 1 - 0", "pinned INTEGER 1 0 0", "stop_cause TEXT 0 - 0",
			"owner TEXT 0 - 0", "record_json TEXT 1 - 0", "created_at REAL 1 - 0", "updated_at REAL 1 - 0", "expires_at REAL 0 - 0"}
		if !slices.Equal(columns, want) {
			t.Fatalf("resumable_subagents has the columns %q, want %q", columns, want)
		}
		indexes := subagentSchemaRows(t, f.st, `SELECT name || ' ' || "partial" FROM pragma_index_list('resumable_subagents') WHERE origin = 'c'
			ORDER BY name`)
		if want := []string{"idx_subagents_pinned 1", "idx_subagents_state 0"}; !slices.Equal(indexes, want) {
			t.Fatalf("resumable_subagents has the indexes %q, want %q", indexes, want)
		}
		keyed := map[string][]string{"idx_subagents_pinned": {"pinned", "updated_at"}, "idx_subagents_state": {"state", "updated_at"}}
		for index, want := range keyed {
			if keys := subagentSchemaRows(t, f.st, `SELECT name FROM pragma_index_info(?) ORDER BY seqno`, index); !slices.Equal(keys, want) {
				t.Fatalf("%s keys %q, want %q", index, keys, want)
			}
		}
	}
	tableAsDeclared()
	fencedExec(t, f.st, `DROP TABLE resumable_subagents`)
	if _, err := f.facet.Subagent(ctx, "default", "sa-1"); !errors.Is(err, fault.ErrPersistence) {
		t.Fatalf("a read of the missing table answered %v, want the store's error for it", err)
	}
	if err := f.st.Close(); err != nil {
		t.Fatal(err)
	}
	if row := f.get("sa-1"); row != nil {
		t.Fatalf("a record outlived its table: %+v", row)
	}
	tableAsDeclared()
	f.seed("sa-2", subagentWriteOf(authority.SubagentResumable), 1)
}

// subagentSchemaRows returns the text of each row the query reads from the store, in the order it reads them
func subagentSchemaRows(t *testing.T, st *store, query string, args ...any) []string {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	rows, err := db.QueryContext(t.Context(), query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	got, err := collect(rows)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return got
}
