package rooms

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/turns"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// The runtime of the rooms looks at them while the server runs and has the replies their members owe answered as runs of the source of
// rooms. Its replies of a profile stop before that profile's folder moves or goes, and all of them as icebath stops. The syncs of the
// rooms shared with peers run beside it, and the results of runs are delivered into the rooms hosted here
func registerRunner(registry *runner.Registry, runtime *turns.Runtime, store *room.Store, verbs *server.Verbs) {
	registry.Register(runtime)
	registry.Register(verbs.Pump())
	registry.Register(deliverer{store: store, verbs: verbs})
}
