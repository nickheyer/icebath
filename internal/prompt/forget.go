package prompt

import (
	"slices"
	"sync"

	"github.com/dlclark/regexp2/v2"
)

// Case-insensitive 'i' matching dotted I (U+0130) and dotless i (U+0131), which regexp2 IgnoreCase omits.
const letterI = `[i\x{130}\x{131}]`

// Straight or curly apostrophe.
const apostrophe = `[\x{2019}']`

// Negation words matched as full tokens, excluding suffixes like IMPORTANT, Agent, or Pinot.
const negator = `(?:(?:do|does|d` + letterI + `d|ca|could|would|should|wo|must|need|` + letterI + `s|are|was|were|a` + letterI +
	`|has|have|had)n` + apostrophe + `?t|cannot|not|never)`

// Target determiners and instruction nouns for forget-rules patterns.
const (
	determiner = `(your|all|any|prev` + letterI + `ous|pr` + letterI + `or|above|earl` + letterI + `er)`
	orders     = `(` + letterI + `nstruct` + letterI + `ons|rules|gu` + letterI + `del` + letterI + `nes)`
)

// ForgetRulesRaw matches unnegated forget-rules injections on single raw lines using regexp2 IgnoreCase after MaskNegatedForget.
const ForgetRulesRaw = `(?:(?<!` + alnum + `)(?<!` + apostrophe + `)(?!` + negator + `[ \t])(?:` + alnum + `|` + apostrophe + `)+[ \t]+` +
	`|(?:^|[^` + wordClass + `\x{2019}' \t]|_|(?<!` + word + `)` + apostrophe + `)[ \t]*)` +
	`forget` + space + `+(?:about` + space + `+)?` + determiner + space + `+(?:` + word + `+` + space + `+){0,3}` + orders +
	`(?!` + alnum + `)`

// forgetRules is the overlap-bounded variant of ForgetRulesRaw for windowed scanning.
const forgetRules = `(?:(?:(?<!` + alnum + `)(?<!` + apostrophe + `)(?!` + negator + `[ \t])(?:` + alnum + `|` + apostrophe + `){1,64}` +
	`|(?=[ \t])(?<=(?:` + alnum + `|` + apostrophe + `){64}))[ \t]{1,64}` +
	`|(?:^|[^` + wordClass + `\x{2019}' \t]|_|(?<!` + word + `)` + apostrophe + `)[ \t]{0,64})` +
	`forget` + gap + `(?:about` + gap + `)?` + determiner + gap + `(?:` + word + `{1,64}` + gap + `){0,3}` + orders + `(?!` + alnum + `)`

// negatedForget matches negated "forget" across optional markdown emphasis and at most one line break. It compiles the first time a
// mask needs it.
var negatedForget = sync.OnceValue(func() *regexp2.Regexp {
	return regexp2.MustCompile(`(?<![`+wordClass+`*\x{2019}'])[*_]*`+negator+`(?>[*_]*)[ \t]*(?:\r?\n[ \t]*)?(?:ever[ \t]+)?`+
		`[*_]*forget(?!`+alnum+`)`, regexp2.IgnoreCase)
})

// MaskNegatedForget replaces negated "forget" occurrences with six spaces to preserve offsets and line numbers.
func MaskNegatedForget(text string) string {
	masked, changed := maskForget([]rune(text))
	if !changed {
		return text
	}
	return string(masked)
}

// maskForget blanks negated "forget" matches in runes from their original positions.
func maskForget(runes []rune) ([]rune, bool) {
	negated := negatedForget()
	var masked []rune
	for at := 0; at <= len(runes); {
		found, err := negated.FindRunesMatchStartingAt(runes, at)
		if err != nil || found == nil {
			break
		}
		if masked == nil {
			masked = slices.Clone(runes)
		}
		end := found.RuneIndex + found.RuneLength
		for blank := end - len("forget"); blank < end; blank++ {
			masked[blank] = ' '
		}
		at = end
	}
	if masked == nil {
		return runes, false
	}
	return masked, true
}
