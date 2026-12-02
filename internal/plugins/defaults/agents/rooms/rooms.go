package rooms

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/api"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/peers"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/profile"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/runner"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/seats"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/turns"
)

// Rooms, where several profiles, of this computer and of its peers, answer one person together, each as a member in its turn: the
// settings of their discussions, the store every profile shares, the runtime that has the replies members owe answered as runs of their
// profiles through the runner host or at the icebath of a member elsewhere, the rooms as a screen, a chat and a program reach them, the
// syncs of the rooms shared with peers, /rooms, the rooms over the HTTP API with the seats other icebaths give the profiles here, what
// becomes of a profile's seats and shares as it is renamed or deleted, what counts on a peer, the checks and the report of all of it,
// the Rooms screen and what a backup keeps of them
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	host := registries.Runner.Host()
	reach := registries.Peers.Host()
	store := room.New(registries.Config, host)
	runtime := turns.New(registries.Config, store, host, registries.Terminal.Host(), registries.Approvals.Host(), registries.Hooks.Host(),
		reach)
	verbs := server.Register(registries.Server, registries.Config, store, runtime, host, reach)
	runner.Register(registries.Runner, runtime, verbs.Pump())
	hooks.Register(registries.Hooks)
	seated := seats.New(registries.Config, store, host, registries.Terminal.Host(), registries.Approvals.Host())
	slash.Register(registries.Slash, verbs)
	api.Register(registries.API, verbs, seated)
	profile.Register(registries.Profile, registries.Config, store)
	peers.Register(registries.Peers, store)
	doctor.Register(registries.Doctor, store, host)
	status.Register(registries.Status, store)
	app.Register(registries.App)
	backup.Register(registries.Backup, store)
}
