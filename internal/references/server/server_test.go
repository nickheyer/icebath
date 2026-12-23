package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/references"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	referencesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/references/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

type probePrefix struct {
	got references.Ask
}

func (p *probePrefix) Prefixes(*config.Config) []references.Prefix {
	return []references.Prefix{{
		Name:  "file",
		About: "Workspace file",
		Expand: func(context.Context, references.Ask, references.Reference) (string, error) {
			return "", nil
		},
		Complete: func(_ context.Context, ask references.Ask, _ string, _ int) []references.Offer {
			p.got = ask
			return []references.Offer{{Text: "@file:main.go"}}
		},
	}}
}

type fakeSessions struct {
	sessions.Store
	items map[string]*sessionsv1.Session
}

func (f *fakeSessions) Get(_ context.Context, id string) (*sessionsv1.Session, error) {
	if s, ok := f.items[id]; ok {
		return s, nil
	}
	return nil, sessions.ErrNotFound
}

type fakeStoreReg struct {
	name  string
	store sessions.Store
}

func (r fakeStoreReg) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{r.name: r.store}
}

// TestCompleteUsesRequestFolderForRemoteTerminal verifies a remote terminal draft window keeps its requested folder
// and Chat=false, chat-surface sessions set Chat=true without accepting a client folder, and hosted profiles drop Folder.
func TestCompleteUsesRequestFolderForRemoteTerminal(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	terminalconfig.Register(cfg, nil)
	refs := references.New(cfg)
	probe := &probePrefix{}
	refs.Register(probe)
	sessHost := sessions.New(cfg, nil)
	t.Cleanup(func() { sessHost.Close() })
	store := &fakeSessions{items: map[string]*sessionsv1.Session{
		"tui-sess":  {Id: "tui-sess", Profile: "default", Source: "tui", Directory: "/work/tui"},
		"chat-sess": {Id: "chat-sess", Profile: "default", Source: "telegram", Directory: "/work/chat"},
	}}
	sessHost.Register(fakeStoreReg{name: "sqlite", store: store})
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}

	svc := &service{config: cfg, references: refs, sessions: sessHost}

	// Remote draft window (no local ticket/peer info, no session ID) receives its directory and Chat=false.
	resp, err := svc.Complete(t.Context(), &referencesv1.CompleteRequest{
		Profile:   "default",
		Directory: "/work/remote-draft",
		Word:      "@file:main",
	})
	if err != nil {
		t.Fatalf("draft Complete failed: %v", err)
	}
	if len(resp.GetOffers()) != 1 {
		t.Fatalf("draft offers = %d, want 1", len(resp.GetOffers()))
	}
	if probe.got.Folder != "/work/remote-draft" || probe.got.Chat {
		t.Fatalf("remote draft ask = {Folder:%q Chat:%v}, want {/work/remote-draft false}", probe.got.Folder, probe.got.Chat)
	}

	// Terminal session keeps Chat=false and uses the session directory.
	probe.got = references.Ask{}
	if _, err := svc.Complete(t.Context(), &referencesv1.CompleteRequest{
		Profile:   "default",
		SessionId: "tui-sess",
		Directory: "/work/other",
		Word:      "@file:main",
	}); err != nil {
		t.Fatalf("tui Complete failed: %v", err)
	}
	if probe.got.Folder != "/work/tui" || probe.got.Chat || probe.got.Surface != "tui" {
		t.Fatalf("tui ask = {Folder:%q Chat:%v Surface:%q}, want {/work/tui false tui}", probe.got.Folder, probe.got.Chat, probe.got.Surface)
	}

	// Chat-surface session sets Chat=true and ignores the client-supplied Directory.
	probe.got = references.Ask{}
	if _, err := svc.Complete(t.Context(), &referencesv1.CompleteRequest{
		Profile:   "default",
		SessionId: "chat-sess",
		Directory: "/work/client-supplied",
		Word:      "@file:main",
	}); err != nil {
		t.Fatalf("chat Complete failed: %v", err)
	}
	if probe.got.Folder != "/work/chat" || !probe.got.Chat || probe.got.Surface != "telegram" {
		t.Fatalf("chat ask = {Folder:%q Chat:%v Surface:%q}, want {/work/chat true telegram}", probe.got.Folder, probe.got.Chat, probe.got.Surface)
	}

	// Hosted profile never takes a host directory from the request or session.
	if err := cfg.Set(terminalconfig.HostedTenant, "tenant-a"); err != nil {
		t.Fatal(err)
	}
	probe.got = references.Ask{}
	if _, err := svc.Complete(t.Context(), &referencesv1.CompleteRequest{
		Profile:   "default",
		Directory: "/work/remote-draft",
		Word:      "@file:main",
	}); err != nil {
		t.Fatalf("hosted Complete failed: %v", err)
	}
	if probe.got.Folder != "" {
		t.Fatalf("hosted ask Folder = %q, want empty", probe.got.Folder)
	}
}
