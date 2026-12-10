package languages

import (
	"cmp"
	"os"
	"strings"
	"sync"
)

// environment returns the POSIX locale from environment variables, or "" if unset.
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

// computer caches the system UI language from environment variables or OS settings.
var computer = sync.OnceValue(func() string { return cmp.Or(environment(), system()) })

// Computer returns the system UI language, or "" if none is detected.
func Computer() string { return computer() }

// unasked caches the system UI language without spawning external commands.
var unasked = sync.OnceValue(func() string { return cmp.Or(environment(), direct()) })

// Told returns the detected UI language from environment variables or direct OS APIs without running external commands.
func Told() string { return unasked() }
