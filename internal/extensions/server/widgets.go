package server

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"unicode"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/server"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// Default character-grid dimensions used when a widget render request leaves cols or rows at zero.
const (
	defaultWidgetCols  = 80
	defaultAmbientCols = 44
	defaultWidgetRows  = 24
)

type widgetService struct {
	host   *extensions.Extensions
	config *config.Config
}

func (w *widgetService) List(ctx context.Context, request *extensionsv1.WidgetsRequest) (*extensionsv1.WidgetsResponse, error) {
	cfg, err := server.Profile(ctx, w.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &extensionsv1.WidgetsResponse{Widgets: widgets(ctx, w.host, cfg)}, nil
}

// widgets returns the widgets cfg's profile has: the built-in ones first under extensions.Itself, then those of each extension that
// has started. An extension still starting is left out, and a watcher is told once it is ready.
func widgets(ctx context.Context, host *extensions.Extensions, cfg *config.Config) []*extensionsv1.Widget {
	return collected(host, cfg, host.Settled(ctx, cfg))
}

// collected returns the built-in widgets of cfg's profile under extensions.Itself, then the widgets each of guests registered.
func collected(host *extensions.Extensions, cfg *config.Config, guests []*extensions.Guest) []*extensionsv1.Widget {
	var out []*extensionsv1.Widget
	for _, widget := range host.Builtins(cfg) {
		out = append(out, &extensionsv1.Widget{Extension: extensions.Itself, Spec: widget.Spec, Key: widget.Spec.GetId()})
	}
	for _, guest := range guests {
		for _, item := range extensions.Specs[protocolv1.Widget](guest) {
			// Skip widgets with an ID that cannot form a valid slash command.
			if !callable(item.Spec.GetId()) {
				continue
			}
			out = append(out, &extensionsv1.Widget{Extension: guest.Extension().Name, Spec: item.Spec, Key: item.Key})
		}
	}
	return out
}

// Widgets returns the widgets cfg's profile has right now, for the slash command each one is opened by: the built-in ones, then those
// of each enabled extension that is running. It starts no extension and waits for none, because the slash commands are resolved for
// every command sent, every completion, every listing and every startup tip: an extension that is slow to start, or never answers its
// load, would hold every one of them up to the startup timeout, and an extension resolving slash commands while it loads would wait
// on its own start. An extension that finishes starting tells watchers it changed, and the commands resolved next have its widgets.
func (v *Verbs) Widgets(cfg *config.Config) []*extensionsv1.Widget {
	host := v.service.host
	var running []*extensions.Guest
	for _, e := range host.Active(cfg) {
		if guest, ok := host.Runs(cfg.Profile(), e.Name); ok {
			running = append(running, guest)
		}
	}
	return collected(host, cfg, running)
}

// callable reports whether id is a valid single-word slash command name (non-empty, printable, no whitespace or slashes).
func callable(id string) bool {
	return id != "" && !strings.ContainsFunc(id, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) || r == '/' })
}

// call dispatches a widget lifecycle call to a built-in or extension-provided widget.
func (w *widgetService) call(ctx context.Context, cfg *config.Config, extension, key string, request, result proto.Message) error {
	if extension == extensions.Itself {
		widget, ok := w.host.Builtin(cfg, key)
		if !ok {
			return connect.NewError(connect.CodeNotFound, "Unknown built-in widget "+key+".")
		}
		return serveBuiltin(ctx, cfg, widget, key, request, result)
	}
	guest, ok := w.host.Guest(cfg, extension)
	if !ok {
		return connect.NewError(connect.CodeUnavailable, extension+" is not running.")
	}
	return failed(guest.Call(ctx, extensions.KindOf(&protocolv1.Widget{}), key, request, result, 0))
}

// serveBuiltin invokes a built-in widget handler and merges the typed reply into result.
func serveBuiltin(ctx context.Context, cfg *config.Config, widget extensions.Builtin, key string, request, result proto.Message) error {
	answer, err := widget.Serve(ctx, cfg, request)
	if err != nil {
		return connect.NewError(connect.CodeFailedPrecondition, err.Error()).WithCause(err)
	}
	if answer == nil || extensions.KindOf(answer) != extensions.KindOf(result) {
		return connect.NewError(connect.CodeInternal, "Built-in widget "+key+" returned an unexpected response type.")
	}
	proto.Merge(result, answer)
	return nil
}

// target validates that extension and key are non-empty and returns them trimmed.
func target(extension, id string) (string, string, error) {
	extension, id = strings.TrimSpace(extension), strings.TrimSpace(id)
	if extension == "" || id == "" {
		return "", "", connect.NewError(connect.CodeInvalidArgument, "Widget extension and id are required.")
	}
	return extension, id, nil
}

