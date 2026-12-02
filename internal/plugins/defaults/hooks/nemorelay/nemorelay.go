package nemorelay

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/backup"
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
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/tools"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/transport"
)

// NeMo Relay: plugins of the person's that see every prompt, reply, model request and tool call of a profile's sessions and may change them,
// run by the interpreter of the Python set the package manager installs on a bridge icebath carries, one runtime a profile, following the
// hook points, with a pipeline around every tool call and one around every model request on the wire
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	packages.Register(registries.Packages)
	relays := runtimes.New(registries.Config, registries.Packages, registries.Terminal)
	hooks.Register(registries.Hooks, relays)
	tools.Register(registries.Tools, relays)
	transport.Register(registries.Transport, relays)
	runner.Register(registries.Runner, relays)
	server.Register(registries.Server, registries.Config, relays)
	slash.Register(registries.Slash, registries.Config, relays)
	app.Register(registries.App)
	doctor.Register(registries.Doctor, relays)
	status.Register(registries.Status, relays)
	security.Register(registries.Security, relays)
	monitoring.Register(registries.Monitoring, relays)
	backup.Register(registries.Backup)
}
