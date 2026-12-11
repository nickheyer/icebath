package prompt

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/device/bridge"
	"github.com/nickheyer/icebath/v2/internal/prompt"
)

type registrant struct {
	bridge *bridge.Bridge
}

func Register(registry *prompt.Registry, b *bridge.Bridge) {
	registry.Register(registrant{bridge: b})
}

// Sections adds the "User's computer" section for a session whose tools can act on the user's own computer. It appears only when the
// offered tools actually take device="user", so the model is never told about a computer it cannot reach.
func (r registrant) Sections(_ context.Context, env *prompt.Env) ([]prompt.Section, error) {
	device, tools := r.device(env)
	if device == nil {
		return nil, nil
	}
	return []prompt.Section{{Tier: prompt.Kept, Name: "user's computer", Text: device.Block(tools)}}, nil
}

// Key keys a built prompt to the computer it describes: another computer, a changed one, or one that came or went rebuilds the prompt,
// while the client switching between asking and always allowing does not.
func (r registrant) Key(env *prompt.Env) string {
	device, tools := r.device(env)
	if device == nil {
		return ""
	}
	return strings.Join([]string{"device", device.Fingerprint(), device.Host, strings.Join(tools, ",")}, "\x1f")
}

// device returns the computer env's session can act on and the tools that take device="user", or nil.
func (r registrant) device(env *prompt.Env) (*prompt.Device, []string) {
	if env == nil || env.Config == nil {
		return nil, nil
	}
	tools := env.DeviceTools()
	if len(tools) == 0 {
		return nil, nil
	}
	device := r.bridge.Device(env.Config, env.SessionID, "")
	if device == nil {
		return nil, nil
	}
	return device, tools
}
