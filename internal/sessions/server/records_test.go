package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// chained is an in-memory test store with configurable compression chain tips and optional Tip failure injection. Resolve returns any
// matching profile session, and sessions absent from tips resolve to themselves.
type chained struct {
	sessions.Store
	held   map[string]*sessionsv1.Session
	tips   map[string]string
	broken error
	// asked counts Tip calls.
	asked int
	// chains holds the compression chain of a session, oldest first, which Lineage answers with.
	chains map[string][]string
}

func (c *chained) Lineage(_ context.Context, id string) ([]string, error) {
	if chain, ok := c.chains[id]; ok {
		return chain, nil
	}
	return []string{id}, nil
}

func (c *chained) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": c} }

func (c *chained) Resolve(_ context.Context, profile, ref string) (*sessionsv1.Session, error) {
	if session, ok := c.held[ref]; ok && session.GetProfile() == profile {
		return session, nil
	}
	return nil, sessions.ErrNotFound
}

func (c *chained) Tip(_ context.Context, id string) (string, error) {
	c.asked++
	if c.broken != nil {
		return "", c.broken
	}
	if tip, ok := c.tips[id]; ok {
		return tip, nil
	}
	return id, nil
}

func (c *chained) Get(_ context.Context, id string) (*sessionsv1.Session, error) {
	if session, ok := c.held[id]; ok {
		return session, nil
	}
	return nil, sessions.ErrNotFound
}

func (c *chained) Coordination() authority.Coordination { return chainedCoordination{} }

// chainedCoordination implements Coordination for chained with no active turn leases.
type chainedCoordination struct{ authority.Coordination }

func (chainedCoordination) ActiveTurnLeases(context.Context, string) []string { return nil }

// chainedService builds a session service backed by store in the default profile.
func chainedService(t *testing.T, store *chained) *service {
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

// TestResolveProjectsThroughTheCompressionChain verifies that Resolve follows the compression chain to its tip only when Tip is set and
// propagates chain-lookup errors as failed preconditions.
func TestResolveProjectsThroughTheCompressionChain(t *testing.T) {
	store := &chained{held: map[string]*sessionsv1.Session{"seg-1": {Id: "seg-1", Profile: "default"},
		"seg-2": {Id: "seg-2", Profile: "default", Title: "the tip"}}, tips: map[string]string{"seg-1": "seg-2"}}
	srv := chainedService(t, store)
	ctx := t.Context()
	tipped, err := srv.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: "seg-1", Tip: true})
	if err != nil || tipped.GetSession().GetId() != "seg-2" || tipped.GetSession().GetTitle() != "the tip" {
		t.Fatalf("Resolve(seg-1, Tip=true) returned (%v, %v), want tip seg-2", tipped.GetSession(), err)
	}
	store.asked = 0
	plain, err := srv.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: "seg-1"})
	if err != nil || plain.GetSession().GetId() != "seg-1" || store.asked != 0 {
		t.Fatalf("Resolve(seg-1, Tip=false) returned (%v, %v) after %d Tip calls, want seg-1 with 0 Tip calls", plain.GetSession(),
			err, store.asked)
	}
	ended, err := srv.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: "seg-2", Tip: true})
	if err != nil || ended.GetSession().GetId() != "seg-2" {
		t.Fatalf("Resolve(seg-2, Tip=true) returned (%v, %v), want seg-2", ended.GetSession(), err)
	}
	store.broken = errors.New("chain lookup failed")
	failed, err := srv.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: "seg-1", Tip: true})
	if !errors.Is(err, store.broken) || connect.CodeOf(err) != connect.CodeFailedPrecondition || failed != nil {
		t.Fatalf("Resolve with broken chain returned (%v, %v), want store.broken as failed precondition", failed, err)
	}
	if refused, _ := errors.AsType[*connect.Error](err); refused == nil || refused.Message() != "Chain lookup failed." {
		t.Errorf("Resolve with broken chain says %v, want the store's error as a whole sentence", err)
	}
	for _, c := range []struct {
		cause error
		code  connect.Code
		said  string
	}{
		{context.DeadlineExceeded, connect.CodeDeadlineExceeded, saidStoreLate},
		{fmt.Errorf("waiting for the writer: %w", context.DeadlineExceeded), connect.CodeDeadlineExceeded, saidStoreLate},
		{context.Canceled, connect.CodeCanceled, saidStoreStopped},
	} {
		store.broken = c.cause
		_, err := srv.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: "seg-1", Tip: true})
		refused, _ := errors.AsType[*connect.Error](err)
		if !errors.Is(err, c.cause) || refused == nil || refused.Code() != c.code || refused.Message() != c.said {
			t.Errorf("Resolve with the store failing with %v returned %v, want the code %v saying %q", c.cause, err, c.code, c.said)
		}
	}
	store.broken = errors.New("chain lookup failed")
	if again, err := srv.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: "seg-1"}); err != nil || again.GetSession().GetId() != "seg-1" {
		t.Fatalf("Resolve(seg-1, Tip=false) with broken chain returned (%v, %v), want seg-1", again.GetSession(), err)
	}
}