func (w *widgetService) Open(ctx context.Context, request *extensionsv1.OpenWidgetRequest) (*extensionsv1.OpenWidgetResponse, error) {
	extension, key, err := target(request.GetExtension(), request.GetId())
	if err != nil {
		return nil, err
	}
	cfg, err := server.Profile(ctx, w.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	state := &protocolv1.WidgetState{}
	if err := w.call(ctx, cfg, extension, key, &protocolv1.WidgetOpen{Argument: request.GetArgument()}, state); err != nil {
		return nil, err
	}
	return &extensionsv1.OpenWidgetResponse{State: state}, nil
}

func (w *widgetService) Press(ctx context.Context, request *extensionsv1.PressWidgetRequest) (*extensionsv1.PressWidgetResponse, error) {
	extension, key, err := target(request.GetExtension(), request.GetId())
	if err != nil {
		return nil, err
	}
	cfg, err := server.Profile(ctx, w.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	state := &protocolv1.WidgetState{}
	if err := w.call(ctx, cfg, extension, key, &protocolv1.WidgetInput{State: request.GetState(), Key: request.GetKey()}, state); err != nil {
		return nil, err
	}
	return &extensionsv1.PressWidgetResponse{State: state}, nil
}

func (w *widgetService) Tick(ctx context.Context, request *extensionsv1.TickWidgetRequest) (*extensionsv1.TickWidgetResponse, error) {
	extension, key, err := target(request.GetExtension(), request.GetId())
	if err != nil {
		return nil, err
	}
	cfg, err := server.Profile(ctx, w.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	state := &protocolv1.WidgetState{}
	if err := w.call(ctx, cfg, extension, key, &protocolv1.WidgetTick{State: request.GetState()}, state); err != nil {
		return nil, err
	}
	return &extensionsv1.TickWidgetResponse{State: state}, nil
}

func (w *widgetService) Render(ctx context.Context, request *extensionsv1.RenderWidgetRequest) (*extensionsv1.RenderWidgetResponse, error) {
	cols, rows := request.GetCols(), request.GetRows()
	if cols < 0 || rows < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Widget cols and rows cannot be negative.")
	}
	extension, key, err := target(request.GetExtension(), request.GetId())
	if err != nil {
		return nil, err
	}
	cfg, err := server.Profile(ctx, w.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	view := &protocolv1.WidgetView{}
	if extension == extensions.Itself {
		widget, ok := w.host.Builtin(cfg, key)
		if !ok {
			return nil, connect.NewError(connect.CodeNotFound, "Unknown built-in widget "+key+".")
		}
		cols, rows = widgetDimensions(widget.Spec, cols, rows)
		if err := serveBuiltin(ctx, cfg, widget, key, &protocolv1.WidgetRender{State: request.GetState(), Cols: cols, Rows: rows}, view); err != nil {
			return nil, err
		}
	} else {
		guest, ok := w.host.Guest(cfg, extension)
		if !ok {
			return nil, connect.NewError(connect.CodeUnavailable, extension+" is not running.")
		}
		var spec *protocolv1.Widget
		for _, item := range extensions.Specs[protocolv1.Widget](guest) {
			if item.Key == key {
				spec = item.Spec
				break
			}
		}
		cols, rows = widgetDimensions(spec, cols, rows)
		if err := failed(guest.Call(ctx, extensions.KindOf(&protocolv1.Widget{}), key,
			&protocolv1.WidgetRender{State: request.GetState(), Cols: cols, Rows: rows}, view, 0)); err != nil {
			return nil, err
		}
	}
	cleanWidgetView(view)
	return &extensionsv1.RenderWidgetResponse{View: view}, nil
}

// widgetDimensions fills in positive default cols and rows whenever the caller passed zero.
func widgetDimensions(spec *protocolv1.Widget, cols, rows int32) (int32, int32) {
	if cols == 0 {
		switch {
		case spec != nil && spec.GetWidth() > 0:
			cols = spec.GetWidth()
		case spec != nil && spec.GetMode() == protocolv1.Mode_MODE_AMBIENT:
			cols = defaultAmbientCols
		default:
			cols = defaultWidgetCols
		}
	}
	if rows == 0 {
		rows = defaultWidgetRows
	}
	return cols, rows
}

// cleanWidgetView detects missing image MIME types and sanitizes display text across all rendered lines.
func cleanWidgetView(view *protocolv1.WidgetView) {
	if view == nil {
		return
	}
	for _, line := range view.GetLines() {
		if pic := line.GetPicture(); len(pic) > 0 && strings.TrimSpace(line.GetPictureMime()) == "" {
			line.PictureMime = pictureMIME(pic)
		}
		for _, span := range line.GetSpans() {
			if text := span.GetText(); text != "" {
				span.Text = term.SanitizeDisplay(text)
			}
		}
	}
}

// pictureMIME returns the detected MIME type for inline widget image bytes.
func pictureMIME(data []byte) string {
	mime := http.DetectContentType(data)
	if mime == "application/octet-stream" && (bytes.HasPrefix(data, []byte("II*\x00")) || bytes.HasPrefix(data, []byte("MM\x00*"))) {
		return "image/tiff"
	}
	return mime
}
