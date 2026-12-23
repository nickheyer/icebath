package rooms

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/turns"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// Registers the room turn runtime, peer sync pump, and runner delivery target with the runner host.
func registerRunner(registry *runner.Registry, runtime *turns.Runtime, store *room.Store, verbs *server.Verbs) {
	registry.Register(runtime)
	registry.Register(verbs.Pump())
	registry.Register(deliverer{store: store, verbs: verbs})
}
