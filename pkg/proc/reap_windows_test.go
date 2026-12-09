//go:build windows

package proc

import (
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

// How long a test waits for the service to read a command, report a status or return
const serviceWait = 10 * time.Second

// An interrogation asks for the phase, a stop of the service and the shutdown of the computer halt, and every command the service does
// not accept is no request of attend
func TestTheCommandsOfTheServiceManager(t *testing.T) {
	for _, c := range []struct {
		cmd   svc.Cmd
		want  control
		known bool
	}{
		{svc.Interrogate, interrogate, true},
		{svc.Stop, halt, true},
		{svc.Shutdown, halt, true},
		{svc.Pause, 0, false},
		{svc.Continue, 0, false},
		{svc.ParamChange, 0, false},
		{svc.NetBindAdd, 0, false},
		{svc.NetBindRemove, 0, false},
		{svc.NetBindEnable, 0, false},
		{svc.NetBindDisable, 0, false},
		{svc.DeviceEvent, 0, false},
		{svc.HardwareProfileChange, 0, false},
		{svc.PowerEvent, 0, false},
		{svc.SessionChange, 0, false},
		{svc.PreShutdown, 0, false},
	} {
		if got, known := asked(svc.ChangeRequest{Cmd: c.cmd}); got != c.want || known != c.known {
			t.Errorf("command %d asks %d, %t; want %d, %t", c.cmd, got, known, c.want, c.known)
		}
	}
}

// Starting is start pending, serving is running and taking a stop and the shutdown of the computer, halting is stop pending
func TestTheStatusOfEachPhase(t *testing.T) {
	for _, c := range []struct {
		p    phase
		want svc.Status
	}{
		{starting, svc.Status{State: svc.StartPending}},
		{serving, svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}},
		{halting, svc.Status{State: svc.StopPending}},
	} {
		if got := told(c.p); got != c.want {
			t.Errorf("phase %d is told as %+v; want %+v", c.p, got, c.want)
		}
	}
}

// Execute over the channels of a dispatcher reports start pending and running, answers an interrogation with running, answers a command
// the service does not accept with nothing, reports stop pending on a stop, and returns false, 0 once the program ended on the stop. The
// report of the stop it sets for Exit then tells the dispatcher twice that the service stopped
func TestTheServiceRunsFromStartPendingToItsEnd(t *testing.T) {
	defer leaving.Store(nil)
	stopped := make(chan struct{})
	s := &service{program: func() { <-stopped }, stopped: stopped}
	requests := make(chan svc.ChangeRequest)
	status := make(chan svc.Status, 8)
	type result struct {
		specific bool
		code     uint32
	}
	returned := make(chan result, 1)
	go func() {
		specific, code := s.Execute(nil, requests, status)
		returned <- result{specific, code}
	}()
	hear := func(want svc.Status) {
		t.Helper()
		select {
		case got := <-status:
			if got != want {
				t.Fatalf("the service reported %+v; want %+v", got, want)
			}
		case <-time.After(serviceWait):
			t.Fatalf("the service reported nothing; want %+v", want)
		}
	}
	send := func(cmd svc.Cmd) {
		t.Helper()
		select {
		case requests <- svc.ChangeRequest{Cmd: cmd}:
		case <-time.After(serviceWait):
			t.Fatalf("the service did not read command %d", cmd)
		}
	}
	up := svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	hear(svc.Status{State: svc.StartPending})
	hear(up)
	if !s.entered.Load() {
		t.Error("Execute runs the program without marking the service entered")
	}
	send(svc.Interrogate)
	hear(up)
	send(svc.Pause)
	send(svc.Stop)
	hear(svc.Status{State: svc.StopPending})
	select {
	case r := <-returned:
		if r.specific || r.code != 0 {
			t.Errorf("Execute returned %t, %d; want false, 0", r.specific, r.code)
		}
	case <-time.After(serviceWait):
		t.Fatal("Execute did not return once the program ended on the stop")
	}
	if len(status) > 0 {
		t.Errorf("the service reported %+v after stop pending", <-status)
	}
	bye := leaving.Load()
	if bye == nil {
		t.Fatal("Execute set no report of the stop for Exit")
	}
	(*bye)()
	hear(svc.Status{State: svc.Stopped})
	hear(svc.Status{State: svc.Stopped})
}

// The report that the service stopped gives up once the bound passed, while a report of a phase holds the turn and when no dispatcher
// takes it, and otherwise reports stopped twice. Once it has the turn it keeps it
func TestTheFarewellGivesUpOnceTheBoundPassed(t *testing.T) {
	gate := make(chan struct{}, 1)
	gate <- struct{}{}
	status := make(chan svc.Status, 2)
	farewell(status, gate, time.Millisecond)
	if len(status) > 0 {
		t.Errorf("the farewell reported %+v while a report of a phase held the turn", <-status)
	}
	<-gate
	farewell(make(chan svc.Status), gate, time.Millisecond)
	if len(gate) != 1 {
		t.Error("the farewell gave the turn back after no dispatcher took its report")
	}
	<-gate
	farewell(status, gate, serviceWait)
	if len(status) != 2 {
		t.Fatalf("the farewell made %d reports; want 2", len(status))
	}
	for range 2 {
		if got := <-status; got != (svc.Status{State: svc.Stopped}) {
			t.Errorf("the farewell reported %+v; want stopped", got)
		}
	}
	if len(gate) != 1 {
		t.Error("the farewell gave the turn back after its reports")
	}
}

// A logoff is handled so the service goes on, the shutdown of the computer is held, and every other console event goes on to the Go
// runtime. kernel32.dll has the call that registers the handler
func TestTheConsoleEventsOfTheService(t *testing.T) {
	if err := consoleHandler.Find(); err != nil {
		t.Fatalf("kernel32.dll has no SetConsoleCtrlHandler: %v", err)
	}
	held := make(chan uintptr, 1)
	go func() { held <- consoleEvent(windows.CTRL_SHUTDOWN_EVENT) }()
	if got := consoleEvent(windows.CTRL_LOGOFF_EVENT); got != 1 {
		t.Errorf("the logoff of a user gives %d; want 1, handled", got)
	}
	for _, event := range []uintptr{windows.CTRL_C_EVENT, windows.CTRL_BREAK_EVENT, windows.CTRL_CLOSE_EVENT} {
		if got := consoleEvent(event); got != 0 {
			t.Errorf("console event %d gives %d; want 0, left to the Go runtime", event, got)
		}
	}
	select {
	case got := <-held:
		t.Errorf("the shutdown of the computer returned %d; want it held until the process ends", got)
	default:
	}
}

// A process that no service manager started runs the program itself, and Main returns once the program returned
func TestMainRunsTheProgramOfAProcessThatIsNoService(t *testing.T) {
	ran := false
	Main(func() { ran = true })
	if !ran {
		t.Error("Main returned without running the program")
	}
}
