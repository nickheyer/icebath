package redact

import (
	"maps"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// Marker replacing vault-autofilled secret values.
const filledMark = "«redacted-vault-secret»"

// Maximum number of vault-filled values retained per profile (oldest evicted first).
const filledKept = 64

// Tracks vault-autofilled values per profile so tool outputs never leak echoed passwords. Fill makes the map on its first write.
var filled struct {
	mu     sync.Mutex
	values map[string][]string
}

// Fill records a vault-filled value for profile along with its newline-stripped variant.
func Fill(profile, value string) {
	if value == "" {
		return
	}
	stripped := strings.NewReplacer("\r", "", "\n", "").Replace(value)
	filled.mu.Lock()
	defer filled.mu.Unlock()
	kept := filled.values[profile]
	for _, v := range []string{value, stripped} {
		if v == "" {
			continue
		}
		kept = append(slices.DeleteFunc(kept, func(old string) bool { return old == v }), v)
	}
	if len(kept) > filledKept {
		kept = kept[len(kept)-filledKept:]
	}
	if filled.values == nil {
		filled.values = map[string][]string{}
	}
	filled.values[profile] = kept
}

// Filled replaces all vault-filled and secret-source values recorded for profile, longest first.
func Filled(profile, text string) string {
	if text == "" {
		return text
	}
	return scrubbed(scrubbed(text, FilledOf(profile), filledMark), Sources(profile), SourceMark)
}

// FilledOf returns the vault-filled values recorded for profile, ordered longest first.
func FilledOf(profile string) []string {
	filled.mu.Lock()
	values := slices.Clone(filled.values[profile])
	filled.mu.Unlock()
	longestFirst(values)
	return values
}

// FilledAny replaces vault-filled and secret-source values from all profiles for unattributed text (e.g., server logs).
func FilledAny(text string) string {
	if text == "" {
		return text
	}
	var values []string
	filled.mu.Lock()
	for _, profile := range slices.Sorted(maps.Keys(filled.values)) {
		values = append(values, filled.values[profile]...)
	}
	filled.mu.Unlock()
	longestFirst(values)
	return scrubbed(scrubbed(text, values, filledMark), sourcesAny(), SourceMark)
}

// scrubbed replaces each value in text with mark in slice order.
func scrubbed(text string, values []string, mark string) string {
	for _, v := range values {
		if v != "" && strings.Contains(text, v) {
			text = strings.ReplaceAll(text, v, mark)
		}
	}
	return text
}

// Maximum runtime secrets retained per profile (oldest evicted first).
const gotKept = 256

// Stores runtime-acquired secrets per profile (empty key applies globally) and notifies the registered listener on new additions.
// Got makes the map on its first write.
var got struct {
	mu     sync.Mutex
	values map[string][]string
	heard  func(profile string)
}

// Got records runtime secrets for profile (empty for all profiles) and notifies the listener before returning
// if any new value of length >= Least was added.
func Got(profile string, values ...string) {
	got.mu.Lock()
	kept, added := got.values[profile], false
	for _, value := range values {
		if value = strings.TrimSpace(value); utf8.RuneCountInString(value) >= Least && !slices.Contains(kept, value) {
			kept, added = append(kept, value), true
		}
	}
	if len(kept) > gotKept {
		kept = kept[len(kept)-gotKept:]
	}
	if got.values == nil {
		got.values = map[string][]string{}
	}
	got.values[profile] = kept
	heard := got.heard
	got.mu.Unlock()
	if added && heard != nil {
		heard(profile)
	}
}

// Carried extracts secret values from HTTP headers: Authorization/Proxy-Authorization credentials
// (excluding per-request AWS4 signatures), Cookie values, and headers with secret-indicating names.
func Carried(header map[string][]string) []string {
	var out []string
	for name, values := range header {
		for _, value := range values {
			value = strings.TrimSpace(value)
			switch {
			case strings.EqualFold(name, "Authorization") || strings.EqualFold(name, "Proxy-Authorization"):
				scheme, credential, ok := strings.Cut(value, " ")
				switch {
				case !ok:
					out = append(out, scheme)
				case !strings.HasPrefix(scheme, "AWS4-"):
					out = append(out, strings.TrimSpace(credential))
				}
			case strings.EqualFold(name, "Cookie"):
				for pair := range strings.SplitSeq(value, ";") {
					if _, held, ok := strings.Cut(pair, "="); ok {
						out = append(out, strings.TrimSpace(held))
					}
				}
			case SecretName(strings.ReplaceAll(name, "-", "_")):
				out = append(out, value)
			}
		}
	}
	return out
}

// GotOf returns runtime secrets recorded for profile plus global runtime secrets.
func GotOf(profile string) []string {
	got.mu.Lock()
	defer got.mu.Unlock()
	return slices.Concat(got.values[profile], got.values[""])
}

// Hearing registers a callback invoked whenever Got records a new runtime secret for a profile.
func Hearing(heard func(profile string)) {
	got.mu.Lock()
	defer got.mu.Unlock()
	got.heard = heard
}

// Forget removes all vault-filled and secret-source values stored for a deleted profile.
func Forget(profile string) {
	filled.mu.Lock()
	delete(filled.values, profile)
	filled.mu.Unlock()
	forgetSources(profile)
}

// Rename transfers vault-filled and secret-source values from old to renamed when a profile is renamed.
func Rename(old, renamed string) {
	if old == renamed {
		return
	}
	filled.mu.Lock()
	if values, ok := filled.values[old]; ok {
		kept := filled.values[renamed]
		for _, v := range values {
			kept = append(slices.DeleteFunc(kept, func(have string) bool { return have == v }), v)
		}
		if len(kept) > filledKept {
			kept = kept[len(kept)-filledKept:]
		}
		filled.values[renamed] = kept
		delete(filled.values, old)
	}
	filled.mu.Unlock()
	renameSources(old, renamed)
}
