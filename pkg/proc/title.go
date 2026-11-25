package proc

import (
	"regexp"
	"sync"
)

// What an icebath process is, as the name ps and top show for it says: the server, or a window on a profile. It never holds what a person
// wrote, a key or a path: a profile is named only while it is a profile's name, the default one not at all
type Title struct {
	Server  bool
	Profile string
}

// Longest name the system keeps for a process, in bytes, as Linux keeps it
const titleBytes = 15

// Shape of a profile's name, the only words of a person a title takes
var titleProfile = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// Name the process goes by: icebath, as alpha names every process; icebath server for the server; icebath and the profile a window works
// on when it is not the default one, cut to what the system keeps
func (t Title) String() string {
	switch {
	case t.Server:
		return "icebath server"
	case t.Profile == "" || t.Profile == "default" || !titleProfile.MatchString(t.Profile):
		return "icebath"
	}
	name := "icebath " + t.Profile
	return name[:min(len(name), titleBytes)]
}

// The name the process was last given, and whether the system took it
var titled struct {
	sync.Mutex
	name  string
	taken bool
}

// Names the process by the system's own means for what it is, at start and again whenever that changes: Linux names the first thread
// of the process, which ps and top read, macOS the thread that asks, and Windows names a process only after its program file. Never
// fatal; whether the system took the name is kept for Titled
func Retitle(t Title) {
	name := t.String()
	taken := retitle(name)
	titled.Lock()
	titled.name, titled.taken = name, taken
	titled.Unlock()
}

// Name the process was last given and whether the system took it; empty before Retitle
func Titled() (string, bool) {
	titled.Lock()
	defer titled.Unlock()
	return titled.name, titled.taken
}
