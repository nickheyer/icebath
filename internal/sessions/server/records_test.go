package server

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// chained is a store of the sessions a test gives it, whose compression chains end at the tips it gives, and whose read of a tip fails
// with broken when that is set. Resolve answers a session of the profile by its id, and a session the tips leave out is its own tip
type chained struct {
	sessions.Store
	held   map[string]*sessionsv1.Session
	tips   map[string]string
	broken error
	// asked counts the reads of a tip
	asked int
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

// chainedCoordination is the coordination of the chained store, in whose conversations no turn holds a lease
type chainedCoordination struct{ authority.Coordination }

func (chainedCoordination) ActiveTurnLeases(context.Context, string) []string { return nil }

// chainedService is the sessions service over the store as the storage that the settings select, in the profile default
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

// A resolve that asks for the tip answers the tip of the compression chain of the session the ref names, the session a resume picks up,
// one that does not answers the session itself without reading the chain, and a chain that can't be read fails the resolve (upstream
// tests/hermes_cli/test_terminal_breadcrumbs.py test_resolve_projects_through_compression_chain)
func TestResolveProjectsThroughTheCompressionChain(t *testing.T) {
	store := &chained{held: map[string]*sessionsv1.Session{"seg-1": {Id: "seg-1", Profile: "default"},
		"seg-2": {Id: "seg-2", Profile: "default", Title: "the tip"}}, tips: map[string]string{"seg-1": "seg-2"}}
	srv := chainedService(t, store)
	ctx := t.Context()
	tipped, err := srv.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: "seg-1", Tip: true})
	if err != nil || tipped.GetSession().GetId() != "seg-2" || tipped.GetSession().GetTitle() != "the tip" {
		t.Fatalf("the resolve of seg-1 through its chain answered %v, %v, want the tip seg-2", tipped.GetSession(), err)
	}
	store.asked = 0
	plain, err := srv.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: "seg-1"})
	if err != nil || plain.GetSession().GetId() != "seg-1" || store.asked != 0 {
		t.Fatalf("the resolve of seg-1 without its tip answered %v, %v after %d reads of the tip, want seg-1 and no read", plain.GetSession(),
			err, store.asked)
	}
	ended, err := srv.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: "seg-2", Tip: true})
	if err != nil || ended.GetSession().GetId() != "seg-2" {
		t.Fatalf("the resolve of the tip itself answered %v, %v, want seg-2", ended.GetSession(), err)
	}
	store.broken = errors.New("the chain does not read")
	failed, err := srv.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: "seg-1", Tip: true})
	if !errors.Is(err, store.broken) || connect.CodeOf(err) != connect.CodeFailedPrecondition || failed != nil {
		t.Fatalf("the resolve over a chain that does not read answered %v, %v, want its failure as a failed precondition", failed, err)
	}
	if again, err := srv.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: "seg-1"}); err != nil || again.GetSession().GetId() != "seg-1" {
		t.Fatalf("the resolve without its tip over a chain that does not read answered %v, %v, want seg-1", again.GetSession(), err)
	}
}

// sqliteService is the sessions service of this process over a SQLite store in a temporary folder, the storage the settings select, in
// the profile default, with the settings of the sandbox registered so the profile can list client variables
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

// createRefused fails the test unless err is the refusal of the reason for the field, and returns it
func createRefused(t *testing.T, err error, reason, field, what string) *fault.Refusal {
	t.Helper()
	refusal, ok := fault.Refused(err)
	if !ok || refusal.Reason != reason || refusal.Field != field {
		t.Fatalf("%s answered %v, want %s for %s", what, err, reason, field)
	}
	return refusal
}

// createPolicy returns the frozen policy that the receipt of the session keeps
func createPolicy(t *testing.T, store sessions.Store, id string) map[string]any {
	t.Helper()
	receipt, err := store.Bindings().Receipt(t.Context(), id)
	if err != nil {
		t.Fatalf("the receipt of %s: %v", id, err)
	}
	return receipt.Policy
}

