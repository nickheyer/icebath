package redact

import (
	"maps"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// What a value filled from the vault shows as
const filledMark = "«redacted-vault-secret»"

// Most filled values a profile keeps, the oldest dropped first
const filledKept = 64

// Values the autofill vault wrote into web pages, by profile, scrubbed from every text a tool of that profile hands the model whatever
// its settings say, so a password a page echoes never reaches the session
var filled = struct {
	mu     sync.Mutex
	values map[string][]string
}{values: map[string][]string{}}

// Remembers a value the vault filled for the profile, and its form with line breaks taken out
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
	filled.values[profile] = kept
}

// Text with every value held for the profile replaced: those the vault filled, then those its secret sources applied, each set the
// longest first so no part of one is left behind
func Filled(profile, text string) string {
	if text == "" {
		return text
	}
	return scrubbed(scrubbed(text, FilledOf(profile), filledMark), Sources(profile), SourceMark)
}

// Values the vault filled for the profile, the longest first
func FilledOf(profile string) []string {
	filled.mu.Lock()
	values := slices.Clone(filled.values[profile])
	filled.mu.Unlock()
	longestFirst(values)
	return values
}

// Text with every value held for any profile replaced, those the vault filled and then those secret sources applied: a text that belongs
// to no profile, such as a record of icebath server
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

// Text with each value given replaced by the mark, in the order given
func scrubbed(text string, values []string, mark string) string {
	for _, v := range values {
		if v != "" && strings.Contains(text, v) {
			text = strings.ReplaceAll(text, v, mark)
		}
	}
	return text
}

// Most secrets of one profile kept of those the process got at run time, the oldest dropped first
const gotKept = 256

// Secrets the process got at run time rather than from the settings, by profile, empty for every profile, such as a key a sign-in
// returned, a token a renewal replaced or one a request carries. And what hears of a profile that got one it did not have
var got = struct {
	mu     sync.Mutex
	values map[string][]string
	heard  func(profile string)
}{values: map[string][]string{}}

// Remembers secrets the process got at run time for the profile, empty for every profile, and tells what hears of a new one before it
// returns, so a log record that holds it waits until the logs mask it. A value too short to be told from a word is left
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
	got.values[profile] = kept
	heard := got.heard
	got.mu.Unlock()
	if added && heard != nil {
		heard(profile)
	}
}

// Secrets the headers of a request carry: the credential of an Authorization header, but not one that signs each request again, the values
// of its cookies, and the value of each header whose name says it holds a secret, such as x-api-key or X-Amz-Security-Token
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

// Secrets the process got at run time for the profile, and those it got for every profile
func GotOf(profile string) []string {
	got.mu.Lock()
	defer got.mu.Unlock()
	return slices.Concat(got.values[profile], got.values[""])
}

// Has heard called with the profile, empty for every profile, each time the process gets a secret of it at run time that it did not have
func Hearing(heard func(profile string)) {
	got.mu.Lock()
	defer got.mu.Unlock()
	got.heard = heard
}

// Drops the values the vault filled for the profile and those its secret sources applied, as it is deleted
func Forget(profile string) {
	filled.mu.Lock()
	delete(filled.values, profile)
	filled.mu.Unlock()
	forgetSources(profile)
}

// Moves the values the vault filled for a profile and those its secret sources applied to its new name, as it is renamed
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
