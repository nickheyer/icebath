package browser

import (
	"context"
	"errors"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// What starts a Chromium of this machine for a feature's own work, such as a meeting bot's, beside the browsers of the browser tools
type Launch struct {
	// Names the browser among the launches of this process: a launch under a key whose browser runs answers that browser
	Key string
	// Profile folder kept between launches, such as one a person signed in to; a throwaway one made for the launch when empty
	Folder string
	// The window shows where the computer has a display
	Headed bool
	// Flags beside those every launch takes
	Args []string
	// Variables of the environment Chromium runs in over the profile's own
	Env map[string]string
	// Longest the start may take, the browser's own limit when zero
	Timeout time.Duration
}

// A Chromium started for a feature: where its DevTools answer, and its process
type Launched struct {
	Endpoint string
	PID      int
}

// Registrant that starts Chromium for other features, the browser tools, whose launcher keeps, reaps and stops every Chromium of this
// machine; one that only brings this ability implements Providers and Pages returning nil
type Launcher interface {
	Launch(ctx context.Context, cfg *config.Config, launch Launch) (*Launched, error)
	// Stops the Chromium of the key, a kept profile folder left as it is
	Halt(cfg *config.Config, key string)
}

// The first registrant that starts Chromium, those of nested registries in their place; nil when none does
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

// Starts a Chromium of this machine for a feature, through the launcher of the browser tools
func (b *Browser) Launch(ctx context.Context, cfg *config.Config, launch Launch) (*Launched, error) {
	launcher := b.launcher()
	if launcher == nil {
		return nil, errors.New("Nothing in this icebath starts Chromium: the browser tools do, and they are not part of it.")
	}
	return launcher.Launch(ctx, cfg, launch)
}

// Stops the Chromium a feature started under the key
func (b *Browser) Halt(cfg *config.Config, key string) {
	if launcher := b.launcher(); launcher != nil {
		launcher.Halt(cfg, key)
	}
}

// Whether something in this icebath starts Chromium for features
func (b *Browser) Launches() bool {
	return b.launcher() != nil
}
