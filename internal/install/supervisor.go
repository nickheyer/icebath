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
	// s6 s6-supervise supervisor (used by s6-overlay containers).
	S6 = "s6"
	// Windows scheduled task that starts the server at sign-in through the launcher icebath writes.
	Task = "task"
)

// StartupScope is the scope of a Task whose launcher the account's Startup folder runs at sign-in, because Windows refused to register
// the scheduled task. Nothing can start it between sign-ins, and the launcher starts a failed server again itself.
const StartupScope = "startup"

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
	case S6:
		return "the s6 service " + s.Name
	case Task:
		if s.Scope == StartupScope {
			return "the Startup folder entry " + s.Name
		}
		return "the scheduled task " + s.Name
	}
	return ""
}
