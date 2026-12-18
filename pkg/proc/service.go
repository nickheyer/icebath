package proc

import (
	"os"
	"sync"
	"sync/atomic"
)

// Control request sent by the service manager.
type control int

const (
	// Status query from the service manager.
	interrogate control = iota
	// Stop or system shutdown request.
	halt
)

// Lifecycle phase reported to the service manager.
type phase int

const (
	// Service initialization in progress.
	starting phase = iota
	// Service is active and handling requests.
	serving
	// Shutdown requested; waiting for program exit.
	halting
)

// stopping returns the channel closed when the service manager requests shutdown, made on its first use.
var stopping = sync.OnceValue(func() chan struct{} { return make(chan struct{}) })

// Serializes closing a stop channel.
var shutting sync.Mutex

// Callback registered under a Windows service to send the final Stopped report before Exit.
var leaving atomic.Pointer[func()]

// Stopping returns a channel that closes when the Windows service manager requests shutdown.
func Stopping() <-chan struct{} {
	return stopping()
}

// Exit sends a final Stopped notification to the Windows service manager on requested shutdown, preventing recovery restarts.
func Exit(code int) {
	depart(stopping())
	os.Exit(code)
}

// depart invokes the exit report callback if stopped is already closed.
func depart(stopped <-chan struct{}) {
	select {
	case <-stopped:
	default:
		return
	}
	if tell := leaving.Load(); tell != nil {
		(*tell)()
	}
}

// shut closes stopped idempotently under shutting.
func shut(stopped chan struct{}) {
	shutting.Lock()
	defer shutting.Unlock()
	select {
	case <-stopped:
	default:
		close(stopped)
	}
}

// attend runs program while processing service control requests until program returns.
// Unknown requests are ignored; halt closes stopped once and reports halting.
func attend[R any](program func(), requests <-chan R, kind func(R) (control, bool), report func(phase), stopped chan struct{}) {
	report(starting)
	done := make(chan struct{})
	go func() {
		defer close(done)
		program()
	}()
	now := serving
	report(now)
	for {
		select {
		case <-done:
			return
		case request, open := <-requests:
			if !open {
				requests = nil
				continue
			}
			what, known := kind(request)
			if !known {
				continue
			}
			if what == halt {
				shut(stopped)
				now = halting
			}
			report(now)
		}
	}
}
