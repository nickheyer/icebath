// Package credential classifies credential keys, detects masked values, sanitizes .env values, and derives secret variable names.
// It avoids importing internal/config so config writers can depend on it without cycles.
package credential

import (
	"slices"
	"strings"
)

// envEndings lists variable suffixes that mark HTTP header credentials requiring ASCII-only values.
var envEndings = []string{"_API_KEY", "_TOKEN", "_SECRET"}

// envStarts lists variable prefixes belonging to .env configuration.
var envStarts = []string{"TERMINAL_SSH"}

// envNames lists known service variables stored in .env.
var envNames = []string{"VOICE_TOOLS_OPENAI_KEY", "FIRECRAWL_API_URL", "API_SERVER_KEY", "BROWSERBASE_PROJECT_ID", "FAL_KEY",
	"TERMINAL_SSH_HOST", "TERMINAL_SSH_USER", "TERMINAL_SSH_KEY", "SUDO_PASSWORD"}

// Exact key names and suffixes that indicate a credential setting.
var (
	secretNames = []string{"api_key", "apikey", "key", "token", "access_token", "refresh_token", "id_token", "secret", "client_secret",
		"password", "passwd", "authorization", "private_key", "bearer", "jwt"}
	secretEndings = []string{"_api_key", "_token", "_secret", "_password", "_key", "_access_key"}
)

// plainEndings lists suffixes that indicate non-secret metadata (URLs, hosts, users, IDs, domains, schemes).
var plainEndings = []string{"_url", "_host", "_user", "_id", "_domain", "_scheme"}

// passwordWords lists final path segments representing user-chosen passwords.
var passwordWords = []string{"password", "passwd", "passphrase"}

// EnvKey reports whether key (without dots) is a recognized .env variable name, case-insensitively.
func EnvKey(key string) bool {
	if strings.Contains(key, ".") {
		return false
	}
	upper := strings.ToUpper(key)
	return slices.Contains(envNames, upper) || ending(upper, envEndings) ||
		slices.ContainsFunc(envStarts, func(start string) bool { return strings.HasPrefix(upper, start) })
}

// Secret reports whether the last non-index segment of key identifies a credential.
// .env keys are treated as secrets unless they end with a plain metadata suffix; other keys match secretNames or secretEndings.
func Secret(key string) bool {
	name := folded(key)
	if EnvKey(key) {
		return !ending(name, plainEndings)
	}
	return slices.Contains(secretNames, name) || ending(name, secretEndings)
}

// Password reports whether key ends with a password word (such as SUDO_PASSWORD or basic_auth.password).
// User-chosen passwords have arbitrary shapes, so mask-shaped values are allowed unless they match a stored value.
func Password(key string) bool {
	name := folded(key)
	return slices.ContainsFunc(passwordWords, func(word string) bool { return name == word || strings.HasSuffix(name, "_"+word) })
}

// HeaderEnv reports whether name ends in _API_KEY, _TOKEN, or _SECRET, indicating an ASCII-only request header credential.
func HeaderEnv(name string) bool {
	return ending(strings.ToUpper(name), envEndings)
}

// folded returns the last non-index segment of key in lowercase with dashes converted to underscores.
func folded(key string) string {
	split := strings.Split(key, ".")
	name := ""
	for i := len(split) - 1; i >= 0; i-- {
		if !index(split[i]) {
			name = split[i]
			break
		}
	}
	return strings.ReplaceAll(strings.ToLower(name), "-", "_")
}

// index reports whether part consists only of ASCII digits.
func index(part string) bool {
	if part == "" {
		return false
	}
	for _, r := range part {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func ending(text string, endings []string) bool {
	return slices.ContainsFunc(endings, func(end string) bool { return strings.HasSuffix(text, end) })
}
