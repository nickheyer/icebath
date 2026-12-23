package server_test

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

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
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	extensionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
)

type stubWidgeter struct {
	builtins []extensions.Builtin
}

func (stubWidgeter) Runtimes() []extensions.Runtime                 { return nil }
func (stubWidgeter) Kinds() []extensions.Kind                       { return nil }
func (s stubWidgeter) Builtins(*config.Config) []extensions.Builtin { return s.builtins }

type widgetPayload struct {
	Arg   string `json:"arg,omitempty"`
	Keys  int    `json:"keys,omitempty"`
	Ticks int    `json:"ticks,omitempty"`
}

type pipeProcess struct {
	reader *io.PipeReader
	writer *io.PipeWriter
	cancel context.CancelFunc
	done   chan struct{}
}

func (p *pipeProcess) Read(b []byte) (int, error)  { return p.reader.Read(b) }
func (p *pipeProcess) Write(b []byte) (int, error) { return p.writer.Write(b) }
func (p *pipeProcess) Done() <-chan struct{}       { return p.done }
func (p *pipeProcess) Err() error                  { return nil }
func (p *pipeProcess) Stop() error {
	p.cancel()
	p.writer.Close()
	p.reader.Close()
	<-p.done
	return nil
}

type widgetRuntime struct {
	mu       sync.Mutex
	lastCols int32
	lastRows int32
}

func (*widgetRuntime) Name() string { return extensions.Program }

func (r *widgetRuntime) Start(ctx context.Context, _ extensions.Spec) (extensions.Process, error) {
	hostIn, extOut := io.Pipe()
	extIn, hostOut := io.Pipe()
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	conn := wire.NewConn(extIn, extOut, func(_ context.Context, frame *protocolv1.Frame) (proto.Message, error) {
		switch body := frame.GetBody().(type) {
		case *protocolv1.Frame_Load:
			good, _ := anypb.New(&protocolv1.Widget{
				Id:    "panel",
				Help:  "Guest test panel",
				Mode:  protocolv1.Mode_MODE_MODAL,
				Input: true,
				Tick:  true,
			})
			bad, _ := anypb.New(&protocolv1.Widget{
				Id:   "bad/name",
				Help: "Skipped because slash is invalid",
			})
			return &protocolv1.Registrations{
				Protocol: wire.Version,
				Registrations: []*protocolv1.Registration{
					{Key: "panel-key", Spec: good},
					{Key: "bad-key", Spec: bad},
				},
			}, nil
		case *protocolv1.Frame_Unload:
			return nil, nil
		case *protocolv1.Frame_Call:
			var openReq protocolv1.WidgetOpen
			if body.Call.GetRequest().UnmarshalTo(&openReq) == nil {
				data, _ := json.Marshal(widgetPayload{Arg: openReq.GetArgument()})
				return &protocolv1.WidgetState{State: data, Open: true}, nil
			}
			var renderReq protocolv1.WidgetRender
			if body.Call.GetRequest().UnmarshalTo(&renderReq) == nil {
				r.mu.Lock()
				r.lastCols, r.lastRows = renderReq.GetCols(), renderReq.GetRows()
				r.mu.Unlock()
				return &protocolv1.WidgetView{
					Lines: []*protocolv1.WidgetLine{
						{Spans: []*protocolv1.Span{{Text: "\x1b[32mguest\x1b[0m"}}},
					},
				}, nil
			}
		}
		return nil, wire.Unknown("Unsupported widget test call.")
	})
	go func() {
		defer close(done)
		defer extOut.Close()
		defer extIn.Close()
		conn.Run(runCtx)
	}()
	return &pipeProcess{reader: hostIn, writer: hostOut, cancel: cancel, done: done}, nil
}