// createdRules is the part of a client that its frozen rules keep, as the policy and the model settings of a session store it
type createdRules struct {
	Behaviour []string `json:"behaviour"`
	Names     []string `json:"names"`
	Prefixes  []string `json:"prefixes"`
	Secret    []string `json:"secret"`
}

// A create with a request id and the environment of a client on this machine reserves a receipted conversation: its id derives from
// the request id, its row holds the folder, the title and the client's shell under the client key of its model settings, and its
// frozen policy holds the create request without its request id and environment, the environment the rules kept with credentials and
// unlisted names left out, and those rules, the profile's client variables among them. The same create sent again answers the same
// session and leaves the policy as it was, also once the profile lists other client variables, because a retry is judged by the rules
// committed with its session: a name those rules drop is ignored, and a name they keep added or left out, a kept value changed or no
// environment at all is another request, refused for request_id, as another title is. A fresh create takes the rules of now. A create without an environment is another
// request than the same create with an empty one, and an environment of more variables than a session keeps is refused for client_env
// before anything is written (upstream tests/gateway/test_session_client_env.py test_client_env_is_filtered_validated_and_never_echoed,
// test_exact_retry_of_a_session_created_before_client_env, test_exact_retry_is_judged_by_the_committed_map_not_the_current_allowlist,
// test_exact_retry_compares_the_complete_map_under_its_committed_rules; gateway/session_local.py:373-375)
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
	principal := authority.PrincipalLocal.With(srv.sessions.Key())
	id := authority.LocalID("default", principal, "req-1")

	made, err := create("req-1", "Topic", env)
	if err != nil {
		t.Fatal(err)
	}
	if made.GetId() != id || made.GetProfile() != "default" || made.GetTitle() != "Topic" || made.GetDirectory() != folder {
		t.Fatalf("the create answered %v, want %s titled Topic in %s", made, id, folder)
	}
	policy := createPolicy(t, store, id)
	asked, err := jsonx.DecodeLoose([]byte(jsonx.Text(policy["request_json"])))
	if want := map[string]any{"directory": folder, "profile": "default", "source": "tui", "title": "Topic"}; err != nil ||
		!jsonx.Equal(asked, want) {
		t.Fatalf("the policy keeps the request %v, %v, want %v without the request id and the environment", policy["request_json"], err, want)
	}
	kept := `{"GEM_HOME": "/gems", "ICEBATH_EPHEMERAL_SYSTEM_PROMPT": "P", "PATH": "/client/bin"}`
	if got := jsonx.Text(policy["client_env_json"]); got != kept {
		t.Fatalf("the policy keeps the environment %s, want %s", got, kept)
	}
	rules, err := tools.FreezeClient(env, true, []string{"GEM_HOME"})
	if err != nil {
		t.Fatal(err)
	}
	var frozen createdRules
	if err := json.Unmarshal([]byte(jsonx.Text(policy["client_env_rules_json"])), &frozen); err != nil || !slices.Equal(frozen.Behaviour,
		rules.Behaviour) || !slices.Equal(frozen.Names, rules.Names) || !slices.Equal(frozen.Prefixes, rules.Prefixes) ||
		!slices.Equal(frozen.Secret, rules.Secret) || !slices.Contains(frozen.Names, "GEM_HOME") {
		t.Fatalf("the policy keeps the rules %v, %v, want those of a client on this machine with GEM_HOME listed", policy["client_env_rules_json"],
			err)
	}
	var stored struct {
		Client *tools.Client `json:"_client"`
	}
	if err := json.Unmarshal([]byte(made.GetModelConfig()), &stored); err != nil || stored.Client == nil || !stored.Client.Local ||
		!maps.Equal(stored.Client.Env, rules.Env) || !slices.Equal(stored.Client.Names, rules.Names) {
		t.Fatalf("the session holds the model settings %s, %v, want the shell of its client under %s", made.GetModelConfig(), err,
			sessions.ClientKey)
	}

	again, err := create("req-1", "Topic", env)
	if err != nil || again.GetId() != id {
		t.Fatalf("the same create sent again answered %v, %v, want %s", again, err, id)
	}
	if !jsonx.Equal(createPolicy(t, store, id), policy) {
		t.Fatal("the same create sent again changed the frozen policy")
	}
	if err := settings.Set(terminalconfig.ClientEnvPassthrough, []string{"BUNDLE_PATH"}); err != nil {
		t.Fatal(err)
	}
	if again, err := create("req-1", "Topic", env); err != nil || again.GetId() != id {
		t.Fatalf("the same create after the profile listed other client variables answered %v, %v, want %s", again, err, id)
	}
	dropped := maps.Clone(env)
	dropped["NODE_AUTH_TOKEN"], dropped["UNLISTED"] = "t", "x"
	if again, err := create("req-1", "Topic", dropped); err != nil || again.GetId() != id {
		t.Fatalf("the same create with names its committed rules drop answered %v, %v, want %s", again, err, id)
	}
	if !jsonx.Equal(createPolicy(t, store, id), policy) {
		t.Fatal("the retries changed the frozen policy")
	}
	for what, values := range map[string]map[string]string{
		"a kept name added":     {"PATH": "/client/bin", "GEM_HOME": "/gems", "ICEBATH_EPHEMERAL_SYSTEM_PROMPT": "P", "VIRTUAL_ENV": "/venv"},
		"a kept value changed":  {"PATH": "/client/bin", "GEM_HOME": "/other", "ICEBATH_EPHEMERAL_SYSTEM_PROMPT": "P"},
		"a kept name left out":  {"PATH": "/client/bin", "ICEBATH_EPHEMERAL_SYSTEM_PROMPT": "P"},
		"no client environment": nil,
	} {
		_, err := create("req-1", "Topic", values)
		refusal := createRefused(t, err, fault.ReasonInvalidParams, "request_id", "the same create with "+what)
		if refusal.Detail != "a resumed request id must carry the same frozen request" {
			t.Fatalf("the same create with %s was refused with %q", what, refusal.Detail)
		}
	}
	_, err = create("req-1", "Another title", env)
	if refusal := createRefused(t, err, fault.ReasonInvalidParams, "request_id", "another create under the same request id"); refusal.Detail !=
		"a resumed request id must carry the same frozen request" {
		t.Fatalf("another create under the same request id was refused with %q", refusal.Detail)
	}
	if got, err := store.Get(ctx, id); err != nil || got.GetTitle() != "Topic" {
		t.Fatalf("the refused creates left the session %v, %v, want it titled Topic", got, err)
	}

	fresh, err := create("req-2", "", env)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := jsonx.Text(createPolicy(t, store, fresh.GetId())["client_env_json"]),
		`{"BUNDLE_PATH": "/bundle", "ICEBATH_EPHEMERAL_SYSTEM_PROMPT": "P", "PATH": "/client/bin"}`; got != want {
		t.Fatalf("a fresh create keeps the environment %s, want %s under the rules of now", got, want)
	}

	bare, err := create("req-3", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if policy := createPolicy(t, store, bare.GetId()); policy["client_env_json"] != nil || policy["client_env_rules_json"] != nil {
		t.Fatalf("a create without an environment froze %v and %v, want neither", policy["client_env_json"], policy["client_env_rules_json"])
	}
	if again, err := create("req-3", "", nil); err != nil || again.GetId() != bare.GetId() {
		t.Fatalf("the same create without an environment answered %v, %v, want %s", again, err, bare.GetId())
	}
	_, err = create("req-3", "", map[string]string{})
	createRefused(t, err, fault.ReasonInvalidParams, "request_id", "the create without an environment sent again with an empty one")

	many := map[string]string{}
	for i := range 257 {
		many["VARIABLE_"+strconv.Itoa(i)] = "x"
	}
	_, err = create("req-big", "", many)
	if refusal := createRefused(t, err, fault.ReasonInvalidParams, "client_env", "a create with 257 variables"); refusal.Detail != tools.ErrClient.Error() {
		t.Fatalf("a create with 257 variables was refused with %q, want %q", refusal.Detail, tools.ErrClient.Error())
	}
	if _, err := store.Get(ctx, authority.LocalID("default", principal, "req-big")); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("the refused create left a session: %v", err)
	}
}

