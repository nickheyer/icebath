package install

import "sync"

// Supervisor describes the service manager supervising the current process, if any.
type Supervisor struct {
	Kind string `json:"kind,omitempty"`
	// Service unit, launchd label, Windows service name, or runit service directory name.
	Name string `json:"name,omitempty"`
	// Supervisor scope (user/system for systemd, gui/<uid>/system for launchd, or parent dir for runit).
	Scope string `json:"scope,omitempty"`
}

// Supported process supervisor kinds.
const (
	Systemd = "systemd"
	Launchd = "launchd"
	// Windows Service Control Manager.
	Service = "service"
	// runit runsv supervisor (used by termux-services, Void Linux, and containers).
	Runit = "runit"
)

// Cached supervisor detection for the current process.
var supervised = sync.OnceValue(supervisor)

// Supervised returns the service supervisor for this process, or empty Kind if unsupervised.
func Supervised() Supervisor {
	return supervised()
}

// Said returns a human-readable description of the supervisor, or empty if unsupervised.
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
