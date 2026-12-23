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

	"github.com/lotekrelay/icebath/v2/internal/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// subagentT0 is the base test timestamp in epoch seconds, and subagentOwner is the test process owner key.
const (
	subagentT0    = 1_700_000_000
	subagentOwner = "4242-owner"
)

// subagentLimits configures test subagent retention: 48h TTL and max 32 pinned records.
var subagentLimits = authority.SubagentLimits{TTL: 48 * time.Hour, Max: 32}

// subagentAt returns subagentT0 offset by the given seconds.
func subagentAt(offset float64) time.Time { return fromSeconds(subagentT0 + offset) }

// subagentFixture manages an isolated test store with configurable missing profiles.
type subagentFixture struct {
	t     *testing.T
	st    *store
	facet subagents
	gone  map[string]bool
}

// newSubagentFixture creates a test store in a temporary config directory.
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
	// The store writes without waiting for the disk, as openTestStore's does.
	if err := cfg.Set(sqliteconfig.Synchronous, "OFF"); err != nil {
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

// subagentWriteOf builds a pinned SubagentWrite owned by subagentOwner with goal "g" and extra key-value pairs.
func subagentWriteOf(state authority.SubagentState, pairs ...any) authority.SubagentWrite {
	return authority.SubagentWrite{State: state, Pinned: true, Owner: subagentOwner, Document: jsonx.NewObject(append([]any{"goal", "g"}, pairs...)...)}
}

// seed writes id into the default profile using the current stored row as expected, stamped at offset, and returns the stored record.
func (f *subagentFixture) seed(id string, write authority.SubagentWrite, offset float64) *authority.Subagent {
	f.t.Helper()
	wrote, err := f.facet.PutSubagent(f.t.Context(), "default", id, write, f.get(id), nil, subagentAt(offset))
	if err != nil || !wrote {
		f.t.Fatalf("PutSubagent(%s) = %v, %v", id, wrote, err)
	}
	return f.get(id)
}

// get returns the default profile record for id.
func (f *subagentFixture) get(id string) *authority.Subagent {
	f.t.Helper()
	row, err := f.facet.Subagent(f.t.Context(), "default", id)
	if err != nil {
		f.t.Fatal(err)
	}
	return row
}

// value fails the test unless the record's document has want at key (nil means absent).
func (f *subagentFixture) value(id, key string, want any) {
	f.t.Helper()
	got, ok := f.get(id).Document.Get(key)
	if want == nil && ok || want != nil && !jsonx.Equal(got, want) {
		f.t.Fatalf("record %s has %v at %s, want %v", id, got, key, want)
	}
}

// state fails the test unless the record is in want state.
func (f *subagentFixture) state(id string, want authority.SubagentState) {
	f.t.Helper()
	if row := f.get(id); row == nil || row.State != want {
		f.t.Fatalf("record %s = %v, want %s", id, row, want)
	}
}

// session creates a session in profile and returns its id.
func (f *subagentFixture) session(profile string) string {
	f.t.Helper()
	made, err := f.st.Create(f.t.Context(), &sessionsv1.Session{Profile: profile, Source: "app"})
	if err != nil {
		f.t.Fatal(err)
	}
	return made.GetId()
}

// unit inserts an async_delegations row for profile at subagentT0 with updated_at offset by offset seconds.
func (f *subagentFixture) unit(id, profile, parent, sessionKey string, offset float64) {
	f.t.Helper()
	fencedExec(f.t, f.st, `INSERT INTO async_delegations (delegation_id, profile, origin_session, origin_ui_session_id, parent_session_id,
		origin_session_id, state, dispatched_at, updated_at, task_json) VALUES (?, ?, ?, 'ui', NULLIF(?, ''), 'os', 'running', ?, ?, '{"goal":"g"}')`,
		id, profile, sessionKey, parent, subagentT0, subagentT0+offset)
}

// autoClaimed seeds a promised resumable record linked to a new open parent session and auto-claims it.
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

// subagentRefused fails the test unless err is a refusal matching reason and field.
func subagentRefused(t *testing.T, err error, reason, field string) {
	t.Helper()
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != reason || refusal.Field != field {
		t.Fatalf("got %v, want %s for %s", err, reason, field)
	}
}

// PutSubagent inserts typed columns, strips run-only keys from document, preserves created_at on update, and enforces CAS.
func TestSubagentPutInsertsThenUpdatesUnderCompareAndSwap(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	if f.get("sa-1") != nil {
		t.Fatal("expected empty store")
	}
	write := subagentWriteOf(authority.SubagentRunning, "cwd", "/a", "auto_claim", "p", "auto_cancel", jsonx.NewObject("state", "stopped"),
		"state", "stopped", "stop_cause", "x", "extra", 1)
	first := f.seed("sa-1", write, 0)
	if first.State != authority.SubagentRunning || !first.Pinned || first.Owner != subagentOwner || first.StopCause != "" ||
		!first.Created.Equal(subagentAt(0)) || !first.Updated.Equal(subagentAt(0)) || !first.Expires.IsZero() {
		t.Fatalf("inserted record = %+v", first)
	}
	for _, key := range []string{"auto_claim", "auto_cancel", "state", "stop_cause"} {
		f.value("sa-1", key, nil)
	}
	f.value("sa-1", "cwd", "/a")
	f.value("sa-1", "extra", 1)
	if wrote, err := f.facet.PutSubagent(ctx, "default", "sa-1", subagentWriteOf(authority.SubagentStopped), nil, nil, subagentAt(1)); err != nil || wrote {
		t.Fatalf("put with nil expected overwrote existing row: %v, %v", wrote, err)
	}
	stopped := subagentWriteOf(authority.SubagentStopped)
	stopped.StopCause, stopped.Expires = "interrupted", subagentAt(100)
	if wrote, err := f.facet.PutSubagent(ctx, "default", "sa-1", stopped, first, nil, subagentAt(2)); err != nil || !wrote {
		t.Fatalf("put on current row = %v, %v", wrote, err)
	}
	if wrote, err := f.facet.PutSubagent(ctx, "default", "sa-1", subagentWriteOf(authority.SubagentCompleted), first, nil, subagentAt(3)); err != nil || wrote {
		t.Fatalf("put on stale row succeeded: %v, %v", wrote, err)
	}
	row := f.get("sa-1")
	if row.State != authority.SubagentStopped || row.StopCause != "interrupted" || !row.Created.Equal(subagentAt(0)) ||
		!row.Updated.Equal(subagentAt(2)) || !row.Expires.Equal(subagentAt(100)) {
		t.Fatalf("updated record = %+v", row)
	}
	f.value("sa-1", "extra", nil)
}

// Limits passed to PutSubagent apply inside the same transaction.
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
		t.Fatalf("expired record = %s, pinned %v", row.State, row.Pinned)
	}
}