// A mark with a title commits the title and the marks as one receipted sidebar change: one revision moves, the same mark sent again
// answers from the receipt and moves none, and the request id sent with the marks alone is another change under a taken id, refused
// (upstream rename_session_endpoint: title and sidebar flags share one revision and receipt)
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
		t.Fatalf("the mark with a title gave title %q, pinned %v, revision %d from %d", got.GetTitle(), got.GetPinned(),
			got.GetRuntimeRevision(), before)
	}
	again, err := srv.Mark(ctx, mark)
	if err != nil || again.GetSession().GetRuntimeRevision() != before+1 {
		t.Fatalf("the same mark sent again gave %v, %v, want the receipt at revision %d", again, err, before+1)
	}
	alone := &sessionsv1.MarkRequest{Id: id, Pinned: new(true), RequestId: "mark-1", ExpectedRevision: new(before + 1)}
	if _, err := srv.Mark(ctx, alone); err == nil {
		t.Fatal("the marks alone under the request id of the mark with a title were committed as a change of their own")
	} else {
		createRefused(t, err, fault.ReasonAdmissionConflict, "receipt", "the marks alone under a taken request id")
	}
	if kept, err := store.Get(ctx, id); err != nil || kept.GetTitle() != "After" || kept.GetRuntimeRevision() != before+1 {
		t.Fatalf("the session stands as %v, %v", kept, err)
	}
}

