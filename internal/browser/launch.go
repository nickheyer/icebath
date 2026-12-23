package browser

import (
	"context"
	"errors"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Launch configures a local Chromium launch for an external feature.
type Launch struct {
	// Key deduplicates launches within this process.
	Key string
	// Folder specifies a persistent user data directory (empty creates a temporary one).
	Folder string
	// Headed shows a browser window when a display is available.
	Headed bool
	// Args appends extra command-line flags.
	Args []string
	// Env overlays environment variables on top of the profile environment.
	Env map[string]string
	// Timeout overrides the default launch timeout when positive.
	Timeout time.Duration
}

// Launched describes a running Chromium instance launched for a feature.
type Launched struct {
	Endpoint string
	PID      int
}

// Launcher manages local Chromium processes for features.
type Launcher interface {
	Launch(ctx context.Context, cfg *config.Config, launch Launch) (*Launched, error)
	// Halt stops the Chromium process launched under key without deleting its profile directory.
	Halt(cfg *config.Config, key string)
}

// launcher returns the first registered Launcher across nested registries.
func (r *Registry) launcher() Launcher {
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			if found := nested.launcher(); found != nil {
				return found
			}
			continue
		}
		if launcher, ok := registrant.(Launcher); ok {
			return launcher
		}
	}
	return nil
}

// Launch starts a local Chromium instance via the registered Launcher.
func (b *Browser) Launch(ctx context.Context, cfg *config.Config, launch Launch) (*Launched, error) {
	launcher := b.launcher()
	if launcher == nil {
		return nil, errors.New("No Chromium launcher is registered in this icebath instance (requires the browser tools plugin).")
	}
	return launcher.Launch(ctx, cfg, launch)
}

// Halt stops a Chromium instance started under key.
func (b *Browser) Halt(cfg *config.Config, key string) {
	if launcher := b.launcher(); launcher != nil {
		launcher.Halt(cfg, key)
	}
}

// Launches reports whether a Chromium launcher is available.
func (b *Browser) Launches() bool {
	return b.launcher() != nil
}