// sqliteService creates a session service backed by a temporary SQLite store in the default profile with sandbox settings registered.
func sqliteService(t *testing.T) (*service, *config.Config, sessions.Store) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := sessions.New(cfg, nil)
	self, err := running.Join(dir, running.Process{Purpose: running.AsServer})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { self.Close() })
	host.Running(self)
	sqliteconfig.Register(cfg)
	terminalconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
	sqlitesessions.Register(&host.Registry, cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	store, err := host.Current()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})
	return &service{config: cfg, sessions: host}, cfg, store
}

// createRefused asserts that err is a refusal matching reason and field and returns it.
func createRefused(t *testing.T, err error, reason, field, what string) *fault.Refusal {
	t.Helper()
	refusal, ok := fault.Refused(err)
	if !ok || refusal.Reason != reason || refusal.Field != field {
		t.Fatalf("%s returned %v, want %s on %s", what, err, reason, field)
	}
	return refusal
}

// createPolicy returns the frozen policy stored on the receipt for session id.
func createPolicy(t *testing.T, store sessions.Store, id string) map[string]any {
	t.Helper()
	receipt, err := store.Bindings().Receipt(t.Context(), id)
	if err != nil {
		t.Fatalf("receipt lookup for %s: %v", id, err)
	}
	return receipt.Policy
}

// createdRules matches the client_env_rules_json schema stored in session receipts and model config.
type createdRules struct {
	Behaviour []string `json:"behaviour"`
	Names     []string `json:"names"`
	Prefixes  []string `json:"prefixes"`
	Secret    []string `json:"secret"`
}

