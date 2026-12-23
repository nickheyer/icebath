package server_test

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	doctorserver "github.com/lotekrelay/icebath/v2/internal/doctor/server"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	extensionsserver "github.com/lotekrelay/icebath/v2/internal/extensions/server"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// gatedRuntime starts the widget test extension, counting every start and holding each start until gate is closed, the way an
// extension that is slow to load does.
type gatedRuntime struct {
	widgetRuntime
	starts atomic.Int32
	gate   chan struct{}
}

func (r *gatedRuntime) Start(ctx context.Context, spec extensions.Spec) (extensions.Process, error) {
	r.starts.Add(1)
	select {
	case <-r.gate:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return r.widgetRuntime.Start(ctx, spec)
}

// TestVerbsWidgetsNeitherStartsNorWaits verifies that the widgets the slash commands are made from are those of the extensions already
// running: resolving the commands starts no extension and does not wait for one that is starting, and an extension that has started
// adds its widgets to the commands resolved next.
func TestVerbsWidgetsNeitherStartsNorWaits(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	tm := terminal.New(cfg, hooks.New(cfg))
	host := extensions.New(cfg, &tools.Registry{}, &skills.Registry{}, tm, packages.New(cfg), &sessions.Registry{})
	checks := doctor.New(cfg)
	srv := server.New(cfg)
	rt := &gatedRuntime{gate: make(chan struct{})}
	host.Register(stubWidgeter{builtins: []extensions.Builtin{{Spec: &protocolv1.Widget{Id: "sample", Help: "Sample widget"}}}})
	host.Register(extensions.Parts{Run: []extensions.Runtime{rt}})
	verbs := extensionsserver.Register(srv, cfg, host, checks, doctorserver.Register(srv, cfg, checks))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	opened := false
	t.Cleanup(func() {
		if !opened {
			close(rt.gate)
		}
		host.Close()
		tm.Close()
		cfg.Close()
	})
	extDir := filepath.Join(extensions.Folder(cfg), "demo-ext")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "name: demo-ext\ntitle: Demo Ext\nruntime: program\nentry: [run.bin]\n"
	if err := os.WriteFile(filepath.Join(extDir, extensions.ManifestFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(extensionsconfig.Of("demo-ext", extensionsconfig.Enabled), true); err != nil {
		t.Fatal(err)
	}
	ids := func() []string {
		t.Helper()
		done := make(chan []string, 1)
		go func() {
			var out []string
			for _, widget := range verbs.Widgets(cfg) {
				out = append(out, widget.GetExtension()+"/"+widget.GetSpec().GetId())
			}
			done <- out
		}()
		select {
		case got := <-done:
			return got
		case <-time.After(3 * time.Second):
			t.Fatal("Widgets waited for an extension that is starting")
			return nil
		}
	}

	if got := ids(); len(got) != 1 || got[0] != extensions.Itself+"/sample" {
		t.Errorf("Widgets before the extension runs = %v, want the built-in widget alone", got)
	}
	if n := rt.starts.Load(); n != 0 {
		t.Errorf("Widgets started the extension %d times, want none", n)
	}

	// The extension starts for a caller that needs it, and its widgets join the commands resolved once it runs.
	started := make(chan bool, 1)
	go func() {
		_, ok := host.Guest(cfg, "demo-ext")
		started <- ok
	}()
	deadline := time.Now().Add(3 * time.Second)
	for rt.starts.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the extension never began to start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := ids(); len(got) != 1 {
		t.Errorf("Widgets while the extension starts = %v, want the built-in widget alone", got)
	}
	opened = true
	close(rt.gate)
	if ok := <-started; !ok {
		t.Fatal("the extension did not start")
	}
	if got := ids(); len(got) != 2 || got[1] != "demo-ext/panel" {
		t.Errorf("Widgets once the extension runs = %v, want the built-in widget and demo-ext/panel", got)
	}
}
