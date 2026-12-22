package languages

import (
	"context"
	"os/exec"
	"regexp"
	"sync"
	"time"
)

// appleLanguage matches a language tag in macOS AppleLanguages output.
var appleLanguage = lazyRegexp(`"?([A-Za-z]{2,3}(?:-[A-Za-z0-9]{2,8})*)"?`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// systems returns the user's macOS languages from global defaults, most preferred first.
func systems() []string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/defaults", "read", "-g", "AppleLanguages").Output()
	if err != nil {
		return nil
	}
	var all []string
	for _, found := range appleLanguage().FindAllSubmatch(out, -1) {
		all = append(all, string(found[1]))
	}
	return all
}

// direct returns "" on macOS because reading AppleLanguages requires running defaults.
func direct() string { return "" }