// TestCreateReservesAReceiptedConversation verifies receipted session creation, frozen client_env filtering and rule snapshots,
// idempotent replay under changing profile passthrough lists, conflict rejection, and client_env limit enforcement.
func TestCreateReservesAReceiptedConversation(t *testing.T) {
	srv, cfg, store := sqliteService(t)
	ctx := t.Context()
	settings := cfg.In("default")
	if err := settings.Set(terminalconfig.ClientEnvPassthrough, []string{"GEM_HOME"}); err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	env := map[string]string{"PATH": "/client/bin", "GEM_HOME": "/gems", "BUNDLE_PATH": "/bundle", "OPENAI_API_KEY": "sk-leak",
		"ICEBATH_EPHEMERAL_SYSTEM_PROMPT": "P"}
	create := func(request, title string, values map[string]string) (*sessionsv1.Session, error) {
		sent := &sessionsv1.CreateRequest{Directory: folder, Title: title, RequestId: request}
		if values != nil {
			sent.ClientEnv = &sessionsv1.ClientEnv{Values: values}
		}
		made, err := srv.Create(ctx, sent)
		return made.GetSession(), err
	}
	principal := srv.principal()
	id := authority.LocalID("default", principal, "req-1")

	made, err := create("req-1", "Topic", env)
	if err != nil {
		t.Fatal(err)
	}
	if made.GetId() != id || made.GetProfile() != "default" || made.GetTitle() != "Topic" || made.GetDirectory() != folder {
		t.Fatalf("Create returned %v, want %s titled Topic in %s", made, id, folder)
	}
	policy := createPolicy(t, store, id)
	asked, err := jsonx.DecodeLoose([]byte(jsonx.Text(policy["request_json"])))
	if want := map[string]any{"directory": folder, "profile": "default", "source": "local", "title": "Topic"}; err != nil ||
		!jsonx.Equal(asked, want) {
		t.Fatalf("policy request_json = (%v, %v), want %v without request_id and client_env", policy["request_json"], err, want)
	}
	kept := `{"GEM_HOME": "/gems", "ICEBATH_EPHEMERAL_SYSTEM_PROMPT": "P", "PATH": "/client/bin"}`
	if got := jsonx.Text(policy["client_env_json"]); got != kept {
		t.Fatalf("policy client_env_json = %s, want %s", got, kept)
	}
	rules, err := tools.FreezeClient(env, true, []string{"GEM_HOME"})
	if err != nil {
		t.Fatal(err)
	}
	var frozen createdRules
	if err := json.Unmarshal([]byte(jsonx.Text(policy["client_env_rules_json"])), &frozen); err != nil || !slices.Equal(frozen.Behaviour,
		rules.Behaviour) || !slices.Equal(frozen.Names, rules.Names) || !slices.Equal(frozen.Prefixes, rules.Prefixes) ||
		!slices.Equal(frozen.Secret, rules.Secret) || !slices.Contains(frozen.Names, "GEM_HOME") {
		t.Fatalf("policy client_env_rules_json = (%v, %v), want local client rules including GEM_HOME", policy["client_env_rules_json"],
			err)
	}
	var stored struct {
		Client *tools.Client `json:"_client"`
	}
	if err := json.Unmarshal([]byte(made.GetModelConfig()), &stored); err != nil || stored.Client == nil || !stored.Client.Local ||
		!maps.Equal(stored.Client.Env, rules.Env) || !slices.Equal(stored.Client.Names, rules.Names) {
		t.Fatalf("session ModelConfig = (%s, %v), want local client env under %s", made.GetModelConfig(), err,
			sessions.ClientKey)
	}

	again, err := create("req-1", "Topic", env)
	if err != nil || again.GetId() != id {
		t.Fatalf("replayed Create returned (%v, %v), want %s", again, err, id)
	}
	if !jsonx.Equal(createPolicy(t, store, id), policy) {
		t.Fatal("replayed Create modified frozen policy")
	}
	if err := settings.Set(terminalconfig.ClientEnvPassthrough, []string{"BUNDLE_PATH"}); err != nil {
		t.Fatal(err)
	}
	if again, err := create("req-1", "Topic", env); err != nil || again.GetId() != id {
		t.Fatalf("replayed Create after passthrough update returned (%v, %v), want %s", again, err, id)
	}
	dropped := maps.Clone(env)
	dropped["NODE_AUTH_TOKEN"], dropped["UNLISTED"] = "t", "x"
	if again, err := create("req-1", "Topic", dropped); err != nil || again.GetId() != id {
		t.Fatalf("replayed Create with ignored client_env keys returned (%v, %v), want %s", again, err, id)
	}
	if !jsonx.Equal(createPolicy(t, store, id), policy) {
		t.Fatal("replayed Creates modified frozen policy")
	}
	for what, values := range map[string]map[string]string{
		"added allowed variable":     {"PATH": "/client/bin", "GEM_HOME": "/gems", "ICEBATH_EPHEMERAL_SYSTEM_PROMPT": "P", "VIRTUAL_ENV": "/venv"},
		"changed variable value":     {"PATH": "/client/bin", "GEM_HOME": "/other", "ICEBATH_EPHEMERAL_SYSTEM_PROMPT": "P"},
		"removed allowed variable":   {"PATH": "/client/bin", "ICEBATH_EPHEMERAL_SYSTEM_PROMPT": "P"},
		"omitted client environment": nil,
	} {
		_, err := create("req-1", "Topic", values)
		refusal := createRefused(t, err, fault.ReasonInvalidParams, "request_id", "Create retry with "+what)
		if refusal.Detail != "resumed request_id must match the original frozen request" {
			t.Fatalf("Create retry with %s failed with %q", what, refusal.Detail)
		}
	}
	_, err = create("req-1", "Another title", env)
	if refusal := createRefused(t, err, fault.ReasonInvalidParams, "request_id", "Create retry with changed title"); refusal.Detail !=
		"resumed request_id must match the original frozen request" {
		t.Fatalf("Create retry with changed title failed with %q", refusal.Detail)
	}
	if got, err := store.Get(ctx, id); err != nil || got.GetTitle() != "Topic" {
		t.Fatalf("refused retries left session (%v, %v), want title Topic", got, err)
	}

	fresh, err := create("req-2", "", env)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := jsonx.Text(createPolicy(t, store, fresh.GetId())["client_env_json"]),
		`{"BUNDLE_PATH": "/bundle", "ICEBATH_EPHEMERAL_SYSTEM_PROMPT": "P", "PATH": "/client/bin"}`; got != want {
		t.Fatalf("new Create client_env_json = %s, want %s under updated passthrough rules", got, want)
	}

	bare, err := create("req-3", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if policy := createPolicy(t, store, bare.GetId()); policy["client_env_json"] != nil || policy["client_env_rules_json"] != nil {
		t.Fatalf("Create without client_env froze (%v, %v), want (nil, nil)", policy["client_env_json"], policy["client_env_rules_json"])
	}
	if again, err := create("req-3", "", nil); err != nil || again.GetId() != bare.GetId() {
		t.Fatalf("replayed Create without client_env returned (%v, %v), want %s", again, err, bare.GetId())
	}
	_, err = create("req-3", "", map[string]string{})
	createRefused(t, err, fault.ReasonInvalidParams, "request_id", "Create retry replacing nil client_env with empty map")

	many := map[string]string{}
	for i := range 257 {
		many["VARIABLE_"+strconv.Itoa(i)] = "x"
	}
	_, err = create("req-big", "", many)
	if refusal := createRefused(t, err, fault.ReasonInvalidParams, "client_env", "Create with 257 variables"); refusal.Detail != tools.ErrClient.Error() {
		t.Fatalf("Create with 257 variables failed with %q, want %q", refusal.Detail, tools.ErrClient.Error())
	}
	if _, err := store.Get(ctx, authority.LocalID("default", principal, "req-big")); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("refused Create left session behind: %v", err)
	}
}

