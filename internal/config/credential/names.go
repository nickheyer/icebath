// Package credential holds the rules that tell a credential from any other value of the settings and of the .env: which names hold a key,
// which values are a masked copy of a key that a writer must refuse, how a value of the .env is cleaned before it is written, and the name
// of the variable a key is kept in outside the settings file. It imports nothing of the settings, so every writer of them can call it
package credential

import (
	"slices"
	"strings"
)

// Endings of a variable name that make it a credential of the .env, and the endings of a variable whose value goes into a header of a
// request, which must be ASCII
var envEndings = []string{"_API_KEY", "_TOKEN", "_SECRET"}

// Starts of a variable name that make it a variable of the .env
var envStarts = []string{"TERMINAL_SSH"}

// Variables of the services icebath reaches that the .env keeps by name, beside those shaped like a credential
var envNames = []string{"VOICE_TOOLS_OPENAI_KEY", "FIRECRAWL_API_URL", "API_SERVER_KEY", "BROWSERBASE_PROJECT_ID", "FAL_KEY",
	"TERMINAL_SSH_HOST", "TERMINAL_SSH_USER", "TERMINAL_SSH_KEY", "SUDO_PASSWORD"}

// What makes the name of a part of the settings a credential: the whole name, or how it ends
var (
	secretNames = []string{"api_key", "apikey", "key", "token", "access_token", "refresh_token", "id_token", "secret", "client_secret",
		"password", "passwd", "authorization", "private_key", "bearer", "jwt"}
	secretEndings = []string{"_api_key", "_token", "_secret", "_password", "_key", "_access_key"}
)

// Endings that make a variable of the .env no credential: an address, a host, a user, an id, a domain or a scheme of a service
var plainEndings = []string{"_url", "_host", "_user", "_id", "_domain", "_scheme"}

// Words a name of a password ends with, after an underscore or as the whole name
var passwordWords = []string{"password", "passwd", "passphrase"}

// Whether a key with no dots names a variable of the .env that holds a credential or the address of one: a variable icebath knows by
// name, one ending in _API_KEY, _TOKEN or _SECRET, or one of the SSH terminal, in any case
func EnvKey(key string) bool {
	if strings.Contains(key, ".") {
		return false
	}
	upper := strings.ToUpper(key)
	return slices.Contains(envNames, upper) || ending(upper, envEndings) ||
		slices.ContainsFunc(envStarts, func(start string) bool { return strings.HasPrefix(upper, start) })
}

// Whether the last part of a key names a credential, read in lower case with its dashes as underscores, so a header such as X-API-Key
// counts. A variable of the .env is a credential unless its name says it is an address, a host, a user, an id, a domain or a scheme; any
// other name is one when it is a name keys are kept under, such as api_key, token or authorization, or ends as one, such as
// client_secret. A word that only holds one, such as token_count, is no credential
func Secret(key string) bool {
	name := folded(key)
	if EnvKey(key) {
		return !ending(name, plainEndings)
	}
	return slices.Contains(secretNames, name) || ending(name, secretEndings)
}

// Whether the last part of a key names a password a person chose, such as SUDO_PASSWORD or basic_auth.password: such a value has no
// shape of its own, so one that looks like a mask may still be the password
func Password(key string) bool {
	name := folded(key)
	return slices.ContainsFunc(passwordWords, func(word string) bool { return name == word || strings.HasSuffix(name, "_"+word) })
}

// Whether the value of a variable goes into a header of a request, which carries ASCII alone: a name ending in _API_KEY, _TOKEN or
// _SECRET in any case. A name that only ends in _KEY may hold a path, as TERMINAL_SSH_KEY does
func HeaderEnv(name string) bool {
	return ending(strings.ToUpper(name), envEndings)
}

// Last part of a key in lower case with its dashes as underscores. A part of digits alone addresses an item of a list, so the name of
// the item is that of its list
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

// Whether a part of a key is a whole number, which addresses an item of a list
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