func TestWidgetServiceLifecycleValidationSanitizationAndMIME(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	tm := terminal.New(cfg, hooks.New(cfg))
	host := extensions.New(cfg, &tools.Registry{}, &skills.Registry{}, tm, packages.New(cfg), &sessions.Registry{})
	checks := doctor.New(cfg)
	srv := server.New(cfg)

	var mu sync.Mutex
	var gotCols, gotRows int32
	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	jpegBytes := []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00")
	gifBytes := []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00")
	webpBytes := []byte("RIFF\x1a\x00\x00\x00WEBPVP8 \x0e\x00\x00\x00")
	tiffBytes := []byte("II*\x00\x08\x00\x00\x00")

	builtin := extensions.Builtin{
		Spec: &protocolv1.Widget{
			Id:    "sample",
			Help:  "Sample widget",
			Mode:  protocolv1.Mode_MODE_AMBIENT,
			Tick:  true,
			Input: true,
		},
		Serve: func(_ context.Context, _ *config.Config, request proto.Message) (proto.Message, error) {
			switch asked := request.(type) {
			case *protocolv1.WidgetOpen:
				data, _ := json.Marshal(widgetPayload{Arg: asked.GetArgument()})
				return &protocolv1.WidgetState{State: data, Open: true}, nil
			case *protocolv1.WidgetInput:
				var st widgetPayload
				_ = json.Unmarshal(asked.GetState(), &st)
				st.Keys++
				data, _ := json.Marshal(st)
				return &protocolv1.WidgetState{State: data, Open: true}, nil
			case *protocolv1.WidgetTick:
				var st widgetPayload
				_ = json.Unmarshal(asked.GetState(), &st)
				st.Ticks++
				data, _ := json.Marshal(st)
				return &protocolv1.WidgetState{State: data, Open: true}, nil
			case *protocolv1.WidgetRender:
				mu.Lock()
				gotCols, gotRows = asked.GetCols(), asked.GetRows()
				mu.Unlock()
				return &protocolv1.WidgetView{
					Lines: []*protocolv1.WidgetLine{
						{Spans: []*protocolv1.Span{
							{Text: "\x1b[31mred\x1b[0m \x1b]8;;https://example.com\x07link\x1b]8;;\x07\x00\x07\r\nok"},
						}},
						{Picture: pngBytes},
						{Picture: jpegBytes},
						{Picture: gifBytes},
						{Picture: webpBytes},
						{Picture: tiffBytes},
						{Picture: pngBytes, PictureMime: "image/custom"},
					},
				}, nil
			}
			return nil, nil
		},
	}

	rt := &widgetRuntime{}
	host.Register(stubWidgeter{builtins: []extensions.Builtin{builtin}})
	host.Register(extensions.Parts{Run: []extensions.Runtime{rt}})
	extensionsserver.Register(srv, cfg, host, checks, doctorserver.Register(srv, cfg, checks))

	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		tm.Close()
		cfg.Close()
	})

	// Install and enable a guest extension exposing one valid widget and one invalid widget ID.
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

	conn := connect.NewClient(connectinprocess.New(srv.Services()))
	widgetClient := extensionsv1connect.NewWidgetServiceClient(conn)
	ctx := t.Context()

	// List returns built-in widgets first and leaves out widgets whose ID cannot be a slash command.
	listed, err := widgetClient.List(ctx, &extensionsv1.WidgetsRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("WidgetService.List error: %v", err)
	}
	if len(listed.GetWidgets()) != 2 {
		t.Fatalf("listed %d widgets, want 2", len(listed.GetWidgets()))
	}
	if listed.GetWidgets()[0].GetExtension() != extensions.Itself || listed.GetWidgets()[0].GetKey() != "sample" {
		t.Errorf("first widget = (%q, %q), want (%q, %q)", listed.GetWidgets()[0].GetExtension(), listed.GetWidgets()[0].GetKey(),
			extensions.Itself, "sample")
	}
	if listed.GetWidgets()[1].GetExtension() != "demo-ext" || listed.GetWidgets()[1].GetKey() != "panel-key" {
		t.Errorf("second widget = (%q, %q), want (%q, %q)", listed.GetWidgets()[1].GetExtension(), listed.GetWidgets()[1].GetKey(),
			"demo-ext", "panel-key")
	}

	// Open, press, and tick carry the widget state from one call to the next.
	opened, err := widgetClient.Open(ctx, &extensionsv1.OpenWidgetRequest{
		Profile:   "default",
		Extension: extensions.Itself,
		Id:        "sample",
		Argument:  "hello",
	})
	if err != nil || !opened.GetState().GetOpen() {
		t.Fatalf("WidgetService.Open = (%+v, %v), want open=true", opened, err)
	}
	pressed, err := widgetClient.Press(ctx, &extensionsv1.PressWidgetRequest{
		Profile:   "default",
		Extension: extensions.Itself,
		Id:        "sample",
		State:     opened.GetState().GetState(),
		Key:       &protocolv1.Key{Name: "enter"},
	})
	if err != nil {
		t.Fatalf("WidgetService.Press error: %v", err)
	}
	ticked, err := widgetClient.Tick(ctx, &extensionsv1.TickWidgetRequest{
		Profile:   "default",
		Extension: extensions.Itself,
		Id:        "sample",
		State:     pressed.GetState().GetState(),
	})
	if err != nil {
		t.Fatalf("WidgetService.Tick error: %v", err)
	}
	var st widgetPayload
	if err := json.Unmarshal(ticked.GetState().GetState(), &st); err != nil {
		t.Fatalf("unmarshal widget state: %v", err)
	}
	if st.Arg != "hello" || st.Keys != 1 || st.Ticks != 1 {
		t.Errorf("widget state = %+v, want {Arg:hello Keys:1 Ticks:1}", st)
	}

	// A size below one cell either way must be rejected with CodeInvalidArgument.
	for _, tc := range []struct {
		name string
		cols int32
		rows int32
	}{
		{"negative cols", -1, 10},
		{"negative rows", 10, -2},
		{"zero cols", 0, 10},
		{"zero rows", 10, 0},
	} {
		if _, err := widgetClient.Render(ctx, &extensionsv1.RenderWidgetRequest{
			Profile:   "default",
			Extension: extensions.Itself,
			Id:        "sample",
			Cols:      tc.cols,
			Rows:      tc.rows,
		}); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("Render(%s) code = %v (err=%v), want CodeInvalidArgument", tc.name, connect.CodeOf(err), err)
		}
	}

	// Empty extension or id must be rejected with CodeInvalidArgument.
	if _, err := widgetClient.Open(ctx, &extensionsv1.OpenWidgetRequest{Profile: "default"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("Open(empty) code = %v, want CodeInvalidArgument", connect.CodeOf(err))
	}

	// The size the client names reaches the widget unchanged, and the view comes back with sanitized text and sniffed image MIME types.
	rendered, err := widgetClient.Render(ctx, &extensionsv1.RenderWidgetRequest{
		Profile:   "default",
		Extension: extensions.Itself,
		Id:        "sample",
		State:     ticked.GetState().GetState(),
		Cols:      38,
		Rows:      12,
	})
	if err != nil {
		t.Fatalf("WidgetService.Render error: %v", err)
	}
	mu.Lock()
	c, r := gotCols, gotRows
	mu.Unlock()
	if c != 38 || r != 12 {
		t.Errorf("builtin render size = (%d, %d), want the asked (38, 12)", c, r)
	}

	lines := rendered.GetView().GetLines()
	if len(lines) != 7 {
		t.Fatalf("rendered line count = %d, want 7", len(lines))
	}
	// A span never breaks its line: escape sequences and control characters go, and a line break becomes a space.
	if got := lines[0].GetSpans()[0].GetText(); got != "red link ok" {
		t.Errorf("sanitized span text = %q, want %q", got, "red link ok")
	}
	wantMIMEs := []string{"image/png", "image/jpeg", "image/gif", "image/webp", "image/tiff", "image/custom"}
	for i, want := range wantMIMEs {
		if got := lines[i+1].GetPictureMime(); got != want {
			t.Errorf("line %d PictureMime = %q, want %q", i+1, got, want)
		}
	}

	// A guest widget renders at the size asked too, with ANSI escapes taken out of its spans.
	guestView, err := widgetClient.Render(ctx, &extensionsv1.RenderWidgetRequest{
		Profile:   "default",
		Extension: "demo-ext",
		Id:        "panel-key",
		Cols:      80,
		Rows:      24,
	})
	if err != nil {
		t.Fatalf("WidgetService.Render(guest) error: %v", err)
	}
	rt.mu.Lock()
	gc, gr := rt.lastCols, rt.lastRows
	rt.mu.Unlock()
	if gc != 80 || gr != 24 {
		t.Errorf("guest render size = (%d, %d), want the asked (80, 24)", gc, gr)
	}
	if got := guestView.GetView().GetLines()[0].GetSpans()[0].GetText(); got != "guest" {
		t.Errorf("guest sanitized span text = %q, want %q", got, "guest")
	}
}