// TestMarkWithATitleIsOneReceipt verifies that Mark with a title updates title and session flags atomically under one revision, replays
// idempotently, and rejects a conflicting request reusing the same request ID.
func TestMarkWithATitleIsOneReceipt(t *testing.T) {
	srv, _, store := sqliteService(t)
	ctx := t.Context()
	made, err := srv.Create(ctx, &sessionsv1.CreateRequest{Directory: t.TempDir(), Title: "Before"})
	if err != nil {
		t.Fatal(err)
	}
	id, before := made.GetSession().GetId(), made.GetSession().GetRuntimeRevision()
	mark := &sessionsv1.MarkRequest{Id: id, Title: new("After"), Pinned: new(true), RequestId: "mark-1", ExpectedRevision: new(before)}
	marked, err := srv.Mark(ctx, mark)
	if err != nil {
		t.Fatal(err)
	}
	if got := marked.GetSession(); got.GetTitle() != "After" || !got.GetPinned() || got.GetRuntimeRevision() != before+1 {
		t.Fatalf("Mark with title gave title %q, pinned %v, revision %d (from %d)", got.GetTitle(), got.GetPinned(),
			got.GetRuntimeRevision(), before)
	}
	again, err := srv.Mark(ctx, mark)
	if err != nil || again.GetSession().GetRuntimeRevision() != before+1 {
		t.Fatalf("replayed Mark gave (%v, %v), want revision %d", again, err, before+1)
	}
	alone := &sessionsv1.MarkRequest{Id: id, Pinned: new(true), RequestId: "mark-1", ExpectedRevision: new(before + 1)}
	if _, err := srv.Mark(ctx, alone); err == nil {
		t.Fatal("expected Mark without title reusing request_id to fail")
	} else {
		createRefused(t, err, fault.ReasonAdmissionConflict, "receipt", "Mark without title reusing request_id")
	}
	if kept, err := store.Get(ctx, id); err != nil || kept.GetTitle() != "After" || kept.GetRuntimeRevision() != before+1 {
		t.Fatalf("stored session = (%v, %v), want title After at revision %d", kept, err, before+1)
	}
}