// A session in whose conversation a turn of a live process holds the turn lease lists as running one, and the read, the resolve and the
// mark of it answer it so, while another session of the profile lists as running none. Once the turn lets its lease go, the same answers
// mark it running none either (upstream tui_gateway/project_tree_paging.py running_session_ids_for_home and _copy_session_row)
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
		t.Fatalf("the turn lease on %s answered %v, %v", busy, took, err)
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
			t.Fatalf("%s the list marks %v, want %s running %v and %s running none", when, marks, busy, want, idle)
		}
		got, err := srv.Get(ctx, &sessionsv1.GetRequest{Id: busy})
		if err != nil || got.GetSession().GetTurnRunning() != want {
			t.Fatalf("%s the read of %s answered %v, %v, want it running %v", when, busy, got.GetSession(), err, want)
		}
		resolved, err := srv.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: busy})
		if err != nil || resolved.GetSession().GetTurnRunning() != want {
			t.Fatalf("%s the resolve of %s answered %v, %v, want it running %v", when, busy, resolved.GetSession(), err, want)
		}
		marked, err := srv.Mark(ctx, &sessionsv1.MarkRequest{Id: busy, Pinned: new(want)})
		if err != nil || marked.GetSession().GetTurnRunning() != want || marked.GetSession().GetPinned() != want {
			t.Fatalf("%s the mark of %s answered %v, %v, want it pinned and running %v", when, busy, marked.GetSession(), err, want)
		}
		if other, err := srv.Get(ctx, &sessionsv1.GetRequest{Id: idle}); err != nil || other.GetSession().GetTurnRunning() {
			t.Fatalf("%s the read of %s answered %v, %v, want it running none", when, idle, other.GetSession(), err)
		}
	}
	answered("while the turn holds its lease", true)
	if err := store.Coordination().ReleaseTurnLease(ctx, busy, holder); err != nil {
		t.Fatal(err)
	}
	answered("after the turn let its lease go", false)
}
