package slash

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsserver "github.com/lotekrelay/icebath/v2/internal/extensions/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	extensionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type commands struct {
	verbs *extensionsserver.Verbs
}

func Register(registry *slash.Slash, verbs *extensionsserver.Verbs) {
	registry.Register(commands{verbs: verbs})
}

func (c commands) Commands(cfg *config.Config) []slash.Command {
	out := []slash.Command{{Name: "extensions", Aliases: []string{"extension", "plugins"}, Usage: extensionsserver.Usage,
		Help: "Find, install, and manage extensions, extension packs, and project extensions", Run: c.extensions,
		UiAction: slash.OpenView("extensions")}}
	if cfg == nil {
		return out
	}
	// Each widget is opened by a command of its own name. The widgets are those of the extensions already running, because the commands
	// are resolved for every command sent and every completion (Verbs.Widgets).
	for _, widget := range c.verbs.Widgets(cfg) {
		out = append(out, c.widget(widget))
	}
	return out
}

// widget returns the slash command that opens widget. It asks the caller's client to open the widget with the whole argument, and a
// client that declared it shows widgets gets nothing more. Any other client gets the widget rendered once as text, so a chat app or a
// client with no widgets still sees what the widget shows.
func (c commands) widget(widget *extensionsv1.Widget) slash.Command {
	spec, extension, key := widget.GetSpec(), widget.GetExtension(), widget.GetKey()
	help := strs.Filled(spec.GetHelp(), "Widget of "+extension)
	return slash.Command{Name: spec.GetId(), Usage: spec.GetUsage(), Help: help, Extra: extension != extensions.Itself, Sessionless: true,
		ReadOnly: true, UiAction: slash.OpenWidget(extension, key),
		Run: func(ctx context.Context, call *slash.Call) (string, error) {
			argument := strings.TrimSpace(call.Argument)
			call.Open(slash.OpenWidget(extension, key).WithArgument(argument))
			if call.Caller().Has(extensionsserver.WidgetsFeature) {
				return "", nil
			}
			return c.verbs.Glance(ctx, call.Config, widget, argument)
		}}
}

// extensions dispatches /extensions commands against the session profile and working directory.
func (c commands) extensions(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(extensionsserver.Calling(extensionsserver.FromSurface(ctx, call.Platform, call.Commands != nil),
		call), call.Config, call.Cwd, call.Argument))
}
