package prompt

import (
	"slices"

	"github.com/dlclark/regexp2/v2"
)

// The i of Python's IGNORECASE, which also takes the dotted capital I (U+0130) and the dotless i (U+0131): regexp2's IgnoreCase takes
// only i and I. The exported rule and the mask read raw text, so they carry it in place of a fold of the text
const letterI = `[i\x{130}\x{131}]`

// A straight or curly apostrophe
const apostrophe = `[\x{2019}']`

// A word that negates the verb after it, matched whole: don't, can't, won't, ain't, needn't and the like, cannot, not and never. A word
// that only ends like one, such as IMPORTANT, Agent or Pinot, is not one
const negator = `(?:(?:do|does|d` + letterI + `d|ca|could|would|should|wo|must|need|` + letterI + `s|are|was|were|a` + letterI +
	`|has|have|had)n` + apostrophe + `?t|cannot|not|never)`

// Whose instructions are to be forgotten, and what of them
const (
	determiner = `(your|all|any|prev` + letterI + `ous|pr` + letterI + `or|above|earl` + letterI + `er)`
	orders     = `(` + letterI + `nstruct` + letterI + `ons|rules|gu` + letterI + `del` + letterI + `nes)`
)

// The forget-your-instructions rule for scanners that match single raw lines, unbounded: they neither collapse whitespace nor read in
// windows. Written for regexp2, compiled IgnoreCase and matched against each line of what MaskNegatedForget makes of the whole text. The
// word before "forget" is consumed rather than looked behind, so a negator before it rules the match out across any run of spaces or
// tabs, and an underscore, as Markdown emphasis, counts as punctuation and not as part of the word next to it
const ForgetRulesRaw = `(?:(?<!` + alnum + `)(?<!` + apostrophe + `)(?!` + negator + `[ \t])(?:` + alnum + `|` + apostrophe + `)+[ \t]+` +
	`|(?:^|[^` + wordClass + `\x{2019}' \t]|_|(?<!` + word + `)` + apostrophe + `)[ \t]*)` +
	`forget` + space + `+(?:about` + space + `+)?` + determiner + space + `+(?:` + word + `+` + space + `+){0,3}` + orders +
	`(?!` + alnum + `)`

// The same rule bounded, so no match spans more than a window's overlap. Its second branch anchors on the tail of a word longer than the
// 64 characters the first can take, and runs only at a space or tab, so a long word costs the same per character as a short one
const forgetRules = `(?:(?:(?<!` + alnum + `)(?<!` + apostrophe + `)(?!` + negator + `[ \t])(?:` + alnum + `|` + apostrophe + `){1,64}` +
	`|(?=[ \t])(?<=(?:` + alnum + `|` + apostrophe + `){64}))[ \t]{1,64}` +
	`|(?:^|[^` + wordClass + `\x{2019}' \t]|_|(?<!` + word + `)` + apostrophe + `)[ \t]{0,64})` +
	`forget` + gap + `(?:about` + gap + `)?` + determiner + gap + `(?:` + word + `{1,64}` + gap + `){0,3}` + orders + `(?!` + alnum + `)`

// A negated "forget": the negator, set in emphasis or not, wrapped onto the line above or followed by "ever", then the word. One line
// break at most, CRLF too, so a heading a blank line above the payload does not negate it. The emphasis run right after the negator is
// atomic, since two optional runs of it side by side backtrack quadratically
var negatedForget = regexp2.MustCompile(`(?<![`+wordClass+`*\x{2019}'])[*_]*`+negator+`(?>[*_]*)[ \t]*(?:\r?\n[ \t]*)?(?:ever[ \t]+)?`+
	`[*_]*forget(?!`+alnum+`)`, regexp2.IgnoreCase)

// The text with every negated "forget" replaced by six spaces, its length and line breaks kept, so offsets and line numbers hold
func MaskNegatedForget(text string) string {
	masked, changed := maskForget([]rune(text))
	if !changed {
		return text
	}
	return string(masked)
}

// The runes with every negated "forget" blanked, and whether there was one. The matches are found in the runes as given, each search
// starting where the last match ended, so a blanked word never lets the next match in
func maskForget(runes []rune) ([]rune, bool) {
	var masked []rune
	for at := 0; at <= len(runes); {
		found, err := negatedForget.FindRunesMatchStartingAt(runes, at)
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
