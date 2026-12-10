package config

import (
	"strconv"
	"strings"
)

// Picker kinds declared in Setting.Picks.
const (
	// PickModel selects a model paired with its provider.
	PickModel = "model"
	// PickProvider selects a configured provider ID.
	PickProvider = "provider"
	// PickAccount selects an account under a provider.
	PickAccount = "account"
)

// Kind returns the picker kind from a Picks string (e.g., "model" from "model:openrouter").
func Kind(picks string) string {
	kind, _, _ := strings.Cut(picks, ":")
	return kind
}

// ModelOf builds a model picker specification restricted to the given provider kinds or IDs.
func ModelOf(kinds ...string) string {
	return PickModel + ":" + strings.Join(kinds, ",")
}

// Of: parses a comma-separated list of provider kinds or IDs.
func Of(of string) []string {
	var out []string
	for _, each := range strings.Split(of, ",") {
		if each = strings.TrimSpace(each); each != "" {
			out = append(out, each)
		}
	}
	return out
}

// Keys exchanged in picker Ask.Values and Done results.
const (
	AskProvider = "provider"
	AskModel    = "model"
	AskAccount  = "account"
	AskEffort   = "effort"
	// Active session model and context token count passed to model guards.
	AskFrom = "from"
	AskHeld = "held"
	// Confirmation token returned after accepting a model guard warning.
	AskConfirmed = "confirmed"
)

// Owner returns the provider ID for a provider-scoped setting key, or empty otherwise.
func Owner(key string) string {
	parts := strings.Split(strings.ToLower(key), ".")
	if len(parts) < 3 || parts[0] != Key {
		return ""
	}
	return parts[1]
}

// Beside returns the sibling provider setting key for a model or account setting key, preserving the prefix.
func Beside(key string) string {
	if Owner(key) != "" {
		return ""
	}
	prefix, last := "", key
	if cut := strings.LastIndex(key, "."); cut >= 0 {
		prefix, last = key[:cut+1], key[cut+1:]
	}
	last = strings.ToLower(last)
	for _, kind := range []string{PickModel, PickAccount} {
		switch {
		case last == kind:
			return prefix + PickProvider
		case strings.HasSuffix(last, "_"+kind):
			return prefix + strings.TrimSuffix(last, kind) + PickProvider
		}
	}
	return ""
}

// Pair formats a provider and model as "provider:model", or just model if provider is empty.
func Pair(provider, model string) string {
	if provider == "" {
		return model
	}
	return provider + ":" + model
}

// Split separates "<provider>:<model>" when isProvider recognizes the prefix before the first colon.
func Split(item string, isProvider func(id string) bool) (provider, model string) {
	item = strings.TrimSpace(item)
	if before, after, ok := strings.Cut(item, ":"); ok && isProvider(strings.TrimSpace(before)) {
		return strings.TrimSpace(before), strings.TrimSpace(after)
	}
	return "", item
}

// Maximum length of a generated config key.
const keyLength = 40

// KeyOf converts a display name into a unique lowercase slug up to 40 characters.
func KeyOf(name, fallback string, taken func(key string) bool) string {
	var out strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			out.WriteRune(r)
		case out.Len() > 0 && !strings.HasSuffix(out.String(), "-"):
			out.WriteByte('-')
		}
	}
	key := strings.Trim(out.String(), "-")
	if len(key) > keyLength {
		key = strings.TrimRight(key[:keyLength], "-")
	}
	if key == "" {
		key = fallback
	}
	for n, candidate := 2, key; ; n, candidate = n+1, key+"-"+strconv.Itoa(n) {
		if !taken(candidate) {
			return candidate
		}
	}
}
