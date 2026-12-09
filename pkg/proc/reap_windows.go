//go:build windows

package proc

import (
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

// How long the report that the service stopped waits for its turn among the reports and for the dispatcher, which takes a report at once
// while it runs
const farewellBound = 5 * time.Second

var consoleHandler = windows.NewLazySystemDLL("kernel32.dll").NewProc("SetConsoleCtrlHandler")

// The Windows service that runs the program for the service manager
type service struct {
	program func()
	// Closed once the service manager asked the service to stop
	stopped chan struct{}
	// Set once the dispatcher started the service, so the program runs under it
	entered atomic.Bool
}

// Runs the program. A process that the Windows service manager started as a service hands the program to the service control
// dispatcher, which runs it as the service and tells the service manager how it stands. Any other process runs it itself. Returns once
// the program returned
func Main(program func()) {
	if is, err := svc.IsWindowsService(); err != nil || !is {
		program()
		return
	}
	ended := make(chan struct{})
	s := &service{
		program: func() {
			defer close(ended)
			console()
			program()
		},
		stopped: stopping,
	}
	err := svc.Run("", s)
	if !s.entered.Load() {
		// A dispatcher that could not start never ran the program, so the process runs it itself. A dispatcher that started and ended
		// without the service leaves the start to the recovery actions of the service, which the end of this process sets off
		if err != nil {
			program()
		}
		return
	}
	// The dispatcher ends after the program returned, unless the service manager refused a report. Then the program is told to stop as
	// for a stop of the service, and the process ends once it returned
	select {
	case <-ended:
	default:
		shut(s.stopped)
		<-ended
	}
}

// Keeps the console events of the service from the program, once the dispatcher started the service. Windows sends a service the logoff
// of each user and the shutdown of the computer, and the Go runtime hands both to a program as SIGTERM, which would stop the server
// whenever someone logs off. The service hears of the shutdown from the service manager. Windows calls the handler registered last
// first, so these events end here
func console() {
	if consoleHandler.Find() != nil {
		return
	}
	consoleHandler.Call(windows.NewCallback(consoleEvent), 1)
}

// Handles a console event of the service. A logoff is handled and the service goes on. The shutdown of the computer is held until the
// process ends, as the Go runtime holds it, because Windows ends the process once the handler returns and the stop that the service
// manager asks for meanwhile takes longer. Every other event goes on to the handler of the Go runtime
func consoleEvent(event uintptr) uintptr {
	switch event {
	case windows.CTRL_LOGOFF_EVENT:
		return 1
	case windows.CTRL_SHUTDOWN_EVENT:
		select {}
	}
	return 0
}

// Runs the program as the service, from the report that it starts to its end. The dispatcher tells the service manager that the service
// stopped once Execute returned, with no error
func (s *service) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	s.entered.Store(true)
	// One report at a time goes to the dispatcher, and the report that the service stopped keeps the turn for good
	gate := make(chan struct{}, 1)
	bye := func() { farewell(status, gate, farewellBound) }
	leaving.Store(&bye)
	attend(s.program, requests, asked, func(p phase) {
		gate <- struct{}{}
		status <- told(p)
		<-gate
	}, s.stopped)
	return false, 0
}

// What the request of the service manager asks of attend: interrogate for an interrogation, halt for a stop of the service and for the
// shutdown of the computer. false for every command the service does not accept
func asked(r svc.ChangeRequest) (control, bool) {
	switch r.Cmd {
	case svc.Interrogate:
		return interrogate, true
	case svc.Stop, svc.Shutdown:
		return halt, true
	}
	return 0, false
}

// The status the service manager hears for the phase: start pending, then running and taking a stop and the shutdown of the computer,
// then stop pending
func told(p phase) svc.Status {
	switch p {
	case starting:
		return svc.Status{State: svc.StartPending}
	case serving:
		return svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	}
	return svc.Status{State: svc.StopPending}
}

// Tells the dispatcher that the service stopped, ahead of an end of the process after a stop the service manager asked for. It takes the
// turn of the reports and keeps it, so no report of a phase follows, and reports twice: the dispatcher takes the second only once the
// service manager has the first. It gives up once the bound passed, because a dispatcher that ended takes no report
func farewell(status chan<- svc.Status, gate chan struct{}, bound time.Duration) {
	timer := time.NewTimer(bound)
	defer timer.Stop()
	select {
	case gate <- struct{}{}:
	case <-timer.C:
		return
	}
	for range 2 {
		select {
		case status <- svc.Status{State: svc.Stopped}:
		case <-timer.C:
			return
		}
	}
}

// Takes up no orphans, which only Linux hands to a process that asks
func Adopt() (Reaping, error) {
	return Unadopted, nil
}

// How this process takes up the processes orphaned below it, and how many it reaped: none here
func Adopted() (Reaping, int64) {
	return Unadopted, 0
}

// Ends nothing, as this process takes up no orphans
func Sweep(time.Duration) int {
	return 0
}

// How many processes whose parent is the one with the pid ended and wait for it to reap them: none this system tells of
func Unreaped(int) int {
	return 0
}

// Name of the program the process with the pid runs, which this system does not tell through a file: empty
func Command(int) string {
	return ""
}
