package rooms

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/api"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/profile"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/seats"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/status"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/turns"
)

// Register wires up the Rooms plugin across config, store, turn runtime, RPC/HTTP APIs, slash commands, diagnostics, and backup.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	host := registries.Runner.Host()
	reach := registries.Peers.Host()
	store := room.New(registries.Config, host)
	registries.Auxiliary.Register(turns.Router{})
	runtime := turns.New(registries.Config, store, host, registries.Terminal.Host(), registries.Approvals.Host(), registries.Hooks.Host(),
		reach, turns.Helpers{Tasks: registries.Auxiliary, Providers: registries.Provider, Transports: registries.Transport,
			Credentials: registries.Credentials})
	// Associate this process key as the host authority for local members and attempts
	runtime.Keyed(registries.Sessions.Key)
	verbs := server.Register(registries.Server, registries.Config, store, runtime, host, reach)
	registerRunner(registries.Runner, runtime, store, verbs)
	registerHooks(registries.Hooks)
	seated := seats.New(registries.Config, store, host, registries.Terminal.Host(), registries.Approvals.Host())
	registerSlash(registries.Slash, verbs)
	api.Register(registries.API, verbs, seated)
	profile.Register(registries.Profile, registries.Config, store, runtime, seated)
	registerPeers(registries.Peers, store)
	doctor.Register(registries.Doctor, store, host)
	status.Register(registries.Status, store)
	registerBackup(registries.Backup, store)
}
