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
	// Address of the Langfuse each profile sent its traces to, as the last look before an uninstall found them
	sent map[string]string
}

// Langfuse leaves nothing on this computer outside the folders of the profiles; what it sent stays in the person's Langfuse project, which
// the account of an uninstall says
func Register(registry *uninstall.Registry, cfg *config.Config) {
	registry.Register(&left{config: cfg, sent: map[string]string{}})
}

// Nothing to remove; the profiles that send traces are noted, so the account names them once their settings are gone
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

// Where the traces of the profiles whose data went still are
func (l *left) Told(scope uninstall.Scope) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, name := range slices.Sorted(maps.Keys(l.sent)) {
		if scope.Takes(uninstall.Data, name) {
			out = append(out, "The traces the profile "+name+" sent stay in its Langfuse project at "+l.sent[name]+". Delete them there.")
		}
	}
	return out
}
