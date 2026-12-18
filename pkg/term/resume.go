package term

import (
	"os"
	"sync"
)

// ResumeVariable authenticates OSC 7577 program resume reports for one terminal pane.
const ResumeVariable = "OSC7577_TOKEN"

var (
	resumeMu sync.Mutex
	// Pane credential claimed from the environment for this process's lifetime.
	claimed string
	// resumeToken matches the pane credential format, compiled on first use.
	resumeToken = lazyRegexp(`^[A-Za-z0-9_-]{22,64}$`)
)

// ValidResumeToken reports whether token matches the pane credential format (22 to 64 URL-safe base64 chars).
func ValidResumeToken(token string) bool {
	return resumeToken().MatchString(token)
}

// ClaimResumeToken removes ResumeVariable from the environment so child processes do not inherit
// it, caches any valid token, and returns the cached token (discarding malformed values without
// overwriting a valid cached token). Must be called before spawning child processes.
func ClaimResumeToken() string {
	resumeMu.Lock()
	defer resumeMu.Unlock()
	if token, ok := os.LookupEnv(ResumeVariable); ok {
		os.Unsetenv(ResumeVariable)
		if ValidResumeToken(token) {
			claimed = token
		}
	}
	return claimed
}