// TestListingsMarkTheSessionsATurnRunsIn verifies that List, Get, Resolve, and Mark set TurnRunning only while the session has an
// active turn lease.
func TestListingsMarkTheSessionsATurnRunsIn(t *testing.T) {
	srv, _, store := sqliteService(t)
	ctx := t.Context()
	folder := t.TempDir()
	made := func(title string) string {
		t.Helper()
		created, err := srv.Create(ctx, &sessionsv1.CreateRequest{Directory: folder, Title: title})
		if err != nil {
			t.Fatal(err)
		}
		return created.GetSession().GetId()
	}
	busy, idle := made("Busy"), made("Idle")
	holder := authority.LeaseHolder(srv.sessions.Key(), "t1")
	if took, err := authority.AcquireTurnLease(ctx, store.Coordination(), busy, holder, authority.DefaultLeaseWait()); err != nil || !took {
		t.Fatalf("AcquireTurnLease(%s) = (%v, %v)", busy, took, err)
	}
	answered := func(when string, want bool) {
		t.Helper()
		listed, err := srv.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{IncludeEmpty: true}})
		if err != nil {
			t.Fatal(err)
		}
		marks := map[string]bool{}
		for _, session := range listed.GetSessions() {
			marks[session.GetId()] = session.GetTurnRunning()
		}
		if running, ok := marks[busy]; !ok || running != want || marks[idle] {
			t.Fatalf("%s: List TurnRunning = %v, want %s=%v and %s=false", when, marks, busy, want, idle)
		}
		got, err := srv.Get(ctx, &sessionsv1.GetRequest{Id: busy})
		if err != nil || got.GetSession().GetTurnRunning() != want {
			t.Fatalf("%s: Get(%s) returned (%v, %v), want TurnRunning=%v", when, busy, got.GetSession(), err, want)
		}
		resolved, err := srv.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: busy})
		if err != nil || resolved.GetSession().GetTurnRunning() != want {
			t.Fatalf("%s: Resolve(%s) returned (%v, %v), want TurnRunning=%v", when, busy, resolved.GetSession(), err, want)
		}
		marked, err := srv.Mark(ctx, &sessionsv1.MarkRequest{Id: busy, Pinned: new(want)})
		if err != nil || marked.GetSession().GetTurnRunning() != want || marked.GetSession().GetPinned() != want {
			t.Fatalf("%s: Mark(%s) returned (%v, %v), want Pinned=%v and TurnRunning=%v", when, busy, marked.GetSession(), err, want, want)
		}
		if other, err := srv.Get(ctx, &sessionsv1.GetRequest{Id: idle}); err != nil || other.GetSession().GetTurnRunning() {
			t.Fatalf("%s: Get(%s) returned (%v, %v), want TurnRunning=false", when, idle, other.GetSession(), err)
		}
	}
	answered("while lease active", true)
	if err := store.Coordination().ReleaseTurnLease(ctx, busy, holder); err != nil {
		t.Fatal(err)
	}
	answered("after lease released", false)
}

// TestDeleteMarksGuardContextAsEndingWhileRenameAndMarkDoNot verifies that SessionService.Delete marks the guard context with
// sessions.WithEnd while Rename and Mark leave sessions.Ending false, and that a guard refusal prevents deletion.
func TestDeleteMarksGuardContextAsEndingWhileRenameAndMarkDoNot(t *testing.T) {
	srv, _, store := sqliteService(t)
	ctx := t.Context()
	made, err := srv.Create(ctx, &sessionsv1.CreateRequest{Directory: t.TempDir(), Title: "Shared"})
	if err != nil {
		t.Fatal(err)
	}
	id := made.GetSession().GetId()
	var seen []bool
	srv.sessions.Guarding(func(ctx context.Context, session string) error {
		if session != id {
			return nil
		}
		ending := sessions.Ending(ctx)
		seen = append(seen, ending)
		if ending {
			return connect.NewError(connect.CodeFailedPrecondition, "held elsewhere")
		}
		return nil
	})
	if _, err := srv.Rename(ctx, &sessionsv1.RenameRequest{Id: id, Title: "Renamed"}); err != nil {
		t.Fatalf("Rename returned %v, want nil", err)
	}
	if _, err := srv.Mark(ctx, &sessionsv1.MarkRequest{Id: id, Pinned: new(true)}); err != nil {
		t.Fatalf("Mark returned %v, want nil", err)
	}
	if _, err := srv.Delete(ctx, &sessionsv1.DeleteRequest{Id: id}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("Delete returned %v, want FailedPrecondition", err)
	}
	if !slices.Equal(seen, []bool{false, false, true}) {
		t.Fatalf("guard Ending flags = %v, want [false false true]", seen)
	}
	if kept, err := store.Get(ctx, id); err != nil || kept.GetTitle() != "Renamed" || !kept.GetPinned() {
		t.Fatalf("session after refused Delete = (%v, %v), want Renamed and Pinned", kept, err)
	}
}

