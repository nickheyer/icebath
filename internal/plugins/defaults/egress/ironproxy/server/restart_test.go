package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	ironconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/config"
	ironterminal "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/terminal"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	egressv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/egress/v1"
)

// keyProxy returns the EgressService for a fresh settings folder with its default profile in use, and the key proxy wired as the plugin
// wires it.
func keyProxy(t *testing.T) (*service, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := terminal.New(cfg, hooks.New(cfg))
	programs := packages.New(cfg)
	sources := secrets.New(cfg)
	ironconfig.Register(cfg)
	egress := ironterminal.Register(&host.Registry, &profile.Registry{}, cfg, &programs.Registry, &sources.Registry)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})
	return &service{config: cfg, egress: egress, secrets: &sources.Registry}, cfg.In("default")
}

// TestRestartingAProxyThatDoesNotRunAnswersTheStartRefusal verifies that a restart with Hide off stops nothing and carries the start
// checks' refusal, the same one Start answers, instead of starting a proxy the profile turned off.
func TestRestartingAProxyThatDoesNotRunAnswersTheStartRefusal(t *testing.T) {
	s, cfg := keyProxy(t)
	restarted, err := s.restart(context.Background(), cfg)
	if err != nil {
		t.Fatalf("restart() error = %v, want the refusal in the answer", err)
	}
	started := restarted.GetStarted()
	if restarted.GetStopped() || started.GetRefusal() != "Hide is off. Run /egress on first." || started.GetPid() != 0 {
		t.Fatalf("restart() = %v, want nothing stopped and the Hide refusal", restarted)
	}
	direct, err := s.start(context.Background(), cfg)
	if err != nil || direct.GetRefusal() != started.GetRefusal() {
		t.Fatalf("start() = %v, %v, want the same refusal as restart", direct, err)
	}
}

// TestRestartingForgetsAProxyThatIsGone verifies that restarting a proxy that left a process file behind and no longer runs reports that
// it stopped nothing, removes the stale file and answers the start checks.
func TestRestartingForgetsAProxyThatIsGone(t *testing.T) {
	s, cfg := keyProxy(t)
	dir := s.egress.Dir(cfg)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// A process ID no process can have on any system icebath runs on.
	stale := filepath.Join(dir, "iron-proxy.pid")
	if err := os.WriteFile(stale, []byte("2147483646"), 0o600); err != nil {
		t.Fatal(err)
	}
	restarted, err := s.restart(context.Background(), cfg)
	if err != nil || restarted.GetStopped() || restarted.GetStarted().GetRefusal() == "" {
		t.Fatalf("restart() = %v, %v, want nothing stopped and the start refusal", restarted, err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("the stale process file is still there: %v", err)
	}
}

// TestRotationAndUncoveredProvidersAreExplained verifies the two explanations a client shows from Status and that setup streams: why
// rotation breaks running sandboxes, and why the named providers keep their real keys in the sandbox.
func TestRotationAndUncoveredProvidersAreExplained(t *testing.T) {
	if got := UncoveredNote(nil); got != "" {
		t.Errorf("UncoveredNote(nil) = %q, want empty", got)
	}
	got := UncoveredNote([]string{"VAR_A", "VAR_B"})
	if !strings.HasPrefix(got, "These providers sign requests or make short-lived tokens") || !strings.HasSuffix(got, "VAR_A and VAR_B.") {
		t.Errorf("UncoveredNote() = %q, want the reason and both names", got)
	}
	if !strings.Contains(RotateWarning, "running Docker sandboxes are refused") {
		t.Errorf("RotateWarning = %q, want it to say running sandboxes are refused", RotateWarning)
	}
	s, cfg := keyProxy(t)
	if status := s.status(context.Background(), cfg); status.GetRotateWarning() != "" || len(status.GetMappings()) != 0 {
		t.Errorf("status() without tokens = %v, want an empty rotation warning", status)
	}
}

// TestStartRequestCannotSkipTheStartChecks verifies that StartRequest carries nothing but the profile, so no client can skip the start
// checks that refuse a proxy with Hide off.
func TestStartRequestCannotSkipTheStartChecks(t *testing.T) {
	fields := (&egressv1.StartRequest{}).ProtoReflect().Descriptor().Fields()
	if fields.Len() != 1 || fields.Get(0).Name() != "profile" {
		t.Fatalf("StartRequest fields = %v, want only profile", fields)
	}
}