// InflightSubagents returns running or claimed records; ContinuableSubagents matches resumable records by unit_id or delegation_id.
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

// PinnedSubagents returns unexpired pinned live records, newest first, capped at limit (or nil if limit < 1).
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

// AutoResumeCandidates returns resumable and owed expired records, oldest updated first; WaitingSubagents returns unexpired owed resumable
// records.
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
		t.Fatal("Owed() did not reflect promise and give-up state")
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

// PinnedSubagents and HasOwedSubagents never create a missing database file and fail gracefully when the table is missing.
func TestSubagentProbesNeverCreateTheFile(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	path, err := f.st.file()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("database file already exists before first use: %v", err)
	}
	if owed, err := f.facet.HasOwedSubagents(ctx, "default"); err != nil || owed {
		t.Fatalf("HasOwedSubagents without db file = %v, %v", owed, err)
	}
	if pinned, err := f.facet.PinnedSubagents(ctx, "default", 5, time.Time{}); err != nil || len(pinned) != 0 {
		t.Fatalf("PinnedSubagents without db file = %v, %v", pinned, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("probe created database file: %v", err)
	}
	if probe := f.st.Health().Probe(ctx); probe != (sessions.Probe{Status: sessions.ProbeOK, Detail: sessions.DetailUninitialized}) {
		t.Fatalf("store probe after probes = %+v, want uninitialized", probe)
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
		t.Fatalf("HasOwedSubagents without table = %v, %v, want true for write pass", owed, err)
	}
	if pinned, err := f.facet.PinnedSubagents(ctx, "default", 5, time.Time{}); err != nil || len(pinned) != 0 {
		t.Fatalf("PinnedSubagents without table = %v, %v", pinned, err)
	}
}

