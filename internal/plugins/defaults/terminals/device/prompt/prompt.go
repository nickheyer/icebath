package prompt

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/device/bridge"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/toolsearch"
)

type registrant struct {
	bridge *bridge.Bridge
	tools  *tools.Registry
}

func Register(registry *prompt.Registry, b *bridge.Bridge, offered *tools.Registry) {
	registry.Register(registrant{bridge: b, tools: offered})
}

// Sections adds the "User's computer" section for a session whose tools can act on the user's own computer. It appears only when the
// offered tools actually take device="user", so the model is never told about a computer it cannot reach.
func (r registrant) Sections(_ context.Context, env *prompt.Env) ([]prompt.Section, error) {
	device, names := r.device(env)
	if device == nil {
		return nil, nil
	}
	return []prompt.Section{{Tier: prompt.Kept, Name: "user's computer", Text: device.Block(names)}}, nil
}

// Key keys a built prompt to the computer it describes: another computer, a changed one, or one that came or went rebuilds the prompt,
// while the client switching between asking and always allowing does not.
func (r registrant) Key(env *prompt.Env) string {
	device, names := r.device(env)
	if device == nil {
		return ""
	}
	return strings.Join([]string{"device", device.Fingerprint(), device.Host, strings.Join(names, ",")}, "\x1f")
}

// device returns the computer env's session can act on and the tools that take device="user", including device-capable tools deferred
// behind tool_search, or nil.
func (r registrant) device(env *prompt.Env) (*prompt.Device, []string) {
	if env == nil || env.Config == nil {
		return nil, nil
	}
	device := r.bridge.Device(env.Config, env.SessionID, "")
	if device == nil {
		return nil, nil
	}
	names := env.DeviceTools()
	if r.tools != nil && slices.Contains(env.Tools, toolsearch.CallTool) {
		var deferred []string
		for _, def := range r.tools.Permitted(&tools.Env{Config: env.Config, Cwd: env.Cwd, Platform: env.Platform, OneShot: env.OneShot,
			Device: device}) {
			if def.Device == nil || slices.Contains(names, def.Name) || env.Focus && def.Unfocused ||
				def.Device.Screen && !device.ComputerUse {
				continue
			}
			deferred = append(deferred, def.Name)
		}
		slices.SortFunc(deferred, cmp.Compare[string])
		names = append(names, deferred...)
	}
	if len(names) == 0 {
		return nil, nil
	}
	return device, names
}