func TestReceiptedRenameReplaysWithoutExpectedRevision(t *testing.T) {
	srv, _, store := sqliteService(t)
	ctx := t.Context()
	made, err := srv.Create(ctx, &sessionsv1.CreateRequest{Directory: t.TempDir(), Title: "Start"})
	if err != nil {
		t.Fatal(err)
	}
	id, before := made.GetSession().GetId(), made.GetSession().GetRuntimeRevision()

	first, err := srv.Rename(ctx, &sessionsv1.RenameRequest{Id: id, Title: "One", RequestId: "R"})
	if err != nil || first.GetTitle() != "One" {
		t.Fatalf("first Rename = (%v, %v), want title One", first, err)
	}
	after, err := store.Get(ctx, id)
	if err != nil || after.GetRuntimeRevision() != before+1 {
		t.Fatalf("after first Rename = (%v, %v), want revision %d", after, err, before+1)
	}

	// Retry omitting expected_revision replays instead of failing as a conflicting request ID.
	again, err := srv.Rename(ctx, &sessionsv1.RenameRequest{Id: id, Title: "One", RequestId: "R"})
	if err != nil || again.GetTitle() != "One" {
		t.Fatalf("retried Rename without expected_revision = (%v, %v), want replayed title One", again, err)
	}
	if kept, err := store.Get(ctx, id); err != nil || kept.GetRuntimeRevision() != before+1 {
		t.Fatalf("revision after replay = (%v, %v), want %d", kept, err, before+1)
	}

	// Reusing the same request ID for another title is still refused as a different mutation.
	if _, err := srv.Rename(ctx, &sessionsv1.RenameRequest{Id: id, Title: "Two", RequestId: "R"}); err == nil {
		t.Fatal("expected Rename with different title under same request ID to fail")
	} else {
		createRefused(t, err, fault.ReasonAdmissionConflict, "receipt", "Rename with another title reusing request_id")
	}

	// A retry that explicitly names the original revision also replays.
	explicit, err := srv.Rename(ctx, &sessionsv1.RenameRequest{Id: id, Title: "One", RequestId: "R", ExpectedRevision: new(before)})
	if err != nil || explicit.GetTitle() != "One" {
		t.Fatalf("retried Rename with original expected_revision = (%v, %v), want replayed title One", explicit, err)
	}
	if kept, err := store.Get(ctx, id); err != nil || kept.GetTitle() != "One" || kept.GetRuntimeRevision() != before+1 {
		t.Fatalf("session after explicit replay = (%v, %v), want title One at revision %d", kept, err, before+1)
	}
}

func TestReceiptedGenerationMutationReplaysWithoutExpectedGeneration(t *testing.T) {
	srv, _, store := sqliteService(t)
	ctx := t.Context()
	made, err := store.Create(ctx,
		&sessionsv1.Session{Profile: "default", Source: "tui", Directory: t.TempDir(), Title: "Rewindable"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "first prompt"},
	)
	if err != nil {
		t.Fatal(err)
	}
	id := made.GetId()
	msgs, err := store.Messages(ctx, id, sessions.Model)
	if err != nil || len(msgs) == 0 {
		t.Fatalf("Messages = (%v, %v), want stored user message", msgs, err)
	}
	target := msgs[0].GetId()
	before, err := store.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	first, err := srv.writer().mutate(ctx, store, before, "rewind-req", nil, nil, authority.Rewind{Target: target})
	if err != nil || first.Replayed {
		t.Fatalf("first Rewind = (%+v, %v), want fresh commit", first, err)
	}
	after, err := store.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if after.GetRuntimeGeneration() != before.GetRuntimeGeneration()+1 || after.GetRuntimeRevision() != before.GetRuntimeRevision()+1 {
		t.Fatalf("after Rewind counters = (rev %d, gen %d), want (%d, %d)",
			after.GetRuntimeRevision(), after.GetRuntimeGeneration(),
			before.GetRuntimeRevision()+1, before.GetRuntimeGeneration()+1)
	}

	// Retry against the updated session without expected_revision or expected_generation replays from receipt.
	again, err := srv.writer().mutate(ctx, store, after, "rewind-req", nil, nil, authority.Rewind{Target: target})
	if err != nil || !again.Replayed {
		t.Fatalf("retried Rewind without fences = (%+v, %v), want replayed", again, err)
	}
	final, err := store.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if final.GetRuntimeGeneration() != after.GetRuntimeGeneration() || final.GetRuntimeRevision() != after.GetRuntimeRevision() {
		t.Fatalf("counters changed on replay: got (%d, %d), want (%d, %d)",
			final.GetRuntimeRevision(), final.GetRuntimeGeneration(),
			after.GetRuntimeRevision(), after.GetRuntimeGeneration())
	}
}