// subagentProbe registers its connection with trackRepair while open so rawSafe blocks concurrent raw byte reads until close.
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
		t.Fatal("rawSafe returned false with no open connection")
	}
	found, err := f.st.subagentProbe(ctx, time.Second, func(db *sql.DB) error {
		if f.st.rawSafe(path) {
			t.Error("rawSafe allowed read while probe connection was open")
		}
		var n int
		return db.QueryRowContext(ctx, `SELECT COUNT(*) FROM resumable_subagents`).Scan(&n)
	})
	if err != nil || !found {
		t.Fatalf("subagentProbe = %v, %v", found, err)
	}
	if !f.st.rawSafe(path) {
		t.Fatal("probe connection still tracked after closing")
	}
}

// ParentSuperseded checks the live tip of parent's compression chain and returns ParentGone for missing or cross-profile parents.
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

// DelegationRoute reads route columns, decoded JSON payloads, and timestamps within the requested profile.
func TestSubagentDelegationRoute(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	if route, err := f.facet.DelegationRoute(ctx, "default", "u-1"); err != nil || route != nil {
		t.Fatalf("DelegationRoute for missing unit = %v, %v", route, err)
	}
	f.unit("u-1", "default", "p-1", "sk", 5)
	route, err := f.facet.DelegationRoute(ctx, "default", "u-1")
	if err != nil || route == nil || route.ID != "u-1" || route.SessionKey != "sk" || route.UISession != "ui" || route.Parent != "p-1" ||
		route.OriginSession != "os" || !jsonx.Equal(route.Task, jsonx.NewObject("goal", "g")) || route.Result != nil ||
		!route.Dispatched.Equal(subagentAt(0)) || !route.Updated.Equal(subagentAt(5)) {
		t.Fatalf("DelegationRoute = %+v, %v", route, err)
	}
	if route, err := f.facet.DelegationRoute(ctx, "other", "u-1"); err != nil || route != nil {
		t.Fatalf("cross-profile DelegationRoute = %v, %v", route, err)
	}
}

// CheckpointSubagent updates running rows only; MarkShutdown marks running rows owned by owner in existing profiles without updating updated_at.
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
		t.Fatal("checkpoint did not update updated_at")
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
		t.Fatalf("marked record = %+v", row)
	}
	if f.get("other").StopCause != "" || f.get("res").StopCause != "" {
		t.Fatal("shutdown mark affected wrong owner or state")
	}
	if cause := fencedText(t, f.st, `SELECT stop_cause FROM resumable_subagents WHERE subagent_id = 'removed'`); cause != "" {
		t.Fatalf("shutdown mark affected removed profile: %q", cause)
	}
}

// ApplySubagentLimits expires finished rows past TTL, deletes unowed expired rows past horizon, and unpins oldest rows beyond max.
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
		t.Fatalf("expired record = %s, pinned %v", got.State, got.Pinned)
	}
	f.state("running", authority.SubagentRunning)
	if f.get("old-exp") != nil || f.get("old-owed") == nil {
		t.Fatal("limits deleted owed expired record or kept unowed expired record")
	}
	for i, want := range []bool{false, true, true} {
		if pinned := f.get("pin-" + strconv.Itoa(i)).Pinned; pinned != want {
			t.Fatalf("pin-%d pinned = %v, want %v", i, pinned, want)
		}
	}
	if !row.Equal(f.get("pin-0")) {
		t.Fatalf("ApplySubagentLimits returned %+v", row)
	}
	if row, err := f.facet.ApplySubagentLimits(t.Context(), "default", subagentLimits, "", subagentAt(at)); err != nil || row != nil {
		t.Fatalf("ApplySubagentLimits without id = %v, %v", row, err)
	}
}

