package slash

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	extensionsserver "github.com/nickheyer/icebath/v2/internal/extensions/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
	// Each widget is opened by a command of its own name, which a client draws through WidgetService. The widgets are those of the
	// extensions already running, because the commands are resolved for every command sent and every completion (Verbs.Widgets).
	for _, widget := range c.verbs.Widgets(cfg) {
		spec, from := widget.GetSpec(), widget.GetExtension()
		help := strs.Filled(strs.Line(spec.GetHelp()), "Widget of "+from)
		command := slash.View(spec.GetId(), usageOf(spec.GetId(), spec.GetUsage()), help, func(context.Context, *slash.Call) (string, error) {
			return strs.Full(help) + " It is the widget " + spec.GetId() + " of " + from + ", which WidgetService draws.", nil
		})
		command.Extra = true
		out = append(out, command)
	}
	return out
}

// usageOf returns what a widget takes after its name, from the usage line its extension wrote.
func usageOf(id, usage string) string {
	usage = strs.Line(usage)
	if len(usage) >= len("usage:") && strings.EqualFold(usage[:len("usage:")], "usage:") {
		usage = strings.TrimSpace(usage[len("usage:"):])
	}
	return strings.TrimSpace(strings.TrimPrefix(usage, "/"+id))
}

// extensions dispatches /extensions commands against the session profile and working directory.
func (c commands) extensions(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(extensionsserver.FromSurface(ctx, call.Platform, call.Commands != nil), call.Config, call.Cwd, call.Argument))
}
