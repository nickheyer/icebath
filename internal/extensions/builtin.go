package extensions

import (
	"context"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Name the widgets icebath brings itself are listed under where an extension's name goes, which no extension may take
const Itself = "icebath"

// A widget icebath brings itself, which the app draws by the very model of an extension's widget: its spec, and what answers the calls of
// it for a profile, WidgetOpen, WidgetInput, WidgetTick and WidgetRender, as an extension's code answers them
type Builtin struct {
	Spec  *protocolv1.Widget
	Serve func(ctx context.Context, cfg *config.Config, request proto.Message) (proto.Message, error)
}

// Registrant that brings widgets of icebath's own, such as the weather, for the profile of the settings; read quickly
type Widgeter interface {
	Builtins(cfg *config.Config) []Builtin
}

// Widgets of icebath's own every registrant brings for the profile, those of registries nested in this one among them
func (r *Registry) Builtins(cfg *config.Config) []Builtin {
	var out []Builtin
	for _, registrant := range r.registrants {
		if widgeter, ok := registrant.(Widgeter); ok {
			out = append(out, widgeter.Builtins(cfg)...)
		}
	}
	return out
}

// Widget of icebath's own of the id for the profile, false for none
func (r *Registry) Builtin(cfg *config.Config, id string) (Builtin, bool) {
	for _, widget := range r.Builtins(cfg) {
		if widget.Spec.GetId() == id {
			return widget, true
		}
	}
	return Builtin{}, false
}
