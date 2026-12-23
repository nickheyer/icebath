package tools

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/device/bridge"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

type registrant struct {
	bridge *bridge.Bridge
}

func Register(registry *tools.Registry, b *bridge.Bridge) {
	registry.Register(registrant{bridge: b})
}

// Tools registers no tool of its own: the device parameter goes on the tools that declare they can act on the user's computer.
func (registrant) Tools() []tools.Def { return nil }

// Device returns the user's computer session's tools can act on, or nil. parent names the session a delegated session runs for.
func (r registrant) Device(cfg *config.Config, session, parent string) *prompt.Device {
	return r.bridge.Device(cfg, session, parent)
}

// Route runs a device="user" call on the user's computer once the user allows it. next runs the tool's own handler.
func (r registrant) Route(ctx context.Context, call *tools.Call, screen bool, summary, detail string, next func(ctx context.Context) string) string {
	return r.bridge.Route(ctx, call, screen, summary, detail, next)
}
