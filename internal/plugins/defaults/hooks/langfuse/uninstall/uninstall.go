package uninstall

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
)

type left struct {
	config *config.Config
	mu     sync.Mutex
	// sent maps each profile to its configured Langfuse destination before uninstall.
	sent map[string]string
}

// Register registers the Langfuse uninstall contributor.
func Register(registry *uninstall.Registry, cfg *config.Config) {
	registry.Register(&left{config: cfg, sent: map[string]string{}})
}

// Leftovers records profiles with Langfuse enabled so post-uninstall output can note their remote data.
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

// Told returns messages noting that exported traces remain in the user's Langfuse projects.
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
