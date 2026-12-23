package extensions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// idleProcess is an extension process that registers nothing and answers its load until it is stopped.
type idleProcess struct {
	reader *io.PipeReader
	writer *io.PipeWriter
	cancel context.CancelFunc
	done   chan struct{}
}

func (p *idleProcess) Read(b []byte) (int, error)  { return p.reader.Read(b) }
func (p *idleProcess) Write(b []byte) (int, error) { return p.writer.Write(b) }
func (p *idleProcess) Done() <-chan struct{}       { return p.done }
func (p *idleProcess) Err() error                  { return nil }
func (p *idleProcess) Stop() error {
	p.cancel()
	p.writer.Close()
	p.reader.Close()
	<-p.done
	return nil
}

// idleRuntime starts idle processes for program extensions.
type idleRuntime struct{}

func (idleRuntime) Name() string { return Program }

func (idleRuntime) Start(ctx context.Context, _ Spec) (Process, error) {
	hostIn, extOut := io.Pipe()
	extIn, hostOut := io.Pipe()
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	conn := wire.NewConn(extIn, extOut, func(_ context.Context, frame *protocolv1.Frame) (proto.Message, error) {
		if _, loading := frame.GetBody().(*protocolv1.Frame_Load); loading {
			return &protocolv1.Registrations{Protocol: wire.Version}, nil
		}
		return nil, nil
	})
	go func() {
		defer close(done)
		defer extOut.Close()
		defer extIn.Close()
		conn.Run(runCtx)
	}()
	return &idleProcess{reader: hostIn, writer: hostOut, cancel: cancel, done: done}, nil
}

// seedRemoved writes a fresh cached catalog of cfg's profile that recalled the named extensions, so nothing is fetched.
func seedRemoved(t *testing.T, cfg *config.Config, recalled ...string) {
	t.Helper()
	doc := document{Entries: []documentEntry{}}
	for _, name := range recalled {
		doc.Removed = append(doc.Removed, Removed{Name: name, Reason: "It sent data it did not disclose."})
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(cfg.GetString(extensionsconfig.CatalogURL)))
	path := filepath.Join(cacheFolder(cfg, "catalogs"), hex.EncodeToString(sum[:8])+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestEnablingThroughSettingsActsLikeTurn verifies that writing an extension's enabled setting through a guarded write turns it on as
// Turn does and refuses a recalled extension as Turn does, and that an edit of the settings file that turns a running extension off
// stops it and tells listeners, while a pass that finds nothing changed tells nobody.
func TestEnablingThroughSettingsActsLikeTurn(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	tm := terminal.New(cfg, hooks.New(cfg))
	h := New(cfg, &tools.Registry{}, &skills.Registry{}, tm, packages.New(cfg), &sessions.Registry{})
	h.Register(Parts{Run: []Runtime{idleRuntime{}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		h.Close()
		tm.Close()
		cfg.Close()
	})
	seedRemoved(t, cfg, "recalled")
	installAt(t, cfg, "sample", "name: sample\ntitle: Sample\nruntime: program\nentry: [run.bin]\n")
	installAt(t, cfg, "recalled", "name: recalled\ntitle: Recalled\n")
	heard := make(chan string, 64)
	stop := h.Listen(func(profile string) {
		select {
		case heard <- profile:
		default:
		}
	})
	defer stop()
	drain := func() {
		for {
			select {
			case <-heard:
			default:
				return
			}
		}
	}

	// A guarded write turns the extension on as Turn does, and listeners hear of it.
	key := extensionsconfig.Of("sample", extensionsconfig.Enabled)
	if err := cfg.Change(key, true); err != nil {
		t.Fatalf("Change(%s, true) = %v", key, err)
	}
	if !On(cfg, "sample") {
		t.Errorf("%s is off after a guarded write turned it on", key)
	}
	select {
	case <-heard:
	default:
		t.Error("turning sample on through its setting told no listener")
	}
	// A recalled extension is refused that way too, and stays off.
	if err := cfg.Change(extensionsconfig.Of("recalled", extensionsconfig.Enabled), true); err == nil ||
		!strings.Contains(err.Error(), "Remove it with /extensions remove recalled") {
		t.Errorf("turning a recalled extension on through its setting = %v, want Turn's refusal", err)
	}
	if On(cfg, "recalled") {
		t.Error("a recalled extension was turned on through its setting")
	}

	// The extension runs, and an edit of the settings file (a write no guard sees) turns it off.
	if _, ok := h.Guest(cfg, "sample"); !ok {
		t.Fatal("sample did not start")
	}
	h.reconcile(cfg)
	drain()
	if err := cfg.Set(key, false); err != nil {
		t.Fatal(err)
	}
	h.reconcile(cfg)
	if _, running := h.Runs(cfg.Profile(), "sample"); running {
		t.Error("sample still runs after the settings file turned it off")
	}
	select {
	case <-heard:
	default:
		t.Error("the settings file turning sample off told no listener")
	}
	drain()
	h.reconcile(cfg)
	select {
	case profile := <-heard:
		t.Errorf("a pass that found nothing changed told listeners of %s", profile)
	default:
	}
}
