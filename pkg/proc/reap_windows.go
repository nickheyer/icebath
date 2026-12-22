//go:build windows

package proc

import (
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

// Maximum wait to deliver the final Stopped status to the Windows service dispatcher.
const farewellBound = 5 * time.Second

var consoleHandler = windows.NewLazySystemDLL("kernel32.dll").NewProc("SetConsoleCtrlHandler")

// service adapts program to the Windows svc.Handler interface.
type service struct {
	program func()
	// Closed when the service manager requests a stop.
	stopped chan struct{}
	// Set once Execute begins running the service.
	entered atomic.Bool
}

// Hold does nothing on Windows, where Main reserves no thread.
func Hold() (release func()) {
	return func() {}
}

// Main runs program directly, or via the Windows service control dispatcher when launched as a service.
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
		stopped: stopping(),
	}
	err := svc.Run("", s)
	if !s.entered.Load() {
		// If svc.Run failed before entering Execute, run directly; otherwise exit so SCM recovery can handle restart.
		if err != nil {
			program()
		}
		return
	}
	// If svc.Run returned before program finished, signal stop and wait for shutdown.
	select {
	case <-ended:
	default:
		shut(s.stopped)
		<-ended
	}
}

// console registers a control handler that suppresses user logoff events and defers shutdown to SCM.
func console() {
	if consoleHandler.Find() != nil {
		return
	}
	consoleHandler.Call(windows.NewCallback(consoleEvent), 1)
}

// consoleEvent ignores user logoff, blocks on machine shutdown so SCM stop can complete, and delegates other events.
func consoleEvent(event uintptr) uintptr {
	switch event {
	case windows.CTRL_LOGOFF_EVENT:
		return 1
	case windows.CTRL_SHUTDOWN_EVENT:
		select {}
	}
	return 0
}

// Execute implements svc.Handler, reporting service lifecycle transitions to SCM.
func (s *service) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	s.entered.Store(true)
	// Serialize status updates; farewell acquires gate permanently on exit.
	gate := make(chan struct{}, 1)
	bye := func() { farewell(status, gate, farewellBound) }
	leaving.Store(&bye)
	defer leaving.Store(nil)
	attend(s.program, requests, asked, func(p phase) {
		gate <- struct{}{}
		status <- told(p)
		<-gate
	}, s.stopped)
	return false, 0
}

// asked maps Windows SCM ChangeRequest commands to internal control actions.
func asked(r svc.ChangeRequest) (control, bool) {
	switch r.Cmd {
	case svc.Interrogate:
		return interrogate, true
	case svc.Stop, svc.Shutdown:
		return halt, true
	}
	return 0, false
}

// told translates internal service phases into Windows svc.Status values.
func told(p phase) svc.Status {
	switch p {
	case starting:
		return svc.Status{State: svc.StartPending}
	case serving:
		return svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	}
	return svc.Status{State: svc.StopPending}
}

// farewell sends two Stopped status updates to SCM within bound and retains the gate lock.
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

// Adopt is a no-op on Windows and returns Unadopted.
func Adopt() (Reaping, error) {
	return Unadopted, nil
}

// Adopted returns Unadopted, 0 on Windows.
func Adopted() (Reaping, int64) {
	return Unadopted, 0
}

// Sweep is a no-op on Windows and returns 0.
func Sweep(time.Duration) int {
	return 0
}

// Unreaped returns 0 on Windows.
func Unreaped(int) int {
	return 0
}

// Command returns "" on Windows.
func Command(int) string {
	return ""
}
