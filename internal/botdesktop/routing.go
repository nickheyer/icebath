package botdesktop

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// Variables a running local desktop gives the agent's commands so the GUI programs they start open on its screen. The desktop's XDG
// folders stay out: they hold its private settings store, and any program started from a shell would read its configuration there.
var routedVariables = []string{"DISPLAY", "XAUTHORITY", "DBUS_SESSION_BUS_ADDRESS"}

// waylandDisplay is withheld from commands while the desktop supplies its X11 display, because a leaked Wayland socket flips GTK and
// Chromium onto the user's own screen.
const waylandDisplay = "WAYLAND_DISPLAY"

// routing points the GUI programs that the agent's terminal commands start on this computer at the profile's running agent desktop. It
// supplies the variables per command, so only the terminal tool's commands and background processes see the desktop: a line the user
// types, a shell hook, an MCP server or a language server keeps the user's own display and session bus. It only reads the published
// state, so a plain command never counts as screen use and the idle stop stays effective.
type routing struct {
	desktop *Desktop
}

func (routing) Backends() []terminal.Backend { return nil }

// SessionNames returns the display variables routing may set or unset, so the shell resolves them for each command and never keeps a
// desktop's display in its saved state after the desktop stops.
func (routing) SessionNames(*config.Config) []string {
	return append(append([]string(nil), routedVariables...), waylandDisplay)
}

// SessionSupplies returns the running local desktop's display, Xauthority file and session bus address for a command that runs on this
// computer, and unsets WAYLAND_DISPLAY with them. It returns nothing while the desktop is stopped, runs inside the terminal sandbox, or
// commands run in a sandbox, so the user's own display passes through untouched.
func (r routing) SessionSupplies(_ context.Context, cfg *config.Config, _ string) (map[string]string, []string) {
	published := r.published(cfg)
	if published["DISPLAY"] == "" {
		return nil, nil
	}
	set := make(map[string]string, len(routedVariables))
	for _, name := range routedVariables {
		if value := published[name]; value != "" {
			set[name] = value
		}
	}
	return set, []string{waylandDisplay}
}

// published returns the variables the local desktop launcher published, or nothing when the desktop is not valid for a process started
// on this computer: unsupported here, a hosted profile, placed inside the terminal sandbox, stopped, or serving commands that run in a
// sandbox.
func (r routing) published(cfg *config.Config) map[string]string {
	if _, hosted := terminal.Hosted(cfg); hosted || !Supported() || readMarker(cfg) != nil || r.desktop.Resolve(cfg).Backend != "local" {
		return nil
	}
	_, alive := live(cfg)
	return localPublished(cfg, alive)
}
