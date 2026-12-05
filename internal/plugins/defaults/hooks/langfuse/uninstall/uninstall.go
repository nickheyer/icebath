package uninstall

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
)

type left struct {
	config *config.Config
	mu     sync.Mutex
	// sent maps each profile to the Langfuse address it sent traces to, as read by the last plan before an uninstall.
	sent map[string]string
}

// Register adds Langfuse's registrant. Langfuse creates nothing on this computer outside the profile folders. Its traces stay in the
// user's Langfuse project, which the uninstall's account notes.
func Register(registry *uninstall.Registry, cfg *config.Config) {
	registry.Register(&left{config: cfg, sent: map[string]string{}})
}

// Leftovers returns nothing to remove. It notes the profiles that send traces, so the account can mention them after their settings are
// removed.
func (l *left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	names, err := profile.Names(l.config)
	if err != nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, name := range names {
		if target := traces.Of(l.config.In(name)); target.Enabled {
			l.sent[name] = target.Shown
		}
	}
	return nil
}

// Told returns where the traces of each removed profile remain.
func (l *left) Told(scope uninstall.Scope) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, name := range slices.Sorted(maps.Keys(l.sent)) {
		if scope.Takes(uninstall.Data, name) {
			out = append(out, "Traces from profile "+name+" remain in Langfuse at "+l.sent[name]+".")
		}
	}
	return out
}
