package harness_test

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"

	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/harness"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

func isolateEnv(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	for name, folder := range map[string]string{
		"HOME":                "home",
		"USERPROFILE":         "home",
		"XDG_CONFIG_HOME":     "home/config",
		"XDG_CACHE_HOME":      "home/cache",
		"XDG_DATA_HOME":       "home/data",
		"XDG_STATE_HOME":      "home/state",
		"AppData":             "home/appdata",
		"LocalAppData":        "home/localappdata",
		"ICEBATH_HOME":        "icebath",
		"ICEBATH_MANAGED_DIR": "managed",
	} {
		t.Setenv(name, filepath.Join(root, filepath.FromSlash(folder)))
	}
	t.Setenv("ICEBATH_MANAGED_SYSTEM", "")
	t.Setenv("TERM", "dumb")
}

func TestHeadlessRunHelp(t *testing.T) {
	isolateEnv(t)
	if err := harness.Run(t.Context(), []string{"--help"}, nil); err != nil {
		t.Fatalf("harness.Run(--help, nil) failed: %v", err)
	}
}

type testFrontend struct {
	mu      sync.Mutex
	host    *harness.Host
	seated  bool
	reached bool
	spoke   bool
	ran     bool
	said    []string
	rpcErr  error
}

func (f *testFrontend) Seat(host *harness.Host) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.host = host
	f.seated = true
}

func (f *testFrontend) Reached(reach harness.Reach) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if reach.Profile != "" {
		f.reached = true
	}
}

func (f *testFrontend) Speak(language *lang.Language) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if language != nil {
		f.spoke = true
	}
}

func (f *testFrontend) Say(text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.said = append(f.said, text)
}

func (f *testFrontend) Run(ctx context.Context, conn *connect.Client) error {
	f.mu.Lock()
	f.ran = true
	f.mu.Unlock()
	if conn == nil {
		return nil
	}
	client := configv1connect.NewConfigServiceClient(conn)
	_, err := client.Value(ctx, &configv1.ValueRequest{Key: "server.address"})
	f.mu.Lock()
	f.rpcErr = err
	f.mu.Unlock()
	return err
}

func TestCustomFrontendPlugsIn(t *testing.T) {
	isolateEnv(t)
	front := &testFrontend{}
	if err := harness.Run(t.Context(), nil, front); err != nil {
		t.Fatalf("harness.Run(nil, front) failed: %v", err)
	}

	front.mu.Lock()
	defer front.mu.Unlock()
	if !front.seated || front.host == nil {
		t.Fatal("expected Seat(host) to be called")
	}
	if front.host.Dir() == "" {
		t.Error("expected host.Dir() to be non-empty")
	}
	if front.host.DefaultProfile() == "" {
		t.Error("expected host.DefaultProfile() to be non-empty")
	}
	if front.host.Local() == nil {
		t.Error("expected host.Local() to be non-nil")
	}
	if front.host.State() == nil {
		t.Error("expected host.State() to be non-nil")
	}
	if front.host.WindowID() == "" {
		t.Error("expected host.WindowID() to be non-empty")
	}
	if !front.ran {
		t.Error("expected Run(ctx, conn) to be called")
	}
	if front.rpcErr != nil {
		t.Errorf("live ConfigService.Value RPC failed: %v", front.rpcErr)
	}
	if !front.reached {
		t.Error("expected Reached(reach) to be called with active profile")
	}
	if !front.spoke {
		t.Error("expected Speak(language) to be called")
	}
}
