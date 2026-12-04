package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	approvalsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/approvals/v1"
)

// The approvals service of a profile whose settings file holds the text, written once as icebath writes it so a write after it changes only
// what it writes. The service, the settings and the path of the file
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
		t.Fatalf("the allowlist is listed as %v", listed.GetAllowed())
	}
	for _, entry := range listed.GetEntries() {
		if strings.Contains(entry.String(), "release-never-shown") {
			t.Fatalf("an entry shows the value of a variable: %v", entry)
		}
	}
}

func TestDisallowRefusesWhatIsNotAllowed(t *testing.T) {
	t.Setenv("BUILD_TARGET", "release")
	s, cfg, path := serving(t, allowlist)
	before := file(t, path)
	_, err := s.Disallow(context.Background(), &approvalsv1.DisallowRequest{Patterns: []string{"git log"}})
	if failure, ok := errors.AsType[*connect.Error](err); !ok || failure.Code() != connect.CodeFailedPrecondition ||
		failure.Message() != "git log does not run without asking, so there is nothing to remove." {
		t.Fatalf("removing what is not allowed gave %v", err)
	}
	if file(t, path) != before {
		t.Fatalf("removing what is not allowed changed the file:\n%s", file(t, path))
	}
	// An entry that refers to a variable is taken out as it reads too
	if _, err := s.Disallow(context.Background(), &approvalsv1.DisallowRequest{Patterns: []string{"make release"}}); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "    - make ${BUILD_TARGET}\n", "", 1); got != want {
		t.Fatalf("removed, the file reads\n%s\nrather than\n%s", got, want)
	}
	if got := cfg.Stored(approvalsconfig.Allowlist); !reflect.DeepEqual(got, []any{"npm run *", "git status"}) {
		t.Fatalf("the allowlist holds %v", got)
	}
}

func TestSuggestSaysTheStoreAsWritten(t *testing.T) {
	t.Setenv("APPROVALS_STORE", "vault-never-shown")
	s, _, _ := serving(t, "sessions:\n  store: ${APPROVALS_STORE}\n")
	_, err := s.Suggest(context.Background(), &approvalsv1.SuggestRequest{})
	failure, ok := errors.AsType[*connect.Error](err)
	if !ok || failure.Code() != connect.CodeNotFound || !strings.Contains(failure.Message(), "${APPROVALS_STORE}") ||
		strings.Contains(failure.Message(), "vault-never-shown") {
		t.Fatalf("a store that is not there is said as %v", err)
	}
}
