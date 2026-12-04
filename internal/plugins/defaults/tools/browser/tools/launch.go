package tools

import (
	"context"
	"errors"
	"maps"

	"github.com/nickheyer/icebath/v2/internal/browser"
	"github.com/nickheyer/icebath/v2/internal/config"
)

// The launcher of the browser tools as the browser host offers it to other features, such as a meeting bot that needs a Chromium of its
// own: started, kept, reaped and stopped as the browsers of the tools are
type launching struct {
	r *registrant
}

func (launching) Providers() []browser.Provider { return nil }

func (launching) Pages() []browser.Page { return nil }

// Starts or reuses the Chromium of the key: on the kept folder the launch names, otherwise on a throwaway one, in the environment of the
// browsers of the tools with the launch's own variables over it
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

// The launcher as the browser host takes it, for the plugin to register
func (b *Browser) Launcher() browser.Registrant {
	return launching{r: b.r}
}
