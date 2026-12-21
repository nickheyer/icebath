package kernel

import (
	"context"
	"sync"
	"time"

	"connectrpc.com/connect/v2"

	doctorserver "github.com/nickheyer/icebath/v2/internal/doctor/server"
	"github.com/nickheyer/icebath/v2/internal/server"
	statusserver "github.com/nickheyer/icebath/v2/internal/status/server"
)

// answersWait is the maximum time a window waits during startup for the server to register its ask streams.
const answersWait = 2 * time.Second

// answer starts answering the server's doctor and status asks over conn with the frontend's own checks and sections, for each kind
// negotiated in the hello. The streams run in running until ctx ends. With own set, conn reaches the server inside this process, and
// opening a stream there returns before the server has recorded it. answer then waits for each stream to be recorded, up to
// answersWait, so the frontend's first doctor or status call already includes the window's part.
func (p *Program) answer(ctx context.Context, conn *connect.Client, own bool, said helloResult, running *sync.WaitGroup) {
	window := ""
	if p.window != nil {
		window = p.window.ID()
	}
	waiting, stop := context.WithTimeout(ctx, answersWait)
	defer stop()
	var recorded sync.WaitGroup
	start := func(run func(ready func()), await func(context.Context, string) error) {
		opened := make(chan struct{})
		// A refused stream is never recorded, so the wait ends when the run ends.
		recording, ended := context.WithCancel(waiting)
		running.Go(func() {
			defer ended()
			run(func() { close(opened) })
		})
		recorded.Go(func() {
			select {
			case <-opened:
			case <-recording.Done():
				return
			}
			if own && await != nil && window != "" {
				_ = await(recording, window)
			}
		})
	}
	if checks := doctorChecks(p.front); checks != nil && said.handles(server.RequestDoctor) {
		start(func(ready func()) { doctorserver.Window(ctx, conn, checks, ready) }, p.waitDoctorWindow)
	}
	if sections := statusSections(p.front); sections != nil && said.handles(server.RequestStatus) {
		start(func(ready func()) { statusserver.Window(ctx, conn, sections, ready) }, p.waitStatusWindow)
	}
	recorded.Wait()
}
