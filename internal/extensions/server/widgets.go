package server

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"time"
	"unicode"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/server"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	extensionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// WidgetsFeature names widgets both ways: the server offers it because it serves WidgetService, and a client declares it when it shows
// widgets itself, so the slash command of a widget asks that client to open the widget and does no work of its own.
const WidgetsFeature = "widgets"

// shortestRefresh is the shortest refresh a widget's spec asks a client for.
const shortestRefresh = 100 * time.Millisecond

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

// Watch streams the widget list on subscribe and again whenever it changes, until the client disconnects. A list equal to the last
// one sent is not sent again.
func (w *widgetService) Watch(ctx context.Context, request *extensionsv1.WidgetsRequest, out extensionsv1connect.WidgetServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, w.config, request.GetProfile())
	if err != nil {
		return err
	}
	changes, stop := following(w.host, cfg)
	defer stop()
	var sent *extensionsv1.WidgetsResponse
	for {
		listed := &extensionsv1.WidgetsResponse{Widgets: widgets(ctx, w.host, cfg)}
		if ctx.Err() != nil {
			return nil
		}
		if sent == nil || !proto.Equal(listed, sent) {
			if err := out.Send(listed); err != nil {
				return err
			}
			sent = listed
		}
		select {
		case <-ctx.Done():
			return nil
		case <-changes:
		}
	}
}

// widgets returns the widgets cfg's profile has: the built-in ones first under extensions.Itself, then those of each extension that
// has started. An extension still starting is left out, and a watcher is told once it is ready.
func widgets(ctx context.Context, host *extensions.Extensions, cfg *config.Config) []*extensionsv1.Widget {
	return collected(host, cfg, host.Settled(ctx, cfg))
}

// collected returns the built-in widgets of cfg's profile under extensions.Itself, then the widgets each of guests registered, every
// spec normalized.
func collected(host *extensions.Extensions, cfg *config.Config, guests []*extensions.Guest) []*extensionsv1.Widget {
	var out []*extensionsv1.Widget
	for _, widget := range host.Builtins(cfg) {
		if callable(widget.Spec.GetId()) {
			out = append(out, &extensionsv1.Widget{Extension: extensions.Itself, Spec: normalized(widget.Spec), Key: widget.Spec.GetId()})
		}
	}
	for _, guest := range guests {
		for _, item := range extensions.Specs[protocolv1.Widget](guest) {
			// Skip widgets with an ID that cannot form a valid slash command.
			if !callable(item.Spec.GetId()) {
				continue
			}
			out = append(out, &extensionsv1.Widget{Extension: guest.Extension().Name, Spec: normalized(item.Spec), Key: item.Key})
		}
	}
	return out
}

// Widgets returns the widgets cfg's profile has right now, for the slash command each one is opened by: the built-in ones, then those
// of each enabled extension that is running. It starts no extension and waits for none, because the slash commands are resolved for
// every command sent, every completion, every listing and every tip a chat hears: an extension that is slow to start, or never answers
// its load, would hold every one of them up to the startup timeout, and an extension resolving slash commands while it loads would
// wait on its own start. An extension that finishes starting tells watchers it changed, and the commands resolved next have its widgets.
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

// normalized returns a copy of spec as the server serves it: help and usage as one line of plain text (usage without a leading
// "usage:" label or the command name), an unspecified or unknown mode as ambient, and a refresh of at least shortestRefresh, or none.
func normalized(spec *protocolv1.Widget) *protocolv1.Widget {
	out := proto.Clone(spec).(*protocolv1.Widget)
	out.Help = plain(out.GetHelp())
	out.Usage = usageOf(out.GetId(), out.GetUsage())
	if _, known := protocolv1.Mode_name[int32(out.GetMode())]; !known || out.GetMode() == protocolv1.Mode_MODE_UNSPECIFIED {
		out.Mode = protocolv1.Mode_MODE_AMBIENT
	}
	switch every := out.GetRefresh().AsDuration(); {
	case out.GetRefresh() == nil || every <= 0:
		out.Refresh = nil
	case every < shortestRefresh:
		out.Refresh = durationpb.New(shortestRefresh)
	}
	return out
}

// plain returns extension text as one line with its escape sequences, hidden characters and control characters taken out.
func plain(text string) string {
	return strs.Line(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, safetext.CleanText(text)))
}

// usageOf returns what the widget id takes after its name, from the usage line its extension wrote, which may start with a
// "usage:" label and the command itself.
func usageOf(id, usage string) string {
	usage = plain(usage)
	if len(usage) >= len("usage:") && strings.EqualFold(usage[:len("usage:")], "usage:") {
		usage = strings.TrimSpace(usage[len("usage:"):])
	}
	return strings.TrimSpace(strings.TrimPrefix(usage, "/"+id))
}

// usageLine returns the line that tells a person how to open the widget of the normalized spec, such as "Usage: /weather [place]".
func usageLine(spec *protocolv1.Widget) string {
	return strings.TrimSpace("Usage: /" + spec.GetId() + " " + spec.GetUsage())
}

// spec returns the normalized spec of the widget key of extension in cfg's profile, starting the extension when it runs code and is not
// running yet.
func (w *widgetService) spec(cfg *config.Config, extension, key string) (*protocolv1.Widget, error) {
	if extension == extensions.Itself {
		widget, ok := w.host.Builtin(cfg, key)
		if !ok || !callable(widget.Spec.GetId()) {
			return nil, connect.NewError(connect.CodeNotFound, "icebath has no built-in widget "+key+".")
		}
		return normalized(widget.Spec), nil
	}
	guest, err := w.host.Up(cfg, extension)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err.Error())
	}
	for _, item := range extensions.Specs[protocolv1.Widget](guest) {
		if item.Key == key && callable(item.Spec.GetId()) {
			return normalized(item.Spec), nil
		}
	}
	return nil, connect.NewError(connect.CodeNotFound, "Extension "+extension+" has no widget "+key+". List the widgets with WidgetService.List.")
}