// ClaimSubagent claims from an expected state and clears auto_promised; HandBackSubagent restores promise or applies pending cancel.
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
		t.Fatalf("claimed record = %+v", row)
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
		t.Fatal("hand-back changed updated_at")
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
		t.Fatalf("hand-back after cancel = %s, pinned %v", row.State, row.Pinned)
	}
	f.value("sa-1", "auto_note", "dismissed by its parent")
	f.value("sa-1", "auto_promised", false)
	f.value("sa-1", "auto_cancel", nil)
	f.value("sa-1", "auto_claim", nil)
}

// NoteSubagent updates notes and states, CancelExpiredSubagent clears owed expired debt, and CancelManualClaim skips auto-claims.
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
		t.Fatalf("noted record = %+v", row)
	}
	f.value("a", "auto_promised", false)

	f.autoClaimed("auto")
	stop := authority.SubagentNote{Note: "n", State: authority.SubagentSuperseded}
	if done, err := f.facet.NoteSubagent(ctx, "default", "auto", stop, subagentAt(2)); err != nil || done {
		t.Fatal(done, err)
	}
	if done, err := f.facet.CancelManualClaim(ctx, "default", "auto", authority.SubagentSuperseded, "n", subagentAt(2)); err != nil || done {
		t.Fatal("CancelManualClaim affected an auto-claimed row", done, err)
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

// ClaimAutoResume skips ineligible rows, marks superseded if the parent ended, and otherwise claims and increments auto_attempts.
func TestSubagentClaimAutoResume(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	parent := f.session("default")
	f.seed("sa-1", subagentWriteOf(authority.SubagentResumable, "auto_promised", true, "auto_attempts", 1), 0)
	if claim, err := f.facet.ClaimAutoResume(ctx, "default", "sa-1", 0, parent, subagentOwner, subagentAt(1)); err != nil || claim.Record != nil ||
		claim.Superseded != "" {
		t.Fatalf("claim with mismatched attempt count = %+v, %v", claim, err)
	}
	claim, err := f.facet.ClaimAutoResume(ctx, "default", "sa-1", 1, parent, "7-claimer", subagentAt(1))
	row := f.get("sa-1")
	if err != nil || !claim.Record.Equal(row) || row.State != authority.SubagentClaimed || row.Owner != "7-claimer" || !row.Updated.Equal(subagentAt(1)) {
		t.Fatalf("ClaimAutoResume = %+v, %v; row = %+v", claim, err, row)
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
			t.Fatalf("ineligible claim %d = %+v, %v", i, claim, err)
		}
		f.state(id, authority.SubagentResumable)
	}
	f.seed("orphan", subagentWriteOf(authority.SubagentResumable, "auto_promised", true), 0)
	claim, err = f.facet.ClaimAutoResume(ctx, "default", "orphan", 0, "gone-parent", "7-claimer", subagentAt(1))
	if err != nil || claim.Record != nil || claim.Superseded != authority.ParentGone {
		t.Fatalf("claim for missing parent = %+v, %v", claim, err)
	}
	f.state("orphan", authority.SubagentSuperseded)
	f.value("orphan", "auto_note", authority.ParentGone)
	f.value("orphan", "auto_promised", false)
}

