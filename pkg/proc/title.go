package proc

import (
	"regexp"
	"sync"
)

// Title describes the process role and sanitized profile name shown in process listings.
type Title struct {
	Server  bool
	Profile string
}

// Linux TASK_COMM_LEN limit excluding NUL terminator.
const titleBytes = 15

// Allowed pattern for profile names included in process titles.
var titleProfile = lazyRegexp(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// String formats the process title truncated to titleBytes.
func (t Title) String() string {
	switch {
	case t.Server:
		return "icebath server"
	case t.Profile == "" || t.Profile == "default" || !titleProfile().MatchString(t.Profile):
		return "icebath"
	}
	name := "icebath " + t.Profile
	return name[:min(len(name), titleBytes)]
}

// Tracks the most recent process title and whether the OS accepted it.
var titled struct {
	sync.Mutex
	name  string
	taken bool
}

// Retitle sets the OS process or thread name on a best-effort basis and records the result. A title the OS already took stays.
func Retitle(t Title) {
	name := t.String()
	if current, taken := Titled(); taken && current == name {
		return
	}
	taken := retitle(name)
	titled.Lock()
	titled.name, titled.taken = name, taken
	titled.Unlock()
}

// Titled returns the last title passed to Retitle and whether the OS accepted it.
func Titled() (string, bool) {
	titled.Lock()
	defer titled.Unlock()
	return titled.name, titled.taken
}
