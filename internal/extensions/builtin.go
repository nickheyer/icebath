package extensions

import (
	"context"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Itself is the reserved extension name used to list built-in widgets.
const Itself = "icebath"

// Builtin defines a built-in icebath widget using the same spec and request handler model as extension widgets.
type Builtin struct {
	Spec  *protocolv1.Widget
	Serve func(ctx context.Context, cfg *config.Config, request proto.Message) (proto.Message, error)
}

// Widgeter is implemented by registrants that provide built-in widgets for a profile.
type Widgeter interface {
	Builtins(cfg *config.Config) []Builtin
}

// Builtins returns all built-in widgets provided by registered Widgeters for cfg.
func (r *Registry) Builtins(cfg *config.Config) []Builtin {
	var out []Builtin
	for _, registrant := range r.registrants {
		if widgeter, ok := registrant.(Widgeter); ok {
			out = append(out, widgeter.Builtins(cfg)...)
		}
	}
	return out
}

// Builtin looks up a built-in widget by ID for cfg.
func (r *Registry) Builtin(cfg *config.Config, id string) (Builtin, bool) {
	for _, widget := range r.Builtins(cfg) {
		if widget.Spec.GetId() == id {
			return widget, true
		}
	}
	return Builtin{}, false
}
