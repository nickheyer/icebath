package nemorelay

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runner"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/status"
)

// Registers NeMo Relay: the user's own plugins see every prompt, reply, model request and tool call in a profile's sessions and can change
// them. The package manager installs a Python set, and the interpreter from that set runs the plugins on a bridge icebath ships, with one
// runtime per profile. They follow the hook points, with one pipeline around every tool call and another around every model request on
// the wire
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	packages.Register(registries.Packages)
	relays := runtimes.New(registries.Config, registries.Packages, registries.Terminal)
	hooks.Register(registries.Hooks, relays)
	registerTools(registries.Tools, relays)
	registerTransport(registries.Transport, relays)
	runner.Register(registries.Runner, relays)
	server.Register(registries.Server, registries.Config, relays)
	slash.Register(registries.Slash, registries.Config, relays)
	doctor.Register(registries.Doctor, relays)
	status.Register(registries.Status, relays)
	security.Register(registries.Security, relays)
	monitoring.Register(registries.Monitoring, relays)
	registerBackup(registries.Backup)
}
