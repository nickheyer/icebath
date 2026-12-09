package proc

import (
	"os"
	"sync"
	"sync/atomic"
)

// A request of the service manager that runs this process, as attend answers it
type control int

const (
	// The service manager asks which phase the program is in
	interrogate control = iota
	// The service manager asks the program to stop, for a stop of the service or for the shutdown of the computer
	halt
)

// Where the program that the service manager runs stands, as attend reports it
type phase int

const (
	// The program is about to run
	starting phase = iota
	// The program runs
	serving
	// The service manager asked the program to stop, and the program has not ended yet
	halting
)

// Closed once the service manager that runs this process asked it to stop
var stopping = make(chan struct{})

// Guards the close of a stop channel, which a request of the service manager and the end of its dispatcher can both close
var shutting sync.Mutex

// Tells the service manager that runs this process that the process stopped, and returns once the service manager took the report or a
// bound passed. Set while a Windows service runs the program, nil on every other system
var leaving atomic.Pointer[func()]

// Closed once the service manager that runs this process asked it to stop, or once its dispatcher ended while the program ran. Only a
// Windows service is asked this way, so on every other system the channel stays open
func Stopping() <-chan struct{} {
	return stopping
}

// Ends the process with the code. When the service manager that runs the process asked it to stop, the service manager hears first that
// the process stopped, so the end is the stop it asked for and never a failure that the recovery actions of the service answer with a
// restart. Any other end stays a failure to the service manager, which starts the server again after the startup watchdog's exit
func Exit(code int) {
	depart(stopping)
	os.Exit(code)
}

// Tells the service manager that the process stopped once the stop channel closed and a report is set. Does nothing otherwise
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

// Closes the stop channel unless it is closed already
func shut(stopped chan struct{}) {
	shutting.Lock()
	defer shutting.Unlock()
	select {
	case <-stopped:
	default:
		close(stopped)
	}
}

// Runs the program for a service manager and answers its requests until the program returned. attend reports starting, runs the program
// on a goroutine of its own and reports serving. A request that kind does not know gets no answer. interrogate is answered with the phase
// the program is in. halt closes stopped, which the program ends on, the first time and reports halting each time. A closed requests
// channel is read no more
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