// ConfirmAutoStart and StartAutoResumedRun re-verify parent status, refunding attempts on cancellation or stale state.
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
		t.Fatalf("StartAutoResumedRun after parent ended = %+v, %v", start, err)
	}
	f.state("sa-2", authority.SubagentSuperseded)
	f.value("sa-2", "auto_attempts", 0)
	if text, err := f.facet.ConfirmAutoStart(ctx, "default", "sa-2"); err != nil || text != authority.AutoResumeCancelled {
		t.Fatalf("ConfirmAutoStart on superseded row = %q, %v", text, err)
	}

	claimed, _ = f.autoClaimed("sa-3")
	moved := authority.AutoResumeCancel(authority.RecordMoved(authority.SubagentClaimed))
	if start, err := f.facet.StartAutoResumedRun(ctx, "default", "sa-3", run, claimed, "1-stranger", subagentAt(2)); err != nil || start.Cancelled != moved {
		t.Fatalf("StartAutoResumedRun with wrong owner = %+v, %v", start, err)
	}
	if !f.get("sa-3").Equal(claimed) {
		t.Fatal("StartAutoResumedRun modified row for wrong owner")
	}
	stop := authority.SubagentNote{Note: "dismissed by its parent", State: authority.SubagentStopped, UnstartedClaim: true}
	if done, err := f.facet.NoteSubagent(ctx, "default", "sa-3", stop, subagentAt(3)); err != nil || !done {
		t.Fatal(done, err)
	}
	start, err = f.facet.StartAutoResumedRun(ctx, "default", "sa-3", run, claimed, subagentOwner, subagentAt(4))
	if err != nil || start.Cancelled != authority.AutoResumeCancel("dismissed by its parent") {
		t.Fatalf("StartAutoResumedRun on stopped row = %+v, %v", start, err)
	}
	f.value("sa-3", "auto_attempts", 0)
	missing := authority.AutoResumeCancel(authority.RecordMoved(""))
	if start, err := f.facet.StartAutoResumedRun(ctx, "default", "none", run, claimed, subagentOwner, time.Time{}); err != nil || start.Cancelled != missing {
		t.Fatalf("StartAutoResumedRun on missing row = %+v, %v", start, err)
	}
	if text, err := f.facet.ConfirmAutoStart(ctx, "default", "none"); err != nil || text != authority.AutoResumeCancelled {
		t.Fatalf("ConfirmAutoStart on missing row = %q, %v", text, err)
	}

	_, parent = f.autoClaimed("sa-4")
	if err := f.st.End(ctx, parent, sessions.EndNewSession); err != nil {
		t.Fatal(err)
	}
	if text, err := f.facet.ConfirmAutoStart(ctx, "default", "sa-4"); err != nil || text != authority.AutoResumeCancel("its parent session ended (new_session)") {
		t.Fatalf("ConfirmAutoStart after parent ended = %q, %v", text, err)
	}
	f.state("sa-4", authority.SubagentSuperseded)
}

// SettleAutoRefusal restores owned claims to resumable without modifying updated_at and leaves other owners' claims unchanged.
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
			t.Fatalf("%s refusal left %+v", kind, row)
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

