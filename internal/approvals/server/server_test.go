package server

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	approvalsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/approvals/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// serving creates an approvals service, config, and config file path for tests.
func serving(t *testing.T, text string) (*service, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("ICEBATH_YOLO_MODE", "")
	cfg := config.New(dir)
	a := approvals.New(cfg, &auxiliary.Auxiliary{}, nil)
	a.Risky(func() []config.Option {
		return []config.Option{{Value: "network", Title: "Network", About: "Reaching the network"}}
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.ProfileDir("default"), "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text+"other:\n  kept: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	return &service{approvals: a, config: cfg, sessions: &sessions.Sessions{}}, cfg, path
}

func file(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

const allowlist = "approvals:\n  allowlist:\n    - npm run *\n    - make ${BUILD_TARGET}\n    - git status\n"

func TestListShowsTheAllowlistAsWritten(t *testing.T) {
	t.Setenv("BUILD_TARGET", "release-never-shown")
	s, _, _ := serving(t, allowlist)
	listed, err := s.List(context.Background(), &approvalsv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(listed.GetAllowed(), []string{"npm run *", "git status", "make ${BUILD_TARGET}"}) {
		t.Fatalf("allowed = %v", listed.GetAllowed())
	}
	for _, entry := range listed.GetEntries() {
		if strings.Contains(entry.String(), "release-never-shown") {
			t.Fatalf("entry leaked env var value: %v", entry)
		}
	}
}

func TestDisallowRefusesWhatIsNotAllowed(t *testing.T) {
	t.Setenv("BUILD_TARGET", "release")
	s, cfg, path := serving(t, allowlist)
	before := file(t, path)
	_, err := s.Disallow(context.Background(), &approvalsv1.DisallowRequest{Patterns: []string{"git log"}})
	if failure, ok := errors.AsType[*connect.Error](err); !ok || failure.Code() != connect.CodeFailedPrecondition ||
		failure.Message() != "git log is not in the allowlist." {
		t.Fatalf("Disallow missing pattern gave %v", err)
	}
	if file(t, path) != before {
		t.Fatalf("Disallow missing pattern modified config file:\n%s", file(t, path))
	}
	// Variable-backed entries match by their expanded values.
	if _, err := s.Disallow(context.Background(), &approvalsv1.DisallowRequest{Patterns: []string{"make release"}}); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "    - make ${BUILD_TARGET}\n", "", 1); got != want {
		t.Fatalf("config file after removal:\n%s\nwant:\n%s", got, want)
	}
	if got := cfg.Stored(approvalsconfig.Allowlist); !reflect.DeepEqual(got, []any{"npm run *", "git status"}) {
		t.Fatalf("allowlist = %v", got)
	}
}

func TestSuggestSaysTheStoreAsWritten(t *testing.T) {
	t.Setenv("APPROVALS_STORE", "vault-never-shown")
	s, _, _ := serving(t, "sessions:\n  store: ${APPROVALS_STORE}\n")
	_, err := s.Suggest(context.Background(), &approvalsv1.SuggestRequest{})
	failure, ok := errors.AsType[*connect.Error](err)
	if !ok || failure.Code() != connect.CodeNotFound || !strings.Contains(failure.Message(), "${APPROVALS_STORE}") ||
		strings.Contains(failure.Message(), "vault-never-shown") {
		t.Fatalf("missing store error = %v", err)
	}
}

type fakeSessionStore struct {
	sessions.Store
	records map[string]*sessionsv1.Session
	modes   map[string][]string
}

func (f *fakeSessionStore) Get(_ context.Context, id string) (*sessionsv1.Session, error) {
	if s, ok := f.records[id]; ok {
		return s, nil
	}
	return nil, sessions.ErrNotFound
}

func (f *fakeSessionStore) Update(_ context.Context, id string, change sessions.Change) error {
	if _, ok := f.records[id]; !ok {
		return sessions.ErrNotFound
	}
	if change.ApprovalMode != nil {
		f.modes[id] = append(f.modes[id], *change.ApprovalMode)
	}
	return nil
}

type fakeSessionRegistrant struct{ store sessions.Store }

func (r fakeSessionRegistrant) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{"sqlite": r.store}
}

func servingWithSessions(t *testing.T, managed, yolo string) (*service, *config.Config, *fakeSessionStore) {
	t.Helper()
	dir := t.TempDir()
	managedDir := filepath.Join(dir, "managed")
	if managed != "" {
		if err := os.MkdirAll(managedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(managedDir, "config.yaml"), []byte(managed), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(config.ManagedDirEnv, managedDir)
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("ICEBATH_YOLO_MODE", yolo)
	cfg := config.New(dir)
	store := &fakeSessionStore{
		records: map[string]*sessionsv1.Session{"s1": {Id: "s1", Profile: "default"}},
		modes:   map[string][]string{},
	}
	sess := sessions.New(cfg, nil)
	sess.Register(fakeSessionRegistrant{store: store})
	a := approvals.New(cfg, &auxiliary.Auxiliary{}, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	svc := &service{approvals: a, config: cfg, sessions: sess}
	a.OnMode(svc.keepMode)
	return svc, cfg, store
}

func TestKeepModePersistsChangesAndIgnoresMissingRecord(t *testing.T) {
	svc, cfg, store := servingWithSessions(t, "", "")
	var out bytes.Buffer
	was := log.Logger
	log.Logger = zerolog.New(&out).Level(zerolog.WarnLevel)
	t.Cleanup(func() { log.Logger = was })

	if _, err := svc.approvals.SetSessionMode(cfg, "s1", approvalsconfig.Manual); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.approvals.SetSessionMode(cfg, "s1", approvalsconfig.Smart); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.approvals.SetSessionMode(cfg, "s1", ""); err != nil {
		t.Fatal(err)
	}
	want := []string{approvalsconfig.Manual, approvalsconfig.Smart, ""}
	if !slices.Equal(store.modes["s1"], want) {
		t.Fatalf("persisted modes = %v, want %v", store.modes["s1"], want)
	}

	// Updating a session whose record does not exist yet must not log a warning.
	if _, err := svc.approvals.SetSessionMode(cfg, "missing", approvalsconfig.Manual); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("missing session record logged warning: %s", out.String())
	}
}

func TestSkipRefusesBelowAPinAndListReportsIt(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := servingWithSessions(t, "approvals:\n  mode: manual\n", "")

	for _, req := range []*approvalsv1.SkipRequest{
		{Session: "s1", Mode: approvalsconfig.Off},
		{Session: "s1", On: true},
	} {
		_, err := svc.Skip(ctx, req)
		failure, ok := errors.AsType[*connect.Error](err)
		if !ok || failure.Code() != connect.CodeFailedPrecondition {
			t.Fatalf("Skip(%+v) = %v, want CodeFailedPrecondition", req, err)
		}
	}

	_, err := svc.Skip(ctx, &approvalsv1.SkipRequest{Session: "s1", Mode: "nonsense"})
	if failure, ok := errors.AsType[*connect.Error](err); !ok || failure.Code() != connect.CodeInvalidArgument {
		t.Fatalf("Skip(nonsense) under pin = %v, want CodeInvalidArgument", err)
	}

	listed, err := svc.List(ctx, &approvalsv1.ListRequest{Session: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if listed.GetPinnedMode() != approvalsconfig.Manual || listed.GetSkipped() {
		t.Fatalf("List = (PinnedMode=%q, Skipped=%v), want (manual, false)", listed.GetPinnedMode(), listed.GetSkipped())
	}

	// Under ICEBATH_YOLO_MODE, an invalid mode still returns InvalidArgument while a valid prompt-enabling mode returns FailedPrecondition (T223).
	yoloSvc, _, _ := servingWithSessions(t, "", "1")
	_, err = yoloSvc.Skip(ctx, &approvalsv1.SkipRequest{Session: "s1", Mode: "nonsense"})
	if failure, ok := errors.AsType[*connect.Error](err); !ok || failure.Code() != connect.CodeInvalidArgument {
		t.Fatalf("Skip(nonsense) under launch yolo = %v, want CodeInvalidArgument", err)
	}
	_, err = yoloSvc.Skip(ctx, &approvalsv1.SkipRequest{Session: "s1", Mode: approvalsconfig.Manual})
	if failure, ok := errors.AsType[*connect.Error](err); !ok || failure.Code() != connect.CodeFailedPrecondition {
		t.Fatalf("Skip(manual) under launch yolo = %v, want CodeFailedPrecondition", err)
	}
	_, err = yoloSvc.Skip(ctx, &approvalsv1.SkipRequest{Session: "", Mode: approvalsconfig.Manual})
	if failure, ok := errors.AsType[*connect.Error](err); !ok || failure.Code() != connect.CodeFailedPrecondition ||
		failure.Message() != approvalsconfig.NoSessionMode {
		t.Fatalf("Skip(\"\", manual) = %v, want CodeFailedPrecondition with NoSessionMode", err)
	}
}
