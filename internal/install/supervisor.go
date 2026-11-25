package install

import "sync"

// How a process runs under a program that starts it, and starts it again, empty Kind for none
type Supervisor struct {
	Kind string `json:"kind,omitempty"`
	// The unit, the label, the name of the Windows service, or the service folder of runit
	Name string `json:"name,omitempty"`
	// systemd: user or system; launchd: the domain, such as gui/501 or system; runit: the folder of its services
	Scope string `json:"scope,omitempty"`
}

// Programs that run a process
const (
	Systemd = "systemd"
	Launchd = "launchd"
	// The service manager of Windows
	Service = "service"
	// runit's runsv, which termux-services runs services with on Termux, and Void Linux and many containers on Linux
	Runit = "runit"
)

// Supervisor of this process, read from its own environment once
var supervised = sync.OnceValue(supervisor)

// How this process runs, empty Kind when nothing runs it
func Supervised() Supervisor {
	return supervised()
}

// The supervisor in words a person reads, such as the systemd user unit icebath.service; empty for none
func (s Supervisor) Said() string {
	switch s.Kind {
	case Systemd:
		return "the systemd " + s.Scope + " unit " + s.Name
	case Launchd:
		return "the launchd job " + s.Name
	case Service:
		if s.Name == "" {
			return "a Windows service"
		}
		return "the Windows service " + s.Name
	case Runit:
		return "the runit service " + s.Name
	}
	return ""
}