// GiveUpAutoResume marks an owed record, inserts a pending failed completion if the unit route still matches, and rejects cross-profile
// delegation id collisions.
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
		t.Fatal("record still owed after give-up")
	}
	row := fencedText(t, f.st, `SELECT state || '|' || delivery_state || '|' || delivery_attempts || '|' || origin_session || '|' || completed_at || '|'
		|| profile || '|' || owner || '|' || json_extract(task_json, '$.goal') || '|' || (json_extract(task_json, '$.role') IS NULL)
		FROM async_delegations WHERE delegation_id = 'u-1:auto:sa-1'`)
	if want := "failed|pending|0|sk|" + strconv.Itoa(subagentT0+9) + ".0|default|5-giver|g|1"; row != want {
		t.Fatalf("failed completion row = %q, want %q", row, want)
	}
	if outcome, err := f.facet.GiveUpAutoResume(ctx, "default", "sa-1", "again", given, subagentAt(11)); err != nil || outcome != authority.GiveUpNotOwed {
		t.Fatalf("second give-up = %q, %v", outcome, err)
	}

	f.seed("sa-2", subagentWriteOf(authority.SubagentExpired, "auto_promised", true), 0)
	if outcome, err := f.facet.GiveUpAutoResume(ctx, "default", "sa-2", "r", nil, subagentAt(1)); err != nil || outcome != authority.GiveUpNoRoute {
		t.Fatalf("give-up without route = %q, %v", outcome, err)
	}
	f.value("sa-2", "auto_gave_up", "r")

	f.unit("u-2", "default", "p-1", "sk", 0)
	f.seed("sa-3", subagentWriteOf(authority.SubagentResumable, "auto_promised", true, "unit_id", "u-2"), 0)
	moved := completion("u-2", "sa-3")
	fencedExec(t, f.st, `UPDATE async_delegations SET updated_at = updated_at + 1 WHERE delegation_id = 'u-2'`)
	if outcome, err := f.facet.GiveUpAutoResume(ctx, "default", "sa-3", "r", moved, subagentAt(1)); err != nil || outcome != authority.GiveUpRouteMoved {
		t.Fatalf("give-up on moved route = %q, %v", outcome, err)
	}
	if !f.get("sa-3").Owed() {
		t.Fatal("give-up on moved route modified record")
	}
	if count := fencedText(t, f.st, `SELECT COUNT(*) FROM async_delegations WHERE delegation_id = 'u-2:auto:sa-3'`); count != "0" {
		t.Fatal("give-up on moved route inserted completion row")
	}
	bad := completion("u-2", "sa-3")
	bad.Owner = ""
	if _, err := f.facet.GiveUpAutoResume(ctx, "default", "sa-3", "r", bad, subagentAt(1)); err == nil {
		t.Fatal("completion without owner succeeded")
	} else {
		subagentRefused(t, err, fault.ReasonInvalidParams, "owner")
	}

	// Preserve existing completion row owned by the same profile.
	f.unit("u-3", "default", "p-1", "sk", 0)
	f.seed("sa-4", subagentWriteOf(authority.SubagentResumable, "auto_promised", true, "unit_id", "u-3"), 0)
	recorded := completion("u-3", "sa-4")
	f.unit("u-3:auto:sa-4", "default", "", "sk-earlier", 0)
	if outcome, err := f.facet.GiveUpAutoResume(ctx, "default", "sa-4", "r", recorded, subagentAt(1)); err != nil ||
		outcome != authority.GiveUpRecorded {
		t.Fatalf("give-up with existing completion row = %q, %v", outcome, err)
	}
	kept := fencedText(t, f.st, `SELECT state || '|' || origin_session FROM async_delegations WHERE delegation_id = 'u-3:auto:sa-4'`)
	if kept != "running|sk-earlier" {
		t.Fatalf("give-up overwrote existing completion row with %q", kept)
	}
	// Reject completion id already owned by another profile without marking the record.
	f.unit("u-4", "default", "p-1", "sk", 0)
	f.seed("sa-5", subagentWriteOf(authority.SubagentResumable, "auto_promised", true, "unit_id", "u-4"), 0)
	taken := completion("u-4", "sa-5")
	f.unit("u-4:auto:sa-5", "other", "", "sk-other", 0)
	_, err := f.facet.GiveUpAutoResume(ctx, "default", "sa-5", "r", taken, subagentAt(1))
	subagentRefused(t, err, fault.ReasonAdmissionConflict, "delegation_id")
	if !f.get("sa-5").Owed() {
		t.Fatal("refused give-up modified record")
	}
	f.value("sa-5", "auto_gave_up", nil)
	held := fencedText(t, f.st, `SELECT profile || '|' || origin_session FROM async_delegations WHERE delegation_id = 'u-4:auto:sa-5'`)
	if held != "other|sk-other" {
		t.Fatalf("other profile row = %q", held)
	}
}

// SupersedeSubagents marks matching claims, resumable records, and owed expired records, returning 0 on an empty scope.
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

// DismissSubagent checks expected row, stops and unpins waiting rows, clears expired debt, and records cancel on manual claims.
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
		t.Fatalf("dismissal on stale row = %q, %v", answer, err)
	}
	if answer, err := f.facet.DismissSubagent(ctx, "default", f.get("res"), "dismissed by its parent", subagentAt(2)); err != nil ||
		answer != authority.Dismissed {
		t.Fatalf("DismissSubagent = %q, %v", answer, err)
	}
	if row := f.get("res"); row.State != authority.SubagentStopped || row.Pinned {
		t.Fatalf("dismissed row = %+v", row)
	}
	f.value("res", "auto_promised", false)
	f.seed("exp", subagentWriteOf(authority.SubagentExpired, "auto_promised", true), 0)
	if answer, err := f.facet.DismissSubagent(ctx, "default", f.get("exp"), "d", subagentAt(3)); err != nil || answer != authority.Dismissed {
		t.Fatalf("DismissSubagent on owed expired row = %q, %v", answer, err)
	}
	f.value("exp", "auto_promised", false)
	f.seed("man", subagentWriteOf(authority.SubagentResumable), 0)
	if claimed, err := f.facet.ClaimSubagent(ctx, "default", "man", authority.SubagentResumable, "1-claimer", subagentAt(0)); err != nil || !claimed {
		t.Fatal(claimed, err)
	}
	if answer, err := f.facet.DismissSubagent(ctx, "default", f.get("man"), "d", subagentAt(3)); err != nil || answer != authority.DismissRecorded {
		t.Fatalf("DismissSubagent on manual claim = %q, %v", answer, err)
	}
	f.value("man", "auto_cancel", jsonx.NewObject("state", "stopped", "note", "d"))
}

