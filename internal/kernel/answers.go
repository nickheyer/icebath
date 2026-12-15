package kernel

import (
	"context"
	"fmt"
	"sync"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	doctorserver "github.com/nickheyer/icebath/v2/internal/doctor/server"
	statusserver "github.com/nickheyer/icebath/v2/internal/status/server"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// answersWait is the maximum time a window waits during startup for the server to register its ask streams.
const answersWait = 2 * time.Second

// answer starts the window-side doctor and status ask streams over conn so a remote server can
// query this window for local terminal checks and status sections. The streams run in running
// until ctx ends. answer waits until both streams register (or fail permanently), or until
// answersWait expires, so the frontend's initial report already includes terminal data. If the
// frontend does not register any terminal checks or sections, no stream is opened.
func (p *Program) answer(ctx context.Context, conn *connect.Client, running *sync.WaitGroup) {
	profile := func(name string) (*config.Config, error) {
		if name == "" {
			name = p.Config.Profile()
		}
		if !p.Config.Exists(name) {
			return nil, fmt.Errorf("profile %s does not exist in this window's settings folder (%s), so terminal information "+
				"cannot be read for it", name, fsx.Tilde(p.Config.Dir()))
		}
		return p.Config.In(name), nil
	}
	var registered sync.WaitGroup
	if dr := p.Registries.Doctor.Host(); dr != nil && dr.Terminal(p.Config) {
		registered.Add(1)
		running.Go(func() { doctorserver.Window(ctx, conn, dr, profile, registered.Done) })
	}
	if su := p.Registries.Status.Host(); su != nil && su.Terminal() {
		registered.Add(1)
		running.Go(func() { statusserver.Window(ctx, conn, su, profile, registered.Done) })
	}
	done := make(chan struct{})
	go func() {
		registered.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(answersWait):
	case <-ctx.Done():
	}
}
