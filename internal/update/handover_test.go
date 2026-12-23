package update

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/install"
)

// TestAnUpdateNeverStopsAProgramThatEmbedsAServer verifies what an update asks of each other process of the installation: a program that
// runs an icebath server in its own process is only told, whatever the update restarts, forces or changes in the data format, while the
// icebath servers keep their rules.
func TestAnUpdateNeverStopsAProgramThatEmbedsAServer(t *testing.T) {
	embedded := install.Process{PID: 11, Purpose: install.Embedded}
	supervised := install.Process{PID: 12, Purpose: install.Server, Supervisor: install.Supervisor{Kind: install.Systemd, Name: "icebath"}}
	byHand := install.Process{PID: 13, Purpose: install.Server}
	cases := []struct {
		name                    string
		restarts, force, epoch  bool
		drift                   string
		process                 install.Process
		want                    install.Want
		stopping, driftConsults bool
	}{
		{name: "embedded, plain update", process: embedded, want: install.Notice},
		{name: "embedded, restarting update", restarts: true, process: embedded, want: install.Notice},
		{name: "embedded, forced restarting update", restarts: true, force: true, process: embedded, want: install.Notice},
		{name: "embedded, new data format", restarts: true, force: true, epoch: true, process: embedded, want: install.Notice},
		{name: "supervised server restarts itself", restarts: true, process: supervised, want: install.Restart, driftConsults: true},
		{name: "supervised server whose unit runs another program", restarts: true, drift: "drift", process: supervised,
			want: install.Spare, driftConsults: true},
		{name: "supervised server, forced", restarts: true, force: true, process: supervised, want: install.Spare},
		{name: "supervised server, new data format", restarts: true, epoch: true, process: supervised, want: install.Spare},
		{name: "server started by hand", restarts: true, process: byHand, want: install.Idle, stopping: true},
		{name: "server started by hand, forced", restarts: true, force: true, process: byHand, want: install.End, stopping: true},
		{name: "server, new data format, no restart", epoch: true, process: byHand, want: install.End},
		{name: "server, no restart", process: supervised, want: install.Notice},
	}
	for _, c := range cases {
		h := &handover{restarts: c.restarts, force: c.force, epoch: c.epoch}
		consulted := false
		want, stopping := h.want(c.process, func() string {
			consulted = true
			return c.drift
		})
		if want != c.want || stopping != c.stopping {
			t.Errorf("%s: want = %q, stopping %v, want %q, stopping %v", c.name, want, stopping, c.want, c.stopping)
		}
		if consulted != c.driftConsults {
			t.Errorf("%s: the service definition was read %v, want %v", c.name, consulted, c.driftConsults)
		}
	}
}

// TestProcessesAreNamedForWhatTheyAre verifies the words an update uses for a process.
func TestProcessesAreNamedForWhatTheyAre(t *testing.T) {
	for _, c := range []struct {
		process install.Process
		want    string
	}{
		{install.Process{PID: 4242, Purpose: install.Server, Profile: "work"}, "icebath server 4242 on work"},
		{install.Process{PID: 4243, Purpose: install.Embedded}, "program 4243 with an embedded icebath server"},
		{install.Process{PID: 4244, Purpose: install.Embedded, Profile: "home"}, "program 4244 with an embedded icebath server on home"},
		{install.Process{PID: 4245}, "icebath process 4245"},
	} {
		if got := processSaid(c.process); got != c.want {
			t.Errorf("processSaid(%+v) = %q, want %q", c.process, got, c.want)
		}
	}
	if got := purposeSaid(install.Embedded); got != "program with an embedded icebath server" {
		t.Errorf("purposeSaid(Embedded) = %q", got)
	}
}