// recoverSubagents finishes inflight records owned by dead or unowned processes, and keepWaitingUnits preserves owed child routes.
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
		t.Fatalf("recovered record = %+v", dead)
	}
	f.value("dead", "outcome", "unknown")
	f.state("moved", authority.SubagentRunning)
	if f.get("missing") != nil {
		t.Fatal("recovery created missing record")
	}
	if ids, err := f.facet.ContinuableSubagents(ctx, "default", "u-1"); err != nil || !slices.Equal(ids, []string{"dead"}) {
		t.Fatalf("ContinuableSubagents after recovery = %v, %v", ids, err)
	}
	// Empty owner matches unowned inflight records without touching records held by active processes.
	ownerless := subagentWriteOf(authority.SubagentRunning, "unit_id", "u-1")
	ownerless.Owner = ""
	f.seed("ownerless", ownerless, 0)
	unowned := []authority.SubagentRecovery{{ID: "ownerless", Write: finished}, {ID: "moved", Write: finished}}
	if err := f.st.write(ctx, func(tx *sql.Tx) error {
		return f.st.recoverSubagents(ctx, tx, "default", unowned, nil, subagentT0+6)
	}); err != nil {
		t.Fatalf("unowned recovery failed: %v", err)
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
		t.Fatalf("prune kept %q, want u-1", kept)
	}
}

// Deleted profiles ignore reads and writes, and records remain isolated across profiles.
func TestSubagentProfilesStayApart(t *testing.T) {
	t.Parallel()
	f := newSubagentFixture(t)
	ctx := t.Context()
	f.gone["removed"] = true
	if wrote, err := f.facet.PutSubagent(ctx, "removed", "sa", subagentWriteOf(authority.SubagentRunning), nil, nil, time.Time{}); err != nil || wrote {
		t.Fatalf("put for removed profile = %v, %v", wrote, err)
	}
	if count := fencedText(t, f.st, `SELECT COUNT(*) FROM resumable_subagents`); count != "0" {
		t.Fatalf("removed profile inserted %s records", count)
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
		t.Fatalf("removed profile row moved to %s", state)
	}

	f.seed("mine", subagentWriteOf(authority.SubagentResumable, "auto_promised", true), 0)
	if row, err := f.facet.Subagent(ctx, "elsewhere", "mine"); err != nil || row != nil {
		t.Fatalf("cross-profile Subagent = %v, %v", row, err)
	}
	if owed, err := f.facet.HasOwedSubagents(ctx, "elsewhere"); err != nil || owed {
		t.Fatalf("cross-profile HasOwedSubagents = %v, %v", owed, err)
	}
	_, err := f.facet.PutSubagent(ctx, "elsewhere", "mine", subagentWriteOf(authority.SubagentRunning), nil, nil, time.Time{})
	subagentRefused(t, err, fault.ReasonAdmissionConflict, "subagent_id")
	f.state("mine", authority.SubagentResumable)

	if err := f.st.write(ctx, func(tx *sql.Tx) error { return moveSubagents(ctx, tx, "default", "renamed") }); err != nil {
		t.Fatal(err)
	}
	if f.get("mine") != nil {
		t.Fatal("moveSubagents left record under old profile name")
	}
	if row, err := f.facet.Subagent(ctx, "renamed", "mine"); err != nil || row == nil || row.Profile != "renamed" {
		t.Fatalf("moved record = %v, %v", row, err)
	}
	if err := f.st.write(ctx, func(tx *sql.Tx) error { return clearSubagents(ctx, tx, "renamed") }); err != nil {
		t.Fatal(err)
	}
	if count := fencedText(t, f.st, `SELECT COUNT(*) FROM resumable_subagents WHERE profile = 'renamed'`); count != "0" {
		t.Fatalf("clearSubagents left %s records", count)
	}
}

