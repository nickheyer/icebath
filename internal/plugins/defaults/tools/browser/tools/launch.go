package tools

import (
	"context"
	"errors"
	"maps"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

// launching implements browser.Registrant to launch, reuse, and stop dedicated Chromium instances.
type launching struct {
	r *registrant
}

func (launching) Providers() []browser.Provider { return nil }

func (launching) Pages() []browser.Page { return nil }

// Launch starts or reuses a Chromium instance for launch.Key in the specified or ephemeral profile directory.
func (l launching) Launch(ctx context.Context, cfg *config.Config, launch browser.Launch) (*browser.Launched, error) {
	env := l.r.childEnv(ctx, cfg)
	maps.Copy(env, launch.Env)
	headed := launch.Headed
	started, failure := l.r.launch(ctx, cfg, launch.Key, launchOptions{dir: launch.Folder, ephemeral: launch.Folder == "", headed: &headed,
		extra: launch.Args, env: env, timeout: launch.Timeout, bypass: true})
	if failure != "" {
		return nil, errors.New(failure)
	}
	return &browser.Launched{Endpoint: started.cdp, PID: started.pid}, nil
}

func (l launching) Halt(cfg *config.Config, key string) {
	l.r.stopBrowser(cfg, key)
}

// Launcher returns the browser.Registrant implementation for plugin registration.
func (b *Browser) Launcher() browser.Registrant {
	return launching{r: b.r}
}
