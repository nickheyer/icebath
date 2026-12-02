package server

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	webhooksconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
)

// The listener takes the address its variable names, while every address a person is told of it, of the listener and of each webhook,
// is the one the settings write, ${NAME} and all
func TestTheListenerIsToldAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	webhooksconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	at := taken.Addr().String()
	t.Setenv("ICEBATH_TEST_HOOKS", at)
	t.Setenv("ICEBATH_TEST_PUBLIC", "https://never-shown.example.com")
	if err := cfg.Set(webhooksconfig.Address, "${ICEBATH_TEST_HOOKS}"); err != nil {
		t.Fatal(err)
	}
	hooks := &Service{config: cfg, boxes: map[string]func(){}}
	if hooks.wanted() != at {
		t.Fatalf("the listener takes %s", hooks.wanted())
	}
	// Each webhook's address starts with this computer's as it is written
	record := service{hooks: hooks}.record(context.Background(), cfg, &Hook{Name: "gh"})
	if record.GetUrl() != "http://${ICEBATH_TEST_HOOKS}/p/default/webhooks/gh" {
		t.Fatalf("the webhook's address is %s", record.GetUrl())
	}
	// The address it can't take is said as it is written, in the log and to every icebath that reads how the listener stands
	hooks.listen()
	listening, _, address, written, problem := hooks.standing()
	if listening || address != at || written != "${ICEBATH_TEST_HOOKS}" {
		t.Fatalf("the listener stands as %v at %s, written %s", listening, address, written)
	}
	if !strings.Contains(problem, "${ICEBATH_TEST_HOOKS}") || strings.Contains(problem, at) || !strings.Contains(problem, "in use") {
		t.Fatalf("the listener says %q", problem)
	}
	// A public address is the start of each webhook's as it is written, never the value of the variable it names
	if err := cfg.Set(webhooksconfig.Public, "${ICEBATH_TEST_PUBLIC}/"); err != nil {
		t.Fatal(err)
	}
	if base := hooks.base(); base != "${ICEBATH_TEST_PUBLIC}" {
		t.Fatalf("the webhooks start with %s", base)
	}
	record = service{hooks: hooks}.record(context.Background(), cfg, &Hook{Name: "gh"})
	if record.GetUrl() != "${ICEBATH_TEST_PUBLIC}/p/default/webhooks/gh" || strings.Contains(record.GetUrl(), "never-shown") {
		t.Fatalf("the webhook's address is %s", record.GetUrl())
	}
}