// Invalid identities, states, kinds, and nil expectations are rejected before starting a transaction.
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
		t.Fatal("refused write created a record")
	}
}

// subagentWrite returns ran=false if the profile disappears between a rolled-back attempt and the retry.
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
		// Delete profile mid-attempt and trigger a retryable error.
		f.gone["leaving"] = true
		return errors.New("no more rows available")
	})
	if err != nil || ran || tries != 1 {
		t.Fatalf("subagentWrite = %v, %v after %d tries, want ran=false after 1 try", ran, err, tries)
	}
	if count := fencedText(t, f.st, `SELECT COUNT(*) FROM resumable_subagents WHERE profile = 'leaving'`); count != "0" {
		t.Fatalf("rolled-back attempt left %s records", count)
	}
	if ran, err := f.st.subagentWrite(ctx, "default", func(*sql.Tx) error { return nil }); err != nil || !ran {
		t.Fatalf("subagentWrite for existing profile = %v, %v", ran, err)
	}
}

// Compression chain resolution ignores untrusted or out-of-range timestamps when selecting the most recent continuation.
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
			t.Fatalf("with activity %v and message timestamp %v: got %q, %v, want %q", activity, message, note, err, want)
		}
	}
	// Trusted message timestamp newer than the other branch's activity selects skewed.
	tip(nil, subagentT0+200, sessions.EndReset)
	// Out-of-range message timestamp is ignored, leaving started_at as the fallback.
	tip(nil, 5e246, sessions.EndNewSession)
	// Out-of-range or text last_activity_at is ignored, leaving the older message timestamp.
	tip(5e246, subagentT0+5, sessions.EndNewSession)
	tip("later", subagentT0+5, sessions.EndNewSession)
	// Trusted last_activity_at still applies alongside an out-of-range message timestamp.
	tip(subagentT0+150, 5e246, sessions.EndReset)
}

// resumable_subagents matches the declared schema and is recreated on reopen if dropped.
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
			t.Fatalf("resumable_subagents columns = %q, want %q", columns, want)
		}
		indexes := subagentSchemaRows(t, f.st, `SELECT name || ' ' || "partial" FROM pragma_index_list('resumable_subagents') WHERE origin = 'c'
			ORDER BY name`)
		if want := []string{"idx_subagents_pinned 1", "idx_subagents_state 0"}; !slices.Equal(indexes, want) {
			t.Fatalf("resumable_subagents indexes = %q, want %q", indexes, want)
		}
		keyed := map[string][]string{"idx_subagents_pinned": {"pinned", "updated_at"}, "idx_subagents_state": {"state", "updated_at"}}
		for index, want := range keyed {
			if keys := subagentSchemaRows(t, f.st, `SELECT name FROM pragma_index_info(?) ORDER BY seqno`, index); !slices.Equal(keys, want) {
				t.Fatalf("%s keys = %q, want %q", index, keys, want)
			}
		}
	}
	tableAsDeclared()
	fencedExec(t, f.st, `DROP TABLE resumable_subagents`)
	if _, err := f.facet.Subagent(ctx, "default", "sa-1"); !errors.Is(err, fault.ErrPersistence) {
		t.Fatalf("Subagent on dropped table = %v, want ErrPersistence", err)
	}
	if err := f.st.Close(); err != nil {
		t.Fatal(err)
	}
	if row := f.get("sa-1"); row != nil {
		t.Fatalf("record survived table drop: %+v", row)
	}
	tableAsDeclared()
	f.seed("sa-2", subagentWriteOf(authority.SubagentResumable), 1)
}

// subagentSchemaRows returns the first string column from each row returned by query.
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
