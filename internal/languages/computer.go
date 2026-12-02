package languages

import (
	"os"
	"strings"
	"sync"
)

// The language this computer is set to for its user, read once: the locale of the environment as programs read their messages by it,
// else what the system says; empty when neither names one
var computer = sync.OnceValue(func() string {
	for _, name := range []string{"LC_ALL", "LC_MESSAGES", "LANGUAGE", "LANG"} {
		value := strings.TrimSpace(os.Getenv(name))
		if name == "LANGUAGE" {
			value, _, _ = strings.Cut(value, ":")
		}
		if value != "" && value != "C" && value != "POSIX" && !strings.HasPrefix(value, "C.") {
			return value
		}
	}
	return system()
})

// The language this computer is set to for its user, empty when nothing names one
func Computer() string { return computer() }
