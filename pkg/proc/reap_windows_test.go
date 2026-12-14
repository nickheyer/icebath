//go:build windows

package proc

import (
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

// Timeout for service state transitions in tests.
const serviceWait = 10 * time.Second

// Verify SCM command mapping for accepted and unsupported commands.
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
			t.Errorf("asked(%d) = %d, %t; want %d, %t", c.cmd, got, known, c.want, c.known)
		}
	}
}

// Verify phase-to-svc.Status translation.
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
			t.Errorf("told(%d) = %+v; want %+v", c.p, got, c.want)
		}
	}
}

// Verify Execute status transitions, stop handling, and exit callback registration.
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
				t.Fatalf("got status %+v; want %+v", got, want)
			}
		case <-time.After(serviceWait):
			t.Fatalf("timed out waiting for status %+v", want)
		}
	}
	send := func(cmd svc.Cmd) {
		t.Helper()
		select {
		case requests <- svc.ChangeRequest{Cmd: cmd}:
		case <-time.After(serviceWait):
			t.Fatalf("timed out sending command %d", cmd)
		}
	}
	up := svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	hear(svc.Status{State: svc.StartPending})
	hear(up)
	if !s.entered.Load() {
		t.Error("Execute did not set entered flag")
	}
	bye := leaving.Load()
	if bye == nil {
		t.Fatal("Execute did not set leaving callback")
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
		t.Fatal("Execute did not return after stop")
	}
	if leaving.Load() != nil {
		t.Fatal("Execute did not clear leaving callback on return")
	}
	if len(status) > 0 {
		t.Errorf("unexpected status %+v after StopPending", <-status)
	}
	(*bye)()
	hear(svc.Status{State: svc.Stopped})
	hear(svc.Status{State: svc.Stopped})
}

// Verify farewell respects timeout bounds and retains the status gate after completion.
func TestTheFarewellGivesUpOnceTheBoundPassed(t *testing.T) {
	gate := make(chan struct{}, 1)
	gate <- struct{}{}
	status := make(chan svc.Status, 2)
	farewell(status, gate, time.Millisecond)
	if len(status) > 0 {
		t.Errorf("farewell sent %+v while gate was locked", <-status)
	}
	<-gate
	farewell(make(chan svc.Status), gate, time.Millisecond)
	if len(gate) != 1 {
		t.Error("farewell released gate after send timeout")
	}
	<-gate
	farewell(status, gate, serviceWait)
	if len(status) != 2 {
		t.Fatalf("farewell sent %d reports; want 2", len(status))
	}
	for range 2 {
		if got := <-status; got != (svc.Status{State: svc.Stopped}) {
			t.Errorf("farewell sent %+v; want Stopped", got)
		}
	}
	if len(gate) != 1 {
		t.Error("farewell released gate after sending reports")
	}
}

// Verify consoleEvent handles logoff, blocks on shutdown, and passes other events through.
func TestTheConsoleEventsOfTheService(t *testing.T) {
	if err := consoleHandler.Find(); err != nil {
		t.Fatalf("SetConsoleCtrlHandler missing in kernel32.dll: %v", err)
	}
	held := make(chan uintptr, 1)
	go func() { held <- consoleEvent(windows.CTRL_SHUTDOWN_EVENT) }()
	if got := consoleEvent(windows.CTRL_LOGOFF_EVENT); got != 1 {
		t.Errorf("CTRL_LOGOFF_EVENT returned %d; want 1", got)
	}
	for _, event := range []uintptr{windows.CTRL_C_EVENT, windows.CTRL_BREAK_EVENT, windows.CTRL_CLOSE_EVENT} {
		if got := consoleEvent(event); got != 0 {
			t.Errorf("console event %d returned %d; want 0", event, got)
		}
	}
	select {
	case got := <-held:
		t.Errorf("CTRL_SHUTDOWN_EVENT returned %d; expected it to block", got)
	default:
	}
}

// Main runs program directly when not invoked by the Windows service manager.
func TestMainRunsTheProgramOfAProcessThatIsNoService(t *testing.T) {
	ran := false
	Main(func() { ran = true })
	if !ran {
		t.Error("Main returned without running the program")
	}
}
