package languages

import (
	"cmp"
	"os"
	"strings"
	"sync"
)

// The locale the environment names, as programs read their messages by it. Empty when it names none
func environment() string {
	for _, name := range []string{"LC_ALL", "LC_MESSAGES", "LANGUAGE", "LANG"} {
		value := strings.TrimSpace(os.Getenv(name))
		if name == "LANGUAGE" {
			value, _, _ = strings.Cut(value, ":")
		}
		if value != "" && value != "C" && value != "POSIX" && !strings.HasPrefix(value, "C.") {
			return value
		}
	}
	return ""
}

// The language this computer is set to for its user, read once: the locale of the environment, otherwise what the system says. Empty when
// neither names one
var computer = sync.OnceValue(func() string { return cmp.Or(environment(), system()) })

// The language this computer is set to for its user, empty when nothing names one
func Computer() string { return computer() }

// The language this computer names without a program being run to ask it, read once
var unasked = sync.OnceValue(func() string { return cmp.Or(environment(), direct()) })

// Told returns the language this computer is set to as far as it is told without running a program: the locale of the environment,
// otherwise what the system answers directly. It is empty where only a program could tell, which Computer runs.
func Told() string { return unasked() }