// call dispatches a widget lifecycle call to a built-in or extension-provided widget.
func (w *widgetService) call(ctx context.Context, cfg *config.Config, extension, key string, request, result proto.Message) error {
	if extension == extensions.Itself {
		widget, ok := w.host.Builtin(cfg, key)
		if !ok {
			return connect.NewError(connect.CodeNotFound, "icebath has no built-in widget "+key+".")
		}
		return serveBuiltin(ctx, cfg, widget, key, request, result)
	}
	guest, err := w.host.Up(cfg, extension)
	if err != nil {
		return connect.NewError(connect.CodeUnavailable, err.Error())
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

// opened resolves the profile and the widget a widget call names, and returns its normalized spec.
func (w *widgetService) opened(ctx context.Context, profile, extension, id string) (*config.Config, string, string, *protocolv1.Widget, error) {
	extension, key, err := target(extension, id)
	if err != nil {
		return nil, "", "", nil, err
	}
	cfg, err := server.Profile(ctx, w.config, profile)
	if err != nil {
		return nil, "", "", nil, err
	}
	spec, err := w.spec(cfg, extension, key)
	if err != nil {
		return nil, "", "", nil, err
	}
	return cfg, extension, key, spec, nil
}

func (w *widgetService) Open(ctx context.Context, request *extensionsv1.OpenWidgetRequest) (*extensionsv1.OpenWidgetResponse, error) {
	cfg, extension, key, spec, err := w.opened(ctx, request.GetProfile(), request.GetExtension(), request.GetId())
	if err != nil {
		return nil, err
	}
	state := &protocolv1.WidgetState{}
	if err := w.call(ctx, cfg, extension, key, &protocolv1.WidgetOpen{Argument: request.GetArgument()}, state); err != nil {
		return nil, err
	}
	response := &extensionsv1.OpenWidgetResponse{State: state}
	if !state.GetOpen() {
		response.Usage = usageLine(spec)
	}
	return response, nil
}

func (w *widgetService) Press(ctx context.Context, request *extensionsv1.PressWidgetRequest) (*extensionsv1.PressWidgetResponse, error) {
	cfg, extension, key, spec, err := w.opened(ctx, request.GetProfile(), request.GetExtension(), request.GetId())
	if err != nil {
		return nil, err
	}
	if !spec.GetInput() {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "The widget /"+spec.GetId()+" takes no keys.")
	}
	pressed, err := canonicalKey(request.GetKey())
	if err != nil {
		return nil, err
	}
	state := &protocolv1.WidgetState{}
	if err := w.call(ctx, cfg, extension, key, &protocolv1.WidgetInput{State: request.GetState(), Key: pressed}, state); err != nil {
		return nil, err
	}
	return &extensionsv1.PressWidgetResponse{State: state}, nil
}

func (w *widgetService) Tick(ctx context.Context, request *extensionsv1.TickWidgetRequest) (*extensionsv1.TickWidgetResponse, error) {
	cfg, extension, key, spec, err := w.opened(ctx, request.GetProfile(), request.GetExtension(), request.GetId())
	if err != nil {
		return nil, err
	}
	if !spec.GetTick() {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "The widget /"+spec.GetId()+" does not tick.")
	}
	state := &protocolv1.WidgetState{}
	if err := w.call(ctx, cfg, extension, key, &protocolv1.WidgetTick{State: request.GetState()}, state); err != nil {
		return nil, err
	}
	return &extensionsv1.TickWidgetResponse{State: state}, nil
}

func (w *widgetService) Render(ctx context.Context, request *extensionsv1.RenderWidgetRequest) (*extensionsv1.RenderWidgetResponse, error) {
	cols, rows := request.GetCols(), request.GetRows()
	if cols < 1 || rows < 1 {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			"Name the size the widget is shown at: cols and rows must both be at least 1.")
	}
	extension, key, err := target(request.GetExtension(), request.GetId())
	if err != nil {
		return nil, err
	}
	cfg, err := server.Profile(ctx, w.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	view, err := w.render(ctx, cfg, extension, key, request.GetState(), cols, rows)
	if err != nil {
		return nil, err
	}
	return &extensionsv1.RenderWidgetResponse{View: view}, nil
}

// render renders the widget key of extension from state at cols by rows character cells, with its text cleaned and its picture types
// filled in.
func (w *widgetService) render(ctx context.Context, cfg *config.Config, extension, key string, state []byte, cols, rows int32) (
	*protocolv1.WidgetView, error) {
	view := &protocolv1.WidgetView{}
	if err := w.call(ctx, cfg, extension, key, &protocolv1.WidgetRender{State: state, Cols: cols, Rows: rows}, view); err != nil {
		return nil, err
	}
	cleanWidgetView(view)
	return view, nil
}

// cleanWidgetView detects missing image MIME types and serves the text of every span on one line, with escape sequences, hidden
// characters and control characters taken out.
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
				span.Text = flat(text)
			}
		}
	}
}

// flat returns span text cleaned of escape sequences and hidden characters, with each line break, tab or other control character
// turned into a space, so a span never breaks its line.
func flat(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, safetext.CleanText(text))
}

// pictureMIME returns the detected MIME type for inline widget image bytes.
func pictureMIME(data []byte) string {
	mime := http.DetectContentType(data)
	if mime == "application/octet-stream" && (bytes.HasPrefix(data, []byte("II*\x00")) || bytes.HasPrefix(data, []byte("MM\x00*"))) {
		return "image/tiff"
	}
	return mime
}
