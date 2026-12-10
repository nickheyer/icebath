package languages

import (
	"context"
	"os/exec"
	"regexp"
	"time"
)

// appleLanguage matches a language tag in macOS AppleLanguages output.
var appleLanguage = regexp.MustCompile(`"?([A-Za-z]{2,3}(?:-[A-Za-z0-9]{2,8})*)"?`)

// system returns the user's primary macOS language from global defaults.
func system() string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/defaults", "read", "-g", "AppleLanguages").Output()
	if err != nil {
		return ""
	}
	if found := appleLanguage.FindSubmatch(out); found != nil {
		return string(found[1])
	}
	return ""
}

// direct returns "" on macOS because reading AppleLanguages requires running defaults.
func direct() string { return "" }
