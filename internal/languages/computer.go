package languages

import (
	"cmp"
	"os"
	"slices"
	"strings"
	"sync"
)

// environments returns the POSIX locales the environment names, most preferred first: LC_ALL, LC_MESSAGES, each entry of LANGUAGE,
// then LANG, leaving out empty entries, C and POSIX.
func environments() []string {
	var out []string
	for _, name := range []string{"LC_ALL", "LC_MESSAGES", "LANGUAGE", "LANG"} {
		values := []string{os.Getenv(name)}
		if name == "LANGUAGE" {
			values = strings.Split(values[0], ":")
		}
		for _, value := range values {
			if value = strings.TrimSpace(value); value != "" && value != "C" && value != "POSIX" && !strings.HasPrefix(value, "C.") {
				out = append(out, value)
			}
		}
	}
	return out
}

// environment returns the POSIX locale the environment names first, or "" if it names none.
func environment() string {
	if all := environments(); len(all) > 0 {
		return all[0]
	}
	return ""
}

// first returns the first of values, or "" when there is none.
func first(values []string) string {
	if len(values) > 0 {
		return values[0]
	}
	return ""
}

// computers caches the user's languages on this computer, most preferred first: those the environment names, then those the system's
// settings list, each once.
var computers = sync.OnceValue(func() []string {
	var all []string
	for _, value := range append(environments(), systems()...) {
		if !slices.Contains(all, value) {
			all = append(all, value)
		}
	}
	return all
})

// Computers returns the user's languages on this computer, most preferred first, as tags or locale strings: the locales the environment
// names (LC_ALL, LC_MESSAGES, each entry of LANGUAGE, LANG), then the languages the system's settings list. A client sends them to
// LanguageService.Pick as the computer's languages.
func Computers() []string { return slices.Clone(computers()) }

// computer caches the system UI language: the first of Computers, read from the system's settings only when the environment names
// none.
var computer = sync.OnceValue(func() string { return cmp.Or(environment(), first(systems())) })

// Computer returns the system UI language, or "" if none is detected.
func Computer() string { return computer() }

// unasked caches the system UI language without spawning external commands.
var unasked = sync.OnceValue(func() string { return cmp.Or(environment(), direct()) })

// Told returns the detected UI language from environment variables or direct OS APIs without running external commands.
func Told() string { return unasked() }
