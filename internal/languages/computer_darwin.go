package languages

import (
	"context"
	"os/exec"
	"regexp"
	"time"
)

// A language of the list macOS keeps of the user's languages
var appleLanguage = regexp.MustCompile(`"?([A-Za-z]{2,3}(?:-[A-Za-z0-9]{2,8})*)"?`)

// The first language of the user's preferred languages of macOS, as the defaults of the global domain list them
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

// macOS tells its languages through a program alone
func direct() string { return "" }
